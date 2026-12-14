package verifys3

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func TestS3Live(t *testing.T) {
	if !*enabled {
		t.Skip("explicitly select -verify-s3 to create an isolated deployment")
	}
	ctx := fixtureContext(t, 27*time.Minute)
	live := startStack(t, ctx, false)
	executed := false
	t.Run("temporary", func(t *testing.T) {
		executed = true
		groupBoundaries(t, startSuite(t, ctx, live), false)
	})
	t.Run("associated", func(t *testing.T) {
		executed = true
		groupBoundaries(t, startSuite(t, ctx, live), true)
	})
	t.Run("direct", func(t *testing.T) {
		executed = true
		directChat(t, startSuite(t, ctx, live))
	})
	check(t, executed, "live filter selected no subtests")
}

func admission(t *testing.T, actor *device, room string) object {
	t.Helper()
	return matrixRequest(t, actor.test.ctx, actor.test.live.matrix, "GET",
		"/_evernet/matrix/v1/rooms/"+url.PathEscape(room)+"/admission", actor.token, nil, 200)
}

func invite(t *testing.T, owner, guest *device, room string) string {
	t.Helper()
	ctx := owner.test.ctx
	invite := value(t, "invite group member", owner.chat.InviteToRoom(ctx, owner.session, room, guest.mxid))
	assertInvitation(t, owner, guest, room, invite.InviteEventID)
	return invite.InviteEventID
}

func assertInvitation(t *testing.T, owner, guest *device, room, anchor string) {
	t.Helper()
	event := memberEvent(t, owner, room, guest.mxid)
	check(t, event["event_id"] == anchor && strings.HasPrefix(anchor, "$") && event["room_id"] == room &&
		event["state_key"] == guest.mxid && event["sender"] == owner.mxid && fields(event["content"])["membership"] == "invite",
		"invitation did not identify the complete Synapse membership event")
	view := admission(t, guest, room)
	invited := fields(view["invited"])
	check(t, len(invited) == 1 && len(fields(view["joined"])) == 0 &&
		fields(invited[guest.mxid])["invite_event_id"] == anchor, "invitee did not receive only its own current admission")
}

func memberEvent(t *testing.T, owner *device, room, user string) object {
	t.Helper()
	return matrixRequest(t, owner.test.ctx, owner.test.live.matrix, "GET",
		matrixPath("rooms", room, "state", "m.room.member", user)+"?format=event", owner.token, nil, 200)
}

func awaitInvitation(t *testing.T, guest *device, room, anchor string) {
	t.Helper()
	ctx := guest.test.ctx
	var last core.S3Result[core.S3Page[core.S3RoomInvite]]
	eventuallyObserved(t, ctx, "Helper did not discover the chosen invitation", 35*time.Second, func() bool {
		page := guest.chat.ListRoomInvites(ctx, guest.session, core.S3PageRequest{})
		last = page
		return page.OK && page.Value != nil && slices.ContainsFunc(page.Value.Items, func(item core.S3RoomInvite) bool {
			return item.RoomID == room && item.InviteEventID == anchor
		})
	}, func() string {
		return fmt.Sprintf(" ok=%t reason=%s generation=%d revision=%d", last.OK, safeReason(last.Reason), last.SessionGeneration, last.Revision)
	})
}

func accept(t *testing.T, guest *device, room, anchor string) string {
	t.Helper()
	ctx := guest.test.ctx
	awaitInvitation(t, guest, room, anchor)
	joined := value(t, "accept selected room invitation", guest.chat.AcceptRoomInvite(ctx, guest.session, room, anchor))
	check(t, joined.RoomID == room && strings.HasPrefix(joined.JoinEventID, "$"), "missing JOIN event from accepted invitation")
	current := fields(fields(admission(t, guest, room)["joined"])[guest.mxid])
	check(t, current["join_event_id"] == joined.JoinEventID && current["invite_event_id"] == anchor, "JOIN is detached from the selected invitation")
	return joined.JoinEventID
}

func marker(test *suite) string {
	result := "s3-plaintext-" + randomHex(24)
	test.remember([]byte(result))
	return result
}

func enqueue(t *testing.T, actor *device, room, id string, action core.S3ChatAction) core.S3Operation {
	t.Helper()
	operation := value(t, "enqueue chat operation", actor.chat.SendChatOperation(actor.test.ctx, actor.session, room, id, action))
	check(t, operation.OperationID == id && operation.RoomID == room, "Go or Helper changed the operation ID or room")
	return operation
}

func waitForSend(t *testing.T, actor *device, id string) string {
	t.Helper()
	var result core.S3Operation
	var last core.S3Result[core.S3Operation]
	eventuallyObserved(t, actor.test.ctx, "operation did not reach a unique server event", 45*time.Second, func() bool {
		reply := actor.chat.ChatOperationStatus(actor.test.ctx, actor.session, id)
		last = reply
		if reply.OK && reply.Value != nil {
			result = *reply.Value
		}
		return reply.SessionGeneration == actor.session && reply.Revision > 0 && result.State == "sent"
	}, func() string { return operationEvidence(last, id) })
	check(t, strings.HasPrefix(result.EventID, "$") && result.OperationID == id, "send completion lacks original operation or event")
	return result.EventID
}

