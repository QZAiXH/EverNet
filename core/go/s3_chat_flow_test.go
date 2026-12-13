package core

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestS3DirectConfirmationUsesCurrentInviteJoinAndRoots(t *testing.T) {
	const room, peer = "!dm:matrix", "@inviter:matrix"
	const firstInvite, nextInvite = "$invite-1", "$invite-2"
	const firstJoin, nextJoin = "$join-1", "$join-2"
	identity := makeTestBusinessRPC("DEV-S3", 3).identity()
	var mu sync.Mutex
	var revision uint64
	invite, join := firstInvite, ""
	inviteRoot, liveRoot := "root-1", "root-1"
	var remoteInvite, remoteJoin, remoteRoot, proofInvite, proofJoin, proofRoot string
	temporaryFailure := true
	outcomes := make(chan string, 16)
	initialScan := make(chan struct{})
	var scanned sync.Once
	client, identity := newS3SessionTestClientWithRoomScan(t, func(writer http.ResponseWriter, request *http.Request) {
		noS3Departures(t, writer, request)
	}, func(_ context.Context, method string, params, output any) error {
		mu.Lock()
		defer mu.Unlock()
		revision++
		query := params.(map[string]any)
		if query["session_generation"] != uint64(1) {
			t.Error("confirmation escaped its helper session", query)
		}
		currentProof := func() bool {
			return join != "" && proofInvite == invite && proofJoin == join && proofRoot == liveRoot && inviteRoot == liveRoot
		}
		switch method {
		case "rooms.list":
			if join == "" && query["limit"] == s3DirectConfirmationPageSize {
				scanned.Do(func() { close(initialScan) })
			}
			membership, sendState := "invited", "syncing_members"
			var pending []map[string]any
			if join != "" {
				membership, sendState = "joined", "pending_verification"
				reason := "unverified"
				if liveRoot != inviteRoot {
					reason = "key_changed"
				}
				pending = []map[string]any{{"mxid": peer, "reason": reason}}
				if currentProof() {
					sendState, pending = "rotating_keys", nil
				}
			}
			return s3SessionTestReply(output, revision, map[string]any{"items": []any{map[string]any{
				"room_id": room, "kind": "dm", "peer_mxid": peer, "membership": membership,
				"join_event_id": join, "invite_event_id": invite, "send_generation": "2",
				"send": map[string]any{"state": sendState, "send_generation": "2", "pending_members": pending},
			}}, "next_cursor": nil})
		case "room.members":
			return s3SessionTestReply(output, revision, map[string]any{"items": []any{
				map[string]any{"mxid": identity.MXID, "membership": "joined", "join_event_id": join, "invite_event_id": invite},
				map[string]any{"mxid": peer, "membership": "joined", "join_event_id": "$peer-join"},
			}, "next_cursor": nil, "send_generation": "2"})
		case "room.accept":
			if query["room_id"] != room || query["invite_event_id"] != invite || join != "" || liveRoot != inviteRoot {
				t.Error("accepted against a different invitation", query)
				return ErrHelperProtocol
			}
			join = firstJoin
			if invite == nextInvite {
				join = nextJoin
			}
			return s3SessionTestReply(output, revision, map[string]any{"room_id": room, "join_event_id": join})
		case "room.confirm_members":
			if len(query) != 2 || query["room_id"] != room || join == "" {
				t.Error("confirmation supplied stale evidence or ran before JOIN", query)
				return ErrHelperProtocol
			}
			if temporaryFailure {
				temporaryFailure = false
				outcomes <- "transient"
				return &HelperRPCError{Code: -32001}
			}
			if liveRoot != inviteRoot {
				outcomes <- "changed-root"
				return &HelperRPCError{Code: -32017}
			}
			pending := []string{peer}
			if remoteInvite == invite && remoteJoin == join && remoteRoot == liveRoot {
				proofInvite, proofJoin, proofRoot = invite, join, liveRoot
				pending = []string{}
			}
			if currentProof() {
				outcomes <- "verified"
			} else {
				outcomes <- "pending"
			}
			return s3SessionTestReply(output, revision, map[string]any{"room_id": room, "pending_users": pending})
		default:
			t.Error("unexpected helper call", method)
			return ErrHelperProtocol
		}
	})
	var core S3Core
	generation := startS3TestSession(t, &core, client, identity)
	waitS3Test(t, initialScan)
	waitOutcome := func(want string) {
		t.Helper()
		select {
		case got := <-outcomes:
			if got != want {
				t.Fatalf("confirmation got %q, want %q", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("expected confirmation outcome %q", want)
		}
	}
	trust := func(want string) S3DirectTrust {
		t.Helper()
		list := core.ListRooms(t.Context(), generation, S3PageRequest{})
		if !list.OK || len(list.Value.Items) != 1 || list.Value.Items[0].Trust == nil || list.Value.Items[0].Trust.State != want {
			t.Fatalf("expected trust %q: %+v", want, list)
		}
		return *list.Value.Items[0].Trust
	}
	joined := core.AcceptRoomInvite(t.Context(), generation, room, firstInvite)
	if !joined.OK || joined.Value.JoinEventID != firstJoin || joined.Value.Trust.State != "pending_join_confirmation" {
		t.Fatal(joined)
	}
	waitOutcome("transient")
	core.ObserveHelperNotification(generation, HelperNotification{
		Method: "event.session_changed", Params: []byte(`{"sessionGeneration":1}`),
	})
	waitOutcome("pending")
	trust("pending_join_confirmation")
	mu.Lock()
	remoteInvite, remoteJoin, remoteRoot = firstInvite, firstJoin, liveRoot
	mu.Unlock()
	core.Refresh(generation)
	waitOutcome("verified")
	if state := trust("verified"); state.InviteEventID != firstInvite || state.JoinEventID != firstJoin {
		t.Fatal(state)
	}

	mu.Lock()
	liveRoot = "root-2"
	mu.Unlock()
	core.EndSession(generation)
	generation = startS3TestSession(t, &core, client, identity)
	waitOutcome("changed-root")
	if state := trust("invalidated"); state.Reason != "key_changed" {
		t.Fatal(state)
	}
	mu.Lock()
	invite, join, inviteRoot = nextInvite, "", liveRoot
	remoteInvite, remoteJoin, remoteRoot = firstInvite, nextJoin, liveRoot
	mu.Unlock()
	if result := core.AcceptRoomInvite(t.Context(), generation, room, firstInvite); result.OK {
		t.Fatal("accepted old invitation", result)
	}
	if result := core.AcceptRoomInvite(t.Context(), generation, room, nextInvite); !result.OK || result.Value.JoinEventID != nextJoin {
		t.Fatal(result)
	}
	waitOutcome("pending")
	trust("pending_join_confirmation")
	mu.Lock()
	remoteInvite, remoteJoin = nextInvite, firstJoin
	mu.Unlock()
	core.Refresh(generation)
	waitOutcome("pending")
	trust("pending_join_confirmation")
	mu.Lock()
	remoteJoin = nextJoin
	mu.Unlock()
	core.Refresh(generation)
	waitOutcome("verified")
	if state := trust("verified"); state.InviteEventID != nextInvite || state.JoinEventID != nextJoin {
		t.Fatal(state)
	}
}

func TestS3GroupMemberChangeRequiresReconciliationBeforeOriginalRetry(t *testing.T) {
	for _, kind := range []string{"temporary_group", "space_room"} {
		for _, method := range []string{"room.leave", "room.kick"} {
			t.Run(kind+"/"+method, func(t *testing.T) { testS3GroupMemberChange(t, kind, method) })
		}
	}
}

func testS3GroupMemberChange(t *testing.T, kind, changeMethod string) {
	const room, operationID = "!group:matrix", "original-op"
	const departing, carol, dylan = "@departing:matrix", "@carol:matrix", "@dylan:matrix"
	const selectedJoin = "$departing-join"
	spaceRoom := kind == "space_room"
	text := "original message"
	action := S3ChatAction{Kind: "text", Text: &text}
	var mu sync.Mutex
	var revision uint64
	var events []string
	var queued, oldRejected, receiptAvailable, reconciled, synced, frozen bool
	var sent int
	sendGeneration := "1"
	verified := map[string]bool{}
	oldPrepared, deliverOld, workerDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	sender := makeTestBusinessRPC("DEV-S3", 3).identity()

	pendingMembers := func() []string {
		var pending []string
		if synced {
			for _, mxid := range []string{carol, dylan} {
				if !verified[mxid] {
					pending = append(pending, mxid)
				}
			}
		}
		return pending
	}
	dispatch := func(caller, method string, params, output any) error {
		mu.Lock()
		defer mu.Unlock()
		revision++
		query := params.(map[string]any)
		reply := func(value map[string]any) error { return s3SessionTestReply(output, revision, value) }
		switch method {
		case "rooms.list":
			state := "rotating_keys"
			if sendGeneration != "1" && !synced {
				state = "syncing_members"
			}
			sendState := map[string]any{"state": state, "send_generation": sendGeneration}
			switch {
			case frozen:
				sendState["state"], sendState["departure_ids"] = "frozen", []string{"space-departure"}
			case len(pendingMembers()) > 0:
				members := []S3PendingMember{}
				for _, mxid := range pendingMembers() {
					members = append(members, S3PendingMember{MXID: mxid, Reason: "unverified"})
				}
				sendState["state"], sendState["pending_members"] = "pending_verification", members
			case sent > 0:
				sendState["state"] = "ready"
			}
			item := map[string]any{"room_id": room, "kind": kind, "membership": "joined", "join_event_id": "$sender-join",
				"frozen": frozen, "permissions": map[string]bool{}, "send": sendState, "send_generation": sendGeneration}
			if spaceRoom {
				item["space_id"], item["binding_id"] = "space", "binding"
			}
			return reply(map[string]any{"items": []any{item}, "next_cursor": nil})
		case "room.leave", "room.kick":
			if method != changeMethod || query["room_id"] != room || query["join_event_id"] != selectedJoin ||
				query["invite_event_id"] != nil || query["departure_id"] != nil ||
				(method == "room.leave" && (caller != departing || query["mxid"] != nil)) ||
				(method == "room.kick" && (caller != sender.MXID || query["mxid"] != departing)) {
				t.Error("wrong ordinary membership write", caller, method, query)
				return ErrHelperProtocol
			}
			events = append(events, method+":"+departing)
			sendGeneration = "2"
			frozen = spaceRoom
			return reply(map[string]any{"room_id": room})
		case "room.members":
			if caller != sender.MXID || query["room_id"] != room || frozen || !reconciled {
				t.Error("synced members before reconciliation or while frozen", caller, query)
				return ErrHelperProtocol
			}
			synced = true
			events = append(events, "sync-current-members")
			return reply(map[string]any{"items": []S3RoomMember{
				{MXID: sender.MXID, Membership: "joined", JoinEventID: "$sender-join"},
				{MXID: carol, Membership: "joined", JoinEventID: "$carol-join"},
				{MXID: dylan, Membership: "joined", JoinEventID: "$dylan-join"},
			}, "next_cursor": nil, "send_generation": sendGeneration})
		case "contact.verify":
			contact, ok := query["contact"].(S3ContactCard)
			if !ok || caller != sender.MXID || (contact.MXID != carol && contact.MXID != dylan) || !synced {
				t.Error("verified the wrong member or before synchronization", caller, query)
				return ErrHelperProtocol
			}
			verified[contact.MXID] = true
			events = append(events, "verify:"+contact.MXID)
			return reply(map[string]any{"verified": true, "mxid": contact.MXID, "master_key_fingerprint": contact.MasterKeyFingerprint})
		case "message.enqueue", "message.retry", "message.status":
			if caller != sender.MXID || query["operation_id"] != operationID {
				t.Error("changed operation identity", caller, query)
				return ErrHelperProtocol
			}
			if method == "message.enqueue" {
				if queued || query["room_id"] != room || query["action"].(S3ChatAction).Kind != "text" ||
					*query["action"].(S3ChatAction).Text != text {
					t.Error("wrong enqueue or created a replacement operation", query)
					return ErrHelperProtocol
				}
				queued = true
				events = append(events, "prepare:1")
				go func() {
					defer close(workerDone)
					close(oldPrepared)
					select {
					case <-deliverOld:
					case <-t.Context().Done():
						return
					}
					mu.Lock()
					defer mu.Unlock()
					if sendGeneration == "1" && !frozen {
						sent++
					} else {
						oldRejected = true
						events = append(events, "reject-old:1")
					}
				}()
			}
			value := map[string]any{"operation_id": operationID, "txn_id": operationID, "room_id": room, "action": action, "state": "sending"}
			if sent > 0 {
				value["state"], value["event_id"] = "sent", "$only-event"
			} else if oldRejected {
				switch {
				case !receiptAvailable:
					value["state"] = "reconciling"
					if method == "message.retry" {
						events = append(events, "reconcile-unavailable:1")
					}
				case method == "message.retry":
					if !reconciled {
						reconciled = true
						events = append(events, "reconcile-not-received:1")
					}
					if frozen || !synced {
						value["last_error"] = "admission_required"
					} else if pending := pendingMembers(); len(pending) != 0 {
						value["last_error"], value["pending_members"] = "verification_required", pending
					} else {
						events = append(events, "rotate:"+sendGeneration, "send:"+sendGeneration+":"+operationID)
						sent++
						value["state"], value["event_id"] = "sent", "$only-event"
					}
				}
			}
			return reply(value)
		default:
			t.Error("unexpected helper call", method)
			return ErrHelperProtocol
		}
	}
	handler := func(writer http.ResponseWriter, request *http.Request) { noS3Departures(t, writer, request) }
	client, sender := newS3SessionTestClient(t, handler, func(_ context.Context, method string, params, output any) error {
		return dispatch(sender.MXID, method, params, output)
	})
	var core, actor S3Core
	generation := startS3TestSession(t, &core, client, sender)
	readSend := func(want string) S3RoomSendState {
		t.Helper()
		list := core.ListRooms(t.Context(), generation, S3PageRequest{})
		if !list.OK || len(list.Value.Items) != 1 || list.Value.Items[0].Send == nil || list.Value.Items[0].Send.State != want {
			t.Fatalf("expected send state %s: %+v", want, list)
		}
		return *list.Value.Items[0].Send
	}
	readSend("rotating_keys")
	core.EndSession(generation)
	generation = startS3TestSession(t, &core, client, sender)
	readSend("rotating_keys")
	if first := core.SendChatOperation(t.Context(), generation, room, operationID, action); !first.OK || first.Value.State != "sending" {
		t.Fatal("first operation could not start rotation", first)
	}
	waitS3Test(t, oldPrepared)
	if changeMethod == "room.kick" {
		if removed := core.RemoveRoomMember(t.Context(), generation, room, departing, selectedJoin); !removed.OK {
			t.Fatal(removed)
		}
	} else {
		business := makeTestBusinessRPC("DEV-LEAVING", 4)
		who := business.identity()
		who.MXID = departing
		actorClient := newTestS2Client(t, s3TestRPC(func(ctx context.Context, method string, params, output any) error {
			switch method {
			case businessGetPublicKey:
				return s3TestReply(output, who)
			case businessSign:
				return business.Call(ctx, method, params, output)
			case "rooms.list":
				return &HelperRPCError{Code: -32001}
			}
			return dispatch(who.MXID, method, params, output)
		}), handler)
		registerS3TestDevice(actorClient, who)
		actorGeneration := startS3TestSession(t, &actor, actorClient, who)
		if left := actor.LeaveRoom(t.Context(), actorGeneration, room, selectedJoin); !left.OK {
			t.Fatal(left)
		}
	}
	close(deliverOld)
	waitS3Test(t, workerDone)
	core.EndSession(generation)
	generation = startS3TestSession(t, &core, client, sender)
	if spaceRoom {
		if state := readSend("frozen"); state.DepartureIDs == nil || !slices.Equal(*state.DepartureIDs, []string{"space-departure"}) {
			t.Fatal(state)
		}
	} else {
		readSend("syncing_members")
	}
	if retry := core.RetryChatOperation(t.Context(), generation, operationID); !retry.OK || retry.Value.State != "reconciling" {
		t.Fatal(retry)
	}
	mu.Lock()
	receiptAvailable = true
	mu.Unlock()
	if retry := core.RetryChatOperation(t.Context(), generation, operationID); !retry.OK || retry.Value.State != "failed" ||
		retry.Value.Reason != "REASON_FORBIDDEN" || retry.Value.EventID != "" {
		t.Fatal(retry)
	}
	currentGeneration := "2"
	if spaceRoom {
		currentGeneration = "3"
		mu.Lock()
		frozen, sendGeneration = false, currentGeneration
		mu.Unlock()
	}
	readSend("syncing_members")
	members := core.ListRoomMembers(t.Context(), generation, room, S3PageRequest{})
	if !members.OK || len(members.Value.Items) != 3 || members.Value.Items[1].MXID != carol || members.Value.Items[2].MXID != dylan {
		t.Fatal(members)
	}
	state := readSend("pending_verification")
	if state.SendGeneration != currentGeneration || len(state.PendingMembers) != 2 || state.PendingMembers[0].MXID != carol ||
		state.PendingMembers[1].MXID != dylan {
		t.Fatal(state)
	}
	if retry := core.RetryChatOperation(t.Context(), generation, operationID); !retry.OK || retry.Value.State != "failed" ||
		!slices.Equal(retry.Value.PendingMembers, []string{carol, dylan}) {
		t.Fatal(retry)
	}
	if result := core.VerifyContact(t.Context(), generation, S3ContactCard{MXID: carol, MasterKeyFingerprint: "carol-root"}); !result.OK {
		t.Fatal(result)
	}
	state = readSend("pending_verification")
	if len(state.PendingMembers) != 1 || state.PendingMembers[0].MXID != dylan {
		t.Fatal(state)
	}
	if retry := core.RetryChatOperation(t.Context(), generation, operationID); !retry.OK || retry.Value.State != "failed" ||
		!slices.Equal(retry.Value.PendingMembers, []string{dylan}) {
		t.Fatal(retry)
	}
	if result := core.VerifyContact(t.Context(), generation, S3ContactCard{MXID: dylan, MasterKeyFingerprint: "dylan-root"}); !result.OK {
		t.Fatal(result)
	}
	readSend("rotating_keys")
	for _, result := range []S3Result[S3Operation]{
		core.RetryChatOperation(t.Context(), generation, operationID),
		core.ChatOperationStatus(t.Context(), generation, operationID),
		core.RetryChatOperation(t.Context(), generation, operationID),
	} {
		if !result.OK || result.Value.OperationID != operationID || result.Value.State != "sent" || result.Value.EventID != "$only-event" {
			t.Fatal(result)
		}
	}
	readSend("ready")
	mu.Lock()
	defer mu.Unlock()
	want := []string{"prepare:1", changeMethod + ":" + departing, "reject-old:1", "reconcile-unavailable:1",
		"reconcile-not-received:1", "sync-current-members", "verify:" + carol, "verify:" + dylan,
		"rotate:" + currentGeneration, "send:" + currentGeneration + ":" + operationID}
	if sent != 1 || !slices.Equal(events, want) {
		t.Fatal("wrong order or accepted more than one send", sent, events)
	}
}
