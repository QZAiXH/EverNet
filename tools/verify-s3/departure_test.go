package verifys3

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func compensationRetry(status int, view object) bool {
	return status == http.StatusServiceUnavailable && view["errcode"] == "M_UNAVAILABLE"
}

func TestS3CompensationRetry(t *testing.T) {
	for _, test := range []struct {
		status int
		code   string
		want   bool
	}{{503, "M_UNAVAILABLE", true}, {503, "M_UNKNOWN", false}, {503, "", false}, {502, "M_UNAVAILABLE", false},
		{403, "M_FORBIDDEN", false}, {429, "M_LIMIT_EXCEEDED", false}, {200, "M_UNAVAILABLE", false}} {
		check(t, compensationRetry(test.status, object{"errcode": test.code}) == test.want, "incorrect compensation retry policy")
	}
}

func awaitCompensation(t *testing.T, owner, departed *device, room, phase, generation string, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(owner.test.ctx, timeout)
	defer cancel()
	before, err := strconv.ParseUint(generation, 10, 64)
	require(t, "parse original room generation", err)
	retries, attempts, status := 0, 0, 0
	var current uint64
	defer func() {
		t.Logf("compensation phase=%s attempts=%d unavailable=%d final HTTP=%d generation=%d/%d",
			phase, attempts, retries, status, before, current)
	}()
	for ctx.Err() == nil {
		attempts++
		var view object
		status, view = matrixResponse(t, ctx, owner.test.live.matrix, http.MethodGet,
			"/_evernet/matrix/v1/rooms/"+url.PathEscape(room)+"/admission", owner.token, "", nil, 200, 503)
		if compensationRetry(status, view) {
			retries++
		} else {
			check(t, status == 200 && view["room_id"] == room && fields(view["joined"])[owner.mxid] != nil &&
				fields(view["invited"]) != nil, "unexpected response during room compensation")
			current, err = strconv.ParseUint(text(view["generation"]), 10, 64)
			require(t, "parse room generation during compensation", err)
			if view["frozen"] == false {
				check(t, current > before && fields(view["joined"])[departed.mxid] == nil &&
					fields(view["invited"])[departed.mxid] == nil, "unfrozen room retained obsolete membership, invitation or generation")
				return
			}
			check(t, view["frozen"] == true, "missing room freeze evidence")
		}
		select {
		case <-ctx.Done():
		case <-time.After(160 * time.Millisecond):
		}
	}
	t.Fatal("room compensation did not converge within the deadline")
}

