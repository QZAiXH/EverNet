package verifys3

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func directChat(t *testing.T, test *suite) {
	ctx := test.ctx
	owner, guest := test.newDevice(t, "a", nil), test.newDevice(t, "b", nil)
	check(t, owner.mxid != guest.mxid, "direct trust fixture requires independent accounts")
	other := test.newDevice(t, "cache-a", owner)
	unverified := test.newDevice(t, "token", guest)
	sas(t, owner, other)
	owner.inspect(t, nil, nil, []string{guest.mxid}, []bool{false})
	guest.inspect(t, nil, nil, []string{owner.mxid}, []bool{false})
	card := value(t, "create contact card", guest.chat.GetContactCard(ctx, guest.session))
	contact := value(t, "inspect contact card", owner.chat.InspectContactCard(ctx, owner.session, card))
	altered := contact
	altered.MasterKeyFingerprint = strings.Repeat("A", 43)
	rejected(t, "verify a tampered root", owner.session, owner.chat.VerifyContact(ctx, owner.session, altered), "REASON_FORBIDDEN")
	rejected(t, "invite before owner verification", owner.session, owner.chat.StartDirectChat(ctx, owner.session, guest.mxid), "REASON_FORBIDDEN")
	owner.inspect(t, nil, nil, []string{guest.mxid}, []bool{false})
	assertFailedSignature(t, owner, guest, contact)
	verify(t, owner, guest)
	inv := value(t, "create direct invitation", owner.chat.StartDirectChat(ctx, owner.session, guest.mxid))
	room := inv.RoomID
	assertInvitation(t, owner, guest, room, inv.InviteEventID)
	test.tap.awaitInvite(t, guest, room, 0)
	test.tap.awaitInvite(t, unverified, room, 0)
	awaitInvitation(t, guest, room, inv.InviteEventID)
	rejected(t, "accept with unilateral contact trust", guest.session,
		guest.chat.AcceptRoomInvite(ctx, guest.session, room, inv.InviteEventID), "REASON_FORBIDDEN")
	assertInvitation(t, owner, guest, room, inv.InviteEventID)
	blocked(t, owner, guest, room, "unaccepted invitation", "admission_required")
	verify(t, guest, owner)
	rejected(t, "accept on an unverified device", unverified.session,
		unverified.chat.AcceptRoomInvite(ctx, unverified.session, room, inv.InviteEventID), "REASON_FORBIDDEN")
	assertInvitation(t, owner, guest, room, inv.InviteEventID)
	accept(t, guest, room, inv.InviteEventID)
	guest.inspect(t, nil, nil, []string{owner.mxid}, []bool{true})
	owner.inspect(t, nil, nil, []string{guest.mxid}, []bool{true})
	confirmDirect(t, owner, guest, room)
	visible := make(map[string]string)
	assertDirectView(t, guest, room, visible)

	guest.stop(t, false)
	unverified.stop(t, false)
	originalText := marker(test)
	originalID := recoverOperation(t, owner, room, core.S3ChatAction{Kind: "text", Text: &originalText})
	original := cryptoEvent{Room: room, Event: fetchEvent(t, owner, room, originalID), Body: originalText}
	owner.stop(t, false)
	other.stop(t, false)
	guest.start(t, "auth.restore_session")
	expectTimeline(t, guest, room, []cryptoEvent{original}, map[string]bool{original.id(): true})
	visible[original.id()] = original.Body
	assertDirectView(t, guest, room, visible)
	check(t, !sentTo(test.tap.after(0), room, guest.mxid, unverified.id), "unverified direct-message device received a key batch")
	unverified.start(t, "auth.restore_session")
	test.tap.awaitEvent(t, unverified, room, original.id())
	unverified.inspect(t, []cryptoEvent{original}, nil, nil, nil)
	owner.start(t, "auth.restore_session")
	response := sentText(t, guest, owner, room, marker(test))
	expectTimeline(t, owner, room, []cryptoEvent{response}, map[string]bool{response.id(): true})
	visible[response.id()] = response.Body
	assertDirectView(t, guest, room, visible)

	replyText := "> 5\n" + marker(test)
	replyID := recoverOperation(t, owner, room, core.S3ChatAction{Kind: "reply", Text: &replyText, TargetEventID: original.id()})
	reply := cryptoEvent{Room: room, Event: fetchEvent(t, owner, room, replyID), Body: replyText, Kind: "reply", Target: original.id()}
	expectTimeline(t, guest, room, []cryptoEvent{reply}, map[string]bool{reply.id(): true})
	visible[reply.id()] = reply.Body
	assertDirectView(t, guest, room, visible)
	editText := marker(test)
	edit := recoverOperation(t, owner, room, core.S3ChatAction{Kind: "edit", Text: &editText, TargetEventID: original.id()})
	assertTimelineText(t, guest, room, original.id(), editText, true)
	visible[original.id()] = editText
	assertDirectView(t, guest, room, visible)
	assertSingleEvent(t, owner, room, edit)
	guest.inspect(t, []cryptoEvent{reply, {
		Room: room, Event: fetchEvent(t, owner, room, edit), Body: editText, Kind: "edit", Target: original.id(),
	}}, map[string]bool{reply.id(): true, edit: true}, nil, nil)
	var withdrawn []string
	for _, operation := range chatOperations(t, owner, room) {
		if operation.EventID == original.id() || operation.EventID == edit {
			withdrawn = append(withdrawn, operation.OperationID)
		}
	}
	check(t, len(withdrawn) == 2, "sender queue lacks the original and edited operations")

	privateMarkers(t, guest, owner, room, original.id(), reply.id())
	other.start(t, "auth.restore_session")
	verify(t, other, guest)
	eventually(t, ctx, "alternate verified device did not establish direct confirmation before redaction", 40*time.Second, func() bool {
		left := other.chat.ConfirmRoomMembers(ctx, other.session, room)
		right := guest.chat.ConfirmRoomMembers(ctx, guest.session, room)
		return left.OK && right.OK && left.Value != nil && right.Value != nil && len(*left.Value)+len(*right.Value) == 0
	})
	guest.stop(t, false)
	redaction := recoverOperation(t, other, room, core.S3ChatAction{Kind: "redact", TargetEventID: original.id()})
	assertSingleEvent(t, owner, room, redaction)
	redactedEvent := fetchEvent(t, owner, room, redaction)
	check(t, redactedEvent["type"] == "m.room.redaction" &&
		(redactedEvent["redacts"] == original.id() || fields(redactedEvent["content"])["redacts"] == original.id()),
		"redaction event did not name the original target")
	committed := fetchEvent(t, owner, room, original.id())
	check(t, fields(fields(committed["unsigned"])["redacted_because"])["event_id"] == redaction &&
		fields(committed["content"])["ciphertext"] == nil, "Synapse did not apply the selected redaction")
	test.tap.awaitRedaction(t, owner, room, redaction)
	assertRedacted(t, owner, room, original, response, editText)
	visible[original.id()] = ""
	assertDirectView(t, owner, room, visible)
	owner.stop(t, true)
	owner.start(t, "auth.restore_session")
	assertRedacted(t, owner, room, original, response, editText)
	assertDirectView(t, owner, room, visible)
	for _, id := range withdrawn {
		status := owner.chat.ChatOperationStatus(ctx, owner.session, id)
		rejected(t, "read withdrawn original or edit from sender queue", owner.session, status, "REASON_NOT_FOUND")
	}
	guest.start(t, "auth.restore_session")
	test.tap.awaitRedaction(t, guest, room, redaction)
	assertRedacted(t, guest, room, original, reply, editText)
	assertDirectView(t, guest, room, visible)
	value(t, "clear recipient history after alternate-device redaction", guest.chat.ClearRoomHistory(ctx, guest.session, room))
	guest.stop(t, true)
	guest.start(t, "auth.restore_session")
	expectTimeline(t, guest, room, []cryptoEvent{reply}, nil)
	assertDirectView(t, guest, room, nil)
	fresh := sentText(t, owner, owner, room, marker(test))
	test.tap.awaitEvent(t, guest, room, fresh.id())
	expectTimeline(t, guest, room, []cryptoEvent{fresh}, map[string]bool{fresh.id(): true})
	assertDirectView(t, guest, room, map[string]string{fresh.id(): fresh.Body})
	assertTimelineExcludesText(t, guest, room, original.Body, editText)
	result := guest.call(t, "room.restore_local", object{"room_id": room, "event_id": reply.id()})
	check(t, result["key_recovery"] == "local_present" && result["ciphertext_status"] == "present_decrypted",
		"independent message did not recover after recipient restart")
	value(t, "actively restore the Go timeline", guest.chat.RestoreRoomHistory(ctx, guest.session, room, core.S3PageRequest{}))
	assertRedacted(t, guest, room, original, reply, editText)
	visible[fresh.id()] = fresh.Body
	assertDirectView(t, guest, room, visible)
	pending := value(t, "start an invitation before rotation", owner.chat.StartDirectChat(ctx, owner.session, guest.mxid))
	check(t, pending.RoomID != room, "pending rotation fixture reused the accepted direct room")
	assertInvitation(t, owner, guest, pending.RoomID, pending.InviteEventID)
	awaitInvitation(t, guest, pending.RoomID, pending.InviteEventID)
	before := value(t, "read old identity card", guest.chat.GetContactCard(ctx, guest.session))
	require(t, "rotate independent account root", guest.process.Call(ctx, "recovery.reset_identity", object{"password": guest.password}, nil))
	after := value(t, "read rotated identity card", guest.chat.GetContactCard(ctx, guest.session))
	check(t, before != after, "test did not change the guest cross-signing root")
	rejected(t, "verify the obsolete contact root", owner.session, owner.chat.VerifyContact(ctx, owner.session, contact), "REASON_FORBIDDEN")
	check(t, len(fields(admission(t, owner, room)["joined"])) == 2,
		"root rotation test lost a current JOIN before checking rejection")
	blocked(t, owner, guest, room, "changed signing root", "verification_required")
	owner.inspect(t, nil, nil, []string{guest.mxid}, []bool{false})
	assertRotatedInvitation(t, owner, guest, pending)
	t.Log("direct chat verified independent trust, offline receipt, SQLCipher crash recovery, private receipts and redaction retention")
}

