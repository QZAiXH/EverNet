package bootstrap

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func newS2TestBridge(t *testing.T, matrix matrixCaller) *BootstrapBridge {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	bridge := newBootstrapBridge(ctx, true)
	bridge.matrix = matrix
	bridge.s2Config.origin = "https://control.example.test"
	bridge.setAccountLocked(&matrixAccount{
		Account:    Account{MXID: "@tester:example.test", DeviceID: "DEVICE", VerificationState: "verified"},
		Generation: 1,
	})
	t.Cleanup(func() {
		cancel()
		bridge.s2Sessions.Wait()
	})
	return bridge
}

func TestS2RegistrationAndActionsRequireVerifiedSession(t *testing.T) {
	matrix := matrixFixture(func(method string, params, result any) error {
		t.Fatalf("unexpected Matrix RPC %s", method)
		return nil
	})
	bridge := newS2TestBridge(t, matrix)
	if registration := bridge.GetS2Registration(); !registration.OK || registration.Value.State != "unregistered" {
		t.Fatalf("initial registration = %+v", registration)
	}
	if result := bridge.ListSpaces(); result.OK || result.Reason != "REASON_DEVICE_AUTH_REQUIRED" {
		t.Fatalf("unregistered access = %+v", result)
	}
	bridge.mu.Lock()
	account := *bridge.account
	account.VerificationState = "unverified"
	bridge.setAccountLocked(&matrixAccount{Account: account, Generation: 1})
	bridge.mu.Unlock()
	if result := bridge.RegisterS2Device(); result.OK || result.Reason != "REASON_DEVICE_AUTH_REQUIRED" {
		t.Fatalf("unverified registration = %+v", result)
	}
}

