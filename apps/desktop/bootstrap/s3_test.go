package bootstrap

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

type s3MatrixFixture func(context.Context, string, any, any) error

func (fixture s3MatrixFixture) Call(ctx context.Context, method string, params, result any) error {
	return fixture(ctx, method, params, result)
}

func s3TestBridge(t *testing.T, handle func(context.Context, string, json.RawMessage, any) error) *BootstrapBridge {
	t.Helper()
	bridge := newBootstrapBridge(t.Context(), true)
	bridge.s2Config.origin = "https://control.example"
	bridge.homeserver.DefaultURL = "https://matrix.example"
	bridge.s3Capable = true
	var revision atomic.Uint64
	bridge.matrix = s3MatrixFixture(func(ctx context.Context, method string, params, result any) error {
		switch method {
		case "matrix.capabilities":
			return json.Unmarshal(fmt.Appendf(nil, `{"session_generation":1,"revision":%d,"api_version":1,"room_admission":true,"transaction_request_binding":true}`, revision.Add(1)), result)
		case "rooms.list":
			return json.Unmarshal(fmt.Appendf(nil, `{"session_generation":1,"revision":%d,"items":[
				{"room_id":"!room:matrix.example","kind":"temporary_group","membership":"invited",
				"invite_event_id":"$original","send_generation":"fixture","send":{"state":"syncing_members","send_generation":"fixture"},
				"permissions":{},"unread":{"unread_count":0,"last_read_event_id":null}}],"next_cursor":null}`, revision.Add(1)), result)
		case "business.getPublicKey":
			return errors.New("no fixture for control plane")
		}
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		return handle(ctx, method, raw, result)
	})
	t.Cleanup(func() {
		bridge.mu.Lock()
		bridge.cancelS2Locked()
		bridge.mu.Unlock()
		bridge.s2Sessions.Wait()
	})
	return bridge
}

func setS3TestAccount(bridge *BootstrapBridge, homeserver string) {
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	bridge.restoring = false
	bridge.setAccountLocked(&matrixAccount{Account: Account{
		MXID: "@fixture:matrix.example", DeviceID: "fixture", VerificationState: "verified", HomeserverURL: homeserver,
	}, Generation: 1})
}