func assertFailedSignature(t *testing.T, owner, peer *device, contact core.S3ContactCard) {
	t.Helper()
	tap, ctx := owner.test.tap, owner.test.ctx
	before := tap.hits("signature")
	signatures := len(tap.signatureWrites(owner.token))
	readbacks := len(tap.signatureReadbacks(owner.token, peer.mxid))
	tap.mu.Lock()
	tap.denySignature[owner.token] = true
	tap.mu.Unlock()
	result := owner.chat.VerifyContact(ctx, owner.session, contact)
	tap.mu.Lock()
	delete(tap.denySignature, owner.token)
	tap.mu.Unlock()
	rejected(t, "signing upload failed", owner.session, result, "REASON_FORBIDDEN")
	check(t, tap.hits("signature") > before && len(tap.signatureWrites(owner.token)) == signatures &&
		len(tap.signatureReadbacks(owner.token, peer.mxid)) == readbacks, "failed signature upload lacked a real intercepted request or produced trust")
	rejected(t, "invite after failed upload", owner.session, owner.chat.StartDirectChat(ctx, owner.session, peer.mxid), "REASON_FORBIDDEN")
	owner.inspect(t, nil, nil, []string{peer.mxid}, []bool{false})
	t.Log("I1 rejected signature upload HTTP=403 SDK trust=false invitation blocked")
}

