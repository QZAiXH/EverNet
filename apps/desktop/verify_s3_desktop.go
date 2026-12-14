//go:build darwin && verify_s3_desktop && !verify_s1_desktop && !verify_s2_desktop

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
	core "github.com/QZAiXH/EverNet/core/go"
	"github.com/egoist/mygo"
)

func runS3VerificationWindow() error {
	if os.Getenv("EVERNET_VERIFY_S3_CHILD") != "1" {
		return errors.New("S3 WebView fixture requires inherited test pipes")
	}
	requests, responses := os.NewFile(3, "S3 test requests"), os.NewFile(4, "S3 test responses")
	defer requests.Close()
	defer responses.Close()
	options := desktopWindowOptions()
	options.Hidden = true
	options.Page.Session = mygo.NewEphemeralSession()
	done := make(chan error, 1)
	observer := &s3NativePages{}
	mygo.Intercept(observer.observe)
	if err := runWindowWithBindings(options, func(page *mygo.Page) {
		go func() {
			done <- serveS3VerificationPage(page, requests, responses)
			mygo.App.Quit()
		}()
	}, func(bridge *bootstrap.BootstrapBridge) {
		mygo.BindAs("S3NativeBridge", bridge)
		mygo.BindAs("S3NativeObservation", observer)
	}); err != nil {
		return errors.New("S3 WebView startup failed")
	}
	select {
	case err := <-done:
		return err
	default:
		return errors.New("S3 WebView stopped early")
	}
}

type s3WebCall struct {
	cursor           string
	cycle            uint64
	PageID           uint64                 `json:"pageID"`
	Method           string                 `json:"method"`
	Sequence         uint64                 `json:"sequence"`
	Phase            string                 `json:"phase"`
	Reason           string                 `json:"reason"`
	OK               bool                   `json:"ok"`
	Generation       uint64                 `json:"generation"`
	Requested        uint64                 `json:"requestGeneration"`
	Revision         uint64                 `json:"revision"`
	RoomID           string                 `json:"roomID"`
	SpaceID          string                 `json:"spaceID"`
	OperationID      string                 `json:"operationID"`
	OperationMatches bool                   `json:"operationMatches"`
	TargetEventID    string                 `json:"targetEventID"`
	InviteEventID    string                 `json:"inviteEventID"`
	JoinEventID      string                 `json:"joinEventID"`
	MembershipID     string                 `json:"membershipID"`
	MXID             string                 `json:"mxid"`
	State            string                 `json:"state"`
	EventID          string                 `json:"eventID"`
	InviteID         string                 `json:"inviteID"`
	DepartureID      string                 `json:"departureID"`
	BindingID        string                 `json:"bindingID"`
	SendGeneration   string                 `json:"sendGeneration"`
	RoomState        string                 `json:"roomState"`
	Departure        *core.S3SpaceDeparture `json:"departure"`
	Action           string                 `json:"action"`
	KeyRecovery      string                 `json:"keyRecovery"`
	CiphertextStatus string                 `json:"ciphertextStatus"`
	InviteMaxUses    uint32                 `json:"inviteMaxUses"`
	InviteTTL        time.Duration          `json:"inviteTTL"`
}

type s3WebRoom struct {
	space, join, binding, generation, state string
	canInvite                               bool
}

func s3ObservedRoom(room core.S3Room) s3WebRoom {
	if room.Send == nil || room.Membership != "joined" {
		return s3WebRoom{}
	}
	return s3WebRoom{
		space: room.SpaceID, join: room.JoinEventID, binding: room.BindingID,
		generation: room.Send.SendGeneration, state: room.Send.State,
		canInvite: room.Permissions != nil && room.Permissions.CanInvite,
	}
}

type s3WebRoomList struct {
	revision      uint64
	cycle         uint64
	next          string
	items         map[string]s3WebRoom
	roomRevisions map[string]uint64
}

func (list *s3WebRoomList) restrictFromLatePage(rooms []core.S3Room, revision uint64) {
	for _, room := range rooms {
		current, known := list.items[room.RoomID]
		if known && revision > list.roomRevisions[room.RoomID] && current != s3ObservedRoom(room) {
			list.items[room.RoomID] = s3WebRoom{}
			list.roomRevisions[room.RoomID] = revision
			list.revision = max(list.revision, revision)
		}
	}
}