func awaitS3TestGeneration(t *testing.T, bridge *BootstrapBridge) uint64 {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if generation := bridge.GetSnapshot().SessionGeneration; generation != 0 {
			return generation
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("S3 generation was not published")
	return 0
}

func TestS3SnapshotPublishesOnlyActiveGenerationToMyGo(t *testing.T) {
	bridge := s3TestBridge(t, func(context.Context, string, json.RawMessage, any) error {
		return core.ErrHelperProtocol
	})
	check := func(expected uint64) {
		t.Helper()
		wire, err := jsonv2.Marshal(bridge.GetSnapshot())
		var snapshot struct {
			Generation *uint64 `json:"sessionGeneration"`
		}
		if err != nil || json.Unmarshal(wire, &snapshot) != nil {
			t.Fatal("MyGo snapshot was not valid JSON")
		}
		if expected == 0 && snapshot.Generation != nil {
			t.Error("inactive S3 generation reached the legacy workspace")
		}
		if expected != 0 && (snapshot.Generation == nil || *snapshot.Generation != expected) {
			t.Error("active S3 generation was lost in the MyGo snapshot")
		}
	}
	setS3TestAccount(bridge, "https://custom.example")
	check(0)
	setS3TestAccount(bridge, "https://matrix.example")
	generation := awaitS3TestGeneration(t, bridge)
	check(generation)
	bridge.mu.Lock()
	bridge.blockS3Locked()
	session := bridge.s2
	bridge.mu.Unlock()
	check(0)
	session.mu.Lock()
	bridge.applyS2Registration(session, S2Registration{State: "registered", DeviceRef: "fixture"}, true)
	session.mu.Unlock()
	next := awaitS3TestGeneration(t, bridge)
	if next <= generation {
		t.Fatal("re-registration reused the blocked chat session")
	}
	check(next)
	if result := bridge.GetContactCard(fmt.Appendf(nil, `{"session_generation":%d}`, generation)); result.Reason != "stale_session" || result.OK {
		t.Fatal("re-registration allowed a request from the old chat session")
	}
}

func TestS3BridgeRejectsUnmanagedAndExpiredSessions(t *testing.T) {
	var calls atomic.Int32
	bridge := s3TestBridge(t, func(_ context.Context, method string, raw json.RawMessage, _ any) error {
		if method == "room.accept" {
			calls.Add(1)
			var request struct {
				InviteID   string `json:"invite_event_id"`
				Generation uint64 `json:"session_generation"`
			}
			if json.Unmarshal(raw, &request) != nil || request.InviteID != "$original" || request.Generation != 1 {
				t.Error("changed selected invite or helper generation")
			}
		}
		return &core.HelperRPCError{Code: -32016}
	})
	setS3TestAccount(bridge, "https://custom.example")
	if snapshot := bridge.GetSnapshot(); snapshot.Account == nil || snapshot.SessionGeneration != 0 {
		t.Fatal("unmanaged account must use the legacy workspace")
	}
	setS3TestAccount(bridge, "https://matrix.example")
	old := awaitS3TestGeneration(t, bridge)
	bridge.mu.Lock()
	bridge.setAccountLocked(nil)
	bridge.mu.Unlock()
	setS3TestAccount(bridge, "https://matrix.example")
	current := awaitS3TestGeneration(t, bridge)
	if current <= old {
		t.Fatal("helper generation was reused by the host")
	}
	input := func(generation uint64, extra string) json.RawMessage {
		return fmt.Appendf(nil, `{"session_generation":%d,"room_id":"!room:matrix.example","invite_event_id":"$original"%s}`, generation, extra)
	}
	if result := bridge.AcceptRoomInvite(input(old, "")); result.OK || result.Reason != "stale_session" || result.Value != nil {
		t.Fatal("an old WebView session reached the helper")
	}
	if result := bridge.AcceptRoomInvite(input(current, `,"share_history":true`)); result.OK || result.Reason != "REASON_INVALID_REQUEST" {
		t.Fatal("legacy history option reached the helper")
	}
	if result := bridge.AcceptRoomInvite(input(current, "")); result.OK || result.Reason != "REASON_FORBIDDEN" || calls.Load() != 1 {
		t.Fatal("admission refusal was masked or retried")
	}
}

func TestS3BridgeDoesNotRestartAnInvalidatedSession(t *testing.T) {
	bridge := s3TestBridge(t, func(_ context.Context, method string, _ json.RawMessage, _ any) error {
		if method == "contact.card" {
			return &core.HelperRPCError{Code: -32021}
		}
		return errors.New("unhandled fixture method")
	})
	setS3TestAccount(bridge, "https://matrix.example")
	generation := awaitS3TestGeneration(t, bridge)
	_, changes, active := bridge.s3Core.Watch(generation)
	if !active {
		t.Fatal("could not subscribe to the original S3 generation")
	}
	input := fmt.Appendf(nil, `{"session_generation":%d}`, generation)
	if result := bridge.GetContactCard(input); result.OK || result.Reason != "stale_session" {
		t.Fatal("helper invalidation was not scoped to the old generation")
	}
	setS3TestAccount(bridge, "https://matrix.example")
	if snapshot := bridge.GetSnapshot(); snapshot.SessionGeneration != 0 {
		t.Fatal("same helper account silently restarted invalidated S3 messaging")
	}
	bridge.mu.Lock()
	blocked := bridge.s3Blocked && bridge.s3 == nil
	bridge.mu.Unlock()
	if !blocked {
		t.Fatal("same helper account left an active or pending S3 session")
	}
	select {
	case <-changes:
	default:
		t.Fatal("Helper invalidation left the original S3 subscription open")
	}
	if _, next, active := bridge.s3Core.Watch(generation); active || next != nil {
		t.Fatal("the invalidated S3 generation still accepts subscriptions")
	}
}

func TestS3BridgeLogoutDiscardsInFlightReply(t *testing.T) {
	started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	bridge := s3TestBridge(t, func(ctx context.Context, method string, _ json.RawMessage, result any) error {
		switch method {
		case "contact.card":
			close(started)
			<-ctx.Done()
			close(cancelled)
			<-release
			return json.Unmarshal([]byte(`{"session_generation":1,"revision":99999,"card":"evernet://private-fixture"}`), result)
		case "auth.logout":
			return json.Unmarshal([]byte(`{"loggedOut":true}`), result)
		default:
			return errors.New("unhandled fixture method")
		}
	})
	setS3TestAccount(bridge, "https://matrix.example")
	generation := awaitS3TestGeneration(t, bridge)
	_, changes, active := bridge.s3Core.Watch(generation)
	if !active || changes == nil {
		t.Fatal("the current S3 generation did not expose its subscription")
	}
	reply := make(chan core.S3Result[string], 1)
	go func() {
		reply <- bridge.GetContactCard(fmt.Appendf(nil, `{"session_generation":%d}`, generation))
	}()
	t.Cleanup(func() { close(release) })
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("helper call did not start")
	}
	if err := bridge.SignOut(); err != nil {
		t.Fatal("fixture sign out failed")
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("logout did not cancel the ongoing S3 call")
	}
	if snapshot := bridge.GetSnapshot(); snapshot.Account != nil || snapshot.SessionGeneration != 0 {
		t.Fatal("logout published an active session")
	}
	select {
	case <-changes:
	case <-time.After(2 * time.Second):
		t.Fatal("logout left the S3 subscription open")
	}
	if _, next, active := bridge.s3Core.Watch(generation); active || next != nil {
		t.Fatal("the logged-out S3 generation still accepts subscriptions")
	}
	release <- struct{}{}
	if result := <-reply; result.OK || result.Value != nil || result.Reason != "stale_session" {
		t.Fatal("logout exposed a late contact card")
	}
}