func spaceDeparture(t *testing.T, owner, remaining, departed *device, space, room string, prior cryptoEvent, self bool) cryptoEvent {
	t.Helper()
	ctx, tap := owner.test.ctx, owner.test.tap
	old := spaceMembership(t, owner, space, departed.mxid)
	ownerMembership := spaceMembership(t, owner, space, owner.mxid)
	rejected(t, "space owner leaves with an active binding", owner.session,
		owner.chat.LeaveSpace(ctx, owner.session, space, ownerMembership), "REASON_FORBIDDEN")
	rejected(t, "ordinary member allocates an associated room", remaining.session,
		remaining.chat.CreateSpaceRoom(ctx, remaining.session, space, "Forbidden"), "REASON_FORBIDDEN")
	ownerJoin := text(fields(fields(admission(t, owner, room)["joined"])[owner.mxid])["join_event_id"])
	rejected(t, "owner leaves a bound room", owner.session, owner.chat.LeaveRoom(ctx, owner.session, room, ownerJoin), "REASON_FORBIDDEN")
	pendingRoom := value(t, "bind a second room for the pending invite",
		owner.chat.CreateSpaceRoom(ctx, owner.session, space, "S3 pending invite")).RoomID
	remainingJoin := accept(t, remaining, pendingRoom, invite(t, owner, remaining, pendingRoom))
	oldInvite := invite(t, owner, departed, pendingRoom)
	pendingSeed := sentText(t, owner, owner, pendingRoom, marker(owner.test))
	expectTimeline(t, remaining, pendingRoom, []cryptoEvent{pendingSeed}, map[string]bool{pendingSeed.id(): true})
	independent := value(t, "create independent temporary room",
		owner.chat.CreateTemporaryRoom(ctx, owner.session, "S3 unaffected")).RoomID
	accept(t, departed, independent, invite(t, owner, departed, independent))
	seed := sentText(t, owner, owner, independent, marker(owner.test))
	expectTimeline(t, departed, independent, []cryptoEvent{seed}, map[string]bool{seed.id(): true})
	direct := value(t, "create an independent direct room", owner.chat.StartDirectChat(ctx, owner.session, departed.mxid))
	accept(t, departed, direct.RoomID, direct.InviteEventID)
	confirmDirect(t, owner, departed, direct.RoomID)

	roomSnapshot := roomMessageIDs(t, owner, room)
	pendingSnapshot := roomMessageIDs(t, owner, pendingRoom)
	oldJoin := text(fields(fields(admission(t, owner, room)["joined"])[departed.mxid])["join_event_id"])
	check(t, oldJoin != "", "missing original JOIN before departure")
	reconcilingID, expectedText := randomHex(16), marker(owner.test)
	tap.holdReconciliation(reconcilingID, true)
	defer tap.holdReconciliation(reconcilingID, false)
	tap.dropReply(reconcilingID)
	reconciling := enqueue(t, departed, room, reconcilingID, core.S3ChatAction{Kind: "text", Text: &expectedText})
	eventually(t, ctx, "space exit fixture did not retain an actual lost server reply and blocked original reconciliation", 40*time.Second, func() bool {
		status := departed.chat.ChatOperationStatus(ctx, departed.session, reconcilingID)
		return tap.replyWasDropped(reconcilingID) && tap.reconciliationHeld(reconcilingID) &&
			status.OK && status.Value != nil && status.Value.OperationID == reconcilingID &&
			status.Value.RoomID == room && status.Value.State == "reconciling" && status.Value.EventID == ""
	})
	var committedID string
	for id := range roomMessageIDs(t, owner, room) {
		if !roomSnapshot[id] {
			check(t, committedID == "", "old reconciliation committed more than one event before departure")
			committedID = id
		}
	}
	check(t, committedID != "", "no real event was committed for the pending reconciliation")
	_, err := departed.control.EnsureRegistered(ctx)
	require(t, "register the departing device before isolating Matrix", err)
	_, err = owner.control.EnsureRegistered(ctx)
	require(t, "register the owner device before isolating Matrix", err)
	tap.offline(departed.token, true)
	defer tap.offline(departed.token, false)
	pendingID, pendingText := randomHex(16), marker(owner.test)
	pending := enqueue(t, departed, room, pendingID, core.S3ChatAction{Kind: "text", Text: &pendingText})
	check(t, pending.EventID == "" && pending.State != "sent", "offline departure queue was sent before the exit")
	tap.offline(owner.token, true)
	pendingOtherID, pendingOtherText := randomHex(16), marker(owner.test)
	pendingOther := enqueue(t, owner, pendingRoom, pendingOtherID, core.S3ChatAction{Kind: "text", Text: &pendingOtherText})
	defer tap.offline(owner.token, false)

	tap.holdMembership(room, true)
	tap.holdMembership(pendingRoom, true)
	defer tap.holdMembership(room, false)
	defer tap.holdMembership(pendingRoom, false)
	var result core.S3DepartureResult
	tapStart := tap.checkpoint()
	if self {
		result = value(t, "commit space self-departure with old queues", departed.chat.LeaveSpace(ctx, departed.session, space, old))
		departed.stop(t, true)
	} else {
		departed.stop(t, false)
		result = value(t, "remove an offline space member", owner.chat.RemoveSpaceMember(ctx, owner.session, space, departed.mxid, old))
	}
	tap.offline(owner.token, false)
	check(t, result.State == "revoked" && result.Departure != nil && result.Departure.MembershipID == old &&
		len(result.Departure.Rooms) == 2, "PG space departure omitted a bound room or changed membership ID")
	for _, task := range result.Departure.Rooms {
		check(t, task.Status == "pending", "departure acknowledged room compensation without real Matrix membership change")
	}
	eventually(t, ctx, "Go host did not start the real compensation on both associated rooms", 30*time.Second, func() bool {
		return tap.membershipHeld(room) && tap.membershipHeld(pendingRoom)
	})
	for _, roomID := range []string{room, pendingRoom} {
		check(t, admission(t, owner, roomID)["frozen"] == true, "associated room allowed writes before compensation")
	}
	verifyFrozenEntry(t, owner, departed, room, prior)
	verifyFrozenEntry(t, owner, remaining, pendingRoom, pendingSeed)
	tap.watchAdmission(owner, room)
	id, body := randomHex(16), marker(owner.test)
	frozen := owner.chat.SendChatOperation(ctx, owner.session, room, id, core.S3ChatAction{Kind: "text", Text: &body})
	if frozen.OK {
		operation := value(t, "project the frozen operation", frozen)
		check(t, operation.OperationID == id && operation.RoomID == room, "frozen operation changed room or ID")
		eventually(t, ctx, "frozen room did not block the pending operation", 24*time.Second, func() bool {
			status := owner.chat.ChatOperationStatus(ctx, owner.session, id)
			return failedOperation(status, owner.session, operation, "REASON_FORBIDDEN", nil)
		})
	} else {
		rejected(t, "enqueue in a frozen room", owner.session, frozen, "REASON_FORBIDDEN")
	}
	tap.requireAdmission(t, owner, room, "frozen-send", prior.generation(), true)
	for _, write := range tap.after(tapStart) {
		check(t, !strings.HasSuffix(write.path, "/"+id) && !sentTo([]matrixWrite{write}, room, departed.mxid, ""),
			"frozen room emitted ciphertext or keys to the departed member")
	}
	if frozen.OK {
		value(t, "cancel the frozen room operation", owner.chat.CancelChatOperation(ctx, owner.session, id))
	}
	owner.stop(t, true)
	owner.start(t, "auth.restore_session")
	departed.start(t, "auth.restore_session")
	for _, operation := range []core.S3Operation{reconciling, pending} {
		readback := value(t, "reopen the original device's encrypted queue", departed.chat.ChatOperationStatus(ctx, departed.session, operation.OperationID))
		check(t, readback.OperationID == operation.OperationID && readback.RoomID == room &&
			reflect.DeepEqual(readback.Action, operation.Action) && readback.EventID == "", "restart changed the old queued action")
	}
	tap.offline(departed.token, false)
	tap.watchAdmission(departed, room)
	tap.watchAdmission(owner, pendingRoom)
	view := admission(t, owner, pendingRoom)
	check(t, view["frozen"] == true && fields(fields(view["invited"])[departed.mxid])["invite_event_id"] == oldInvite,
		"space departure did not preserve the exact pending invite until room compensation")
	entryReject := matrixGenerationRequest(t, ctx, owner.test.live.matrix, "POST", matrixPath("join", pendingRoom), departed.token,
		text(view["generation"]), withRoomBinding(view, object{"org.evernet.membership_event_id": oldInvite}), 403)
	check(t, entryReject["errcode"] == "M_FORBIDDEN", "frozen room entry failed for an unrelated reason")
	acceptOld := departed.chat.AcceptRoomInvite(ctx, departed.session, pendingRoom, oldInvite)
	reason := "REASON_FORBIDDEN"
	if acceptOld.Reason == "REASON_NOT_FOUND" {
		reason = "REASON_NOT_FOUND"
	}
	rejected(t, "accept a revoked space member's pending invite", departed.session, acceptOld, reason)
	for _, row := range []struct {
		actor     *device
		operation core.S3Operation
	}{{departed, pending}, {departed, reconciling}, {owner, pendingOther}} {
		retry := row.actor.chat.RetryChatOperation(ctx, row.actor.session, row.operation.OperationID)
		if retry.OK {
			retried := value(t, "retry original queued action during room freeze", retry)
			check(t, retried.OperationID == row.operation.OperationID && retried.RoomID == row.operation.RoomID &&
				reflect.DeepEqual(retried.Action, row.operation.Action) && retried.EventID == "",
				"frozen retry changed or confirmed the original action")
		} else {
			rejected(t, "retry original action while frozen", row.actor.session, retry, "REASON_FORBIDDEN")
		}
	}
	eventually(t, ctx, "frozen second room did not block its original operation", 24*time.Second, func() bool {
		return failedOperation(owner.chat.ChatOperationStatus(ctx, owner.session, pendingOtherID), owner.session,
			pendingOther, "REASON_FORBIDDEN", nil)
	})
	tap.requireAdmission(t, owner, pendingRoom, "frozen-owner-retry", pendingSeed.generation(), true)
	tap.requireAdmission(t, departed, room, "frozen-departed-retry", prior.generation(), true)
	for _, row := range []struct {
		actor *device
		id    string
	}{{owner, pendingOtherID}, {departed, pendingID}} {
		eventually(t, ctx, "frozen original operation lacked a definite admission rejection", 20*time.Second, func() bool {
			raw := row.actor.call(t, "message.status", object{"operation_id": row.id})
			return raw["last_error"] == "admission_required" && raw["txn_id"] == row.id && text(raw["event_id"]) == ""
		})
	}
	for _, roomID := range []string{room, pendingRoom} {
		for _, actor := range []*device{owner, remaining, departed} {
			assertNoRoomWrites(t, tap, tapStart, actor, roomID, "before independent compensation confirmation")
		}
	}
	value(t, "cancel the original unsent action in the second room", owner.chat.CancelChatOperation(ctx, owner.session, pendingOtherID))
	independentFresh := sentText(t, owner, owner, independent, marker(owner.test))
	expectTimeline(t, departed, independent, []cryptoEvent{independentFresh}, map[string]bool{independentFresh.id(): true})
	confirmDirect(t, owner, departed, direct.RoomID)
	directFresh := sentText(t, owner, owner, direct.RoomID, marker(owner.test))
	expectTimeline(t, departed, direct.RoomID, []cryptoEvent{directFresh}, map[string]bool{directFresh.id(): true})
	pull := value(t, "resume durable departure tasks after process restart", owner.chat.ListSpaceDepartures(ctx, owner.session))
	check(t, slices.ContainsFunc(pull, func(item core.S3SpaceDeparture) bool {
		return item.DepartureID == result.Departure.DepartureID && item.MembershipID == old && len(item.Rooms) == 2
	}), "process restart lost pending room compensation")
	freshInvite := value(t, "create possible reentry code", owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, nil))
	_, err = departed.control.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: freshInvite.Code})
	requireS2Status(t, "space reentry while room proofs are pending", err, http.StatusForbidden, v1.Reason_REASON_FORBIDDEN)

	unfreezeStart := tap.checkpoint()
	checkFrozenWrites := func(roomID string) {
		t.Helper()
		for _, actor := range []*device{owner, remaining, departed} {
			assertNoRoomWrites(t, tap, tapStart, actor, roomID, "through room confirmation")
		}
	}
	tap.holdMembership(room, false)
	owner.chat.Refresh(owner.session)
	awaitCompensation(t, owner, departed, room, "joined", prior.generation(), 45*time.Second)
	checkFrozenWrites(room)
	otherRoom := admission(t, owner, pendingRoom)
	check(t, otherRoom["frozen"] == true && otherRoom["generation"] == pendingSeed.generation() &&
		fields(fields(otherRoom["invited"])[departed.mxid])["invite_event_id"] == oldInvite, "other room changed without its own confirmation")
	checkpoint := tap.checkpoint()
	fresh := sentText(t, owner, owner, room, marker(owner.test))
	check(t, fresh.generation() != prior.generation() && fresh.session() != prior.session(), "departure confirmation did not rotate sending")
	expectTimeline(t, remaining, room, []cryptoEvent{fresh}, map[string]bool{fresh.id(): true})
	check(t, !sentTo(tap.after(checkpoint), room, departed.mxid, ""), "compensated room distributed a new key to the former member")
	departed.inspect(t, []cryptoEvent{prior, fresh}, map[string]bool{prior.id(): true}, nil, nil)
	unaffected := sentText(t, owner, owner, independent, marker(owner.test))
	expectTimeline(t, departed, independent, []cryptoEvent{unaffected}, map[string]bool{unaffected.id(): true})
	for _, actor := range []*device{owner, remaining, departed} {
		assertNoRoomWrites(t, tap, tapStart, actor, pendingRoom, "second room before its own confirmation")
	}
	tap.holdMembership(pendingRoom, false)
	owner.chat.Refresh(owner.session)
	awaitCompensation(t, owner, departed, pendingRoom, "invited", pendingSeed.generation(), 40*time.Second)
	checkFrozenWrites(pendingRoom)
	secondFresh := sentText(t, owner, owner, pendingRoom, marker(owner.test))
	check(t, secondFresh.generation() != pendingSeed.generation() && secondFresh.session() != pendingSeed.session(),
		"second room reused its keys after independently confirming compensation")
	expectTimeline(t, remaining, pendingRoom, []cryptoEvent{secondFresh}, map[string]bool{secondFresh.id(): true})
	pendingSnapshot[secondFresh.id()] = true
	check(t, reflect.DeepEqual(roomMessageIDs(t, owner, pendingRoom), pendingSnapshot), "second room gained unexpected events during compensation")
	departed.inspect(t, []cryptoEvent{pendingSeed, secondFresh}, nil, nil, nil)
	value(t, "remaining member leaves the independently resolved second room",
		remaining.chat.LeaveRoom(ctx, remaining.session, pendingRoom, remainingJoin))
	binding := text(admission(t, owner, pendingRoom)["binding_id"])
	require(t, "unbind the empty compensated pending room", owner.control.UnbindSpaceRoom(ctx, space, pendingRoom, binding))
	_, err = departed.control.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: freshInvite.Code})
	require(t, "rejoin space after all room proofs", err)
	newID := spaceMembership(t, owner, space, departed.mxid)
	check(t, newID != old, "space reentry reused the old membership ID")
	tap.watchAdmission(departed, room)
	originalRoomJoin := accept(t, departed, room, invite(t, owner, departed, room))
	check(t, originalRoomJoin != oldJoin, "space reentry reused the old JOIN")
	late := owner.chat.RemoveSpaceMember(ctx, owner.session, space, departed.mxid, old)
	if late.OK {
		check(t, late.Value != nil && late.Value.Departure != nil && late.Value.Departure.DepartureID == result.Departure.DepartureID,
			"stale removal did not return the original completed task")
	} else {
		rejected(t, "remove using the obsolete space membership", owner.session, late, "REASON_FORBIDDEN")
	}
	check(t, spaceMembership(t, owner, space, departed.mxid) == newID &&
		fields(fields(admission(t, owner, room)["joined"])[departed.mxid])["join_event_id"] == originalRoomJoin,
		"stale departure affected the new space or room membership")
	current := admission(t, departed, room)
	joined := tap.requireAdmission(t, departed, room, "rejoined", text(current["generation"]), false)
	check(t, fields(fields(joined["joined"])[departed.mxid])["join_event_id"] == originalRoomJoin, "reopened Helper did not observe the new JOIN")
	releaseStart := tap.checkpoint()
	tap.holdReconciliation(reconcilingID, false)
	replayed := departed.chat.RetryChatOperation(ctx, departed.session, reconcilingID)
	if replayed.OK {
		check(t, replayed.Value != nil && replayed.Value.OperationID == reconcilingID &&
			(replayed.Value.EventID == "" || replayed.Value.EventID == committedID), "old reconciliation created a replacement event")
	} else {
		rejected(t, "reconcile after a different JOIN", departed.session, replayed, "REASON_FORBIDDEN")
	}
	eventually(t, ctx, "original committed transaction did not reconcile after reentry", 35*time.Second, func() bool {
		status := value(t, "read original transaction after releasing reconciliation",
			departed.chat.ChatOperationStatus(ctx, departed.session, reconcilingID))
		check(t, status.OperationID == reconcilingID && status.RoomID == room && reflect.DeepEqual(status.Action, reconciling.Action) &&
			(status.EventID == "" || status.EventID == committedID), "original transaction changed after reentry")
		return status.State == "sent" && status.EventID == committedID
	})
	assertOperationEvent(t, departed, room, reconcilingID, committedID)
	check(t, tap.confirmedTransaction(departed, room, reconcilingID, committedID, prior.generation()),
		"reconciliation lacked the original device, room, generation, transaction and event receipt")
	retried := departed.chat.RetryChatOperation(ctx, departed.session, pendingID)
	if retried.OK {
		eventually(t, ctx, "old offline send was not rejected after reentry", 25*time.Second, func() bool {
			status := departed.chat.ChatOperationStatus(ctx, departed.session, pendingID)
			check(t, status.Value == nil || status.Value.EventID == "", "old pending send attached to the new membership")
			return failedOperation(status, departed.session, pending, "REASON_INVALID_REQUEST", nil)
		})
	} else {
		rejected(t, "retry an old offline send after reentry", departed.session, retried, "REASON_INVALID_REQUEST")
	}
	expired := departed.call(t, "message.status", object{"operation_id": pendingID})
	check(t, expired["last_error"] == "sender_join_expired" && expired["txn_id"] == pendingID &&
		text(expired["event_id"]) == "", "old JOIN did not produce a permanent Helper rejection")
	cancelled := value(t, "cancel permanently expired offline send", departed.chat.CancelChatOperation(ctx, departed.session, pendingID))
	check(t, cancelled.State == "cancelled" && cancelled.OperationID == pendingID, "old JOIN queue was not cancelled")
	assertNoRoomWrites(t, tap, unfreezeStart, departed, room, "old queues during compensation, reentry and retry")
	for _, actor := range []*device{owner, remaining, departed} {
		for _, target := range []string{room, pendingRoom} {
			assertNoRoomWrites(t, tap, releaseStart, actor, target, "reconciliation after reentry")
		}
	}
	assertSingleEvent(t, owner, room, committedID)
	roomSnapshot[committedID], roomSnapshot[fresh.id()] = true, true
	check(t, reflect.DeepEqual(roomMessageIDs(t, owner, room), roomSnapshot), "space exit or reentry changed the expected room event set")
	check(t, reflect.DeepEqual(roomMessageIDs(t, owner, pendingRoom), pendingSnapshot), "late reconciliation changed the second room event set")
	t.Logf("space departure self=%t committed with two room proofs and reopened queues, independent temporary and direct room delivered", self)
	return fresh
}