func assertRotatedInvitation(t *testing.T, owner, guest *device, pending core.S3RoomInvite) {
	t.Helper()
	ctx, tap := owner.test.ctx, owner.test.tap
	checkpoint := tap.checkpoint()
	rejectOld := func() {
		t.Helper()
		rejected(t, "accept pre-rotation invitation", guest.session,
			guest.chat.AcceptRoomInvite(ctx, guest.session, pending.RoomID, pending.InviteEventID), "REASON_FORBIDDEN")
		assertInvitation(t, owner, guest, pending.RoomID, pending.InviteEventID)
		for _, actor := range []*device{owner, guest} {
			assertNoRoomWrites(t, tap, checkpoint, actor, pending.RoomID, "pre-rotation invitation")
		}
	}
	rejectOld()
	for _, pair := range [][2]*device{{owner, guest}, {guest, owner}} {
		sender, peer := pair[0], pair[1]
		uploads := len(tap.signatureWrites(sender.token))
		reads := len(tap.signatureReadbacks(sender.token, peer.mxid))
		verify(t, sender, peer)
		check(t, len(tap.signatureWrites(sender.token)) > uploads && len(tap.signatureReadbacks(sender.token, peer.mxid)) > reads,
			"renewed contact trust lacked a new signature and live readback")
		sender.inspect(t, nil, nil, []string{peer.mxid}, []bool{true})
	}
	rejectOld()
	fresh := value(t, "invite under newly verified roots", owner.chat.StartDirectChat(ctx, owner.session, guest.mxid))
	check(t, fresh.InviteEventID != pending.InviteEventID && fresh.RoomID != pending.RoomID, "renewed verification reused the obsolete invitation")
	assertInvitation(t, owner, guest, fresh.RoomID, fresh.InviteEventID)
	accept(t, guest, fresh.RoomID, fresh.InviteEventID)
	confirmDirect(t, owner, guest, fresh.RoomID)
	left := sentText(t, owner, owner, fresh.RoomID, marker(owner.test))
	expectTimeline(t, guest, fresh.RoomID, []cryptoEvent{left}, map[string]bool{left.id(): true})
	right := sentText(t, guest, guest, fresh.RoomID, marker(owner.test))
	expectTimeline(t, owner, fresh.RoomID, []cryptoEvent{right}, map[string]bool{right.id(): true})
	t.Log("I1 obsolete invitation rejected before and after renewed bilateral trust, two new deliveries")
}