func (previous s3WebRoomList) updated(incoming s3WebRoomList) s3WebRoomList {
	if incoming.cycle >= previous.cycle {
		return incoming
	}
	if incoming.revision <= previous.revision {
		return previous
	}
	previous.revision = incoming.revision
	if previous.next != "" || incoming.next != "" {
		previous.items, previous.next = nil, ""
		return previous
	}
	for id, room := range previous.items {
		if current, ok := incoming.items[id]; !ok || current != room {
			delete(previous.items, id)
		}
	}
	return previous
}

type s3NativePages struct {
	mu    sync.Mutex
	pages map[*mygo.Page]*s3NativeObservation
}

func (pages *s3NativePages) forPage(page *mygo.Page) *s3NativeObservation {
	pages.mu.Lock()
	defer pages.mu.Unlock()
	if pages.pages == nil {
		pages.pages = make(map[*mygo.Page]*s3NativeObservation)
	}
	if pages.pages[page] == nil {
		pages.pages[page] = &s3NativeObservation{id: uint64(len(pages.pages) + 1), holds: make(map[string]*s3NativeHold)}
	}
	return pages.pages[page]
}

func (pages *s3NativePages) observe(ctx context.Context, call mygo.CallInfo, next func(context.Context) (any, error)) (any, error) {
	return pages.forPage(mygo.CallerPage(ctx)).observe(ctx, call, next)
}

func (pages *s3NativePages) PageID(ctx context.Context) uint64 {
	return pages.forPage(mygo.CallerPage(ctx)).id
}

func (pages *s3NativePages) Reset(ctx context.Context) bool {
	return pages.forPage(mygo.CallerPage(ctx)).Reset()
}

func (pages *s3NativePages) Calls(ctx context.Context, method string) []s3WebCall {
	return pages.forPage(mygo.CallerPage(ctx)).Calls(method)
}

func (pages *s3NativePages) Hold(ctx context.Context, method, at string) bool {
	return pages.forPage(mygo.CallerPage(ctx)).Hold(method, at)
}

func (pages *s3NativePages) Release(ctx context.Context, method string) bool {
	return pages.forPage(mygo.CallerPage(ctx)).Release(method)
}

func (pages *s3NativePages) RoomObserved(ctx context.Context, generation uint64, roomID, join, binding, sendGeneration, state string) bool {
	return pages.forPage(mygo.CallerPage(ctx)).RoomObserved(generation, roomID, join, binding, sendGeneration, state)
}

type s3NativeHold struct {
	submit  chan struct{}
	reply   chan struct{}
	claimed bool
}

type s3NativeObservation struct {
	mu         sync.Mutex
	id         uint64
	calls      []*s3WebCall
	holds      map[string]*s3NativeHold
	next       uint64
	snapshot   uint64
	generation uint64
	rooms      s3WebRoomList
	bindings   map[string]s3WebRoomList
}

func (observer *s3NativeObservation) Reset() bool {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	observer.calls = slices.DeleteFunc(observer.calls, func(call *s3WebCall) bool {
		return call.Phase == "returned" || call.Phase == "rejected"
	})
	return true
}

func (observer *s3NativeObservation) Calls(method string) []s3WebCall {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	calls := []s3WebCall{}
	for _, call := range observer.calls {
		if call.Method == method {
			calls = append(calls, *call)
		}
	}
	return calls
}

func (observer *s3NativeObservation) RoomObserved(generation uint64, roomID, join, binding, sendGeneration, state string) bool {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	room, ok := observer.currentRoom(generation, roomID)
	return ok && room.join == join && room.binding == binding && room.generation == sendGeneration && room.state == state
}

func (observer *s3NativeObservation) currentRoom(generation uint64, roomID string) (s3WebRoom, bool) {
	room := observer.rooms.items[roomID]
	if generation == 0 || generation != observer.generation || observer.rooms.next != "" || room.join == "" || room.generation == "" {
		return s3WebRoom{}, false
	}
	if room.space != "" || room.binding != "" {
		attached := observer.bindings[room.space].items[roomID]
		if room.space == "" || room.binding == "" || attached.binding != room.binding ||
			attached.generation != room.generation || attached.state != "active" {
			return s3WebRoom{}, false
		}
	}
	return room, true
}

func (observer *s3NativeObservation) setSession(generation uint64) {
	if observer.generation != generation {
		observer.generation = generation
		observer.rooms = s3WebRoomList{}
		observer.bindings = make(map[string]s3WebRoomList)
	}
}

