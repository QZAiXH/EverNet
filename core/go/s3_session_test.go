package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func newS3SessionTestClient(t *testing.T, handler http.HandlerFunc, calls s3TestRPC) (*S2Client, businessIdentity) {
	return newS3SessionTestClientWithRoomScan(t, handler, func(ctx context.Context, method string, params, result any) error {
		if method == "rooms.list" && params.(map[string]any)["limit"] == s3DirectConfirmationPageSize {
			return &HelperRPCError{Code: -32001}
		}
		return calls(ctx, method, params, result)
	})
}

func newS3SessionTestClientWithRoomScan(t *testing.T, handler http.HandlerFunc, calls s3TestRPC) (*S2Client, businessIdentity) {
	t.Helper()
	business := makeTestBusinessRPC("DEV-S3", 3)
	identity := business.identity()
	client := newTestS2Client(t, s3TestRPC(func(ctx context.Context, method string, params, result any) error {
		switch method {
		case businessGetPublicKey, businessSign:
			return business.Call(ctx, method, params, result)
		default:
			return calls(ctx, method, params, result)
		}
	}), handler)
	registerS3TestDevice(client, identity)
	return client, identity
}

func noS3Departures(t *testing.T, writer http.ResponseWriter, request *http.Request) {
	t.Helper()
	if request.URL.Path != "/v1/s2/spaceDepartures" {
		t.Error("unexpected S3 request", request.URL.Path)
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	testWriteProto(t, writer, &v1.ListSpaceDeparturesResponse{})
}

func s3SessionTestReply(result any, version uint64, value map[string]any) error {
	value["session_generation"], value["revision"] = 1, version
	return s3TestReply(result, value)
}

func startS3TestSession(t *testing.T, core *S3Core, client *S2Client, identity businessIdentity) uint64 {
	t.Helper()
	generation, err := core.StartSession(t.Context(), client, S3SessionIdentity{
		HelperGeneration: 1, MXID: identity.MXID, DeviceID: identity.DeviceID,
		HomeserverURL: "https://matrix.example.test/", ManagedHomeserverURL: "https://matrix.example.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { core.EndSession(generation) })
	return generation
}

func TestS3RefreshAndWaitLargeAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Distinguish the requested scan from concurrent background polling.
		type reconnectKey struct{}
		var revision atomic.Uint64
		var complete, reconciled atomic.Bool
		const roomCount = 128
		offsets := map[string]int{"observe:": 0}
		for offset := 8; offset < roomCount; offset += 8 {
			offsets[fmt.Sprintf("observe:!%03d:test", offset)] = offset
		}
		client, identity := newS3SessionTestClientWithRoomScan(t, func(w http.ResponseWriter, r *http.Request) {
			if complete.Load() {
				reconciled.Store(true)
			}
			noS3Departures(t, w, r)
		}, func(ctx context.Context, method string, params, result any) error {
			if method != "rooms.list" {
				t.Error("unexpected helper method", method)
				return ErrHelperProtocol
			}
			if ctx.Value(reconnectKey{}) == nil {
				return s3SessionTestReply(result, revision.Add(1), map[string]any{"items": []any{}})
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(4 * time.Second):
			}
			cursor, _ := params.(map[string]any)["cursor"].(string)
			offset, ok := offsets[cursor]
			if !ok {
				t.Error("unexpected room cursor", cursor)
				return ErrHelperProtocol
			}
			rooms := make([]s3RoomWire, 8)
			for i := range rooms {
				rooms[i].RoomID = fmt.Sprintf("!%03d:test", offset+i+1)
			}
			page := map[string]any{"items": rooms}
			if offset+len(rooms) < roomCount {
				page["next_cursor"] = "observe:" + rooms[7].RoomID
			} else {
				complete.Store(true)
			}
			return s3SessionTestReply(result, revision.Add(1), page)
		})
		var core S3Core
		generation := startS3TestSession(t, &core, client, identity)
		ctx := context.WithValue(t.Context(), reconnectKey{}, true)
		if err := core.RefreshAndWait(ctx, generation); err != nil || !reconciled.Load() {
			t.Fatalf("128-room refresh did not reach departure reconciliation: %v", err)
		}
		limited, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		started := time.Now()
		if err := core.RefreshAndWait(limited, generation); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != 6*time.Second {
			t.Fatalf("caller deadline during page two: %v after %s", err, time.Since(started))
		}
	})
}

func TestS3SessionRequiresTheManagedHomeserver(t *testing.T) {
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		t.Error("unmanaged session accessed control plane", request.URL.Path)
	}, func(_ context.Context, method string, _, _ any) error {
		t.Error("unmanaged session accessed helper", method)
		return ErrHelperProtocol
	})
	var core S3Core
	generation, err := core.StartSession(t.Context(), client, S3SessionIdentity{
		HelperGeneration: 1, MXID: identity.MXID, DeviceID: identity.DeviceID,
		HomeserverURL: "https://custom.example.test", ManagedHomeserverURL: "https://matrix.example.test",
	})
	if generation != 0 || err == nil {
		t.Fatal("unmanaged Matrix session enabled S3", generation, err)
	}
}

func TestS3SessionEndsOnHelperExitOrDeviceRevocation(t *testing.T) {
	t.Run("helper-exit", func(t *testing.T) {
		helper := &Helper{stopped: make(chan struct{}), pending: make(map[uint64]chan helperReply)}
		client, err := NewS2Client(s2TestOrigin, helper, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)
		verifyS3SessionClosed(t, client, makeTestBusinessRPC("DEV-S3", 3).identity(), func() {
			helper.stop(ErrHelperExited)
		})
	})
	t.Run("device-revoked", func(t *testing.T) {
		revoked := make(chan struct{})
		client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Path != "/v1/s2/spaceDepartures" {
				t.Error("unexpected HTTP request", request.URL.Path)
			}
			select {
			case <-revoked:
			case <-request.Context().Done():
				return
			}
			writer.WriteHeader(http.StatusForbidden)
			testWriteProto(t, writer, &v1.ErrorResponse{Reason: "REASON_DEVICE_REVOKED"})
		}, func(_ context.Context, method string, _, _ any) error {
			t.Error("invalidated session accessed the helper", method)
			return ErrHelperProtocol
		})
		verifyS3SessionClosed(t, client, identity, func() { close(revoked) })
	})
}

func verifyS3SessionClosed(t *testing.T, client *S2Client, identity businessIdentity, invalidate func()) {
	t.Helper()
	var core S3Core
	generation := startS3TestSession(t, &core, client, identity)
	_, changed, active := core.Watch(generation)
	if !active {
		t.Fatal("session ended before invalidation")
	}
	invalidate()
	waitS3Test(t, changed)
	if _, _, active := core.Watch(generation); active {
		t.Fatal("subscription survived session invalidation")
	}
	if card := core.GetContactCard(t.Context(), generation); card.OK || card.Reason != "stale_session" {
		t.Fatal("invalidated session accepted an operation", card)
	}
}