func assertDirectView(t *testing.T, actor *device, room string, expected map[string]string) {
	t.Helper()
	eventually(t, actor.test.ctx, "complete direct message view differs from expected events", 30*time.Second, func() bool {
		items, ok := roomTimeline(t, actor, room)
		if !ok {
			return false
		}
		ids, bodies := make(map[string]bool), make(map[string]bool)
		for _, item := range items {
			want, found := expected[item.EventID]
			check(t, found && !ids[item.EventID], "unexpected or duplicate direct message bubble")
			ids[item.EventID] = true
			if want == "" {
				check(t, item.Kind == "redacted" && item.Text == nil, "redaction retained a body or lost its placeholder")
			} else {
				check(t, item.Kind == "message" && item.Text != nil && *item.Text == want && !bodies[want],
					"direct message body was duplicated or changed")
				bodies[want] = true
			}
		}
		return len(ids) == len(expected)
	})
}

func confirmDirect(t *testing.T, first, second *device, room string) {
	t.Helper()
	ctx := first.test.ctx
	eventually(t, ctx, "direct peers did not exchange reciprocal Olm admission", 45*time.Second, func() bool {
		left := first.chat.ConfirmRoomMembers(ctx, first.session, room)
		right := second.chat.ConfirmRoomMembers(ctx, second.session, room)
		return left.OK && left.Value != nil && len(*left.Value) == 0 &&
			right.OK && right.Value != nil && len(*right.Value) == 0
	})
}

func blocked(t *testing.T, actor, peer *device, room, step, detail string) {
	t.Helper()
	ctx := actor.test.ctx
	checkpoint := actor.test.tap.checkpoint()
	known := roomMessageIDs(t, actor, room)
	id, body := randomHex(16), marker(actor.test)
	generation := text(admission(t, actor, room)["generation"])
	check(t, generation != "", step+" lacks live admission")
	actor.test.tap.watchAdmission(actor, room)
	result := actor.chat.SendChatOperation(ctx, actor.session, room, id, core.S3ChatAction{Kind: "text", Text: &body})
	if result.OK {
		operation := value(t, step+" enqueue", result)
		check(t, operation.OperationID == id && operation.RoomID == room && operation.Action.Kind == "text",
			step+" changed the original operation")
		var status core.S3Result[core.S3Operation]
		eventuallyObserved(t, ctx, step+" did not block the queue", 30*time.Second, func() bool {
			status = actor.chat.ChatOperationStatus(ctx, actor.session, id)
			check(t, status.Value == nil || status.Value.State != "sent", step+" allowed a message")
			if failedOperation(status, actor.session, operation, "REASON_FORBIDDEN", nil) {
				return true
			}
			return failedOperation(status, actor.session, operation, "REASON_FORBIDDEN", []string{peer.mxid})
		}, func() string { return operationEvidence(status, id) })
		raw := actor.call(t, "message.status", object{"operation_id": id})
		check(t, raw["last_error"] == detail && raw["operation_id"] == id && raw["txn_id"] == id && raw["room_id"] == room,
			step+" returned an unrelated queue failure or altered the original ID")
		value(t, "cancel blocked original operation", actor.chat.CancelChatOperation(ctx, actor.session, id))
	} else {
		rejected(t, step+" send", actor.session, result, "REASON_FORBIDDEN")
	}
	view := actor.test.tap.requireAdmission(t, actor, room, detail, generation, false)
	if detail == "admission_required" {
		check(t, fields(view["joined"])[peer.mxid] == nil && fields(view["invited"])[peer.mxid] != nil,
			"unaccepted invitation lacked actual pending admission evidence")
	} else {
		check(t, fields(view["joined"])[peer.mxid] != nil, "rotated peer was no longer joined")
	}
	check(t, admission(t, actor, room)["generation"] == generation, step+" changed the sending generation")
	assertNoRoomWrites(t, actor.test.tap, checkpoint, actor, room, step)
	check(t, reflect.DeepEqual(roomMessageIDs(t, actor, room), known), step+" changed the server-side room event set")
	for _, write := range actor.test.tap.after(checkpoint) {
		check(t, !strings.HasSuffix(write.path, "/"+id), step+" emitted ciphertext through Matrix entry")
	}
}