func TestS3BridgeWaitsForControlledCapability(t *testing.T) {
	bridge := s3TestBridge(t, func(context.Context, string, json.RawMessage, any) error {
		t.Error("the capability check did not isolate an unconfirmed session")
		return core.ErrHelperProtocol
	})
	checked, release := make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	bridge.matrix = s3MatrixFixture(func(ctx context.Context, method string, params, result any) error {
		if method != "matrix.capabilities" {
			t.Error("the host started S3 reads before checking the controlled entry")
			return core.ErrHelperProtocol
		}
		checked <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return json.Unmarshal([]byte(`{"session_generation":1,"revision":1,"api_version":1,"room_admission":true,"transaction_request_binding":false}`), result)
	})
	setS3TestAccount(bridge, "https://matrix.example")
	select {
	case <-checked:
	case <-time.After(time.Second):
		t.Fatal("managed account did not probe controlled admission")
	}
	bridge.mu.Lock()
	bridge.setAccountLocked(nil)
	bridge.mu.Unlock()
	if snapshot := bridge.GetSnapshot(); snapshot.Account != nil || snapshot.SessionGeneration != 0 {
		t.Fatal("capability response made an ended session available")
	}
}

type s3HealthTransport func(*http.Request) (*http.Response, error)

func (transport s3HealthTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestS3MatrixHealthUsesUnauthenticatedPinnedEndpoint(t *testing.T) {
	var requests int
	status := http.StatusOK
	client := newMatrixHealthClient()
	client.Transport = s3HealthTransport(func(request *http.Request) (*http.Response, error) {
		requests++
		if request.Method != http.MethodGet || request.URL.String() != "https://matrix.example/prefix/health" ||
			request.Header.Get("Authorization") != "" || request.Body != nil {
			t.Fatal("Matrix health probe used the wrong target or attached session data")
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Location": []string{"https://elsewhere.example/health"}},
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})
	if matrixUnavailable(t.Context(), client, "https://matrix.example/prefix/") {
		t.Fatal("healthy Matrix entry was reported down")
	}
	for _, response := range []int{http.StatusTemporaryRedirect, http.StatusUnauthorized, http.StatusForbidden} {
		status = response
		if matrixUnavailable(t.Context(), client, "https://matrix.example/prefix/") {
			t.Fatal("Matrix health treated a redirect or denial as an outage")
		}
	}
	if matrixUnavailable(t.Context(), client, "http://remote.example") || requests != 4 {
		t.Fatal("invalid Matrix origin reached the transport")
	}
	status = http.StatusServiceUnavailable
	if !matrixUnavailable(t.Context(), client, "https://matrix.example/prefix/") || requests != 5 {
		t.Fatal("Matrix health did not recognize a service outage")
	}
}

func TestS3MatrixHealthSameTickRecoveryIgnoresLateOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session := &desktopS3Session{ctx: t.Context(), origin: "https://matrix.example"}
		bridge := &BootstrapBridge{s3: session}
		bridge.diagnostics.Readiness = Readiness{Configuration: "valid", LocalCore: core.StatusHealthy, Service: core.StatusHealthy}
		started, release := make(chan struct{}), make(chan struct{})
		var calls int
		bridge.matrixHealth = &http.Client{Transport: s3HealthTransport(func(*http.Request) (*http.Response, error) {
			calls++
			status := http.StatusServiceUnavailable
			switch calls {
			case 1:
				close(started)
				<-release
			case 3:
				status = http.StatusOK
			}
			return &http.Response{StatusCode: status, Body: http.NoBody}, nil
		})}

		go bridge.checkS3MatrixHealth(session)
		<-started
		bridge.checkS3MatrixHealth(session)
		if got := bridge.GetSanitizedDiagnostics().ConnectionState; got != "offline" {
			t.Errorf("outage = %s", got)
		}
		bridge.checkS3MatrixHealth(session)
		if got := bridge.GetSanitizedDiagnostics().ConnectionState; got != "online" {
			t.Errorf("same-tick recovery = %s", got)
		}
		close(release)
		synctest.Wait()
		if got := bridge.GetSanitizedDiagnostics().ConnectionState; got != "online" {
			t.Errorf("after stale outage = %s", got)
		}
	})
}