func TestS3UnreachableDeparturePullDoesNotBlockIndependentChat(t *testing.T) {
	pulling := make(chan struct{})
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/s2/spaceDepartures" {
			t.Error("unexpected request", request.URL.Path)
		}
		close(pulling)
		<-request.Context().Done()
	}, func(_ context.Context, method string, _, result any) error {
		if method != "contact.card" {
			t.Error("unexpected helper call", method)
		}
		return s3SessionTestReply(result, 1, map[string]any{"card": "independent chat"})
	})
	var core S3Core
	generation := startS3TestSession(t, &core, client, identity)
	waitS3Test(t, pulling)
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	card := core.GetContactCard(ctx, generation)
	if !card.OK || *card.Value != "independent chat" {
		t.Fatal("control plane outage blocked independent chat", card)
	}
}

func TestS3BlockedDepartureConfirmationDoesNotBlockIndependentChat(t *testing.T) {
	const room, independent = "!departing:matrix", "!independent:matrix"
	const target = "@departing:matrix"
	var revision atomic.Uint64
	posting := make(chan struct{})
	departure := &v1.SpaceDeparture{DepartureId: "departure", SpaceId: "space", Mxid: target, MembershipId: "member",
		Rooms: []*v1.SpaceDepartureRoom{{MatrixRoomId: room, BindingId: "binding",
			Status: v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_PENDING}}}
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/s2/spaceDepartures":
			testWriteProto(t, writer, &v1.ListSpaceDeparturesResponse{Departures: []*v1.SpaceDeparture{departure}})
		case "/v1/s2/spaces/space/departures/departure:confirm":
			close(posting)
			<-request.Context().Done()
		default:
			t.Error("unexpected HTTP request", request.URL.Path)
		}
	}, func(_ context.Context, method string, params, result any) error {
		query := params.(map[string]any)
		switch method {
		case "room.kick":
			return s3SessionTestReply(result, revision.Add(1), map[string]any{"org.evernet.departure_receipt": map[string]any{
				"departure_id": "departure", "room_id": room, "target_mxid": target, "binding_id": "binding",
				"membership_id": "member", "state": "left", "receipt": "proof",
			}})
		case "room.timeline":
			if query["room_id"] != independent {
				t.Error("wrong timeline", query)
			}
			return s3SessionTestReply(result, revision.Add(1), map[string]any{"items": []any{}, "next_cursor": nil})
		case "message.enqueue":
			if query["room_id"] != independent || query["operation_id"] != "independent-op" {
				t.Error("wrong operation", query)
			}
			return s3SessionTestReply(result, revision.Add(1), map[string]any{
				"room_id": independent, "operation_id": "independent-op", "txn_id": "independent-op",
				"action": query["action"], "state": "sending",
			})
		default:
			t.Error("unexpected RPC", method)
			return ErrHelperProtocol
		}
	})
	var core S3Core
	generation := startS3TestSession(t, &core, client, identity)
	waitS3Test(t, posting)
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	timeline := core.ListTimeline(ctx, generation, independent, S3PageRequest{})
	text := "independent"
	sent := core.SendChatOperation(ctx, generation, independent, "independent-op", S3ChatAction{Kind: "text", Text: &text})
	if !timeline.OK || !sent.OK || sent.Revision <= timeline.Revision {
		t.Fatal("departure HTTP blocked an independent room", timeline, sent)
	}
}

func TestS3OriginalMemberEventsAndInvitationPages(t *testing.T) {
	const roomID, inviter, oldInvite, newInvite, originalJoin = "!test:matrix", "@inviter:matrix", "$old-invite", "$new-invite", "$original-join"
	var revision atomic.Uint64
	target := makeTestBusinessRPC("DEV-S3", 3).identity().MXID
	accepted := false
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		noS3Departures(t, writer, request)
	}, func(_ context.Context, method string, params, result any) error {
		query := params.(map[string]any)
		if query["session_generation"] != uint64(1) {
			t.Error("helper generation is missing")
		}
		next := revision.Add(1)
		switch method {
		case "room.invites":
			if len(query) > 3 {
				t.Error("unexpected invite parameter", query)
			}
			var cursor any = "!older:matrix"
			items := []map[string]any{}
			if query["cursor"] == cursor {
				items = append(items, map[string]any{"room_id": roomID, "inviter_mxid": inviter,
					"invitee_mxid": target, "invite_event_id": newInvite})
				cursor = nil
			}
			return s3SessionTestReply(result, next, map[string]any{"items": items, "next_cursor": cursor})
		case "rooms.list":
			return s3SessionTestReply(result, next, map[string]any{"items": []map[string]any{{
				"room_id": roomID, "membership": "invited", "kind": "temporary_group", "invite_event_id": newInvite,
				"unread": map[string]any{}, "permissions": map[string]any{}, "send_generation": "1",
				"send": map[string]any{"state": "syncing_members", "send_generation": "1"},
			}}, "next_cursor": nil})
		case "room.accept":
			if query["invite_event_id"] != newInvite || len(query) != 3 {
				t.Error("accept did not use selected invite", query)
				return ErrHelperProtocol
			}
			accepted = true
			return s3SessionTestReply(result, next, map[string]any{"room_id": roomID, "join_event_id": originalJoin})
		case "room.members":
			return s3SessionTestReply(result, next, map[string]any{"items": []map[string]any{{
				"mxid": target, "membership": "joined", "join_event_id": originalJoin,
			}}, "next_cursor": nil, "send_generation": "2"})
		case "room.leave", "room.kick":
			if query["join_event_id"] != originalJoin || query["invite_event_id"] != nil {
				t.Error("ordinary removal did not pass original JOIN", query)
			}
			return &HelperRPCError{Code: -32016}
		case "room.decline", "room.revoke_invite":
			if query["invite_event_id"] != oldInvite || query["join_event_id"] != nil {
				t.Error("old invitation was retargeted", query)
			}
			return &HelperRPCError{Code: -32016}
		case "room.timeline":
			if !accepted {
				return &HelperRPCError{Code: -32016}
			}
			return s3SessionTestReply(result, next, map[string]any{"items": []map[string]any{{
				"event_id": "$after-join", "sender_mxid": inviter, "kind": "message", "text": "after join", "edited": false,
			}}, "next_cursor": nil})
		default:
			t.Error("unexpected helper call", method)
			return ErrHelperProtocol
		}
	})
	var core S3Core
	session := startS3TestSession(t, &core, client, identity)
	first := core.ListRoomInvites(t.Context(), session, S3PageRequest{})
	if !first.OK || len(first.Value.Items) != 0 || first.Value.NextCursor == nil {
		t.Fatal(first)
	}
	page := core.ListRoomInvites(t.Context(), session, S3PageRequest{Cursor: *first.Value.NextCursor})
	if !page.OK || len(page.Value.Items) != 1 || page.Value.Items[0].InviteEventID != newInvite || page.Revision <= first.Revision {
		t.Fatal(page)
	}
	for _, result := range []S3Result[any]{
		core.DeclineRoomInvite(t.Context(), session, roomID, oldInvite),
		core.RevokeRoomInvite(t.Context(), session, roomID, inviter, oldInvite),
		core.LeaveRoom(t.Context(), session, roomID, originalJoin),
		core.RemoveRoomMember(t.Context(), session, roomID, inviter, originalJoin),
	} {
		if result.OK || result.Reason != "REASON_FORBIDDEN" {
			t.Fatal(result)
		}
	}
	revisionBefore := revision.Load()
	if result := core.LeaveRoom(t.Context(), session, roomID, ""); result.OK || revision.Load() != revisionBefore {
		t.Fatalf("missing JOIN went to Helper: %+v", result)
	}
	if core.AcceptRoomInvite(t.Context(), session, roomID, oldInvite).OK || core.AcceptRoomInvite(t.Context(), session, roomID, "").OK {
		t.Fatal("old or missing invite was accepted")
	}
	if core.ListTimeline(t.Context(), session, roomID, S3PageRequest{}).OK {
		t.Fatal("timeline was readable before JOIN")
	}
	joined := core.AcceptRoomInvite(t.Context(), session, roomID, newInvite)
	if !joined.OK || joined.Value.JoinEventID != originalJoin || joined.Value.InviteEventID != newInvite || joined.Value.Send.SendGeneration != "2" {
		t.Fatal(joined)
	}
	timeline := core.ListTimeline(t.Context(), session, roomID, S3PageRequest{})
	if !timeline.OK || len(timeline.Value.Items) != 1 || timeline.Value.Items[0].EventID != "$after-join" ||
		timeline.Value.Items[0].Text == nil || *timeline.Value.Items[0].Text != "after join" {
		t.Fatal(timeline)
	}
}