func crashCommit(t *testing.T, actor *device, room, id string, action core.S3ChatAction, phase string) {
	t.Helper()
	ctx := actor.test.ctx
	trigger := filepath.Join(actor.test.root, actor.profile, ".verify-s3-crash")
	require(t, "arm the selected temporary SQLCipher crash hook", os.WriteFile(trigger, []byte(id+"\n"+phase), 0600))
	checkpoint := actor.test.tap.checkpoint()
	generation := actor.session
	reply := actor.chat.SendChatOperation(ctx, generation, room, id, action)
	rejected(t, "SQLCipher crash before IPC acknowledgement", generation, reply, "stale_session")
	_, err := os.Stat(trigger)
	check(t, errors.Is(err, os.ErrNotExist), "the selected SQLCipher crash hook was not reached")
	eventually(t, ctx, "crashed Helper process was not reaped", 12*time.Second, actor.process.Reaped)
	hit := trigger + ".hit"
	record, err := os.ReadFile(hit)
	require(t, "read private proof of the SQLCipher fault", err)
	check(t, string(record) == id+"\n"+phase, "the fault hit a different operation or commit phase")
	require(t, "remove the private SQLCipher fault record", os.Remove(hit))
	actor.stop(t, true)
	actor.test.tap.offline(actor.token, true)
	actor.start(t, "auth.restore_session")
	rejected(t, "retry from the crashed Go generation", generation, actor.chat.RetryChatOperation(ctx, generation, id), "stale_session")
	status := actor.chat.ChatOperationStatus(ctx, actor.session, id)
	if phase == "before_commit" {
		rejected(t, "look up uncommitted operation after crash", actor.session, status, "REASON_NOT_FOUND")
	} else {
		check(t, status.OK && status.SessionGeneration == actor.session && status.Revision > 0 && status.Value != nil &&
			status.Value.OperationID == id && status.Value.RoomID == room && reflect.DeepEqual(status.Value.Action, action) &&
			status.Value.EventID == "" && (status.Value.State == "sending" || status.Value.State == "failed"),
			"committed queue operation did not survive a lost IPC response")
	}
	for _, write := range actor.test.tap.after(checkpoint) {
		check(t, !strings.HasSuffix(write.path, "/"+id), "operation went to Matrix before local commit or while offline")
	}
	t.Logf("operation=%s phase=%s crash hook consumed, IPC ended, Helper reaped", action.Kind, phase)
}