func (observer *s3NativeObservation) returned(entry *s3WebCall, value any) {
	entry.Phase = "returned"
	if snapshot, ok := value.(bootstrap.Snapshot); ok {
		if snapshot.SnapshotSequence > observer.snapshot {
			observer.snapshot = snapshot.SnapshotSequence
			observer.setSession(snapshot.SessionGeneration)
		}
		return
	}
	if entry.Requested == 0 || entry.Generation != entry.Requested || entry.Generation != observer.generation {
		return
	}
	if entry.Reason == "stale_session" {
		observer.setSession(0)
		return
	}
	switch result := value.(type) {
	case core.S3Result[core.S3Page[core.S3Room]]:
		if entry.Method != "ListRooms" {
			return
		}
		if entry.cursor != "" && (entry.cycle != observer.rooms.cycle || entry.cursor != observer.rooms.next) &&
			entry.OK && result.Value != nil {
			observer.rooms.restrictFromLatePage(result.Value.Items, entry.Revision)
			return
		}
		if entry.Revision < observer.rooms.revision {
			return
		}
		list := s3WebRoomList{cycle: entry.Sequence, revision: entry.Revision}
		if !entry.OK || result.Value == nil || entry.Revision == 0 {
			observer.rooms = observer.rooms.updated(list)
			return
		}
		if entry.cursor == "" {
			list.items = make(map[string]s3WebRoom)
			list.roomRevisions = make(map[string]uint64)
		} else {
			list = observer.rooms
			list.revision, list.next = entry.Revision, ""
		}
		for _, room := range result.Value.Items {
			if _, duplicate := list.items[room.RoomID]; duplicate {
				list.items = nil
				break
			}
			list.items[room.RoomID] = s3ObservedRoom(room)
			list.roomRevisions[room.RoomID] = entry.Revision
		}
		if cursor := result.Value.NextCursor; cursor != nil && list.items != nil {
			if *cursor <= entry.cursor {
				list.items = nil
			} else {
				list.next = *cursor
			}
		}
		observer.rooms = observer.rooms.updated(list)
	case core.S3Result[[]core.S3SpaceRoom]:
		if entry.Method != "ListSpaceRooms" || entry.SpaceID == "" {
			return
		}
		prior := observer.bindings[entry.SpaceID]
		if entry.Revision < prior.revision {
			return
		}
		list := s3WebRoomList{cycle: entry.Sequence, revision: entry.Revision, items: make(map[string]s3WebRoom)}
		if entry.OK && result.Value != nil && entry.Revision != 0 {
			for _, room := range *result.Value {
				if !room.Frozen {
					list.items[room.MatrixRoomID] = s3WebRoom{binding: room.BindingID, generation: room.SendGeneration, state: "active"}
				}
			}
		}
		observer.bindings[entry.SpaceID] = prior.updated(list)
	}
}

func (observer *s3NativeObservation) Hold(method, at string) bool {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if observer.holds[method] != nil {
		return false
	}
	hold := &s3NativeHold{}
	if at == "submit" || at == "both" {
		hold.submit = make(chan struct{})
	}
	if at == "reply" || at == "both" {
		hold.reply = make(chan struct{})
	}
	observer.holds[method] = hold
	return true
}

func (observer *s3NativeObservation) Release(method string) bool {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	hold := observer.holds[method]
	if hold == nil || !hold.claimed {
		return false
	}
	if hold.submit != nil {
		close(hold.submit)
		hold.submit = nil
	} else if hold.reply != nil {
		close(hold.reply)
		hold.reply = nil
	}
	if hold.submit == nil && hold.reply == nil {
		delete(observer.holds, method)
	}
	return true
}