func TestS3OperationIPCRecoveryAndSessionIsolation(t *testing.T) {
	const roomID, operationID = "!test:matrix", "stable-operation"
	const cancelID = "cancel-operation"
	body := "text"
	var revision atomic.Uint64
	enqueues := 0
	enter, finish := make(chan struct{}), make(chan struct{})
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		noS3Departures(t, writer, request)
	}, func(_ context.Context, method string, params, result any) error {
		query := params.(map[string]any)
		value := map[string]any{"txn_id": operationID, "operation_id": operationID, "room_id": roomID,
			"action": map[string]any{"kind": "text", "text": body}, "state": "sending"}
		if method != "contact.card" && query["operation_id"] != operationID && query["operation_id"] != cancelID {
			t.Error("operation ID changed", query)
		}
		if query["operation_id"] == cancelID {
			value["txn_id"], value["operation_id"] = cancelID, cancelID
		}
		next := revision.Add(1)
		switch method {
		case "message.enqueue":
			if query["operation_id"] == operationID {
				enqueues++
				if enqueues == 1 {
					return context.DeadlineExceeded
				}
			}
		case "message.retry":
			value["state"] = "reconciling"
			value["pending_members"] = []string{"@carol:matrix"}
		case "message.status":
			value["state"], value["event_id"] = "sent", "$only-event"
		case "message.cancel":
			if query["operation_id"] == operationID {
				return &HelperRPCError{Code: -32018}
			}
			value["state"] = "cancelled"
		case "contact.card":
			close(enter)
			<-finish
			value = map[string]any{"card": "old account card"}
		default:
			t.Error("unexpected helper call", method)
			return ErrHelperProtocol
		}
		return s3SessionTestReply(result, next, value)
	})
	var core S3Core
	generation := startS3TestSession(t, &core, client, identity)
	action := S3ChatAction{Kind: "text", Text: &body}
	first := core.SendChatOperation(t.Context(), generation, roomID, operationID, action)
	resent := core.SendChatOperation(t.Context(), generation, roomID, operationID, action)
	if first.OK || !resent.OK || resent.Value.OperationID != operationID ||
		resent.Value.State != "sending" || resent.Revision <= first.Revision || enqueues != 2 {
		t.Fatal(first, resent)
	}
	retry := core.RetryChatOperation(t.Context(), generation, operationID)
	if !retry.OK || retry.Value.State != "reconciling" || len(retry.Value.PendingMembers) != 1 || retry.Value.PendingMembers[0] != "@carol:matrix" {
		t.Fatal(retry)
	}
	if queued := core.SendChatOperation(t.Context(), generation, roomID, cancelID, action); !queued.OK {
		t.Fatal(queued)
	}
	cancelled := core.CancelChatOperation(t.Context(), generation, cancelID)
	if !cancelled.OK || cancelled.Value.State != "cancelled" {
		t.Fatal(cancelled)
	}
	sent := core.ChatOperationStatus(t.Context(), generation, operationID)
	if !sent.OK || sent.Value.State != "sent" || sent.Value.EventID != "$only-event" {
		t.Fatal(sent)
	}
	if result := core.CancelChatOperation(t.Context(), generation, operationID); result.OK || result.Reason != "REASON_FORBIDDEN" {
		t.Fatal("cancel succeeded for a confirmed operation", result)
	}

	late := make(chan S3Result[string], 1)
	go func() { late <- core.GetContactCard(t.Context(), generation) }()
	select {
	case <-enter:
	case <-time.After(2 * time.Second):
		t.Fatal("old RPC did not start")
	}
	_, changed, present := core.Watch(generation)
	if !present {
		t.Fatal("old subscription missing")
	}
	core.EndSession(generation)
	newGeneration := startS3TestSession(t, &core, client, identity)
	if newGeneration <= generation {
		t.Fatal("helper generation reuse leaked to UI")
	}
	close(finish)
	if reply := <-late; reply.OK || reply.Reason != "stale_session" || reply.Value != nil {
		t.Fatalf("old generation returned content: %+v", reply)
	}
	select {
	case <-changed:
	default:
		t.Fatal("old subscription still active")
	}
	core.ObserveHelperNotification(generation, HelperNotification{Method: "event.session_changed",
		Params: json.RawMessage(`{"sessionGeneration":1,"loggedOut":true}`)})
	if _, _, present := core.Watch(newGeneration); !present {
		t.Fatal("stale logout ended new session")
	}
	core.ObserveHelperNotification(newGeneration, HelperNotification{Method: "event.session_changed",
		Params: json.RawMessage(`{"sessionGeneration":1,"loggedOut":true}`)})
	if _, _, present := core.Watch(newGeneration); present {
		t.Fatal("logout did not end active session")
	}
}

func TestS3LateHelperRevisionCannotReplaceCurrentState(t *testing.T) {
	var replies atomic.Uint64
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		noS3Departures(t, writer, request)
	}, func(_ context.Context, method string, _ any, result any) error {
		if method != "contact.card" {
			return errors.New("unexpected method")
		}
		version := replies.Add(1)
		if version == 2 {
			version = 1
		}
		return s3SessionTestReply(result, version, map[string]any{"card": "current"})
	})
	var core S3Core
	session := startS3TestSession(t, &core, client, identity)
	current := core.GetContactCard(t.Context(), session)
	late := core.GetContactCard(t.Context(), session)
	next := core.GetContactCard(t.Context(), session)
	if !current.OK || late.OK || late.Value != nil || !next.OK || next.Revision <= current.Revision {
		t.Fatal(current, late, next)
	}
}