func recoverOperation(t *testing.T, actor *device, room string, action core.S3ChatAction) string {
	t.Helper()
	ctx := actor.test.ctx
	id := randomHex(16)
	defer actor.test.tap.offline(actor.token, false)
	baseline := roomMessageIDs(t, actor, room)
	crashCommit(t, actor, room, id, action, "before_commit")
	crashCommit(t, actor, room, id, action, "after_commit")
	ipc := filepath.Join(actor.test.root, actor.profile, ".verify-s3-ipc")
	require(t, "arm the isolated Helper IPC response loss", os.WriteFile(ipc, []byte(id), 0600))
	ipcContext, cancel := context.WithTimeout(ctx, 6*time.Second)
	pid := actor.process.PID()
	reply := actor.chat.SendChatOperation(ipcContext, actor.session, room, id, action)
	cancel()
	rejected(t, "read the dropped IPC response while Helper stays alive", actor.session, reply, "REASON_UNAVAILABLE")
	hit := ipc + ".hit"
	record, err := os.ReadFile(hit)
	require(t, "read the isolated IPC loss proof", err)
	check(t, string(record) == id && !actor.process.Reaped() && actor.process.PID() == pid, "IPC loss did not hit the original operation in the live process")
	require(t, "remove the private IPC loss proof", os.Remove(hit))
	queued := value(t, "read the original queue entry from the same Helper after IPC loss",
		actor.chat.ChatOperationStatus(ctx, actor.session, id))
	check(t, queued.OperationID == id && queued.RoomID == room && queued.EventID == "" &&
		reflect.DeepEqual(queued.Action, action), "lost IPC reply changed the original queued operation")
	t.Logf("operation=%s phase=ipc loss consumed, original process and queued action preserved", action.Kind)
	offlineHits := actor.test.tap.hits("offline")
	matrixRequest(t, ctx, actor.test.tap.origin, "GET", matrixPath("account", "whoami"), actor.token, nil, 503)
	check(t, actor.test.tap.hits("offline") > offlineHits, "offline operation had no actual Matrix transport fault")
	operation := enqueue(t, actor, room, id, action)
	check(t, operation.State != "sent" && operation.EventID == "", "offline operation was projected as sent")
	var changed core.S3ChatAction
	if action.Text != nil {
		changed = action
		altered := marker(actor.test)
		changed.Text = &altered
	} else {
		changed = core.S3ChatAction{Kind: "redact", TargetEventID: "$" + randomHex(16)}
	}
	const attempts = 4
	start := make(chan struct{})
	results := make(chan core.S3Result[core.S3Operation], attempts)
	conflicted := make(chan core.S3Result[core.S3Operation], 1)
	for range attempts {
		go func() {
			<-start
			results <- actor.chat.SendChatOperation(ctx, actor.session, room, id, action)
		}()
	}
	go func() {
		<-start
		conflicted <- actor.chat.SendChatOperation(ctx, actor.session, room, id, changed)
	}()
	close(start)
	for range attempts {
		repeated := value(t, "resubmit the same offline operation concurrently", <-results)
		check(t, repeated.OperationID == id && repeated.RoomID == room &&
			reflect.DeepEqual(repeated.Action, action) && repeated.EventID == "", "identical concurrent retry changed the stored operation")
	}
	rejected(t, "concurrently reuse the ID with different content or target", actor.session, <-conflicted, "REASON_FORBIDDEN")
	actor.stop(t, true)
	actor.start(t, "auth.restore_session")
	check(t, slices.ContainsFunc(chatOperations(t, actor, room), func(item core.S3Operation) bool {
		return item.OperationID == id && reflect.DeepEqual(item.Action, action) && item.EventID == ""
	}), "offline operation lost its original ID, action or target after restart")
	actor.test.tap.dropReply(id)
	actor.test.tap.offline(actor.token, false)
	matrixRequest(t, ctx, actor.test.tap.origin, "GET", matrixPath("account", "whoami"), actor.token, nil, 200)
	value(t, "retry original offline operation", actor.chat.RetryChatOperation(ctx, actor.session, id))
	eventually(t, ctx, "the real Matrix entry did not acknowledge the cut operation", 40*time.Second, func() bool {
		return actor.test.tap.replyWasDropped(id)
	})
	event := waitForSend(t, actor, id)
	repeated := enqueue(t, actor, room, id, action)
	check(t, repeated.EventID == event && repeated.State == "sent", "same ID did not return the original Matrix event")
	rejected(t, "reuse the committed ID with different content or target", actor.session,
		actor.chat.SendChatOperation(ctx, actor.session, room, id, changed), "REASON_FORBIDDEN")
	var added []string
	final := roomMessageIDs(t, actor, room)
	for after := range final {
		if !baseline[after] {
			added = append(added, after)
		}
	}
	check(t, slices.Equal(added, []string{event}), "real room gained more than the one expected encrypted message or redaction")
	baseline[event] = true
	check(t, reflect.DeepEqual(final, baseline), "operation removed an earlier event from the room")
	assertOperationEvent(t, actor, room, id, event)
	t.Logf("operation=%s offline restart and lost Matrix reply, %d idempotent concurrent retries, one new event", action.Kind, attempts)
	return event
}

func roomMessageIDs(t *testing.T, actor *device, room string) map[string]bool {
	t.Helper()
	ids := make(map[string]bool)
	for _, item := range matrixTimeline(t, actor, room) {
		if item["type"] == "m.room.encrypted" || item["type"] == "m.room.redaction" || item["type"] == "m.room.message" {
			id := text(item["event_id"])
			check(t, id != "" && !ids[id], "room message pagination omitted or repeated an event identifier")
			ids[id] = true
		}
	}
	return ids
}

func assertOperationEvent(t *testing.T, actor *device, room, id, event string) {
	t.Helper()
	unique := make(map[string]bool)
	for _, write := range actor.test.tap.after(0) {
		if write.token == actor.token && strings.HasSuffix(write.path, "/"+id) && write.event != "" {
			unique[write.event] = true
		}
	}
	check(t, len(unique) == 1 && unique[event], "original transaction ID did not converge to exactly one real event")
	assertSingleEvent(t, actor, room, event)
}

func assertTimelineText(t *testing.T, actor *device, room, event, body string, edited bool) {
	t.Helper()
	eventually(t, actor.test.ctx, "timeline did not project the original event exactly once with the expected edit", 35*time.Second, func() bool {
		items, ok := roomTimeline(t, actor, room)
		if !ok {
			return false
		}
		count := 0
		matches := false
		for _, item := range items {
			if item.EventID != event {
				continue
			}
			count++
			if item.Text != nil && *item.Text == body {
				check(t, !edited || (item.Edited != nil && *item.Edited), "edit was projected as an ordinary unedited message")
				matches = true
			}
		}
		check(t, count <= 1, "Go projected the same message twice")
		return count == 1 && matches
	})
}

