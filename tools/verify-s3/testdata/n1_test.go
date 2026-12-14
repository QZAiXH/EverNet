package data_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/jackc/pgx/v5"

	gateway "github.com/QZAiXH/EverNet-server/deploy/matrix-entry"
)

func TestS3ConcurrentOrdinaryMembership(t *testing.T) {
	binary := os.Getenv("EVERNET_TEST_S3_HELPER")
	if binary == "" {
		t.Fatal("concurrent membership verification requires the isolated Helper")
	}
	for _, associated := range []bool{false, true} {
		kind := "temporary"
		if associated {
			kind = "associated"
		}
		t.Run(kind, func(t *testing.T) {
			for _, mode := range []string{"concurrent", "self_leave", "kick"} {
				t.Run(mode, func(t *testing.T) { testN1Membership(t, binary, associated, mode) })
			}
		})
	}
}

func testN1Membership(t *testing.T, binary string, associated bool, mode string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
	t.Cleanup(cancel)
	upstream := startTestSynapse(ctx, t)
	admin, _, controlURL, key := helperSpaceControl(ctx, t, upstream)
	transport := &n1Transport{reached: make(chan struct{}), release: make(chan struct{}), authenticated: make(chan string, 2)}
	release := sync.OnceFunc(func() { close(transport.release) })
	defer release()
	handler := gateway.New(upstream, controlURL, t.TempDir(), []byte(key), &http.Client{Transport: transport})
	var accounts sync.Map
	listener := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost {
			switch {
			case strings.HasSuffix(request.URL.Path, "/leave"):
				request = request.WithContext(context.WithValue(request.Context(), n1MembershipContext{}, "leave"))
			case strings.HasSuffix(request.URL.Path, "/kick"):
				request = request.WithContext(context.WithValue(request.Context(), n1MembershipContext{}, "kick"))
			case strings.HasSuffix(request.URL.Path, "/register"):
				reply := httptest.NewRecorder()
				handler.ServeHTTP(reply, request)
				if reply.Code == http.StatusOK {
					var account matrixFixture
					if json.Unmarshal(reply.Body.Bytes(), &account) == nil && account.UserID != "" && account.AccessToken != "" {
						accounts.Store(account.UserID, &account)
					}
				}
				for name, values := range reply.Header() {
					writer.Header()[name] = values
				}
				writer.WriteHeader(reply.Code)
				_, _ = writer.Write(reply.Body.Bytes())
				return
			}
		}
		handler.ServeHTTP(writer, request)
	}))
	t.Cleanup(listener.Close)
	matrix := matrixEntryFixture{t: t, ctx: ctx, server: listener}
	owner := startS3Helper(ctx, t, binary, "a", listener.URL)
	guest := startS3Helper(ctx, t, binary, "b", listener.URL)
	reader := startS3Helper(ctx, t, binary, "c", listener.URL)
	participants := []*s3Helper{owner, guest, reader}
	cards := make([]helperFields, len(participants))
	for index, helper := range participants {
		cards[index] = helper.call(t, "contact.card", helperFields{})
	}
	for index, helper := range participants {
		for peerIndex, card := range cards {
			if index == peerIndex {
				continue
			}
			result := helper.call(t, "contact.verify", helperFields{"contact": helperFields{
				"mxid": card["mxid"], "master_key_fingerprint": card["fingerprint"],
			}})
			if result["verified"] != true {
				t.Fatal("Helper did not verify its independent peer")
			}
		}
	}
	ownerAccount, ownerFound := accounts.Load(cards[0]["mxid"])
	guestAccount, guestFound := accounts.Load(cards[1]["mxid"])
	readerAccount, readerFound := accounts.Load(cards[2]["mxid"])
	if !ownerFound || !guestFound || !readerFound {
		t.Fatal("isolated Helper registration did not return three Matrix sessions")
	}
	creator, member := ownerAccount.(*matrixFixture), guestAccount.(*matrixFixture)
	binding := ""
	if !associated {
		admin = nil
	}
	room := createHelperRoom(ctx, t, admin, owner, creator.UserID, member.UserID)
	if associated {
		binding = "binding"
		if _, err := admin.Exec(ctx, `INSERT INTO space_members(space_id,mxid,membership_id)
					VALUES ('space',$1,'reader')`, cards[2]["mxid"]); err != nil {
			t.Fatal("could not provision the independent remaining space member")
		}
	}
	var join string
	for index := 1; index < len(participants); index++ {
		invite := owner.call(t, "room.invite", helperFields{"room_id": room, "mxid": cards[index]["mxid"]})
		accepted := participants[index].call(t, "room.accept", helperFields{
			"room_id": room, "invite_event_id": invite["invite_event_id"],
		})
		if index == 1 {
			join = stringField(t, accepted, "join_event_id")
		}
	}
	n1Enqueue(t, reader, room, "n1-offline-seed")
	offlineSeedID := n1Sent(t, ctx, reader, "n1-offline-seed")
	n1Read(t, ctx, guest, room, offlineSeedID, "n1-offline-seed")
	reader.closeFixture()
	n1Enqueue(t, owner, room, "n1-seed")
	seedID := n1Sent(t, ctx, owner, "n1-seed")
	seedCipher := transport.body("n1-seed", "")
	if seedCipher == nil || seedCipher["ciphertext"] == "" {
		t.Fatal("the real Helper did not send the preceding Megolm ciphertext")
	}
	n1Read(t, ctx, guest, room, seedID, "n1-seed")

	before := matrix.expect(200, http.MethodGet, s3AdmissionPath(room), "", creator, nil)
	generation := stringField(t, before, "generation")
	hold := "n1-inflight"
	if mode != "concurrent" {
		hold = "keys"
	}
	transport.arm(creator.AccessToken, hold, member.UserID)
	n1Enqueue(t, owner, room, "n1-inflight")
	select {
	case <-transport.reached:
	case <-ctx.Done():
		t.Fatal("the actual Helper operation did not reach the selected Synapse write boundary")
	}
	oldKeys := transport.body("keys", member.UserID)
	if oldKeys == nil {
		t.Fatal("rotation did not produce an actual Olm batch addressed to the old member")
	}
	leave := matrix.request(http.MethodPost, s3RoomPath(room, "leave"), generation, member, s3Anchor(join, binding))
	kickBody := s3Anchor(join, binding)
	kickBody["user_id"] = member.UserID
	kick := matrix.request(http.MethodPost, s3RoomPath(room, "kick"), generation, creator, kickBody)
	changed := make(chan s3Reply, 2)
	requests := []*http.Request{leave, kick}
	switch mode {
	case "self_leave":
		requests = []*http.Request{leave}
	case "kick":
		requests = []*http.Request{kick}
	}
	for _, request := range requests {
		go func() { changed <- doMatrixEntry(listener.Client(), request) }()
	}
	enteredActions := make(map[string]bool)
	for range requests {
		select {
		case action := <-transport.authenticated:
			enteredActions[action] = true
		case <-ctx.Done():
			t.Fatal("both ordinary membership requests must reach Matrix entry")
		}
	}
	if mode == "concurrent" && (!enteredActions["leave"] || !enteredActions["kick"]) ||
		mode == "self_leave" && !enteredActions["leave"] || mode == "kick" && !enteredActions["kick"] {
		t.Fatal("did not observe the selected ordinary member operations")
	}
	deadline := time.Now().Add(5 * time.Second)
	for gateway.S3WaitingWriters(handler, room) != len(requests) {
		if ctx.Err() != nil || time.Now().After(deadline) {
			t.Fatal("selected ordinary membership writers never queued behind the real send")
		}
		time.Sleep(10 * time.Millisecond)
	}
	matrix.expect(http.StatusServiceUnavailable, http.MethodGet, s3AdmissionPath(room), "", creator, nil)
	pausedEvent := transport.body("n1-inflight", "")
	if pausedEvent == nil {
		pausedEvent = make(helperFields, len(seedCipher))
		for key, value := range seedCipher {
			pausedEvent[key] = value
		}
		pausedEvent["org.evernet.send_generation"] = generation
	}
	for _, attempt := range []struct {
		route string
		body  any
	}{
		{s3RoomPath(room, "send/m.room.encrypted/n1-paused-message"), pausedEvent},
		{s3KeyPath(room, "n1-paused-keys"), oldKeys},
	} {
		if reply := matrix.expect(http.StatusServiceUnavailable, http.MethodPut, attempt.route, generation, creator, attempt.body); reply["errcode"] != "M_UNAVAILABLE" {
			t.Fatal("closed write admission returned an unexpected Matrix error")
		}
	}
	if transport.reachedTxn("n1-paused-message") || transport.reachedTxn("n1-paused-keys") {
		t.Fatal("new message or key reached Synapse while the ordinary membership operation was waiting")
	}
	if gateway.S3WaitingWriters(handler, room) != len(requests) || transport.changesAfterDrain(t) != 0 {
		t.Fatal("membership escaped the waiting queue before the upstream write drained")
	}
	select {
	case <-changed:
		t.Fatal("ordinary membership change completed before the authorized send drained")
	default:
	}
	release()
	accepted, stale := 0, 0
	for range requests {
		select {
		case response := <-changed:
			if response.err == nil && response.status == http.StatusOK {
				accepted++
			}
			if response.err == nil && response.status == http.StatusForbidden {
				stale++
			}
		case <-ctx.Done():
			t.Fatal("leave or kick did not resolve after send drain")
		}
	}
	if accepted != 1 || stale != len(requests)-1 {
		t.Fatal("concurrent leave and kick did not commit exactly one selected JOIN change")
	}
	if transport.changesAfterDrain(t) != 1 {
		t.Fatal("the released write was not followed by exactly one upstream membership mutation")
	}
	after := matrix.expect(200, http.MethodGet, s3AdmissionPath(room), "", creator, nil)
	fresh := stringField(t, after, "generation")
	if fresh == generation || after["joined"].(map[string]any)[member.UserID] != nil {
		t.Fatal("ordinary membership change failed to advance generation or remove the member")
	}
	if associated {
		var stillAuthorized bool
		err := admin.QueryRow(ctx, `SELECT EXISTS (
					SELECT 1 FROM space_members WHERE space_id='space' AND mxid=$1
				)`, member.UserID).Scan(&stillAuthorized)
		if err != nil || !stillAuthorized {
			t.Fatal("ordinary Matrix membership change removed the independent space authorization")
		}
	}
	beforeEvent := n1Sent(t, ctx, owner, "n1-inflight")
	if mode == "concurrent" {
		oldCipher := transport.body("n1-inflight", "")
		if oldCipher == nil {
			t.Fatal("no actual Megolm ciphertext was captured for replay")
		}
		n1Replay(t, matrix, transport, room, generation, fresh, creator, oldCipher, oldKeys)
		n1Enqueue(t, owner, room, "n1-fresh")
		afterEvent := n1Sent(t, ctx, owner, "n1-fresh")
		n1Sequence(t, matrix, room, creator, member, beforeEvent, afterEvent, generation, fresh)
	} else {
		row := matrix.expect(200, http.MethodGet, s3RoomPath(room, "event/"+beforeEvent), "", creator, nil)
		if row["content"].(helperFields)["org.evernet.send_generation"] != fresh {
			t.Fatal("interrupted send continued with stale keys after the ordinary membership change")
		}
		n1Replay(t, matrix, transport, room, generation, fresh, creator, seedCipher, oldKeys)
		n1Enqueue(t, owner, room, "n1-fresh")
	}
	afterEvent := n1Sent(t, ctx, owner, "n1-fresh")
	offline := readerAccount.(*matrixFixture)
	transport.mu.Lock()
	transport.restarted = "Bearer " + offline.AccessToken
	transport.membersPath = matrixPrefix + "/rooms/" + room + "/joined_members"
	transport.mu.Unlock()
	reader = restartN1Helper(t, ctx, binary, reader.fixtureEnv, offline)
	n1Read(t, ctx, reader, room, beforeEvent, "n1-inflight")
	n1Read(t, ctx, reader, room, afterEvent, "n1-fresh")
	n1Enqueue(t, reader, room, "n1-offline-resumed")
	resumedID := n1Sent(t, ctx, reader, "n1-offline-resumed")
	transport.mu.Lock()
	valid := transport.updated && transport.resumed && !transport.earlyResume && !transport.oldRecipient
	transport.mu.Unlock()
	if !valid {
		t.Fatal("a restarted sender wrote before membership refresh or new keys reached the former member")
	}
	n1Read(t, ctx, owner, room, resumedID, "n1-offline-resumed")
	seed := matrix.expect(200, http.MethodGet, s3RoomPath(room, "event/"+seedID), "", creator, nil)
	newEvent := matrix.expect(200, http.MethodGet, s3RoomPath(room, "event/"+afterEvent), "", creator, nil)
	resumed := matrix.expect(200, http.MethodGet, s3RoomPath(room, "event/"+resumedID), "", creator, nil)
	offlineSeed := matrix.expect(200, http.MethodGet, s3RoomPath(room, "event/"+offlineSeedID), "", creator, nil)
	n1Sequence(t, matrix, room, creator, member, offlineSeedID, resumedID, generation, fresh)
	ordered := []string{resumedID, afterEvent, "leave", beforeEvent, seedID, offlineSeedID}
	if mode != "concurrent" {
		ordered[2], ordered[3] = ordered[3], ordered[2]
		n1Sequence(t, matrix, room, creator, member, seedID, beforeEvent, generation, fresh)
		n1Sequence(t, matrix, room, creator, member, seedID, afterEvent, generation, fresh)
	}
	page := matrix.expect(200, http.MethodGet, s3RoomPath(room, "messages")+"?dir=b&limit=40", "", creator, nil)
	var actual []string
	for _, raw := range page["chunk"].([]any) {
		event := raw.(helperFields)
		switch event["type"] {
		case "m.room.encrypted", "m.room.message", "m.room.redaction":
			actual = append(actual, stringField(t, event, "event_id"))
		case "m.room.member":
			if event["state_key"] == member.UserID && event["content"].(helperFields)["membership"] == "leave" {
				actual = append(actual, "leave")
			}
		}
	}
	if !slices.Equal(actual, ordered) {
		t.Fatal("full Synapse event set did not match the selected drain and restart order")
	}
	absent := []helperFields{newEvent, resumed}
	if mode != "concurrent" {
		absent = append(absent, matrix.expect(200, http.MethodGet, s3RoomPath(room, "event/"+beforeEvent), "", creator, nil))
	}
	verifyN1StoredKeys(t, ctx, binary, guest, room, seed, offlineSeed, absent)
	t.Logf("N1 waiters=%d upstream before drain=0 after drain=1 recovered sends=2 offline rotation=true", len(requests))
	t.Logf("N1 mode=%s admission HTTP=503, changed=%d stale=%d generations=%s/%s remaining device decrypted=true former device old key=true new key=false",
		mode, accepted, stale, generation, fresh)
}