func verifyFrozenEntry(t *testing.T, owner, recipient *device, room string, prior cryptoEvent) {
	t.Helper()
	ctx := owner.test.ctx
	frozen := admission(t, owner, room)
	generation := text(frozen["generation"])
	check(t, generation != "" && generation == prior.generation() && frozen["frozen"] == true,
		"frozen room did not preserve the prior generation before compensation")
	var keyWire []byte
	for _, write := range owner.test.tap.after(0) {
		if write.token == owner.token && write.generation == generation && sentTo([]matrixWrite{write}, room, recipient.mxid, recipient.id) {
			keyWire = write.body
			break
		}
	}
	check(t, len(keyWire) > 0, "no actual prior Olm key batch found for the frozen room entry probe")
	encrypted := fields(prior.Event["content"])
	deniedMessage := matrixGenerationRequest(t, ctx, owner.test.live.matrix, "PUT",
		matrixPath("rooms", room, "send", "m.room.encrypted", randomHex(16)), owner.token, generation, encrypted, 403)
	deniedKeys := matrixRequestWire(t, ctx, owner.test.live.matrix, "PUT",
		matrixPath("sendToDevice", "m.room.encrypted", randomHex(16))+"?evernet_room_id="+url.QueryEscape(room),
		owner.token, generation, keyWire, 403)
	check(t, deniedMessage["errcode"] == "M_FORBIDDEN" && deniedKeys["errcode"] == "M_FORBIDDEN",
		"frozen room entry did not give definitive send and key denials")
}

func spaceMembership(t *testing.T, owner *device, space, user string) string {
	t.Helper()
	members := value(t, "read current space membership", owner.chat.ListSpaceMembers(owner.test.ctx, owner.session, space))
	for _, member := range members {
		if member.MXID == user {
			check(t, member.MembershipID != "", "control plane omitted the membership ID")
			return member.MembershipID
		}
	}
	t.Fatal("space membership is missing")
	return ""
}