func TestS3RoomReadDistinguishesOutageFromAdmissionDenial(t *testing.T) {
	for _, probeFirst := range []bool{false, true} {
		t.Run(fmt.Sprint("probe_first_", probeFirst), func(t *testing.T) {
			bridge := s3TestBridge(t, func(context.Context, string, json.RawMessage, any) error {
				return core.ErrHelperProtocol
			})
			caller := bridge.matrix
			var interrupted atomic.Bool
			bridge.matrix = s3MatrixFixture(func(ctx context.Context, method string, params, result any) error {
				if method == "rooms.list" {
					if interrupted.Load() {
						return &core.HelperRPCError{Code: -32001}
					}
					return &core.HelperRPCError{Code: -32016}
				}
				return caller.Call(ctx, method, params, result)
			})
			var unavailable atomic.Bool
			bridge.matrixHealth = &http.Client{Transport: s3HealthTransport(func(*http.Request) (*http.Response, error) {
				status := http.StatusOK
				if unavailable.Load() {
					status = http.StatusServiceUnavailable
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			setS3TestAccount(bridge, "https://matrix.example")
			generation := awaitS3TestGeneration(t, bridge)
			bridge.mu.Lock()
			bridge.diagnostics.LocalCore = core.StatusHealthy
			bridge.diagnostics.Service = core.StatusHealthy
			bridge.diagnostics.Checking = false
			session := bridge.s3
			bridge.mu.Unlock()
			unavailable.Store(true)
			interrupted.Store(true)
			if probeFirst {
				bridge.checkS3MatrixHealth(session)
			}
			input := fmt.Appendf(nil, `{"session_generation":%d}`, generation)
			result := bridge.ListRooms(input)
			if !probeFirst {
				bridge.checkS3MatrixHealth(session)
			}
			snapshot := bridge.GetSnapshot()
			if result.OK || result.Reason != "REASON_UNAVAILABLE" || result.SessionGeneration != generation ||
				snapshot.ConnectionState != "offline" || snapshot.LocalCore != core.StatusHealthy || snapshot.SessionGeneration != generation {
				t.Fatal("offline read invalidated the confirmed room or healthy local session")
			}
			unavailable.Store(false)
			interrupted.Store(false)
			bridge.checkS3MatrixHealth(session)
			result = bridge.ListRooms(input)
			if result.OK || result.Reason != "REASON_FORBIDDEN" || bridge.GetSnapshot().ConnectionState != "online" {
				t.Fatal("reachable Matrix admission denial was lost")
			}
		})
	}
}

func TestS3RoomReadPreservesRestrictionsDuringOutage(t *testing.T) {
	const restricted = `{"room_id":"!left:matrix.example","kind":"temporary_group","membership":"left",
		"permissions":{},"send_generation":"a","send":{"state":"syncing_members","send_generation":"a"}},
		{"room_id":"!frozen:matrix.example","kind":"space_room","membership":"joined","join_event_id":"$join",
		"space_id":"space","binding_id":"binding","permissions":{},"send_generation":"b",
		"send":{"state":"frozen","send_generation":"b","departure_ids":["departure"]}}`
	const mixed = restricted + `,
		{"room_id":"!pending:matrix.example","kind":"dm","peer_mxid":"@peer:matrix.example","membership":"joined",
		"join_event_id":"$own","send_generation":"c"},
		{"room_id":"!confirm:matrix.example","kind":"dm","peer_mxid":"@peer:matrix.example","membership":"joined",
		"join_event_id":"$own","send_generation":"c","send":{"state":"syncing_members","send_generation":"c"}},
		{"room_id":"!changed:matrix.example","kind":"dm","peer_mxid":"@peer:matrix.example","membership":"joined",
		"join_event_id":"$own","send_generation":"c","send":{"state":"pending_verification","send_generation":"c",
		"pending_members":[{"mxid":"@peer:matrix.example","reason":"key_changed"}]}}`
	for _, probeFirst := range []bool{false, true} {
		for name, items := range map[string]string{"denied": "", "restricted": restricted, "mixed": mixed} {
			t.Run(fmt.Sprintf("%s/probe_first_%t", name, probeFirst), func(t *testing.T) {
				bridge := s3TestBridge(t, func(context.Context, string, json.RawMessage, any) error {
					return core.ErrHelperProtocol
				})
				caller := bridge.matrix
				var revision atomic.Uint64
				bridge.matrix = s3MatrixFixture(func(ctx context.Context, method string, params, result any) error {
					switch method {
					case "rooms.list":
						if items == "" {
							return &core.HelperRPCError{Code: -32016}
						}
						return json.Unmarshal(fmt.Appendf(nil, `{"session_generation":1,"revision":%d,"items":[%s],"next_cursor":null}`,
							revision.Add(1), items), result)
					case "room.members":
						return json.Unmarshal(fmt.Appendf(nil, `{"session_generation":1,"revision":%d,"items":[
							{"mxid":"@fixture:matrix.example","membership":"joined","join_event_id":"$own"},
							{"mxid":"@peer:matrix.example","membership":"joined","join_event_id":"$peer","invite_event_id":"$invite"}],
							"send_generation":"c","next_cursor":null}`, revision.Add(1)), result)
					default:
						return caller.Call(ctx, method, params, result)
					}
				})
				var probes atomic.Int32
				bridge.matrixHealth = &http.Client{Transport: s3HealthTransport(func(*http.Request) (*http.Response, error) {
					probes.Add(1)
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				})}
				setS3TestAccount(bridge, "https://matrix.example")
				generation := awaitS3TestGeneration(t, bridge)
				bridge.mu.Lock()
				session := bridge.s3
				bridge.mu.Unlock()
				if probeFirst {
					bridge.checkS3MatrixHealth(session)
				}
				result := bridge.ListRooms(fmt.Appendf(nil, `{"session_generation":%d}`, generation))
				if !probeFirst {
					bridge.checkS3MatrixHealth(session)
				}
				if probes.Load() != 1 || result.SessionGeneration != generation || result.Revision == 0 {
					t.Error("room read ran a second health probe or lost its session version")
				}
				if items == "" {
					if result.OK || result.Value != nil || result.Reason != "REASON_FORBIDDEN" {
						t.Fatalf("admission denial changed during an outage: %s", result.Reason)
					}
					return
				}
				if !result.OK || result.Value == nil || result.Reason != "" {
					t.Fatalf("a successful room page was discarded: %s", result.Reason)
				}
				rooms := result.Value.Items
				if len(rooms) < 2 || rooms[0].Membership != "left" || rooms[1].Send == nil || rooms[1].Send.State != "frozen" {
					t.Fatal("room restrictions were lost")
				}
				if name == "mixed" && (len(rooms) != 5 || rooms[2].Trust == nil || rooms[2].Trust.State != "pending_verification" ||
					rooms[3].Trust == nil || rooms[3].Trust.State != "pending_join_confirmation" ||
					rooms[4].Trust == nil || rooms[4].Trust.State != "invalidated" || rooms[4].Trust.Reason != "key_changed") {
					t.Fatal("pending confirmation or changed account trust was lost")
				}
			})
		}
	}
}

func TestS3BridgeForwardsOperationAndGroupTrust(t *testing.T) {
	var revision atomic.Uint64
	revision.Store(10000)
	var calls atomic.Int32
	bridge := s3TestBridge(t, func(_ context.Context, method string, raw json.RawMessage, result any) error {
		var input struct {
			OperationID string            `json:"operation_id"`
			RoomID      string            `json:"room_id"`
			Action      core.S3ChatAction `json:"action"`
		}
		if err := json.Unmarshal(raw, &input); err != nil || input.OperationID != "original-operation" {
			t.Error("the operation ID did not reach the Helper")
		}
		state, eventID := "sending", ""
		switch method {
		case "message.enqueue":
			if input.RoomID != "!room:matrix.example" || input.Action.Kind != "reply" || input.Action.TargetEventID != "$target" ||
				input.Action.Text == nil || *input.Action.Text != "> 5 synthetic" {
				t.Error("reply kind, target or body changed before the Helper")
			}
		case "message.retry":
			if input.RoomID != "" || input.Action.Kind != "" {
				t.Error("retry tried to substitute another room or action")
			}
			state, eventID = "sent", "$stored"
		default:
			return core.ErrHelperProtocol
		}
		calls.Add(1)
		return json.Unmarshal(fmt.Appendf(nil, `{"session_generation":1,"revision":%d,"txn_id":"original-operation",
			"operation_id":"original-operation","room_id":"!room:matrix.example","state":%q,"event_id":%q,
			"action":{"kind":"reply","target_event_id":"$target","text":"> 5 synthetic"},
			"last_error":"verification_required","pending_members":["@peer:matrix.example"]}`,
			revision.Add(1), state, eventID), result)
	})
	setS3TestAccount(bridge, "https://matrix.example")
	generation := awaitS3TestGeneration(t, bridge)
	accepted := bridge.SendChatOperation(fmt.Appendf(nil, `{"session_generation":%d,"room_id":"!room:matrix.example",
		"operation_id":"original-operation","action":{"kind":"reply","target_event_id":"$target","text":"> 5 synthetic"}}`, generation))
	if !accepted.OK || accepted.Value == nil || accepted.Value.State != "failed" ||
		accepted.Value.Reason != "REASON_FORBIDDEN" || len(accepted.Value.PendingMembers) != 1 {
		t.Fatal("the pending group trust state was lost or promoted")
	}
	retried := bridge.RetryChatOperation(fmt.Appendf(nil, `{"session_generation":%d,"operation_id":"original-operation"}`, generation))
	if !retried.OK || retried.Value == nil || retried.Value.EventID != "$stored" || retried.Revision <= accepted.Revision || calls.Load() != 2 {
		t.Fatal("retry lost its original ID, result or revision")
	}
}