func TestS3RoomScanKeepsCursorEvidenceAndChecksRoomOrder(t *testing.T) {
	for _, lookup := range []bool{false, true} {
		var calls int
		client, _ := newS3SessionTestClientWithRoomScan(t, nil, func(_ context.Context, method string, params, result any) error {
			cursor, _ := params.(map[string]any)["cursor"].(string)
			calls++
			if method != "rooms.list" {
				t.Fatal(method)
			}
			page := map[string]any{"items": []any{}}
			switch calls {
			case 1:
				if cursor != "observe:" {
					t.Fatalf("background lookup used the foreground scan %q", cursor)
				}
				page["next_cursor"] = "observe:denied:!a:test"
			case 2:
				if cursor != "observe:denied:!a:test" {
					t.Fatalf("lost scan evidence %q", cursor)
				}
				page["items"] = []any{map[string]any{"room_id": "!b:test"}}
				page["next_cursor"] = "observe:denied:!b:test"
			case 3:
				page["next_cursor"] = "observe:denied:!a:test"
			default:
				t.Fatal("scan loop")
			}
			return s3SessionTestReply(result, uint64(calls), page)
		})
		session := &s3Session{client: client, ctx: t.Context(), helperGeneration: 1, serial: make(chan struct{}, 1)}
		if lookup {
			room, err := session.findRoom(t.Context(), "!b:test")
			if err != nil || room.RoomID != "!b:test" || calls != 2 {
				t.Fatal(room.RoomID, err, calls)
			}
			continue
		}
		cursor := ""
		for _, want := range []string{"observe:denied:!a:test", "observe:denied:!b:test"} {
			next, _, err := session.refreshDirectConfirmations(t.Context(), cursor)
			if err != nil || next != want {
				t.Fatal(next, err)
			}
			cursor = next
		}
		if _, _, err := session.refreshDirectConfirmations(t.Context(), cursor); !errors.Is(err, ErrHelperProtocol) {
			t.Fatal("accepted a backwards scan")
		}
	}
}

func TestS3ListRoomsPreservesAdmissionErrorsAndMixedRestrictions(t *testing.T) {
	var calls atomic.Int32
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		noS3Departures(t, writer, request)
	}, func(_ context.Context, method string, params, result any) error {
		switch method {
		case "rooms.list":
			switch calls.Add(1) {
			case 1:
				return &HelperRPCError{Code: -32001}
			case 2:
				return &HelperRPCError{Code: -32016}
			}
			return s3SessionTestReply(result, 1, map[string]any{"items": []map[string]any{
				{"room_id": "!a:test", "kind": "dm", "peer_mxid": "@peer:test", "membership": "joined",
					"join_event_id": "$join", "send_generation": "1", "send": map[string]any{"state": "syncing_members"}},
				{"room_id": "!b:test", "kind": "temporary_group", "membership": "joined", "join_event_id": "$group",
					"send_generation": "2", "frozen": true, "permissions": map[string]any{},
					"send": map[string]any{"state": "frozen", "send_generation": "2", "departure_ids": []string{"depart"}}},
				{"room_id": "!c:test", "kind": "dm", "peer_mxid": "@other:test", "membership": "left", "send_generation": "3"},
			}, "next_cursor": "!c:test"})
		case "room.members":
			return &HelperRPCError{Code: -32016}
		default:
			t.Error("unexpected helper method", method)
			return ErrHelperProtocol
		}
	})
	var core S3Core
	generation := startS3TestSession(t, &core, client, identity)
	var revision uint64
	for _, reason := range []string{"REASON_UNAVAILABLE", "REASON_FORBIDDEN"} {
		page := core.ListRooms(t.Context(), generation, S3PageRequest{})
		if page.OK || page.Value != nil || page.Reason != reason || page.SessionGeneration != generation || page.Revision <= revision {
			t.Fatalf("expected %s, got %s", reason, page.Reason)
		}
		revision = page.Revision
	}
	page := core.ListRooms(t.Context(), generation, S3PageRequest{})
	if !page.OK || page.SessionGeneration != generation || page.Revision <= revision || len(page.Value.Items) != 3 ||
		page.Value.NextCursor == nil || *page.Value.NextCursor != "!c:test" {
		t.Fatal("lost mixed room page or continuation")
	}
	items := page.Value.Items
	if items[0].Trust.State != "pending_verification" || items[1].Send.State != "frozen" ||
		items[2].Membership != "left" || items[2].Trust.State != "invalidated" {
		t.Fatal("member lookup changed another room's restrictions")
	}
}