func TestS2SessionEndCancelsInflightReplyAndGate(t *testing.T) {
	helper := new(core.Helper)
	bridge := newS2TestBridge(t, helper)
	started := make(chan *publishedGate, 1)
	result := make(chan S2Result[string], 1)
	go func() {
		result <- s2Call(bridge, false, func(session *s2Session) (string, error) {
			ctx, cancel := context.WithCancel(session.ctx)
			gate := &publishedGate{ctx: ctx, cancel: cancel, done: make(chan struct{})}
			go func() {
				<-ctx.Done()
				close(gate.done)
			}()
			session.gates["service"] = gate
			started <- gate
			<-session.ctx.Done()
			return "stale-result", nil
		})
	}()
	select {
	case <-t.Context().Done():
		t.Fatal("S2 action did not start")
	case <-time.After(3 * time.Second):
		t.Fatal("S2 action did not start")
	case gate := <-started:
		bridge.handleNotification(helper, core.HelperNotification{
			Method: "event.session_changed", Params: json.RawMessage(`{"loggedOut":true,"sessionGeneration":1}`),
		})
		select {
		case reply := <-result:
			if reply.OK || reply.Value != nil || reply.Reason != "REASON_DEVICE_AUTH_REQUIRED" {
				t.Fatalf("stale S2 response = %+v", reply)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("session notification did not cancel pending S2 action")
		}
		bridge.s2Sessions.Wait()
		if gate.ctx.Err() == nil || bridge.GetSnapshot().Account != nil {
			t.Fatal("a Gate or the Matrix account survived session invalidation")
		}
	}
}

func TestS2SignOutWaitsForLocalNetworkingCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	gate := &publishedGate{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	go func() {
		<-ctx.Done()
		close(gate.done)
	}()
	t.Cleanup(cancel)
	matrix := matrixFixture(func(method string, params, result any) error {
		if method != "auth.logout" {
			t.Fatalf("unexpected Matrix RPC %s", method)
		}
		if gate.ctx.Err() != nil {
			t.Fatal("Gate closed before Matrix logout resolved")
		}
		return json.Unmarshal([]byte(`{"loggedOut":true}`), result)
	})
	bridge := newS2TestBridge(t, matrix)
	s2Call(bridge, false, func(session *s2Session) (any, error) {
		session.gates["service"] = gate
		return nil, nil
	})
	if err := bridge.SignOut(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.done:
	default:
		t.Fatal("successful logout returned before local Gate cleanup")
	}
}

func attachS2TestGate(bridge *BootstrapBridge) *publishedGate {
	var gate *publishedGate
	s2Call(bridge, false, func(session *s2Session) (any, error) {
		ctx, cancel := context.WithCancel(session.ctx)
		gate = &publishedGate{ctx: ctx, cancel: cancel, done: make(chan struct{})}
		go func() {
			<-ctx.Done()
			close(gate.done)
		}()
		session.registration = S2Registration{State: "registered", DeviceRef: "device-ref"}
		session.gates["published-service"] = gate
		return nil, nil
	})
	return gate
}

func TestS2UnconfirmedSignOutClosesPublishedGateWithoutWithdrawal(t *testing.T) {
	for _, code := range []int{matrixRequestFailed, matrixAuthenticationFailed} {
		t.Run((&core.HelperRPCError{Code: code}).Error(), func(t *testing.T) {
			failure := &core.HelperRPCError{Code: code}
			bridge := newS2TestBridge(t, matrixFixture(func(method string, params, result any) error {
				if method != "auth.logout" {
					t.Fatalf("unexpected remote withdrawal RPC %s", method)
				}
				return failure
			}))
			bridge.restoring = false
			gate := attachS2TestGate(bridge)
			if err := bridge.SignOut(); !errors.Is(err, failure) {
				t.Fatalf("logout error = %v", err)
			}
			select {
			case <-gate.done:
			default:
				t.Fatal("unconfirmed Matrix logout left the Gate active")
			}
			if bridge.GetSnapshot().Account == nil {
				t.Fatal("S1 session was discarded before the logout outcome was known")
			}
			if reply := bridge.GetS2Registration(); reply.OK || reply.Reason != "REASON_DEVICE_AUTH_REQUIRED" {
				t.Fatalf("an unconfirmed logout allowed a new S2 session: %+v", reply)
			}
			bridge.mu.Lock()
			bridge.setAccountLocked(&matrixAccount{Account: *bridge.account, Generation: 2})
			bridge.mu.Unlock()
			if reply := bridge.GetS2Registration(); !reply.OK || reply.Value.State != "unregistered" {
				t.Fatalf("a fresh Matrix session could not start S2 again: %+v", reply)
			}
		})
	}
}

func TestS2WrongResetPasswordPreservesPublishedGate(t *testing.T) {
	rejected := &core.HelperRPCError{Code: matrixAuthenticationFailed}
	var businessCalls []string
	bridge := newS2TestBridge(t, matrixFixture(func(method string, params, result any) error {
		if method != "recovery.reset_identity" {
			businessCalls = append(businessCalls, method)
			return errors.New("unexpected business RPC")
		}
		return rejected
	}))
	gate := attachS2TestGate(bridge)
	if _, err := bridge.ResetCryptoIdentity("wrong-password"); !errors.Is(err, rejected) {
		t.Fatalf("reset error = %v", err)
	}
	if gate.ctx.Err() != nil || len(businessCalls) != 0 {
		t.Fatalf("wrong password affected the Gate: context %v, business calls %v", gate.ctx.Err(), businessCalls)
	}
}

func TestS2NoMatrixSessionInvalidatesAccount(t *testing.T) {
	matrix := matrixFixture(func(method string, params, result any) error {
		if method != "business.getPublicKey" {
			t.Fatalf("unexpected Matrix RPC %s", method)
		}
		return &core.HelperRPCError{Code: matrixNoSession}
	})
	bridge := newS2TestBridge(t, matrix)
	if reply := bridge.RegisterS2Device(); reply.OK || reply.Reason != "REASON_DEVICE_AUTH_REQUIRED" {
		t.Fatalf("registration with a missing Matrix session = %+v", reply)
	}
	if snapshot := bridge.GetSnapshot(); snapshot.Account != nil {
		t.Fatal("account survived helper session loss")
	}
}

func TestS2AmbiguousIdentityResetClosesNetworking(t *testing.T) {
	var lifetime context.Context
	failure := errors.New("could not finish clearing old recovery data")
	matrix := matrixFixture(func(method string, params, result any) error {
		if method != "recovery.reset_identity" || lifetime.Err() != nil {
			t.Fatalf("Matrix RPC %s began after S2 cancellation", method)
		}
		return failure
	})
	bridge := newS2TestBridge(t, matrix)
	s2Call(bridge, false, func(session *s2Session) (any, error) {
		lifetime = session.ctx
		return nil, nil
	})
	if _, err := bridge.ResetCryptoIdentity("password"); !errors.Is(err, failure) {
		t.Fatalf("identity reset error = %v", err)
	}
	if lifetime.Err() == nil {
		t.Fatal("an ambiguous identity reset left the old S2 session active")
	}
}

func TestS2InvalidEnvironmentRelayDoesNotReachWebView(t *testing.T) {
	matrix := matrixFixture(func(method string, params, result any) error {
		t.Fatalf("unexpected Matrix RPC %s", method)
		return nil
	})
	bridge := newS2TestBridge(t, matrix)
	bridge.s2Config.NetworkName = "test-network"
	bridge.s2Config.NetworkSecret = "test-secret"
	bridge.s2Config.Relay = "tcp://local:private-relay-password@relay.example.test:11010"
	s2Call(bridge, false, func(session *s2Session) (any, error) {
		session.registration = S2Registration{State: "registered", DeviceRef: "device-ref"}
		return nil, nil
	})
	reply := bridge.GetNetworkStatus()
	wire, err := jsonv2.Marshal(reply)
	if err != nil || !reply.OK || reply.Value.State != "error" || reply.Value.RelayURL != nil ||
		strings.Contains(string(wire), "private-relay-password") {
		t.Fatalf("invalid relay status = %s (%v)", wire, err)
	}
}

func TestS2SetRelayRejectsInvalidInput(t *testing.T) {
	bridge := newS2TestBridge(t, matrixFixture(func(method string, params, result any) error {
		t.Fatalf("unexpected Matrix RPC %s", method)
		return nil
	}))
	s2Call(bridge, false, func(session *s2Session) (any, error) {
		session.registration = S2Registration{State: "registered", DeviceRef: "device-ref"}
		return nil, nil
	})
	for _, relay := range []string{
		"https://relay.example.test:11010",
		"tcp://relay.example.test",
		"tcp://relay.example.test:0",
		"tcp://relay.example.test:11010/?query",
		"tcp://user:password@relay.example.test:11010",
		"tcp://relay.example.test:11010/path",
	} {
		reply := bridge.SetRelay(&relay)
		if reply.OK || reply.Reason != "REASON_INVALID_REQUEST" {
			t.Errorf("invalid relay returned reason %q", reply.Reason)
		}
	}
}

func TestS2FrozenRegistrationBlocksBusinessAndKeepsFingerprints(t *testing.T) {
	matrix := matrixFixture(func(method string, params, result any) error {
		t.Fatalf("unexpected Matrix RPC %s", method)
		return nil
	})
	bridge := newS2TestBridge(t, matrix)
	s2Call(bridge, false, func(session *s2Session) (any, error) {
		session.registration = registrationView(&v1.RegisterDeviceResponse{
			Outcome: &v1.RegisterDeviceResponse_Frozen{Frozen: &v1.AccountKeyFrozen{
				Reason: v1.Reason_REASON_ACCOUNT_KEY_FROZEN, PreviousFingerprint: "previous", CurrentFingerprint: "current",
			}},
		})
		session.recordFailure(v1.Reason_REASON_ACCOUNT_KEY_FROZEN)
		return nil, nil
	})
	if reply := bridge.ListSpaces(); reply.OK || reply.Reason != "REASON_ACCOUNT_KEY_FROZEN" {
		t.Fatalf("frozen space access = %+v", reply)
	}
	wire, err := jsonv2.Marshal(bridge.GetS2Registration())
	if want := `{"ok":true,"value":{"state":"frozen","reason":"REASON_ACCOUNT_KEY_FROZEN","previousFingerprint":"previous","currentFingerprint":"current"}}`; err != nil || string(wire) != want {
		t.Fatalf("frozen receipt = %s (%v)", wire, err)
	}
	var value any
	wire, err = jsonv2.Marshal(S2Result[any]{OK: true, Value: &value})
	if err != nil || string(wire) != `{"ok":true,"value":null}` {
		t.Fatalf("void receipt = %s (%v)", wire, err)
	}
	empty := []S2Space{}
	wire, err = jsonv2.Marshal(S2Result[[]S2Space]{OK: true, Value: &empty})
	if err != nil || string(wire) != `{"ok":true,"value":[]}` {
		t.Fatalf("empty list receipt = %s (%v)", wire, err)
	}
}