func assertRedacted(t *testing.T, actor *device, room string, original, witness cryptoEvent, edited string) {
	t.Helper()
	eventually(t, actor.test.ctx, "redaction did not suppress the original and its edited body", 35*time.Second, func() bool {
		items, ok := roomTimeline(t, actor, room)
		if !ok {
			return false
		}
		redactions, witnesses := 0, 0
		for _, item := range items {
			check(t, item.Text == nil || (!strings.Contains(*item.Text, original.Body) && !strings.Contains(*item.Text, edited)),
				"redacted original or edit became readable after Synapse redaction")
			if item.EventID == original.id() {
				if item.Kind != "redacted" || item.Text != nil {
					return false
				}
				redactions++
			}
			if item.EventID == witness.id() && item.Text != nil && *item.Text == witness.Body {
				witnesses++
			}
		}
		check(t, redactions <= 1 && witnesses <= 1, "redaction or its independent control produced a duplicate result")
		return redactions == 1 && witnesses == 1
	})
}

type verification struct {
	Flow     string           `json:"flowId"`
	Stage    string           `json:"stage"`
	Emojis   []map[string]any `json:"emojis"`
	Decimals []int            `json:"decimals"`
}

func sas(t *testing.T, first, second *device) {
	t.Helper()
	ctx := first.test.ctx
	watch := func(dev *device) <-chan verification {
		events := make(chan verification, 64)
		generation := dev.session
		dev.process.OnNotification(func(note core.HelperNotification) {
			dev.chat.ObserveHelperNotification(generation, note)
			var event verification
			if note.Method == "event.verification_updated" && json.Unmarshal(note.Params, &event) == nil {
				select {
				case events <- event:
				default:
				}
			}
		})
		return events
	}
	left, right := watch(first), watch(second)
	call := func(dev *device, method string, input any) verification {
		var result verification
		require(t, method, dev.process.Call(ctx, method, input, &result))
		return result
	}
	request := call(second, "verification.request_self", nil)
	check(t, request.Flow != "", "SAS did not expose a verification flow")
	wait := func(stream <-chan verification, stage string) verification {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		for {
			select {
			case event := <-stream:
				if event.Flow != request.Flow {
					continue
				}
				check(t, event.Stage != "error" && event.Stage != "cancelled", "SAS flow terminated before verification")
				if event.Stage == stage {
					return event
				}
			case <-ctx.Done():
				t.Fatal("SAS context ended")
			case <-timer.C:
				t.Fatal("SAS did not reach " + stage)
			}
		}
	}
	input := object{"flowId": request.Flow}
	wait(left, "requested")
	call(first, "verification.accept", input)
	wait(right, "ready")
	call(second, "verification.start_sas", input)
	a, b := wait(left, "keys_exchanged"), wait(right, "keys_exchanged")
	check(t, len(a.Emojis) == 7 && len(a.Decimals) == 3 &&
		reflect.DeepEqual(a.Emojis, b.Emojis) && slices.Equal(a.Decimals, b.Decimals), "SAS codes differed")
	call(first, "verification.confirm_sas", input)
	call(second, "verification.confirm_sas", input)
	wait(left, "done")
	wait(right, "done")
	for _, dev := range []*device{first, second} {
		eventually(t, ctx, "device verification was not read back from Matrix SDK", 25*time.Second, func() bool {
			var state object
			err := dev.process.Call(ctx, "session.status", nil, &state)
			return err == nil && state["verificationState"] == "verified" && state["crossSigningReady"] == true
		})
	}
}