func restartN1Helper(t *testing.T, ctx context.Context, binary string, env []string, original *matrixFixture) *s3Helper {
	t.Helper()
	command := exec.CommandContext(ctx, binary)
	command.Env = env
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal("open restarted Helper input")
	}
	output, err := command.StdoutPipe()
	if err != nil || command.Start() != nil {
		t.Fatal("restart offline sender with its original SQLCipher profile")
	}
	t.Cleanup(func() {
		_ = input.Close()
		if command.Wait() != nil {
			t.Error("offline sender did not shut down cleanly")
		}
	})
	helper := &s3Helper{encode: json.NewEncoder(input), decode: json.NewDecoder(output)}
	helper.decode.UseNumber()
	account := helper.call(t, "auth.restore_session", helperFields{})
	helper.generation = account["sessionGeneration"]
	if helper.generation == nil || account["mxid"] != original.UserID || account["deviceId"] != original.DeviceID {
		t.Fatal("offline restart changed sender identity or device")
	}
	return helper
}

func n1Read(t *testing.T, ctx context.Context, helper *s3Helper, room, id, body string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		page := helper.call(t, "room.timeline", helperFields{"room_id": room, "limit": 24})
		items, _ := page["items"].([]any)
		for _, raw := range items {
			item := raw.(helperFields)
			if item["event_id"] == id && item["text"] == body {
				return
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal("Helper did not decrypt its authorized message through the real room timeline")
}

func verifyN1StoredKeys(t *testing.T, ctx context.Context, binary string, guest *s3Helper, room string, seed, offlineSeed helperFields, absent []helperFields) {
	t.Helper()
	guest.closeFixture()
	events := []helperFields{{"room": room, "event": seed, "body": "n1-seed"},
		{"room": room, "event": offlineSeed, "body": "n1-offline-seed"}}
	for index, event := range absent {
		events = append(events, helperFields{"room": room, "event": event, "body": []string{"n1-fresh", "n1-offline-resumed", "n1-inflight"}[index]})
	}
	wire, err := json.Marshal(helperFields{"profiles": []string{"b"}, "s3_events": events})
	if err != nil {
		t.Fatal("encode the isolated former-member SQLCipher probe")
	}
	command := exec.CommandContext(ctx, binary, "s3-inspect")
	command.Env, command.Stdin = guest.fixtureEnv, bytes.NewReader(wire)
	output, err := command.Output()
	if err != nil {
		t.Fatal("former-member SQLCipher probe did not reopen the actual Helper store")
	}
	var proof struct {
		Results []struct {
			State  string `json:"state"`
			HasKey bool   `json:"has_key"`
		}
	}
	if json.Unmarshal(output, &proof) != nil || len(proof.Results) != len(events) {
		t.Fatal("former member key inspection returned an incomplete event set")
	}
	for index, result := range proof.Results {
		if index < 2 && (result.State != "decrypted" || !result.HasKey) ||
			index >= 2 && (result.State != "missing_key" || result.HasKey) {
			t.Fatal("former member did not retain only the actual old-generation keys")
		}
	}
}

type n1Write struct {
	txn  string
	key  bool
	body helperFields
}

type n1Transport struct {
	mu               sync.Mutex
	actor, hold      string
	recipient        string
	writes           []n1Write
	reached, release chan struct{}
	authenticated    chan string
	drained          bool
	earlyChange      bool
	changes          int
	restarted        string
	membersPath      string
	updated          bool
	resumed          bool
	earlyResume      bool
	oldRecipient     bool
}

func (transport *n1Transport) changesAfterDrain(t *testing.T) int {
	t.Helper()
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.earlyChange {
		t.Fatal("Synapse received a membership change before the interrupted write succeeded")
	}
	return transport.changes
}

type n1MembershipContext struct{}

func (transport *n1Transport) arm(token, hold, recipient string) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	transport.actor, transport.hold = "Bearer "+token, hold
	transport.recipient = recipient
}

func (transport *n1Transport) RoundTrip(request *http.Request) (*http.Response, error) {
	if kind, ok := request.Context().Value(n1MembershipContext{}).(string); ok && request.Method == http.MethodPut &&
		path.Base(path.Dir(request.URL.Path)) == kind {
		transport.mu.Lock()
		transport.earlyChange = transport.earlyChange || !transport.drained
		transport.changes++
		transport.mu.Unlock()
	}
	key := strings.Contains(request.URL.Path, "/sendToDevice/m.room.encrypted/")
	if request.Method != http.MethodPut || (!key && !strings.Contains(request.URL.Path, "/send/m.room.encrypted/")) {
		reply, err := http.DefaultTransport.RoundTrip(request)
		if request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/joined_members") &&
			err == nil && reply.StatusCode == http.StatusOK {
			transport.mu.Lock()
			if request.Header.Get("Authorization") == transport.restarted && request.URL.Path == transport.membersPath {
				transport.updated = true
			}
			transport.mu.Unlock()
		}
		if kind, ok := request.Context().Value(n1MembershipContext{}).(string); ok && request.Method == http.MethodGet &&
			strings.HasSuffix(request.URL.Path, "/account/whoami") && err == nil && reply.StatusCode == http.StatusOK {
			select {
			case transport.authenticated <- kind:
			default:
			}
		}
		return reply, err
	}
	wire, err := io.ReadAll(io.LimitReader(request.Body, 1<<20))
	_ = request.Body.Close()
	if err != nil {
		return nil, err
	}
	var body helperFields
	if err := json.Unmarshal(wire, &body); err != nil {
		return nil, err
	}
	request.Body = io.NopCloser(bytes.NewReader(wire))
	txn := path.Base(request.URL.Path)
	transport.mu.Lock()
	transport.writes = append(transport.writes, n1Write{txn: txn, key: key, body: body})
	recipients, _ := body["messages"].(helperFields)
	if transport.changes > 0 && key && recipients[transport.recipient] != nil {
		transport.oldRecipient = true
	}
	if transport.restarted != "" && request.Header.Get("Authorization") == transport.restarted {
		transport.earlyResume = transport.earlyResume || !transport.updated
		transport.resumed = transport.resumed || txn == "n1-offline-resumed"
	}
	held := request.Header.Get("Authorization") == transport.actor &&
		(transport.hold == txn || key && transport.hold == "keys" && recipients[transport.recipient] != nil)
	if held {
		transport.hold = ""
		close(transport.reached)
	}
	transport.mu.Unlock()
	if held {
		select {
		case <-transport.release:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
	}
	reply, err := http.DefaultTransport.RoundTrip(request)
	if held && err == nil && reply.StatusCode == http.StatusOK {
		transport.mu.Lock()
		transport.drained = true
		transport.mu.Unlock()
	}
	return reply, err
}

func (transport *n1Transport) body(txn, recipient string) helperFields {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	for _, write := range slices.Backward(transport.writes) {
		if txn == write.txn {
			return write.body
		}
		if txn == "keys" && write.key {
			if targets, ok := write.body["messages"].(helperFields); ok && targets[recipient] != nil {
				return write.body
			}
		}
	}
	return nil
}

func (transport *n1Transport) reachedTxn(txn string) bool {
	return transport.body(txn, "") != nil
}

func n1Replay(t *testing.T, matrix matrixEntryFixture, transport *n1Transport, room, old, fresh string,
	creator *matrixFixture, ciphertext, keys helperFields) {
	t.Helper()
	for _, tc := range []struct{ label, generation string }{{"old", old}, {"new", fresh}} {
		keyID := "n1-replay-keys-" + tc.label
		matrix.expect(http.StatusForbidden, http.MethodPut, s3KeyPath(room, keyID), tc.generation, creator, keys)
		if transport.reachedTxn(keyID) {
			t.Fatal("replayed actual Olm ciphertext reached Synapse")
		}
		joined := matrix.expect(200, http.MethodGet, s3AdmissionPath(room), "", creator, nil)["joined"].(helperFields)
		for recipient, packets := range keys["messages"].(helperFields) {
			if joined[recipient] == nil {
				continue
			}
			joinedKeyID := "n1-replay-joined-keys-" + tc.label
			matrix.expect(http.StatusForbidden, http.MethodPut, s3KeyPath(room, joinedKeyID), tc.generation, creator,
				helperFields{"messages": helperFields{recipient: packets}})
			if transport.reachedTxn(joinedKeyID) {
				t.Fatal("old-generation Olm ciphertext reached a still-joined member")
			}
		}
		message := make(helperFields, len(ciphertext))
		for key, value := range ciphertext {
			message[key] = value
		}
		message["org.evernet.send_generation"] = tc.generation
		messageID := "n1-replay-message-" + tc.label
		matrix.expect(http.StatusForbidden, http.MethodPut, s3RoomPath(room, "send/m.room.encrypted/"+messageID), tc.generation, creator, message)
		if transport.reachedTxn(messageID) {
			t.Fatal("replayed actual Megolm ciphertext reached Synapse")
		}
	}
}

func verifyS3BindingNegatives(t *testing.T, matrix matrixEntryFixture, control s2Fixture, owner, member *matrixFixture, spacePath, existing string) {
	t.Helper()
	control.reason(http.MethodPost, spacePath+"/rooms:prepare", member, nil, v1.Reason_REASON_FORBIDDEN)
	prepared := new(v1.PrepareSpaceRoomResponse)
	control.ok(http.MethodPost, spacePath+"/rooms:prepare", owner, nil, prepared)
	credential := prepared.GetRoomCreationCredential()
	spaceID := strings.TrimPrefix(spacePath, "spaces/")
	for _, state := range []helperFields{
		{"room_version": "12", "creation_content": helperFields{"m.federate": false, "additional_creators": []string{member.UserID}}},
		{"power_level_content_override": helperFields{"kick": 101, "users": helperFields{owner.UserID: 100, member.UserID: 100}}},
	} {
		state["org.evernet.space_id"], state["org.evernet.owner_credential"] = spaceID, credential
		rejected := matrix.expect(http.StatusBadRequest, http.MethodPost, matrixPrefix+"/createRoom", "", owner, state)
		if rejected["errcode"] != "M_INVALID_PARAM" {
			t.Fatal("unsafe creator or kick policy was not rejected by the controlled entry")
		}
	}
	created := matrix.expect(http.StatusOK, http.MethodPost, matrixPrefix+"/createRoom", "", owner,
		helperFields{"org.evernet.space_id": spaceID, "org.evernet.owner_credential": credential})
	newRoom := stringField(t, created, "room_id")
	receipt := stringField(t, created, "org.evernet.creation_receipt")
	legacyRoom := stringField(t, matrix.expect(http.StatusOK, http.MethodPost, matrixPrefix+"/createRoom", "", owner, helperFields{}), "room_id")
	for _, room := range []string{legacyRoom, existing} {
		control.reason(http.MethodPost, spacePath+"/rooms", owner,
			map[string]string{"matrixRoomId": room, "roomCreationCredential": credential, "creationReceipt": receipt},
			v1.Reason_REASON_FORBIDDEN)
	}
	bound := new(v1.BindSpaceRoomResponse)
	control.ok(http.MethodPost, spacePath+"/rooms", owner,
		map[string]string{"matrixRoomId": newRoom, "roomCreationCredential": credential, "creationReceipt": receipt}, bound)
	binding := bound.GetRoom().GetBindingId()
	if binding == "" || bound.GetRoom().GetMatrixRoomId() != newRoom {
		t.Fatal("negative binding probes consumed the valid creation proof")
	}
	matrix.expect(http.StatusForbidden, http.MethodPut, s3RoomPath(newRoom, "state/m.room.power_levels"), "", owner,
		helperFields{"kick": 101})
	control.ok(http.MethodDelete, spacePath+"/rooms/"+testEncode([]byte(newRoom))+"?bindingId="+binding,
		owner, nil, new(v1.UnbindSpaceRoomResponse))
	t.Log("B6 own-room proof stayed usable after rejecting another room, shared creators and disabled kicking")
}

func verifyN1Authorization(t *testing.T, pg *pgx.Conn, matrix matrixEntryFixture, owner, member *matrixFixture,
	room, binding, membershipID string, sources, grants, permits []string) {
	t.Helper()
	temporary := stringField(t, matrix.expect(http.StatusOK, http.MethodPost, matrixPrefix+"/createRoom", "", owner, helperFields{}), "room_id")
	for _, group := range []struct{ room, binding string }{{room, binding}, {temporary, ""}} {
		for _, kind := range []string{"leave", "kick"} {
			admission := matrix.expect(200, http.MethodGet, s3AdmissionPath(group.room), "", owner, nil)
			if admission["joined"].(helperFields)[member.UserID] == nil {
				inviteAndJoin(t, matrix, member, owner, group.room, group.binding, stringField(t, admission, "generation"))
				admission = matrix.expect(200, http.MethodGet, s3AdmissionPath(group.room), "", owner, nil)
			}
			join := stringField(t, admission["joined"].(helperFields)[member.UserID].(helperFields), "join_event_id")
			actor := member
			body := s3Anchor(join, group.binding)
			if kind == "kick" {
				actor = owner
				body["user_id"] = member.UserID
			}
			matrix.expect(200, http.MethodPost, s3RoomPath(group.room, kind), stringField(t, admission, "generation"), actor, body)
			var members, sourceCount, grantCount, permitCount, revokedCount int
			err := pg.QueryRow(matrix.ctx, `SELECT
				(SELECT count(*) FROM space_members WHERE membership_id=$1),
				(SELECT count(*) FROM sources WHERE id=ANY($2::varchar[]) AND NOT revoked),
				(SELECT count(*) FROM grants WHERE id=ANY($3::varchar[]) AND NOT revoked),
				(SELECT count(*) FROM permits WHERE id=ANY($4::varchar[]) AND NOT revoked),
				(SELECT count(*) FROM revocation_events WHERE permit_id=ANY($4::varchar[]))`,
				membershipID, sources, grants, permits).Scan(&members, &sourceCount, &grantCount, &permitCount, &revokedCount)
			if err != nil || members != 1 || sourceCount != len(sources) || grantCount != len(grants) ||
				permitCount != len(permits) || revokedCount != 0 {
				t.Fatal("ordinary Matrix membership operation changed real PG Source, Grant, Permit or revocation state")
			}
		}
	}
	admission := matrix.expect(200, http.MethodGet, s3AdmissionPath(room), "", owner, nil)
	inviteAndJoin(t, matrix, member, owner, room, binding, stringField(t, admission, "generation"))
	t.Log("N1 both room types and both member operations retained real PostgreSQL space authorization and Permit rows")
}

func verifyLateDepartureReceipt(t *testing.T, pg *pgx.Conn, matrix matrixEntryFixture, control s2Fixture,
	owner, member *matrixFixture, confirm, room string, latest helperFields, old map[string]string) {
	t.Helper()
	var membership string
	err := pg.QueryRow(matrix.ctx, `SELECT member_row.membership_id
		FROM space_members AS member_row JOIN space_departures AS departed
		ON member_row.space_id=departed.space_id AND member_row.mxid=departed.mxid
		WHERE departed.membership_id=$1`, old["membershipId"]).Scan(&membership)
	if err != nil || membership == "" || membership == old["membershipId"] {
		t.Fatal("missing distinct new space membership before late compensation receipt")
	}
	mixed := make(map[string]string, len(old))
	for key, value := range old {
		mixed[key] = value
	}
	mixed["membershipId"] = membership
	control.reason(http.MethodPost, confirm, owner, mixed, v1.Reason_REASON_FORBIDDEN)
	original := new(v1.ConfirmSpaceDepartureResponse)
	control.ok(http.MethodPost, confirm, owner, old, original)
	if original.GetDeparture().GetMembershipId() != old["membershipId"] {
		t.Fatal("late receipt acknowledged a different membership")
	}
	readback := matrix.expect(200, http.MethodGet, s3AdmissionPath(room), "", owner, nil)
	before := latest["joined"].(helperFields)[member.UserID].(helperFields)
	after, _ := readback["joined"].(helperFields)[member.UserID].(helperFields)
	if readback["generation"] != latest["generation"] || after["join_event_id"] != before["join_event_id"] ||
		readback["frozen"] != false {
		t.Fatal("late receipt changed the new JOIN, generation or admission")
	}
	t.Log("B7 late signed room receipt remained scoped to the original confirmed membership")
}

func n1Enqueue(t *testing.T, owner *s3Helper, room, id string) {
	t.Helper()
	owner.call(t, "message.enqueue", helperFields{"room_id": room, "operation_id": id,
		"action": helperFields{"kind": "text", "text": id}})
}

func n1Sent(t *testing.T, ctx context.Context, owner *s3Helper, id string) string {
	t.Helper()
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		status := owner.call(t, "message.status", helperFields{"operation_id": id})
		if status["state"] == "sent" && status["txn_id"] == id {
			return stringField(t, status, "event_id")
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal("Helper did not confirm the original queue transaction")
	return ""
}

func n1Sequence(t *testing.T, matrix matrixEntryFixture, room string, owner, guest *matrixFixture, before, after, old, fresh string) {
	t.Helper()
	page := matrix.expect(200, http.MethodGet, s3RoomPath(room, "messages")+"?dir=b&limit=40", "", owner, nil)
	ordered := []string{after, "leave", before}
	sessions := make(map[string]string)
	position := 0
	for _, item := range page["chunk"].([]any) {
		event := item.(helperFields)
		content := event["content"].(helperFields)
		id, _ := event["event_id"].(string)
		if event["type"] == "m.room.member" && event["state_key"] == guest.UserID && content["membership"] == "leave" {
			id = "leave"
		}
		if id != after && id != before && id != "leave" {
			continue
		}
		if position >= len(ordered) || ordered[position] != id {
			t.Fatal("Synapse did not persist one old send, one membership change and one new send in that order")
		}
		position++
		if id != "leave" {
			generation := old
			if id == after {
				generation = fresh
			}
			if event["type"] != "m.room.encrypted" || content["org.evernet.send_generation"] != generation || content["ciphertext"] == nil {
				t.Fatal("Synapse did not persist the expected Helper ciphertext and generation")
			}
			sessions[id] = stringField(t, content, "session_id")
		}
	}
	if position != len(ordered) || sessions[before] == sessions[after] {
		t.Fatal("Synapse omitted an ordered event or Helper reused the old Megolm session")
	}
}