func (observer *s3NativeObservation) observe(ctx context.Context, call mygo.CallInfo, next func(context.Context) (any, error)) (any, error) {
	method, bound := strings.CutPrefix(call.Method, "BootstrapBridge.")
	if !bound {
		return next(ctx)
	}
	switch method {
	case "GetSnapshot", "GetS2Registration", "RegisterS2Device", "ListRooms", "ListRoomMembers", "ListSpaceMembers",
		"ListSpaceRooms", "ListSpaceDepartures", "InviteToRoom", "AcceptRoomInvite", "DeclineRoomInvite",
		"RevokeRoomInvite", "RemoveRoomMember", "LeaveRoom", "SendChatOperation", "RetryChatOperation",
		"CancelChatOperation", "ListChatOperations", "ListTimeline", "ClearRoomHistory", "RestoreRoomHistory",
		"RemoveSpaceMember", "LeaveSpace", "ConfirmSpaceDeparture", "CreateS3SpaceInvite", "RevokeSpaceInvite", "JoinSpace",
		"InspectContactCard", "VerifyContact", "CreateSpaceRoom", "CreateTemporaryRoom":
	default:
		return next(ctx)
	}
	entry := &s3WebCall{PageID: observer.id, Method: method, Phase: "submitted"}
	if len(call.Args) > 0 {
		if raw, ok := call.Args[0].(json.RawMessage); ok {
			entry.readInput(raw)
		}
	}
	observer.mu.Lock()
	observer.next++
	entry.Sequence = observer.next
	if method == "ListRooms" && entry.cursor != "" {
		entry.cycle = observer.rooms.cycle
	}
	if method == "SendChatOperation" {
		if room, ok := observer.currentRoom(entry.Requested, entry.RoomID); ok {
			entry.SpaceID, entry.JoinEventID, entry.BindingID = room.space, room.join, room.binding
			entry.SendGeneration, entry.RoomState = room.generation, room.state
		}
	}
	var submit, reply <-chan struct{}
	if hold := observer.holds[method]; hold != nil && !hold.claimed {
		hold.claimed = true
		submit, reply = hold.submit, hold.reply
	}
	if submit != nil {
		entry.Phase = "waiting-to-submit"
	}
	observer.calls = append(observer.calls, entry)
	if len(observer.calls) > 512 {
		if index := slices.IndexFunc(observer.calls, func(call *s3WebCall) bool {
			return call.Phase == "returned" || call.Phase == "rejected"
		}); index >= 0 {
			observer.calls = slices.Delete(observer.calls, index, index+1)
		}
	}
	observer.mu.Unlock()
	if submit != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-submit:
		}
		observer.mu.Lock()
		entry.Phase = "submitted"
		observer.mu.Unlock()
	}
	value, err := next(ctx)
	observer.mu.Lock()
	entry.readResult(value)
	switch {
	case err != nil:
		entry.Phase = "rejected"
	case reply != nil:
		entry.Phase = "held"
	default:
		observer.returned(entry, value)
	}
	observer.mu.Unlock()
	if reply != nil && err == nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-reply:
		}
		observer.mu.Lock()
		observer.returned(entry, value)
		observer.mu.Unlock()
	}
	return value, err
}

func (entry *s3WebCall) readInput(raw json.RawMessage) {
	var input struct {
		Generation   uint64 `json:"session_generation"`
		Cursor       string `json:"cursor"`
		RoomID       string `json:"room_id"`
		MatrixRoomID string `json:"matrix_room_id"`
		SpaceID      string `json:"space_id"`
		OperationID  string `json:"operation_id"`
		InviteEvent  string `json:"invite_event_id"`
		JoinEvent    string `json:"join_event_id"`
		MembershipID string `json:"membership_id"`
		MXID         string `json:"mxid"`
		DepartureID  string `json:"departure_id"`
		BindingID    string `json:"binding_id"`
		InviteID     string `json:"invite_id"`
		Action       struct {
			Kind   string `json:"kind"`
			Target string `json:"target_event_id"`
		} `json:"action"`
	}
	if json.Unmarshal(raw, &input) != nil {
		return
	}
	entry.Generation, entry.RoomID, entry.SpaceID = input.Generation, input.RoomID, input.SpaceID
	entry.Requested = input.Generation
	entry.cursor = input.Cursor
	if entry.RoomID == "" {
		entry.RoomID = input.MatrixRoomID
	}
	entry.OperationID, entry.Action, entry.TargetEventID = input.OperationID, input.Action.Kind, input.Action.Target
	entry.InviteEventID, entry.JoinEventID, entry.InviteID = input.InviteEvent, input.JoinEvent, input.InviteID
	entry.MembershipID, entry.MXID = input.MembershipID, input.MXID
	entry.DepartureID, entry.BindingID = input.DepartureID, input.BindingID
}