func TestS3ListRoomsDirectMemberInterruption(t *testing.T) {
	for _, scenario := range []string{"outage", "timeout", "denied", "verified", "invitee", "rejoin", "changed", "mixed"} {
		t.Run(scenario, func(t *testing.T) {
			var revision, lookups atomic.Uint64
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				noS3Departures(t, writer, request)
			}, func(_ context.Context, method string, params, result any) error {
				switch method {
				case "rooms.list":
					direct := map[string]any{"room_id": "!a:test", "kind": "dm", "peer_mxid": "@peer:test",
						"membership": "joined", "join_event_id": "$join", "send_generation": "2",
						"send": map[string]any{"state": "rotating_keys", "send_generation": "2"}}
					items := []map[string]any{direct}
					switch scenario {
					case "verified":
						direct["trust"] = S3DirectTrust{State: "verified", InviteEventID: "$invite", JoinEventID: "$peer"}
					case "invitee", "rejoin":
						direct["invite_event_id"] = "$invite"
						direct["trust"] = S3DirectTrust{State: "verified", InviteEventID: "$invite", JoinEventID: "$join"}
						if scenario == "rejoin" {
							direct["join_event_id"] = "$other"
						}
					case "changed":
						direct["trust"] = S3DirectTrust{State: "verified", InviteEventID: "$invite", JoinEventID: "$peer"}
						direct["send"] = S3RoomSendState{State: "pending_verification", SendGeneration: "2",
							PendingMembers: []S3PendingMember{{MXID: "@peer:test", Reason: "key_changed"}}}
					}
					if scenario == "mixed" {
						items = append(items, map[string]any{
							"room_id": "!b:test", "kind": "temporary_group", "membership": "joined", "join_event_id": "$join",
							"send_generation": "2", "permissions": map[string]any{}, "frozen": true,
							"send": map[string]any{"state": "frozen", "send_generation": "2"},
						}, map[string]any{
							"room_id": "!c:test", "kind": "dm", "peer_mxid": "@peer:test", "membership": "joined",
							"join_event_id": "$join", "send_generation": "2",
							"send": map[string]any{"state": "pending_verification", "send_generation": "2",
								"pending_members": []S3PendingMember{{MXID: "@peer:test", Reason: "key_changed"}}},
						})
					}
					return s3SessionTestReply(result, revision.Add(1), map[string]any{"items": items, "next_cursor": "!c:test"})
				case "room.members":
					lookups.Add(1)
					if scenario == "denied" {
						return &HelperRPCError{Code: -32016}
					}
					if scenario == "timeout" {
						return context.DeadlineExceeded
					}
					return &HelperRPCError{Code: -32001}
				}
				return ErrHelperProtocol
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			page := core.ListRooms(t.Context(), generation, S3PageRequest{})
			switch scenario {
			case "outage", "timeout":
				if page.OK || page.Reason != "REASON_UNAVAILABLE" || page.Value != nil {
					t.Fatal("member transport failure became a trust change")
				}
			case "denied":
				if !page.OK || page.Value.Items[0].Trust.State != "pending_verification" {
					t.Fatal("explicit member denial was lost")
				}
				members := core.ListRoomMembers(t.Context(), generation, "!a:test", S3PageRequest{})
				if members.OK || members.Reason != "REASON_FORBIDDEN" {
					t.Fatal("independent member denial was reclassified")
				}
			case "verified", "invitee":
				if !page.OK || page.Value.Items[0].Trust.State != "verified" || lookups.Load() != 0 {
					t.Fatal("the verified admission was fetched again")
				}
			case "rejoin":
				if !page.OK || page.Value.Items[0].Trust.State == "verified" || lookups.Load() != 0 {
					t.Fatal("a verified invitation was reused after rejoin")
				}
			case "changed":
				if !page.OK || page.Value.Items[0].Trust.Reason != "key_changed" || lookups.Load() != 0 {
					t.Fatal("the projected trust overrode an explicit restriction")
				}
			case "mixed":
				if !page.OK || len(page.Value.Items) != 3 || page.Value.NextCursor == nil || *page.Value.NextCursor != "!c:test" ||
					page.Value.Items[1].Send.State != "frozen" || page.Value.Items[2].Trust.Reason != "key_changed" {
					t.Fatal("member transport failure erased a known restriction")
				}
			}
		})
	}
}

func TestS3TrustFreezeAndRecoveryProjections(t *testing.T) {
	const dm, group, temporary = "!dm:matrix", "!space:matrix", "!temporary:matrix"
	const peer = "@peer:matrix"
	account := makeTestBusinessRPC("DEV-S3", 3).identity()
	var revision atomic.Uint64
	var phase atomic.Int32
	var statusCalls atomic.Int32
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		noS3Departures(t, writer, request)
	}, func(_ context.Context, method string, params, result any) error {
		if method == "session.status" {
			if params != nil {
				t.Error("session.status must use empty parameters", params)
			}
			statusCalls.Add(1)
			return s3TestReply(result, map[string]any{"mxid": account.MXID, "deviceId": account.DeviceID,
				"sessionGeneration": 1, "backupState": "disabled", "recoveryState": "disabled"})
		}
		query := params.(map[string]any)
		next := revision.Add(1)
		switch method {
		case "rooms.list":
			direct := map[string]any{"state": "pending_verification", "send_generation": "2",
				"pending_members": []map[string]any{{"mxid": peer, "reason": "unverified"}}}
			space := map[string]any{"state": "frozen", "send_generation": "8", "departure_ids": []string{"depart"}}
			if phase.Load() == 1 {
				direct = map[string]any{"state": "rotating_keys", "send_generation": "2"}
				space = map[string]any{"state": "syncing_members", "send_generation": "9"}
			} else if phase.Load() == 2 {
				direct["pending_members"] = []map[string]any{{"mxid": peer, "reason": "key_changed"}}
				space = map[string]any{"state": "rotating_keys", "send_generation": "9"}
			} else if phase.Load() == 3 {
				direct = map[string]any{"state": "rotating_keys", "send_generation": "2"}
			}
			return s3SessionTestReply(result, next, map[string]any{"items": []map[string]any{
				{"room_id": dm, "kind": "dm", "peer_mxid": peer, "membership": "joined", "join_event_id": "$creator",
					"send": direct, "send_generation": "2"},
				{"room_id": group, "kind": "space_room", "space_id": "space", "binding_id": "binding", "membership": "joined", "join_event_id": "$join",
					"permissions": map[string]any{"can_invite": true}, "send": space, "send_generation": space["send_generation"], "frozen": phase.Load() == 0},
				{"room_id": temporary, "kind": "temporary_group", "membership": "joined", "join_event_id": "$joined-temp",
					"permissions": map[string]any{}, "send_generation": "4", "send": map[string]any{
						"state": "pending_verification", "send_generation": "4",
						"pending_members": []map[string]any{{"mxid": "@carol:matrix", "reason": "no_trusted_device"}},
					}},
			}, "next_cursor": nil})
		case "room.members":
			if query["room_id"] != dm {
				t.Error("unexpected membership lookup", query)
			}
			ownJoin := "$creator"
			if phase.Load() == 3 {
				ownJoin = "$new-join"
			}
			return s3SessionTestReply(result, next, map[string]any{"items": []map[string]any{
				{"mxid": makeTestBusinessRPC("DEV-S3", 3).identity().MXID, "membership": "joined", "join_event_id": ownJoin},
				{"mxid": peer, "membership": "joined", "join_event_id": "$peer-join", "invite_event_id": "$dm-invite"},
			}, "send_generation": "2", "next_cursor": nil})
		case "room.confirm_members":
			return s3SessionTestReply(result, next, map[string]any{"room_id": temporary, "pending_users": []string{"@carol:matrix"}})
		case "room.read_markers":
			if len(query) != 3 || query["m.read.private"] != "$private" || query["room_id"] != dm {
				t.Error("read receipt is not private", query)
			}
			return s3SessionTestReply(result, next, map[string]any{"unread_count": 4,
				"last_read_event_id": "$private", "unread_count_is_lower_bound": true})
		case "room.clear_local":
			return s3SessionTestReply(result, next, map[string]any{"room_id": dm, "boundary_event_id": "$private"})
		case "room.restore_local":
			if query["cursor"] == "empty" || query["cursor"] == "redacted" {
				items := []any{}
				if query["cursor"] == "redacted" {
					items = append(items, map[string]any{"event_id": "$redacted", "key_recovery": nil,
						"ciphertext_status": "absent_or_redacted"})
				}
				return s3SessionTestReply(result, next, map[string]any{"room_id": dm, "key_recovery": nil,
					"ciphertext_status": "absent_or_redacted", "items": items, "next_cursor": nil})
			}
			ciphertext := "present_undecryptable"
			key := "missing_recovery_key"
			var cursor any = "recovery-page"
			if query["cursor"] == cursor {
				key, ciphertext, cursor = "restored_from_backup", "present_decrypted", nil
			}
			return s3SessionTestReply(result, next, map[string]any{"room_id": dm, "key_recovery": key,
				"ciphertext_status": ciphertext, "next_cursor": cursor})
		default:
			t.Error("unexpected helper call", method)
			return ErrHelperProtocol
		}
	})
	var core S3Core
	generation := startS3TestSession(t, &core, client, identity)
	first := core.ListRooms(t.Context(), generation, S3PageRequest{})
	if !first.OK || len(first.Value.Items) != 3 || first.Value.Items[0].Trust.State != "pending_join_confirmation" ||
		first.Value.Items[1].Send.State != "frozen" || (*first.Value.Items[1].Send.DepartureIDs)[0] != "depart" ||
		first.Value.Items[2].Send.PendingMembers[0].MXID != "@carol:matrix" {
		t.Fatal(first)
	}
	phase.Store(1)
	refreshed := core.ListRooms(t.Context(), generation, S3PageRequest{})
	if !refreshed.OK || refreshed.Value.Items[0].Trust.State != "verified" ||
		refreshed.Value.Items[0].Trust.InviteEventID != "$dm-invite" || refreshed.Value.Items[0].Trust.JoinEventID != "$peer-join" ||
		refreshed.Value.Items[1].Send.SendGeneration != "9" || refreshed.Value.Items[1].Send.State != "syncing_members" ||
		refreshed.Value.Items[2].Send.SendGeneration != "4" {
		t.Fatal(refreshed)
	}
	phase.Store(2)
	changedRoot := core.ListRooms(t.Context(), generation, S3PageRequest{})
	if !changedRoot.OK || changedRoot.Value.Items[0].Trust.State != "invalidated" ||
		changedRoot.Value.Items[0].Trust.Reason != "key_changed" || changedRoot.Value.Items[1].Send.State != "rotating_keys" {
		t.Fatal(changedRoot)
	}
	phase.Store(3)
	newJoin := core.ListRooms(t.Context(), generation, S3PageRequest{})
	if !newJoin.OK || newJoin.Value.Items[0].Trust.State == "verified" {
		t.Fatal("trusted an old JOIN from the room list", newJoin)
	}
	members := core.ConfirmRoomMembers(t.Context(), generation, temporary)
	if !members.OK || len(*members.Value) != 1 || (*members.Value)[0] != "@carol:matrix" {
		t.Fatal(members)
	}
	unread := core.MarkReadPrivately(t.Context(), generation, dm, "$private")
	cleared := core.ClearRoomHistory(t.Context(), generation, dm)
	restored := core.RestoreRoomHistory(t.Context(), generation, dm, S3PageRequest{})
	if !unread.OK || !unread.Value.CountIsLowerBound || !cleared.OK || *cleared.Value.BoundaryEventID != "$private" ||
		!restored.OK || *restored.Value.KeyRecovery != "missing_recovery_key" ||
		restored.Value.CiphertextStatus != "present_undecryptable" || restored.Value.NextCursor == nil {
		t.Fatal(unread, cleared, restored)
	}
	second := core.RestoreRoomHistory(t.Context(), generation, dm, S3PageRequest{Cursor: *restored.Value.NextCursor})
	if !second.OK || *second.Value.KeyRecovery != "restored_from_backup" || second.Value.CiphertextStatus != "present_decrypted" ||
		second.Value.NextCursor != nil || second.Revision <= restored.Revision {
		t.Fatal(second)
	}
	for _, cursor := range []string{"empty", "redacted"} {
		absent := core.RestoreRoomHistory(t.Context(), generation, dm, S3PageRequest{Cursor: cursor})
		if !absent.OK || absent.Value.KeyRecovery == nil || *absent.Value.KeyRecovery != "backup_unavailable" ||
			absent.Value.CiphertextStatus != "absent_or_redacted" || absent.Value.NextCursor != nil {
			t.Fatal(cursor, absent)
		}
	}
	if statusCalls.Load() != 2 {
		t.Fatal("missing key evidence must be checked against the active session", statusCalls.Load())
	}
}