func privateMarkers(t *testing.T, actor, observer *device, room, helperEvent, httpEvent string) {
	t.Helper()
	ctx, origin := actor.test.ctx, actor.test.live.matrix
	check(t, helperEvent != httpEvent, "privacy probes need independent events")
	syncView := func(token, since string) object {
		query := url.Values{"timeout": {"0"}, "set_presence": {"offline"}}
		if since != "" {
			query.Set("since", since)
		}
		return matrixRequest(t, ctx, origin, "GET", matrixPath("sync")+"?"+query.Encode(), token, nil, 200)
	}
	observerCursor := text(syncView(observer.token, "")["next_batch"])
	check(t, observerCursor != "", "privacy test lacks an observer cursor before rejected writes")
	matrixRequest(t, ctx, origin, "POST", matrixPath("createRoom"), actor.token, object{"enable_share_history_on_invite": true}, 400)
	matrixRequest(t, ctx, origin, "PUT", matrixPath("rooms", room, "state", "m.room.history_visibility"), actor.token,
		object{"history_visibility": "shared"}, 403)
	public := matrixPath("rooms", room, "receipt", "m.read", helperEvent)
	presence := matrixPath("presence", actor.mxid, "status")
	typing := matrixPath("rooms", room, "typing", actor.mxid)
	for _, version := range []string{"v3", "r0", "api/v1", "unstable"} {
		alias := strings.Replace(public, "/client/v3/", "/client/"+version+"/", 1)
		matrixRequest(t, ctx, origin, "POST", alias, actor.token, object{}, 403)
	}
	matrixRequest(t, ctx, origin, "POST", strings.Replace(public, "/receipt/", "/rece%69pt/", 1), actor.token, object{}, 400)
	for _, query := range []string{"?set_presence=online", "?set_presence=offline&set_presence=offline"} {
		matrixRequest(t, ctx, origin, "GET", matrixPath("sync")+query, actor.token, nil, 400)
	}
	markers := matrixPath("rooms", room, "read_markers")
	for _, bad := range []string{
		`{"m.read.private":` + jsonString(helperEvent) + `,"m.read":` + jsonString(helperEvent) + `}`,
		`{"m.read.private":` + jsonString(helperEvent) + `,"m.read.\u0070rivate":` + jsonString(httpEvent) + `}`,
		`{"m.read.private":` + jsonString(helperEvent) + `}{}`,
		`{"m.read.private":`,
	} {
		matrixRawRequest(t, ctx, origin, "POST", markers, actor.token, []byte(bad), 400)
	}
	for _, example := range []struct {
		method, path string
		body         object
	}{
		{"POST", public, object{}}, {"PUT", presence, object{"presence": "online"}}, {"PUT", typing, object{"typing": true}},
	} {
		matrixRequest(t, ctx, origin, example.method, example.path, actor.token, example.body, 403)
	}
	login := matrixRequest(t, ctx, origin, "POST", matrixPath("login"), "", object{
		"type": "m.login.password", "password": actor.password,
		"identifier": object{"type": "m.id.user", "user": actor.mxid}, "device_id": "PRIVACY_" + randomHex(8),
	}, 200)
	alternate := text(login["access_token"])
	check(t, alternate != "" && alternate != actor.token, "second receipt device did not receive a distinct session")
	ownCursor := text(syncView(alternate, "")["next_batch"])
	check(t, ownCursor != "", "privacy test lacks a same-account cursor")
	roomSection := func(view object, section string) []any {
		rooms := fields(fields(view["rooms"])["join"])
		return array(fields(fields(rooms[room])[section])["events"])
	}
	ephemeral := func(view object) []any {
		return roomSection(view, "ephemeral")
	}
	assertOwn := func(stage, event string, fullyRead bool) {
		t.Helper()
		eventually(t, ctx, stage+" did not reach the account's other device", 12*time.Second, func() bool {
			view := syncView(alternate, ownCursor)
			seenReceipt, seenFullyRead := false, false
			for _, item := range ephemeral(view) {
				content := fields(fields(item)["content"])
				receipt := fields(fields(content[event])["m.read.private"])
				seenReceipt = seenReceipt || receipt[actor.mxid] != nil
			}
			for _, item := range roomSection(view, "account_data") {
				eventData := fields(item)
				seenFullyRead = seenFullyRead || eventData["type"] == "m.fully_read" && fields(eventData["content"])["event_id"] == event
			}
			if !seenReceipt || fullyRead && !seenFullyRead {
				return false
			}
			ownCursor = text(view["next_batch"])
			return ownCursor != ""
		})
	}
	unread := value(t, "set private read marker through Go and Rust", actor.chat.MarkReadPrivately(ctx, actor.session, room, helperEvent))
	check(t, unread.LastReadEventID != nil && *unread.LastReadEventID == helperEvent, "Helper did not read back the private marker")
	assertOwn("Helper private receipt", helperEvent, false)
	matrixRequest(t, ctx, origin, "POST", markers, actor.token, object{"m.read.private": httpEvent, "m.fully_read": httpEvent}, 200)
	assertOwn("direct HTTP private markers", httpEvent, true)
	view := syncView(observer.token, observerCursor)
	for _, item := range ephemeral(view) {
		eventData := fields(item)
		check(t, eventData["type"] != "m.typing", "observer received typing state")
		for _, event := range []string{helperEvent, httpEvent} {
			receipt := fields(fields(eventData["content"])[event])
			check(t, receipt["m.read"] == nil && receipt["m.read.private"] == nil, "observer received a receipt for the marked event")
		}
	}
	for _, item := range roomSection(view, "account_data") {
		eventData := fields(item)
		event := fields(eventData["content"])["event_id"]
		check(t, eventData["type"] != "m.fully_read" || (event != helperEvent && event != httpEvent),
			"observer received the other account's fully-read marker")
	}
	check(t, len(array(fields(view["presence"])["events"])) == 0, "observer received presence events")
}

func jsonString(value string) string {
	wire, _ := json.Marshal(value)
	return string(wire)
}