func (entry *s3WebCall) setResult(version core.S3Version, ok bool, reason string) {
	entry.Generation, entry.Revision, entry.OK, entry.Reason = version.SessionGeneration, version.Revision, ok, reason
}

func (entry *s3WebCall) readResult(value any) {
	switch result := value.(type) {
	case bootstrap.Snapshot:
		entry.Generation, entry.State, entry.OK = result.SessionGeneration, result.ConnectionState, true
	case bootstrap.S2Result[bootstrap.S2Registration]:
		entry.OK, entry.Reason = result.OK, result.Reason
		if result.Value != nil {
			entry.State = result.Value.State
		}
	case bootstrap.S2Result[bootstrap.S2Space]:
		entry.OK, entry.Reason = result.OK, result.Reason
		if result.Value != nil {
			entry.SpaceID = result.Value.SpaceID
		}
	case core.S3Result[core.S3Operation]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
		if result.Value != nil {
			entry.State, entry.EventID = result.Value.State, result.Value.EventID
			entry.OperationMatches = entry.OperationID == result.Value.OperationID &&
				(entry.Method != "SendChatOperation" || (entry.RoomID == result.Value.RoomID &&
					entry.Action == result.Value.Action.Kind && entry.TargetEventID == result.Value.Action.TargetEventID))
		}
	case core.S3Result[core.S3RoomInvite]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
		if result.Value != nil {
			entry.InviteEventID = result.Value.InviteEventID
		}
	case core.S3Result[core.S3CreatedSpaceInvite]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
		if result.Value != nil {
			entry.InviteID = result.Value.InviteID
			entry.InviteMaxUses = result.Value.MaxUses
			entry.InviteTTL = result.Value.ExpiresAt.Sub(result.Value.CreatedAt)
		}
	case core.S3Result[core.S3RecoveryResult]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
		if result.Value != nil {
			entry.CiphertextStatus = result.Value.CiphertextStatus
			if result.Value.KeyRecovery != nil {
				entry.KeyRecovery = *result.Value.KeyRecovery
			}
		}
	case core.S3Result[core.S3DepartureResult]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
		if result.Value != nil {
			entry.State, entry.Departure = result.Value.State, result.Value.Departure
		}
	case core.S3Result[core.S3SpaceDeparture]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
		entry.Departure = result.Value
	case core.S3Result[core.S3Room]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
		if result.Value != nil {
			entry.RoomID = result.Value.RoomID
		}
	case core.S3Result[core.S3ContactCard]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
	case core.S3Result[core.S3HistoryClearance]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
	case core.S3Result[core.S3Page[core.S3Operation]]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
	case core.S3Result[core.S3Page[core.S3Room]]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
	case core.S3Result[core.S3Page[core.S3RoomMember]]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
	case core.S3Result[core.S3Page[core.S3TimelineItem]]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
	case core.S3Result[[]core.S3SpaceMember]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
	case core.S3Result[[]core.S3SpaceRoom]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
	case core.S3Result[[]core.S3SpaceDeparture]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
	case core.S3Result[any]:
		entry.setResult(result.S3Version, result.OK, result.Reason)
	}
}

type s3NativeEvaluation struct {
	Script    string
	Secondary bool
}

func serveS3VerificationPage(primary *mygo.Page, requests io.Reader, responses io.Writer) error {
	decoder, encoder := json.NewDecoder(requests), json.NewEncoder(responses)
	var secondary *mygo.Window
	for {
		var request s3NativeEvaluation
		if err := decoder.Decode(&request); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return errors.New("S3 WebView request pipe failed")
		}
		page := primary
		if request.Secondary {
			if secondary == nil {
				options := desktopWindowOptions()
				options.Hidden = true
				options.Page.Session = mygo.NewEphemeralSession()
				secondary = mygo.NewWindow(options)
				secondary.Page().OnWillNavigate(func(event *mygo.NavigateEvent) {
					if event.URL != frontendURL {
						event.PreventDefault()
					}
				})
				secondary.Page().SetWindowOpenHandler(func(mygo.WindowOpenRequest) *mygo.WindowOptions { return nil })
			}
			page = secondary.Page()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		value, err := page.EvalContext(ctx, request.Script)
		cancel()
		if err := encoder.Encode(struct {
			Value  any  `json:"value"`
			Failed bool `json:"failed"`
		}{Value: value, Failed: err != nil}); err != nil {
			return errors.New("S3 WebView response pipe failed")
		}
	}
}