func TestS3RestoreChecksEveryRecoveryItem(t *testing.T) {
	const room = "!mixed:matrix"
	item := func(event string, key any, ciphertext string) map[string]any {
		return map[string]any{"event_id": event, "key_recovery": key, "ciphertext_status": ciphertext}
	}
	redacted := item("$redacted", nil, "absent_or_redacted")
	local := item("$local", "local_present", "present_decrypted")
	restored := item("$restored", "restored_from_backup", "present_decrypted")
	missing := item("$missing", "missing_recovery_key", "present_undecryptable")
	for _, test := range []struct {
		name       string
		items      []map[string]any
		key        string
		ciphertext string
	}{
		{"redaction-before-restored", []map[string]any{redacted, restored}, "restored_from_backup", "present_decrypted"},
		{"unreadable-last", []map[string]any{local, restored, missing}, "missing_recovery_key", "present_undecryptable"},
		{"unreadable-first", []map[string]any{missing, restored, local}, "missing_recovery_key", "present_undecryptable"},
		{"backup-unavailable", []map[string]any{local, item("$unavailable", "backup_unavailable", "present_undecryptable")}, "backup_unavailable", "present_undecryptable"},
		{"local-and-restored", []map[string]any{local, restored}, "restored_from_backup", "present_decrypted"},
		{"redacted-with-local-key", []map[string]any{redacted, item("$known", "local_present", "absent_or_redacted")}, "local_present", "absent_or_redacted"},
		{"independent-states", []map[string]any{local, item("$locked", "local_present", "present_undecryptable")}, "local_present", "present_undecryptable"},
		{"invalid-key", []map[string]any{local, item("$bad", "unknown", "present_decrypted")}, "", ""},
		{"invalid-ciphertext", []map[string]any{local, item("$bad", "local_present", "unknown")}, "", ""},
		{"missing-key", []map[string]any{local, item("$bad", nil, "present_undecryptable")}, "", ""},
		{"over-limit", []map[string]any{redacted, local, restored, missing}, "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				noS3Departures(t, writer, request)
			}, func(_ context.Context, method string, params, result any) error {
				if method != "room.restore_local" || params.(map[string]any)["limit"] != 3 {
					t.Error("unexpected RPC", method, params)
					return ErrHelperProtocol
				}
				return s3SessionTestReply(result, 1, map[string]any{"room_id": room,
					"key_recovery": test.items[0]["key_recovery"], "ciphertext_status": test.items[0]["ciphertext_status"],
					"items": test.items, "next_cursor": "next"})
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			limit := 3
			result := core.RestoreRoomHistory(t.Context(), generation, room, S3PageRequest{Limit: &limit})
			if test.key == "" {
				if result.OK || result.Value != nil || result.Reason != "REASON_UNAVAILABLE" {
					t.Fatal("invalid recovery evidence accepted", result)
				}
				return
			}
			if !result.OK || result.Value.RoomID != room || result.Value.KeyRecovery == nil || *result.Value.KeyRecovery != test.key ||
				result.Value.CiphertextStatus != test.ciphertext || result.Value.NextCursor == nil || *result.Value.NextCursor != "next" {
				t.Fatal(result, result.Value)
			}
		})
	}
}