type cryptoEvent struct {
	Room   string `json:"room"`
	Event  object `json:"event"`
	Body   string `json:"body,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Target string `json:"target,omitempty"`
}

func sentText(t *testing.T, author, witness *device, room, body string) cryptoEvent {
	t.Helper()
	id := randomHex(16)
	enqueue(t, author, room, id, core.S3ChatAction{Kind: "text", Text: &body})
	eventID := waitForSend(t, author, id)
	return cryptoEvent{Room: room, Event: fetchEvent(t, witness, room, eventID), Body: body}
}

func fetchEvent(t *testing.T, actor *device, room, id string) object {
	t.Helper()
	return matrixRequest(t, actor.test.ctx, actor.test.live.matrix, "GET", matrixPath("rooms", room, "event", id),
		actor.token, nil, 200)
}

func (event cryptoEvent) id() string      { return text(event.Event["event_id"]) }
func (event cryptoEvent) session() string { return text(fields(event.Event["content"])["session_id"]) }
func (event cryptoEvent) generation() string {
	return text(fields(event.Event["content"])["org.evernet.send_generation"])
}

func (dev *device) inspect(t *testing.T, events []cryptoEvent, readable map[string]bool, peers []string, trust []bool, forbidden ...string) {
	t.Helper()
	dev.stop(t, false)
	var proof struct {
		Results []struct {
			State  string `json:"state"`
			HasKey bool   `json:"has_key"`
		}
		Trust []bool
	}
	dev.test.probe(t, "s3-inspect", object{
		"profiles":     []string{dev.profile},
		"s3_events":    append([]cryptoEvent{}, events...),
		"s3_peers":     append([]string{}, peers...),
		"s3_forbidden": append([]string{}, forbidden...),
	}, &proof)
	check(t, len(proof.Results) == len(events) && slices.Equal(proof.Trust, trust), "SDK probe counts or trust readback differ")
	for index, event := range events {
		got := proof.Results[index]
		if event.Body == "" {
			continue
		}
		if readable[event.id()] {
			check(t, got.HasKey && got.State == "decrypted", "SDK failed to decrypt an authorized ciphertext with its actual keys")
		} else {
			check(t, !got.HasKey && got.State == "missing_key", "SDK possessed a key or decrypted ciphertext outside the readable interval")
		}
	}
	t.Logf("SDK reopened SQLCipher and checked %d stored-key/ciphertext pairs and %d peer trust states", len(events), len(peers))
	dev.start(t, "auth.restore_session")
}

func assertNoHistoricalCopies(t *testing.T, guest *device, room string, excluded []cryptoEvent) {
	t.Helper()
	forbidden := make([]string, 0, len(excluded))
	restrictedCiphertexts := make(map[string]bool)
	for _, event := range excluded {
		forbidden = append(forbidden, event.Body)
		if ciphertext := text(fields(event.Event["content"])["ciphertext"]); ciphertext != "" {
			restrictedCiphertexts[ciphertext] = true
		}
	}
	assertTimelineExcludesText(t, guest, room, forbidden...)
	received := guest.test.tap.receivedCiphertexts(guest, room)
	seen := make(map[string]bool, len(received))
	for _, event := range received {
		seen[event.id()] = true
	}
	for _, event := range matrixTimeline(t, guest, room) {
		if event["type"] == "m.room.encrypted" && fields(event["content"])["ciphertext"] != nil && !seen[text(event["event_id"])] {
			received = append(received, cryptoEvent{Room: room, Event: event})
		}
		if fields(event["content"])["body"] != nil {
			for _, body := range forbidden {
				check(t, !strings.Contains(text(fields(event["content"])["body"]), body), "wire plaintext exposed a historical copy")
			}
		}
	}
	check(t, len(received) > 0, "no encrypted receipt to scan for historical copies")
	for _, event := range received {
		check(t, !restrictedCiphertexts[text(fields(event.Event["content"])["ciphertext"])],
			"received an out-of-interval ciphertext copied under a different event ID")
	}
	guest.inspect(t, received, nil, nil, nil, forbidden...)
}

func expectTimeline(t *testing.T, dev *device, room string, events []cryptoEvent, want map[string]bool) {
	t.Helper()
	known := make(map[string]string, len(events))
	for _, event := range events {
		known[event.id()] = event.Body
	}
	eventually(t, dev.test.ctx, "Go timeline did not contain the required readable events", 40*time.Second, func() bool {
		items, ok := roomTimeline(t, dev, room)
		if !ok {
			return false
		}
		found := make(map[string]bool)
		seen := make(map[string]bool)
		for _, item := range items {
			expected, fixture := known[item.EventID]
			if !fixture {
				continue
			}
			check(t, want[item.EventID], "Go timeline exposed an event outside the expected view")
			check(t, !seen[item.EventID], "Go timeline duplicated an event across pages")
			seen[item.EventID] = true
			if item.Text != nil {
				check(t, *item.Text == expected, "Go timeline projected the wrong message text")
				found[item.EventID] = true
			}
		}
		return len(found) == len(want)
	})
}

func roomTimeline(t *testing.T, dev *device, room string) ([]core.S3TimelineItem, bool) {
	t.Helper()
	var items []core.S3TimelineItem
	query := core.S3PageRequest{}
	cursors := make(map[string]bool)
	for range 32 {
		result := dev.chat.ListTimeline(dev.test.ctx, dev.session, room, query)
		if !result.OK || result.Value == nil {
			return nil, false
		}
		items = append(items, result.Value.Items...)
		if result.Value.NextCursor == nil {
			return items, true
		}
		query.Cursor = *result.Value.NextCursor
		check(t, query.Cursor != "" && !cursors[query.Cursor], "Go timeline repeated a cursor")
		cursors[query.Cursor] = true
	}
	t.Fatal("Go timeline failed to terminate")
	return nil, false
}

func assertTimelineExcludesText(t *testing.T, dev *device, room string, bodies ...string) {
	t.Helper()
	eventually(t, dev.test.ctx, "could not check all recipient timeline pages for restricted content", 25*time.Second, func() bool {
		items, ok := roomTimeline(t, dev, room)
		if !ok {
			return false
		}
		for _, item := range items {
			if item.Text == nil {
				continue
			}
			for _, body := range bodies {
				check(t, !strings.Contains(*item.Text, body), "recipient timeline exposed restricted text or an embedded quote")
			}
		}
		return true
	})
}

func matrixTimeline(t *testing.T, actor *device, room string) []object {
	t.Helper()
	var events []object
	query := url.Values{"dir": {"b"}, "limit": {"50"}}
	seen := make(map[string]bool)
	for range 32 {
		page := matrixRequest(t, actor.test.ctx, actor.test.live.matrix, "GET", matrixPath("rooms", room, "messages")+"?"+query.Encode(),
			actor.token, nil, 200)
		check(t, text(page["start"]) != "", "real Matrix timeline omitted its start cursor")
		for _, event := range array(page["chunk"]) {
			events = append(events, fields(event))
		}
		next := text(page["end"])
		if next == "" || (next == text(page["start"]) && len(array(page["chunk"])) == 0) {
			return events
		}
		check(t, !seen[next], "real Matrix timeline repeated a cursor")
		seen[next] = true
		query.Set("from", next)
	}
	t.Fatal("real Matrix timeline did not terminate")
	return nil
}

func assertServerExcludes(t *testing.T, dev *device, room string, excluded map[string]bool) {
	t.Helper()
	for _, event := range matrixTimeline(t, dev, room) {
		check(t, !excluded[text(event["event_id"])], "real Matrix pagination returned an out-of-interval ciphertext")
	}
	dev.test.tap.assertNotReceived(t, dev, excluded)
}

func sentTo(writes []matrixWrite, room, mxid, device string) bool {
	for _, write := range writes {
		path, err := url.ParseRequestURI(write.path)
		if err != nil || path.Query().Get("evernet_room_id") != room {
			continue
		}
		var body object
		if json.Unmarshal(write.body, &body) != nil {
			continue
		}
		targets := fields(fields(body["messages"])[mxid])
		if device == "" && len(targets) != 0 || targets[device] != nil || targets["*"] != nil {
			return true
		}
	}
	return false
}

func groupBoundaries(t *testing.T, test *suite, associated bool) {
	ctx := test.ctx
	owner, partner, guest := test.newDevice(t, "a", nil), test.newDevice(t, "b", nil), test.newDevice(t, "c", nil)
	guestUnverified := test.newDevice(t, "token", guest)
	check(t, owner.mxid != partner.mxid && partner.mxid != guest.mxid && guest.mxid != owner.mxid &&
		guest.mxid == guestUnverified.mxid && guest.id != guestUnverified.id, "group fixture did not use isolated accounts and devices")
	verify(t, owner, partner)
	verify(t, partner, owner)
	verify(t, owner, guest)
	verify(t, guest, owner)

	var room, space string
	if associated {
		space, room = associatedRoom(t, owner, partner, guest)
	} else {
		room = value(t, "create temporary room", owner.chat.CreateTemporaryRoom(ctx, owner.session, "S3 temporary")).RoomID
	}
	accept(t, partner, room, invite(t, owner, partner, room))
	view := admission(t, owner, room)
	check(t, view["history_visibility"] == "joined" && view["encrypted"] == true, "group is not encrypted with joined visibility")
	kind := "temporary_group"
	if associated {
		kind = "space_room"
	}
	check(t, view["kind"] == kind && (!associated || view["space_id"] == space), "unexpected group binding")
	matrixRequest(t, ctx, test.live.matrix, "POST", matrixPath("createRoom"), owner.token,
		object{"enable_share_history_on_invite": true}, 400)
	matrixRequest(t, ctx, test.live.matrix, "PUT", matrixPath("rooms", room, "state", "m.room.history_visibility"), owner.token,
		object{"history_visibility": "shared"}, 403)
	share := withRoomBinding(view, object{"user_id": guest.mxid, "share_history": true})
	matrixGenerationRequest(t, ctx, test.live.matrix, "POST", matrixPath("rooms", room, "invite"), owner.token,
		text(view["generation"]), share, 403)

	var events []cryptoEvent
	var ordered []string
	old := make(map[string]bool)
	var latest string
	start := test.tap.checkpoint()
	for index := 1; index <= 140; index++ {
		author := partner
		if index%2 == 1 {
			author = owner
		}
		event := sentText(t, author, owner, room, marker(test))
		events = append(events, event)
		ordered = append(ordered, event.id())
		old[event.id()] = true
		if index == 100 {
			first := invite(t, owner, guest, room)
			value(t, "decline original invitation", guest.chat.DeclineRoomInvite(ctx, guest.session, room, first))
			revoked := invite(t, owner, guest, room)
			value(t, "revoke selected invitation", owner.chat.RevokeRoomInvite(ctx, owner.session, room, guest.mxid, revoked))
			guestBefore, unverifiedBefore := test.tap.inviteCount(guest, room), test.tap.inviteCount(guestUnverified, room)
			latest = invite(t, owner, guest, room)
			ordered = append(ordered, latest)
			check(t, first != revoked && revoked != latest, "reinvitation reused a membership event")
			test.tap.awaitInvite(t, guest, room, guestBefore)
			test.tap.awaitInvite(t, guestUnverified, room, unverifiedBefore)
			awaitInvitation(t, guest, room, latest)
			pendingView := admission(t, guest, room)
			generation := text(pendingView["generation"])
			for _, operation := range []struct {
				actor *device
				path  string
				body  object
			}{
				{guest, matrixPath("join", room), object{"org.evernet.membership_event_id": revoked}},
				{guest, matrixPath("rooms", room, "leave"), object{"org.evernet.membership_event_id": revoked}},
				{owner, matrixPath("rooms", room, "kick"), object{"org.evernet.membership_event_id": revoked, "user_id": guest.mxid}},
			} {
				result := matrixGenerationRequest(t, ctx, test.live.matrix, "POST", operation.path, operation.actor.token,
					generation, withRoomBinding(pendingView, operation.body), 403)
				check(t, result["errcode"] == "M_FORBIDDEN", "entry returned an unrelated rejection for an obsolete invitation")
				assertInvitation(t, owner, guest, room, latest)
			}
			rejected(t, "accept the obsolete invitation", guest.session,
				guest.chat.AcceptRoomInvite(ctx, guest.session, room, revoked), "REASON_NOT_FOUND")
			assertInvitation(t, owner, guest, room, latest)
			rejected(t, "decline the obsolete invitation", guest.session,
				guest.chat.DeclineRoomInvite(ctx, guest.session, room, revoked), "REASON_FORBIDDEN")
			assertInvitation(t, owner, guest, room, latest)
			rejected(t, "revoke the obsolete invitation", owner.session,
				owner.chat.RevokeRoomInvite(ctx, owner.session, room, guest.mxid, revoked), "REASON_FORBIDDEN")
			assertInvitation(t, owner, guest, room, latest)
			check(t, generation != "" && admission(t, guest, room)["generation"] == generation,
				"stale invitation operations changed the admission generation")
		}
	}
	check(t, len(old) == 140 && latest != "", "test did not produce 140 unique pre-JOIN events")
	test.tap.assertNotReceived(t, guest, old)
	test.tap.assertNotReceived(t, guestUnverified, old)
	check(t, len(test.tap.receivedCiphertexts(guest, room)) == 0 && len(test.tap.receivedCiphertexts(guestUnverified, room)) == 0,
		"an effectively synchronized pending device received room ciphertext before JOIN")
	check(t, !sentTo(test.tap.after(start), room, guest.mxid, ""), "pending invite account received a room key batch")
	guest.inspect(t, events, nil, nil, nil)
	guestUnverified.inspect(t, events, nil, nil, nil)
	queued := queueOfflineRelation(t, partner, room, "edit", events[139].id())
	preJoin := text(admission(t, owner, room)["generation"])
	firstNewKey := test.tap.checkpoint()
	originalJoin := accept(t, guest, room, latest)
	postJoin := text(admission(t, owner, room)["generation"])
	event141 := sentText(t, owner, owner, room, marker(test))
	check(t, event141.session() != "" && event141.session() != events[138].session() &&
		preJoin != "" && postJoin != "" && preJoin != postJoin &&
		events[138].generation() == preJoin && event141.generation() == postJoin,
		"owner did not rotate between its messages 139 and 141 and the authoritative JOIN generations")
	t.Logf("group=%s events=139,141 send generations before=%s after=%s new Megolm session=true", kind, preJoin, postJoin)
	events = append(events, event141)
	expectTimeline(t, guest, room, events, map[string]bool{event141.id(): true})
	assertServerExcludes(t, guest, room, old)
	guest.inspect(t, events, map[string]bool{event141.id(): true}, []string{owner.mxid}, []bool{true})
	historical := guest.call(t, "room.restore_local", object{"room_id": room, "event_id": events[98].id()})
	check(t, historical["ciphertext_status"] == "absent_or_redacted" && historical["key_recovery"] == nil,
		"supported history recovery widened the original JOIN interval")
	assertNoHistoricalCopies(t, guest, room, events[:140])
	assertCrossBoundaryRelations(t, owner, guest, room, events[98])

	if associated {
		value(t, "remove member with selected JOIN", owner.chat.RemoveRoomMember(ctx, owner.session, room, guest.mxid, originalJoin))
		roster := value(t, "list space membership after ordinary kick", owner.chat.ListSpaceMembers(ctx, owner.session, space))
		check(t, slices.ContainsFunc(roster, func(member core.S3SpaceMember) bool { return member.MXID == guest.mxid }),
			"ordinary group kick removed the space membership")
	} else {
		value(t, "leave with selected JOIN", guest.chat.LeaveRoom(ctx, guest.session, room, originalJoin))
	}
	leave := memberEvent(t, owner, room, guest.mxid)
	check(t, fields(leave["content"])["membership"] == "leave", "completed leave or kick did not commit a Synapse membership event")
	event142 := sentText(t, owner, owner, room, marker(test))
	check(t, event142.session() != event141.session() && event142.generation() != event141.generation(),
		"owner reused Megolm session or generation when the member left")
	guest.inspect(t, []cryptoEvent{event141, event142}, map[string]bool{event141.id(): true}, nil, nil)
	secondJoin := accept(t, guest, room, invite(t, owner, guest, room))
	check(t, secondJoin != originalJoin, "reentry reused an old JOIN event")
	rejected(t, "leave by obsolete JOIN", guest.session, guest.chat.LeaveRoom(ctx, guest.session, room, originalJoin), "REASON_FORBIDDEN")
	rejected(t, "kick by obsolete JOIN", owner.session, owner.chat.RemoveRoomMember(ctx, owner.session, room, guest.mxid, originalJoin), "REASON_FORBIDDEN")
	check(t, fields(fields(admission(t, guest, room)["joined"])[guest.mxid])["join_event_id"] == secondJoin,
		"stale leave or kick changed the actual member event")

	event143 := sentText(t, owner, owner, room, marker(test))
	check(t, event143.session() != event142.session() && event143.generation() != event142.generation(),
		"owner reused Megolm session or generation on reentry")
	t.Logf("group=%s events=141,142,143 send generations=%s/%s/%s old member kept 141 key and lacked 142 key",
		kind, event141.generation(), event142.generation(), event143.generation())
	assertForwardingBlocked(t, owner, guest, room, firstNewKey, event143.generation())
	ordered = append(ordered, originalJoin, event141.id(), text(leave["event_id"]), event142.id(), secondJoin, event143.id())
	assertMatrixSequence(t, owner, room, ordered...)
	expected := append(slices.Clone(events), event142, event143)
	allMessages := roomMessageIDs(t, owner, room)
	check(t, len(allMessages) == len(expected), "room produced an extra message, history copy or relation during the 143-event boundary")
	for _, event := range expected {
		check(t, allMessages[event.id()], "one of the 143 messages was not present in the real room")
	}
	n2Start := test.tap.checkpoint()
	resumeOfflineRelation(t, partner, room, queued)
	eventN2 := verifyPerSender(t, owner, partner, guest, guestUnverified, room, n2Start)
	check(t, eventN2.session() != events[139].session() && eventN2.generation() == event143.generation(),
		"offline sender resumed using an earlier Megolm session or generation")
	assertBlockedRelation(t, partner, room, queued)
	events = append(events, event142, event143, eventN2)
	readable := map[string]bool{event141.id(): true, event143.id(): true, eventN2.id(): true}
	old[event142.id()] = true
	expectTimeline(t, guest, room, events, readable)
	assertServerExcludes(t, guest, room, old)
	assertNoHistoricalCopies(t, guest, room, append(slices.Clone(events[:140]), event142))
	guest.inspect(t, events, readable, []string{owner.mxid, partner.mxid}, []bool{true, true})
	expectTimeline(t, guest, room, events, readable)
	assertKeyRecovery(t, owner, guest, guestUnverified, room, events, event141, event142, event143)
	original := make(map[string]bool, len(events))
	for _, event := range events {
		original[event.id()] = true
	}
	expectTimeline(t, partner, room, events, original)
	assertClearRestore(t, owner, guest, room, events, readable, event141, event142, event143)
	if associated {
		prior := spaceDeparture(t, owner, partner, guest, space, room, event143, false)
		guest.inspect(t, []cryptoEvent{prior}, nil, nil, nil)
		baseline := sentText(t, owner, owner, room, marker(test))
		expectTimeline(t, guest, room, []cryptoEvent{baseline}, map[string]bool{baseline.id(): true})
		spaceDeparture(t, owner, partner, guest, space, room, baseline, true)
	}
	t.Log("JOIN intervals verified across actual Matrix receipt, stored keys, Go timeline, restart and local recovery")
}

func withRoomBinding(view object, body object) object {
	if binding := text(view["binding_id"]); binding != "" {
		body["org.evernet.binding_id"] = binding
	}
	return body
}

func assertForwardingBlocked(t *testing.T, owner, guest *device, room string, start int, generation string) {
	t.Helper()
	var old object
	for _, write := range owner.test.tap.after(start) {
		if write.token == owner.token && sentTo([]matrixWrite{write}, room, guest.mxid, guest.id) {
			require(t, "decode actual prior Olm ciphertext", json.Unmarshal(write.body, &old))
			break
		}
	}
	check(t, old != nil, "no actual pre-departure encrypted room-key batch available for forwarding proof")
	targets := fields(fields(old["messages"])[guest.mxid])
	check(t, targets[guest.id] != nil, "captured room key was not individually addressed")
	payload := object{"messages": object{guest.mxid: object{guest.id: targets[guest.id]}}}
	for _, query := range []string{"", "?evernet_room_id=" + url.QueryEscape(room)} {
		header := ""
		if query != "" {
			header = generation
		}
		path := matrixPath("sendToDevice", "m.room.encrypted", randomHex(16)) + query
		result := matrixGenerationRequest(t, owner.test.ctx, owner.test.live.matrix, "PUT", path, owner.token, header, payload, 403)
		check(t, result["errcode"] == "M_FORBIDDEN", "real entry unexpectedly accepted an old key as a new forward")
	}
}

func assertMatrixSequence(t *testing.T, owner *device, room string, ordered ...string) {
	t.Helper()
	position := len(ordered) - 1
	for _, event := range matrixTimeline(t, owner, room) {
		id := text(event["event_id"])
		if position >= 0 && id == ordered[position] {
			position--
		} else {
			check(t, !slices.Contains(ordered, id), "Synapse timeline reordered or duplicated a numbered message or membership event")
		}
	}
	check(t, position < 0, "Synapse timeline omitted a numbered message or membership event")
	t.Logf("Synapse order verified for all %d numbered messages and membership events", len(ordered))
}

func associatedRoom(t *testing.T, owner, partner, guest *device) (string, string) {
	t.Helper()
	ctx := owner.test.ctx
	created, err := owner.control.CreateSpace(ctx, &v1.CreateSpaceRequest{Name: "S3 associated"})
	require(t, "create real control-plane space", err)
	space := created.GetSpace().GetSpaceId()
	check(t, space != "", "control plane did not return a space")
	assertInviteCompatibility(t, owner, partner, guest, space)
	room := value(t, "create and bind via production Go client", owner.chat.CreateSpaceRoom(ctx, owner.session, space, "S3 associated"))
	check(t, room.SpaceID == space && room.BindingID != "", "Go did not read back the active space binding")
	return space, room.RoomID
}

func queueOfflineRelation(t *testing.T, actor *device, room, kind, target string) core.S3Operation {
	t.Helper()
	actor.test.tap.offline(actor.token, true)
	id, body := randomHex(16), marker(actor.test)
	operation := enqueue(t, actor, room, id, core.S3ChatAction{Kind: kind, Text: &body, TargetEventID: target})
	check(t, operation.EventID == "", "offline relation was already sent")
	actor.stop(t, true)
	return operation
}

func resumeOfflineRelation(t *testing.T, actor *device, room string, operation core.S3Operation) {
	t.Helper()
	actor.start(t, "auth.restore_session")
	queue := chatOperations(t, actor, room)
	check(t, slices.ContainsFunc(queue, func(item core.S3Operation) bool {
		return item.OperationID == operation.OperationID && item.Action.TargetEventID == operation.Action.TargetEventID &&
			item.Action.Kind == operation.Action.Kind && item.EventID == "" && item.Action.Text != nil &&
			*item.Action.Text == *operation.Action.Text
	}), "cold queue lost its original action or membership-sensitive target")
	actor.test.tap.offline(actor.token, false)
}

func chatOperations(t *testing.T, actor *device, room string) []core.S3Operation {
	t.Helper()
	var operations []core.S3Operation
	query := core.S3PageRequest{}
	cursors := make(map[string]bool)
	for range 32 {
		page := value(t, "read persisted room operation page",
			actor.chat.ListChatOperations(actor.test.ctx, actor.session, room, query))
		operations = append(operations, page.Items...)
		if page.NextCursor == nil {
			return operations
		}
		query.Cursor = *page.NextCursor
		check(t, query.Cursor != "" && !cursors[query.Cursor], "persisted operation listing repeated a cursor")
		cursors[query.Cursor] = true
	}
	t.Fatal("persisted operation listing did not terminate")
	return nil
}

func assertBlockedRelation(t *testing.T, actor *device, room string, operation core.S3Operation) {
	t.Helper()
	ctx, id := actor.test.ctx, operation.OperationID
	current := admission(t, actor, room)
	check(t, current["frozen"] == false && fields(current["joined"])[actor.mxid] != nil,
		"cold relation was tested without an open room and a current JOIN")
	target := operation.Action.TargetEventID
	atTarget := matrixRequest(t, ctx, actor.test.live.matrix, "GET", matrixPath("rooms", room, "context", target)+"?limit=0", actor.token, nil, 200)
	check(t, fields(atTarget["event"])["event_id"] == target, "cold relation did not target an event still visible to its author")
	excluded := false
	for account := range fields(current["joined"]) {
		joined := slices.ContainsFunc(array(atTarget["state"]), func(raw any) bool {
			item := fields(raw)
			return item["type"] == "m.room.member" && item["state_key"] == account &&
				fields(item["content"])["membership"] == "join"
		})
		excluded = excluded || !joined
	}
	check(t, excluded, "cold relation target was originally visible to every current member")
	lookups := actor.test.tap.contextsRead(actor, room, target)
	retry := actor.chat.RetryChatOperation(ctx, actor.session, id)
	if !retry.OK {
		rejected(t, "retry original relation in current JOIN", actor.session, retry, "REASON_FORBIDDEN")
	}
	eventually(t, ctx, "old relation was not stopped by its original target's history boundary", 30*time.Second, func() bool {
		status := actor.chat.ChatOperationStatus(ctx, actor.session, id)
		check(t, status.Value == nil || status.Value.State != "sent", "old relation crossed a new JOIN boundary")
		return (failedOperation(status, actor.session, operation, "REASON_UNAVAILABLE", nil) &&
			actor.test.tap.contextsRead(actor, room, target) > lookups) ||
			failedOperation(status, actor.session, operation, "REASON_FORBIDDEN", nil)
	})
	for _, write := range actor.test.tap.after(0) {
		check(t, !strings.HasSuffix(write.path, "/"+id), "old relation was sent using another JOIN or generation")
	}
	value(t, "cancel the original out-of-interval relation", actor.chat.CancelChatOperation(ctx, actor.session, id))
	for _, event := range matrixTimeline(t, actor, room) {
		check(t, fields(event["unsigned"])["transaction_id"] != id, "stale relation appears in Matrix timeline")
	}
}

func assertCrossBoundaryRelations(t *testing.T, owner, guest *device, room string, old cryptoEvent) {
	t.Helper()
	ctx := owner.test.ctx
	for _, kind := range []string{"edit", "reply"} {
		before := owner.test.tap.checkpoint()
		targetLookups := owner.test.tap.contextsRead(owner, room, old.id())
		known := roomMessageIDs(t, owner, room)
		view := admission(t, owner, room)
		check(t, fields(view["joined"])[guest.mxid] != nil && view["frozen"] == false,
			"cross-boundary relation did not run with a current joined recipient and open admission")
		atTarget := matrixRequest(t, ctx, owner.test.live.matrix, "GET", matrixPath("rooms", room, "context", old.id())+"?limit=0",
			owner.token, nil, 200)
		check(t, fields(atTarget["event"])["event_id"] == old.id(), "cross-boundary control did not find its real target")
		for _, raw := range array(atTarget["state"]) {
			item := fields(raw)
			check(t, item["type"] != "m.room.member" || item["state_key"] != guest.mxid || fields(item["content"])["membership"] != "join",
				"recipient was already joined at the chosen original event")
		}
		id, body := randomHex(16), marker(owner.test)
		result := owner.chat.SendChatOperation(ctx, owner.session, room, id, core.S3ChatAction{Kind: kind, Text: &body, TargetEventID: old.id()})
		if result.OK {
			operation := value(t, "read cross-boundary queued action", result)
			check(t, operation.OperationID == id && operation.RoomID == room && operation.Action.TargetEventID == old.id(),
				"cross-boundary action lost its original operation or target")
			eventually(t, ctx, "cross-boundary relation was not rejected", 18*time.Second, func() bool {
				status := owner.chat.ChatOperationStatus(ctx, owner.session, id)
				check(t, status.Value == nil || status.Value.EventID == "", "cross-boundary relation returned an event")
				return failedOperation(status, owner.session, operation, "REASON_UNAVAILABLE", nil) &&
					owner.test.tap.contextsRead(owner, room, old.id()) > targetLookups
			})
			value(t, "cancel rejected cross-boundary relation", owner.chat.CancelChatOperation(ctx, owner.session, id))
		} else {
			rejected(t, "submit a cross-boundary relation", owner.session, result, "REASON_FORBIDDEN")
		}
		for _, write := range owner.test.tap.after(before) {
			check(t, !strings.HasSuffix(write.path, "/"+id), "cross-boundary relation reached the Matrix entry")
		}
		check(t, !sentTo(owner.test.tap.after(before), room, guest.mxid, ""), "cross-boundary operation emitted a key batch")
		check(t, admission(t, owner, room)["generation"] == view["generation"], "cross-boundary operation changed generation")
		assertNoRoomWrites(t, owner.test.tap, before, owner, room, "cross-boundary relation")
		actual := roomMessageIDs(t, owner, room)
		check(t, len(actual) == len(known), "cross-boundary relation added a server-side ciphertext")
		for id := range actual {
			check(t, known[id], "cross-boundary relation changed the server-side event set")
		}
		assertNoHistoricalCopies(t, guest, room, []cryptoEvent{old, {Body: body}})
	}
}

func verifyPerSender(t *testing.T, owner, partner, guest, unverified *device, room string, start int) cryptoEvent {
	t.Helper()
	ctx := owner.test.ctx
	id, body := randomHex(16), marker(owner.test)
	generation := text(admission(t, owner, room)["generation"])
	before := roomMessageIDs(t, owner, room)
	operation := enqueue(t, partner, room, id, core.S3ChatAction{Kind: "text", Text: &body})
	var status core.S3Result[core.S3Operation]
	eventuallyObserved(t, ctx, "unverified receiving account did not block the entire send", 25*time.Second, func() bool {
		status = partner.chat.ChatOperationStatus(ctx, partner.session, id)
		return failedOperation(status, partner.session, operation, "REASON_FORBIDDEN", []string{guest.mxid})
	}, func() string { return operationEvidence(status, id) })
	for _, write := range owner.test.tap.after(start) {
		check(t, write.token != partner.token, "unverified sender relationship emitted ciphertext or room key traffic")
	}
	partner.inspect(t, nil, nil, []string{owner.mxid, guest.mxid}, []bool{true, false})
	guest.inspect(t, nil, nil, []string{partner.mxid}, []bool{false})
	verify(t, guest, partner)
	guest.inspect(t, nil, nil, []string{partner.mxid}, []bool{true})
	assertNoRoomWrites(t, owner.test.tap, start, partner, room, "N2 before sender trust readback")
	signaturesBefore := len(owner.test.tap.signatureWrites(partner.token))
	readbacksBefore := len(owner.test.tap.signatureReadbacks(partner.token, guest.mxid))
	verify(t, partner, guest)
	signatures := owner.test.tap.signatureWrites(partner.token)
	readbacks := owner.test.tap.signatureReadbacks(partner.token, guest.mxid)
	check(t, len(signatures) > signaturesBefore, "N2 did not observe the sender's signed SDK trust upload")
	check(t, len(readbacks) > readbacksBefore, "N2 did not observe a Synapse key query reading back the sender's signature")
	firstAllowedWrite := readbacks[readbacksBefore]
	check(t, firstAllowedWrite >= signatures[signaturesBefore] && firstAllowedWrite >= start,
		"N2 observed trust readback out of order")
	partner.inspect(t, nil, nil, []string{owner.mxid, guest.mxid}, []bool{true, true})
	for _, write := range owner.test.tap.after(start)[:firstAllowedWrite-start] {
		check(t, write.token != partner.token, "N2 emitted a room write before the sender's successful trust upload")
	}
	value(t, "retry N2 operation using its original ID", partner.chat.RetryChatOperation(ctx, partner.session, id))
	eventID := waitForSend(t, partner, id)
	event := cryptoEvent{Room: room, Event: fetchEvent(t, owner, room, eventID), Body: body}
	firstKey, firstMessage := -1, -1
	for index, write := range owner.test.tap.after(firstAllowedWrite) {
		if write.token != partner.token {
			continue
		}
		if firstMessage < 0 && write.event == eventID {
			firstMessage = index
			check(t, write.generation == generation, "N2 first message request used the wrong generation")
		}
		if firstKey < 0 && sentTo([]matrixWrite{write}, room, guest.mxid, guest.id) {
			firstKey = index
			check(t, write.generation == generation, "N2 first key share used the wrong generation")
		}
	}
	check(t, firstKey >= 0 && firstMessage > firstKey, "N2 did not observe an actual trusted-device key share before the message")
	for _, actor := range []*device{owner, guest} {
		expectTimeline(t, actor, room, []cryptoEvent{event}, map[string]bool{eventID: true})
	}
	assertOperationEvent(t, partner, room, id, eventID)
	check(t, generation != "" && event.generation() == generation && admission(t, owner, room)["generation"] == generation,
		"N2 used a different admission generation")
	after := roomMessageIDs(t, owner, room)
	delete(after, eventID)
	check(t, len(after) == len(before), "N2 added another event besides the original operation")
	for id := range after {
		check(t, before[id], "N2 altered the server event set besides the original operation")
	}
	check(t, !sentTo(owner.test.tap.after(0), room, guest.mxid, unverified.id), "unverified device received an addressed key batch")
	owner.test.tap.awaitEvent(t, unverified, room, eventID)
	unverified.inspect(t, []cryptoEvent{event}, nil, nil, nil)
	t.Logf("N2 original operation emitted one event generation=%s after accepted signature and bilateral SDK trust readback", generation)
	return event
}

func assertSingleEvent(t *testing.T, reader *device, room, id string) {
	t.Helper()
	timeline := matrixTimeline(t, reader, room)
	count := 0
	for _, event := range timeline {
		if event["event_id"] == id {
			count++
		}
	}
	check(t, count == 1, "real Synapse timeline does not contain exactly one event for the operation")
}

func assertKeyRecovery(t *testing.T, owner, guest, unverified *device, room string, events []cryptoEvent, event141, event142, event143 cryptoEvent) {
	t.Helper()
	ctx, tap := guest.test.ctx, guest.test.tap
	tap.awaitEvent(t, unverified, room, event141.id())
	restore := func(dev *device, event cryptoEvent) object {
		t.Helper()
		return dev.call(t, "room.restore_local", object{"room_id": room, "event_id": event.id()})
	}
	before := restore(unverified, event141)
	check(t, before["ciphertext_status"] == "present_undecryptable" && before["key_recovery"] == "backup_unavailable",
		"unverified device did not distinguish a real undecryptable event from the absent backup")
	for _, event := range []cryptoEvent{events[138], event141, event142} {
		id := randomHex(16)
		content := object{
			"action": "request", "request_id": id, "requesting_device_id": unverified.id,
			"body": object{"algorithm": "m.megolm.v1.aes-sha2", "room_id": room, "session_id": event.session()},
		}
		path := matrixPath("sendToDevice", "m.room_key_request", id)
		checkpoint := tap.checkpoint()
		matrixRequest(t, ctx, tap.origin, "PUT", path, unverified.token,
			object{"messages": object{guest.mxid: object{guest.id: content}}}, 200)
		tap.awaitKeyRequest(t, guest, id)
		matrixRequest(t, ctx, guest.test.live.matrix, "PUT", matrixPath("sendToDevice", "m.room_key_request", randomHex(16)),
			unverified.token, object{"messages": object{text(event.Event["sender"]): object{"*": content}}}, 403)
		for _, write := range tap.after(checkpoint) {
			if write.token != guest.token {
				continue
			}
			var batch object
			if json.Unmarshal(write.body, &batch) == nil {
				targets := fields(fields(batch["messages"])[guest.mxid])
				check(t, targets[unverified.id] == nil && targets["*"] == nil, "same-account key request forwarded an Olm packet to an unverified device")
			}
		}
	}
	unverified.inspect(t, events, nil, nil, nil)
	setup := object{}
	require(t, "enable verified member's backup", guest.process.Call(ctx, "recovery.setup", nil, &setup))
	reveal := object{}
	check(t, text(setup["revealToken"]) != "", "backup setup did not return a one-time reveal ticket")
	require(t, "resolve the isolated backup recovery key", guest.process.Call(ctx, "recovery.claim_one_time_key",
		object{"revealToken": setup["revealToken"]}, &reveal))
	recoveryKey := text(reveal["recoveryKey"])
	check(t, recoveryKey != "", "backup recovery key was unavailable")
	guest.test.remember([]byte(recoveryKey))
	version := matrixRequest(t, ctx, guest.test.live.matrix, "GET", matrixPath("room_keys", "version"), guest.token, nil, 200)
	check(t, text(version["version"]) != "", "configured backup was not visible in Synapse")
	for _, event := range []cryptoEvent{event141, event143} {
		path := matrixPath("room_keys", "keys", room, event.session()) + "?version=" + url.QueryEscape(text(version["version"]))
		eventually(t, ctx, "backup upload did not include an authorized session", 50*time.Second, func() bool {
			result := matrixRequest(t, ctx, guest.test.live.matrix, "GET", path, guest.token, nil, 200, 404)
			return fields(result["session_data"])["ciphertext"] != nil
		})
	}
	missing := restore(unverified, event141)
	check(t, missing["ciphertext_status"] == "present_undecryptable" && missing["key_recovery"] == "missing_recovery_key",
		"unverified device did not distinguish an existing backup from a missing recovery key")
	backupVersion := text(version["version"])
	backupReadable := map[string]bool{event141.id(): true, event143.id(): true}
	numbered := append(slices.Clone(events[:140]), event141, event142, event143)
	devices := map[string]bool{guest.id: true, unverified.id: true}
	for _, route := range []struct{ profile, want string }{{"cache-a", "local_present"}, {"cache-b", "restored_from_backup"}} {
		recovery := guest.test.newDevice(t, route.profile, guest)
		check(t, recovery.mxid == guest.mxid && !devices[recovery.id], "recovery reused an existing device")
		devices[recovery.id] = true
		tap.awaitEvent(t, recovery, room, event143.id())
		recovery.inspect(t, events, nil, nil, nil)
		scoped := route.want == "restored_from_backup"
		if scoped {
			tap.holdBackupList(recovery, true)
			defer tap.holdBackupList(recovery, false)
		}
		bulkBefore := tap.successfulBackupReads(recovery, backupVersion, "", "")
		require(t, "recover the same account on a fresh device", recovery.process.Call(ctx, "recovery.recover_with_key",
			object{"recoveryKey": recoveryKey}, nil))
		if scoped {
			check(t, tap.holdBackupList(recovery, true) > 0, "fresh recovery device did not attempt the bulk backup read")
		} else {
			check(t, tap.successfulBackupReads(recovery, backupVersion, "", "") > bulkBefore, "bulk recovery did not receive HTTP 200")
		}
		verify(t, recovery, owner)
		for _, event := range []cryptoEvent{event141, event143} {
			before := tap.successfulBackupReads(recovery, backupVersion, room, event.session())
			state := restore(recovery, event)
			check(t, state["key_recovery"] == route.want && state["ciphertext_status"] == "present_decrypted",
				"same-account recovery did not restore an authorized ciphertext through the selected route")
			if scoped {
				check(t, tap.successfulBackupReads(recovery, backupVersion, room, event.session()) > before,
					"selected room and session download did not return HTTP 200")
			}
		}
		for _, event := range []cryptoEvent{events[0], events[139], event142} {
			state := restore(recovery, event)
			check(t, state["key_recovery"] == nil && state["ciphertext_status"] == "absent_or_redacted",
				"same-account recovery widened a historical JOIN interval")
		}
		recovery.inspect(t, numbered, backupReadable, nil, nil)
		if scoped {
			check(t, tap.successfulBackupReads(recovery, backupVersion, "", "") == bulkBefore, "bulk read bypassed the scoped recovery fault")
		}
		recovery.stop(t, false)
		t.Logf("backup role=%s HTTP=200 141,143=%s decrypted=true excluded_count=141 excluded_range=1-140,142 missing_key=true", route.profile, route.want)
	}
	t.Log("key requests reached the account's other device; backup states checked for unavailable, missing recovery key, restored and absent")
}

func assertClearRestore(t *testing.T, owner, guest *device, room string, events []cryptoEvent, readable map[string]bool, event141, event142, event143 cryptoEvent) {
	t.Helper()
	ctx := guest.test.ctx
	value(t, "clear local timeline", guest.chat.ClearRoomHistory(ctx, guest.session, room))
	expectTimeline(t, guest, room, events, nil)
	guest.stop(t, false)
	guest.start(t, "auth.restore_session")
	expectTimeline(t, guest, room, events, nil)
	fresh := sentText(t, owner, owner, room, marker(owner.test))
	guest.test.tap.awaitEvent(t, guest, room, fresh.id())
	expectTimeline(t, guest, room, []cryptoEvent{fresh}, map[string]bool{fresh.id(): true})
	expectTimeline(t, guest, room, events, nil)
	for _, event := range []cryptoEvent{event142, event141, event143} {
		data := guest.call(t, "room.restore_local", object{"room_id": room, "event_id": event.id()})
		if event.id() == event142.id() {
			check(t, data["ciphertext_status"] == "absent_or_redacted" && data["key_recovery"] == nil,
				"restore widened history into the absent interval")
			expectTimeline(t, guest, room, events, nil)
		} else {
			check(t, data["ciphertext_status"] == "present_decrypted" && data["key_recovery"] == "local_present",
				"restore did not separately prove local key and decryptable ciphertext")
		}
	}
	result := value(t, "actively restore the Go timeline",
		guest.chat.RestoreRoomHistory(ctx, guest.session, room, core.S3PageRequest{}))
	check(t, result.KeyRecovery != nil && *result.KeyRecovery == "local_present" && result.CiphertextStatus == "present_decrypted",
		"Go restore did not project independent key and ciphertext status")
	expectTimeline(t, guest, room, events, readable)
	guest.inspect(t, events, readable, nil, nil)
	for _, event := range []cryptoEvent{events[0], events[139], event142} {
		data := guest.call(t, "room.restore_local", object{"room_id": room, "event_id": event.id()})
		check(t, data["ciphertext_status"] == "absent_or_redacted" && data["key_recovery"] == nil,
			"reopened recovered SQLCipher widened an excluded interval")
	}
}