func TestS3RestoreUnprovenKeyDoesNotInventBackupState(t *testing.T) {
	account := makeTestBusinessRPC("DEV-S3", 3).identity()
	for _, state := range []string{"enabled", "enabling", "incomplete", "error", "unreachable", "wrong-device", "wrong-account", "changed", "logged-out"} {
		t.Run(state, func(t *testing.T) {
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				noS3Departures(t, writer, request)
			}, func(_ context.Context, method string, params, result any) error {
				switch method {
				case "room.restore_local":
					return s3SessionTestReply(result, 1, map[string]any{"room_id": "!empty:matrix", "key_recovery": nil,
						"ciphertext_status": "absent_or_redacted", "items": []any{}, "next_cursor": nil})
				case "session.status":
					status := map[string]any{"mxid": account.MXID, "deviceId": account.DeviceID,
						"sessionGeneration": 1, "backupState": state, "recoveryState": "unknown"}
					switch state {
					case "enabled":
						status["recoveryState"] = "enabled"
					case "unreachable":
						return context.DeadlineExceeded
					case "wrong-device":
						status["deviceId"], status["backupState"] = "other", "disabled"
					case "wrong-account":
						status["mxid"], status["backupState"] = "@other:matrix", "disabled"
					case "changed":
						status["sessionGeneration"], status["backupState"] = 2, "disabled"
					case "logged-out":
						return s3TestReply(result, nil)
					}
					return s3TestReply(result, status)
				default:
					t.Error("unexpected RPC", method)
					return ErrHelperProtocol
				}
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			result := core.RestoreRoomHistory(t.Context(), generation, "!empty:matrix", S3PageRequest{})
			stale := state == "changed" || state == "wrong-device" || state == "wrong-account" || state == "logged-out"
			want := "REASON_UNAVAILABLE"
			if stale {
				want = "stale_session"
			}
			if _, _, active := core.Watch(generation); active == stale || result.OK || result.Value != nil || result.Reason != want {
				t.Fatal("unproven key state or incorrect session lifecycle", result, active)
			}
		})
	}
}

func TestS3RestoreFollowsPagesWithoutKeyEvidence(t *testing.T) {
	const room = "!restore:matrix"
	account := makeTestBusinessRPC("DEV-S3", 3).identity()
	for _, test := range []struct {
		name    string
		cursors []string
	}{
		{"empty", []string{"", "message"}},
		{"redacted", []string{"redacted", "message"}},
		{"consecutive", []string{"", "redacted", "message"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			limit, maxBytes := 2, 4096
			calls, statusCalls := 0, 0
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				noS3Departures(t, writer, request)
			}, func(_ context.Context, method string, params, result any) error {
				if method == "session.status" {
					statusCalls++
					return s3TestReply(result, map[string]any{"mxid": account.MXID, "deviceId": account.DeviceID,
						"sessionGeneration": 1, "backupState": "enabled", "recoveryState": "enabled"})
				}
				query := params.(map[string]any)
				cursor, _ := query["cursor"].(string)
				if method != "room.restore_local" || calls >= len(test.cursors) || cursor != test.cursors[calls] ||
					query["room_id"] != room || query["session_generation"] != uint64(1) ||
					query["limit"] != limit || query["max_bytes"] != maxBytes {
					t.Fatal("unexpected restore request", calls, method, query)
				}
				calls++
				if cursor == "message" {
					return s3SessionTestReply(result, uint64(calls), map[string]any{"room_id": room, "key_recovery": "restored_from_backup",
						"ciphertext_status": "present_decrypted", "next_cursor": "older", "items": []any{
							map[string]any{"event_id": "$visible", "key_recovery": "restored_from_backup", "ciphertext_status": "present_decrypted"},
						}})
				}
				items := []any{}
				if cursor == "redacted" {
					items = append(items, map[string]any{"event_id": "$removed", "key_recovery": nil, "ciphertext_status": "absent_or_redacted"})
				}
				return s3SessionTestReply(result, uint64(calls), map[string]any{"room_id": room, "key_recovery": nil,
					"ciphertext_status": "absent_or_redacted", "items": items, "next_cursor": test.cursors[calls]})
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			result := core.RestoreRoomHistory(t.Context(), generation, room, S3PageRequest{
				Cursor: test.cursors[0], Limit: &limit, MaxBytes: &maxBytes,
			})
			if !result.OK || result.Value.RoomID != room || result.Value.KeyRecovery == nil || *result.Value.KeyRecovery != "restored_from_backup" ||
				result.Value.CiphertextStatus != "present_decrypted" || result.Value.NextCursor == nil || *result.Value.NextCursor != "older" ||
				calls != len(test.cursors) || statusCalls != 0 || result.Revision < uint64(calls) {
				t.Fatal("recoverable page not reached", result, result.Value, calls, statusCalls)
			}
		})
	}
}

func TestS3RestoreBudgetResumesOnlyMatchingRequest(t *testing.T) {
	const room, other = "!history:matrix", "!other:matrix"
	for _, start := range []string{"", "older"} {
		t.Run("from-"+start, func(t *testing.T) {
			path := []string{start, "one", "two", "three", "four", "five", "six"}
			calls, position := 0, 0
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				noS3Departures(t, writer, request)
			}, func(_ context.Context, method string, params, result any) error {
				if method != "room.restore_local" {
					t.Fatal("unexpected RPC", method)
				}
				calls++
				query := params.(map[string]any)
				cursor, _ := query["cursor"].(string)
				requested := query["room_id"].(string)
				if requested == other {
					if cursor != start {
						t.Fatal("another room inherited progress", cursor)
					}
				} else if cursor != "explicit" {
					if cursor != path[position] {
						t.Fatal("unexpected cursor", cursor, "want", path[position])
					}
					if position+1 < len(path) {
						position++
						return s3SessionTestReply(result, uint64(calls), map[string]any{"room_id": room, "key_recovery": nil,
							"ciphertext_status": "absent_or_redacted", "items": []any{}, "next_cursor": path[position]})
					}
					position = 0
				}
				return s3SessionTestReply(result, uint64(calls), map[string]any{"room_id": requested, "key_recovery": "local_present",
					"ciphertext_status": "present_undecryptable", "next_cursor": nil})
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			request := S3PageRequest{Cursor: start}
			var revision uint64
			for range 2 {
				before := calls
				page := core.RestoreRoomHistory(t.Context(), generation, room, request)
				if page.OK || page.Value != nil || page.Reason != "REASON_UNAVAILABLE" || calls-before != 3 || page.Revision <= revision {
					t.Fatal("unproven state or unbounded recovery", page, calls-before)
				}
				revision = page.Revision
				if !core.RestoreRoomHistory(t.Context(), generation, other, request).OK ||
					!core.RestoreRoomHistory(t.Context(), generation, room, S3PageRequest{Cursor: "explicit"}).OK {
					t.Fatal("unrelated restore blocked")
				}
			}
			page := core.RestoreRoomHistory(t.Context(), generation, room, request)
			if !page.OK || page.Value.KeyRecovery == nil || *page.Value.KeyRecovery != "local_present" ||
				page.Value.CiphertextStatus != "present_undecryptable" || page.Value.NextCursor != nil || page.Revision <= revision {
				t.Fatal("lost recovery status after retry", page)
			}
			if fresh := core.RestoreRoomHistory(t.Context(), generation, room, request); fresh.OK || position != 3 {
				t.Fatal("completed recovery retained its cursor", fresh, position)
			}
		})
	}
}

func TestS3RestoreRejectsRepeatedCursors(t *testing.T) {
	for _, test := range []struct {
		name string
		next []string
	}{
		{"same", []string{"start"}},
		{"cycle", []string{"one", "start"}},
		{"across-budget", []string{"one", "two", "three", "one"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			const room = "!loop:matrix"
			calls := 0
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				noS3Departures(t, writer, request)
			}, func(_ context.Context, method string, params, result any) error {
				if method != "room.restore_local" || calls > len(test.next) {
					t.Fatal("cursor loop", method, calls)
				}
				cursor := params.(map[string]any)["cursor"]
				calls++
				if calls > len(test.next) {
					if cursor != "start" {
						t.Fatal("loop retained", cursor)
					}
					return s3SessionTestReply(result, uint64(calls), map[string]any{"room_id": room,
						"key_recovery": "local_present", "ciphertext_status": "present_decrypted", "next_cursor": nil})
				}
				return s3SessionTestReply(result, uint64(calls), map[string]any{"room_id": room, "key_recovery": nil,
					"ciphertext_status": "absent_or_redacted", "items": []any{}, "next_cursor": test.next[calls-1]})
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			restore := func() S3Result[S3RecoveryResult] {
				return core.RestoreRoomHistory(t.Context(), generation, room, S3PageRequest{Cursor: "start"})
			}
			for attempts := 0; attempts < 2 && calls < len(test.next); attempts++ {
				if page := restore(); page.OK || page.Value != nil || page.Reason != "REASON_UNAVAILABLE" {
					t.Fatal("cycle accepted", page)
				}
			}
			if calls != len(test.next) || !restore().OK {
				t.Fatal("did not restart after invalid cursor", calls)
			}
		})
	}
}

func TestS3RestoreResetsProgressOnClearSessionChangeOrExpiredCursor(t *testing.T) {
	const room, other = "!history:matrix", "!other:matrix"
	for _, action := range []string{"clear", "clear-other", "new-session", "expired"} {
		t.Run(action, func(t *testing.T) {
			var revision uint64
			path := []any{nil, "one", "two", "three"}
			calls := 0
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				noS3Departures(t, writer, request)
			}, func(_ context.Context, method string, params, result any) error {
				revision++
				query := params.(map[string]any)
				if method == "room.clear_local" {
					return s3SessionTestReply(result, revision, map[string]any{"room_id": query["room_id"], "boundary_event_id": "$end"})
				}
				if method != "room.restore_local" || query["room_id"] != room {
					t.Fatal("unexpected RPC", method, params)
				}
				calls++
				if calls <= 3 {
					if query["cursor"] != path[calls-1] {
						t.Fatal("unexpected recovery cursor", params)
					}
					return s3SessionTestReply(result, revision, map[string]any{"room_id": room, "key_recovery": nil,
						"ciphertext_status": "absent_or_redacted", "items": []any{}, "next_cursor": path[calls]})
				}
				if action == "clear-other" || (action == "expired" && calls == 4) {
					if query["cursor"] != "three" {
						t.Fatal("lost pending progress", params)
					}
					if action == "expired" {
						return &HelperRPCError{Code: -32602}
					}
				} else if query["cursor"] != nil {
					t.Fatal("stale recovery cursor survived reset", params)
				}
				return s3SessionTestReply(result, revision, map[string]any{"room_id": room, "key_recovery": "local_present",
					"ciphertext_status": "present_decrypted", "next_cursor": nil})
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			restore := func() S3Result[S3RecoveryResult] {
				return core.RestoreRoomHistory(t.Context(), generation, room, S3PageRequest{})
			}
			if page := restore(); page.OK || page.Value != nil || calls != 3 {
				t.Fatal("expected pending recovery", page, calls)
			}
			switch action {
			case "clear", "clear-other":
				target := room
				if action == "clear-other" {
					target = other
				}
				if cleared := core.ClearRoomHistory(t.Context(), generation, target); !cleared.OK || cleared.Value.RoomID != target {
					t.Fatal(cleared)
				}
			case "new-session":
				core.EndSession(generation)
				if stale := restore(); stale.Reason != "stale_session" || calls != 3 {
					t.Fatal("ended session resumed recovery", stale)
				}
				generation = startS3TestSession(t, &core, client, identity)
			case "expired":
				if page := restore(); page.Reason != "REASON_INVALID_REQUEST" || page.Value != nil {
					t.Fatal("expired cursor accepted", page)
				}
			}
			if page := restore(); !page.OK || page.SessionGeneration != generation {
				t.Fatal("restore did not recover", page)
			}
		})
	}
}

func TestS3RestoreValidatesEachContinuation(t *testing.T) {
	const room = "!restore:matrix"
	for _, failure := range []string{"wrong-room", "wrong-session", "stale-revision", "invalid-item", "empty-cursor"} {
		t.Run(failure, func(t *testing.T) {
			calls := 0
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				noS3Departures(t, writer, request)
			}, func(_ context.Context, method string, params, result any) error {
				calls++
				if method != "room.restore_local" || calls > 2 {
					t.Fatal("followed invalid continuation", method, params)
				}
				reply := map[string]any{"room_id": room, "key_recovery": nil, "ciphertext_status": "absent_or_redacted",
					"items": []any{}, "next_cursor": "one", "session_generation": 1, "revision": calls}
				if calls == 2 {
					reply["next_cursor"] = "two"
					switch failure {
					case "wrong-room":
						reply["room_id"] = "!other:matrix"
					case "wrong-session":
						reply["session_generation"] = 2
					case "stale-revision":
						reply["revision"] = 1
					case "invalid-item":
						reply["items"] = []any{map[string]any{"event_id": "$bad", "key_recovery": nil, "ciphertext_status": "present_decrypted"}}
					case "empty-cursor":
						reply["next_cursor"] = ""
					}
				}
				return s3TestReply(result, reply)
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			page := core.RestoreRoomHistory(t.Context(), generation, room, S3PageRequest{})
			if page.OK || page.Value != nil || page.Reason != "REASON_UNAVAILABLE" || calls != 2 {
				t.Fatal("unexpected continuation result", page, calls)
			}
		})
	}
}
