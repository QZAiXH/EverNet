package bootstrap

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func TestControlPlaneURL(t *testing.T) {
	for _, test := range []struct {
		name, input, expected string
		present, valid        bool
	}{
		{name: "default", expected: "http://127.0.0.1:8080", valid: true},
		{name: "override", input: "https://service.example/base", expected: "https://service.example/base", present: true, valid: true},
		{name: "local override", input: "http://localhost:8123", expected: "http://localhost:8123", present: true, valid: true},
		{name: "empty override", present: true},
		{name: "invalid scheme", input: "file:///private/location", present: true},
		{name: "remote http", input: "http://service.example", present: true},
		{name: "credentials", input: "https://name:secret@service.example", present: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			endpoint, valid := controlPlaneURL(func(key string) (string, bool) {
				if key != "EVERNET_CONTROL_PLANE_URL" {
					t.Fatalf("lookup key = %q", key)
				}
				return test.input, test.present
			}, "")
			if endpoint != test.expected || valid != test.valid {
				t.Fatalf("controlPlaneURL = %q, %t", endpoint, valid)
			}
		})
	}
}

func TestBridgeProbesAndRetriesWithoutExposingRawDiagnostics(t *testing.T) {
	const private = "/private/bootstrap/access-token"
	const homeserver = "https://matrix.example" + private
	var healthReady atomic.Bool
	var defaultHomeserver atomic.Value
	defaultHomeserver.Store(homeserver)
	var bootstrapCalls atomic.Int32
	var holdNextBootstrap atomic.Bool
	inFlight := make(chan struct{})
	releaseResponse := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected bootstrap request: %s %s", r.Method, r.URL.Path)
		}
		switch r.URL.Path {
		case "/v1/health":
			if healthReady.Load() {
				fmt.Fprintf(w, `{"ready":true,"serverTime":"2026-12-08T00:00:00Z","protocolVersion":"0.2.0","componentVersions":{"untrustedKey":"1.2.3","control-plane":"0.1.2","gateway":%q}}`, private)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, `{"message":%q,"reason":%q}`, private, private)
		case "/v1/bootstrap":
			bootstrapCalls.Add(1)
			endpoint := defaultHomeserver.Load()
			if holdNextBootstrap.Swap(false) {
				close(inFlight)
				select {
				case <-releaseResponse:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprintf(w, `{"transport":"http","push":["ws","sse"],"capabilities":[%q],"defaultHomeserverUrl":%q,"serverDisplayName":"private display name","accountRecoveryGuidance":"private recovery guidance"}`, private, endpoint)
		default:
			t.Errorf("unexpected bootstrap path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	t.Setenv("EVERNET_CONTROL_PLANE_URL", server.URL)
	bridge, stop := Start(t.Context(), filepath.Join(t.TempDir(), "private-helper"))
	defer stop()

	first := awaitProbe(t, bridge)
	if first.LocalCore != core.StatusError || first.Service != core.StatusDegraded || first.Account != nil {
		t.Fatalf("initial snapshot = %+v", first)
	}
	if _, err := bridge.SignIn("Alice", "password"); err == nil {
		t.Fatal("failed probe allowed sign-in")
	}
	healthReady.Store(true)
	if !bridge.Retry().Checking {
		t.Fatal("retry did not report checking")
	}
	if next := awaitProbe(t, bridge); next.Service != core.StatusHealthy || next.LocalCore != core.StatusError {
		t.Fatalf("retried snapshot = %+v", next)
	}
	data, err := json.Marshal(bridge.GetSanitizedDiagnostics())
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"appVersion":"0.1.0-s0a"`, `"clientVersion":"0.1.0-s0a"`, `"connectionState":"core-error"`, `"protocolVersion":"0.2.0"`, `"control-plane":"0.1.2"`, `"diagnosticsText":`} {
		if !strings.Contains(string(data), fragment) {
			t.Errorf("diagnostics missing %s: %s", fragment, data)
		}
	}
	for _, forbidden := range []string{private, "untrustedKey", "gateway", "latencyMillis", "private display name", "private recovery guidance", "serverConfigInvalid"} {
		if strings.Contains(string(data), forbidden) {
			t.Errorf("diagnostics exposed %q: %s", forbidden, data)
		}
	}

	t.Run("server_configuration", func(t *testing.T) {
		defaultHomeserver.Store("")
		bridge := &BootstrapBridge{diagnostics: summarize(core.Diagnosis{}, true), recheck: make(chan struct{}, 1)}
		bridge.diagnostics.Checking = true
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		defer func() { cancel(); <-done }()
		go func() {
			defer close(done)
			bridge.run(ctx, func() managedHelper { return &fixtureHelper{} }, func(managedHelper) core.Diagnosis {
				report := core.Diagnose(ctx, nil, server.URL, probeTimeout)
				report.Rust = healthyDiagnosis().Rust
				return report
			})
		}()

		assertConfigError := func(snapshot Snapshot) {
			t.Helper()
			if !snapshot.ServerConfigInvalid || snapshot.Configuration != "valid" || snapshot.Service != core.StatusError || snapshot.ConnectionState != "offline" ||
				!strings.Contains(snapshot.DiagnosticsText, `"serverConfigInvalid": true`) || snapshot.Account != nil {
				t.Fatalf("server configuration snapshot = %+v", snapshot)
			}
			if strings.Contains(snapshot.DiagnosticsText, private) {
				t.Fatal("server configuration snapshot exposed private data")
			}
			if _, err := bridge.SignIn("Alice", "password"); err == nil {
				t.Error("server configuration error allowed sign-in")
			}
			if _, err := bridge.SignUp("Alice", "password", "Alice"); err == nil {
				t.Error("server configuration error allowed sign-up")
			}
		}
		assertConfigError(awaitProbe(t, bridge))
		defaultHomeserver.Store("http://matrix.example" + private)
		if snapshot := bridge.Retry(); !snapshot.Checking || snapshot.ConnectionState != "offline" {
			t.Fatalf("retry snapshot = %+v", snapshot)
		}
		assertConfigError(awaitProbe(t, bridge))

		callsBeforeRetry := bootstrapCalls.Load()
		defaultHomeserver.Store("")
		holdNextBootstrap.Store(true)
		bridge.Retry()
		select {
		case <-inFlight:
		case <-time.After(probeTimeout):
			t.Fatal("retry did not reach the in-flight bootstrap handler")
		}
		defaultHomeserver.Store(homeserver)
		for range 3 {
			if snapshot := bridge.Retry(); !snapshot.Checking {
				t.Fatalf("in-flight retry snapshot = %+v", snapshot)
			}
		}
		close(releaseResponse)
		if snapshot := awaitProbe(t, bridge); snapshot.ServerConfigInvalid || snapshot.ConnectionState != "online" || snapshot.Service != core.StatusHealthy ||
			strings.Contains(snapshot.DiagnosticsText, "serverConfigInvalid") {
			t.Fatalf("recovered snapshot = %+v", snapshot)
		}
		if calls := bootstrapCalls.Load() - callsBeforeRetry; calls != 2 {
			t.Fatalf("bootstrap calls = %d, want one in-flight and one follow-up", calls)
		}
		if _, err := bridge.SignIn("Alice", "password"); err == nil {
			t.Fatal("probe fixture without a Matrix RPC implementation authenticated")
		}
	})
}

func TestInvalidOverrideSurfacesConfigurationState(t *testing.T) {
	t.Setenv("EVERNET_CONTROL_PLANE_URL", "file:///private/bootstrap")
	bridge, stop := Start(t.Context(), "")
	defer stop()
	if result := bridge.Retry(); result.Configuration != "invalid" || result.Service != core.StatusError || result.Checking ||
		strings.Contains(result.DiagnosticsText, "serverConfigInvalid") {
		t.Fatalf("invalid configuration snapshot = %+v", result)
	}
	select {
	case <-bridge.recheck:
		t.Fatal("invalid configuration queued a retry")
	default:
	}
	if _, err := bridge.SignUp("Alice", "password", "Alice"); err == nil {
		t.Fatal("invalid configuration allowed sign-up")
	}
}

func TestBridgeProjectsMatrixSessionAndPreservesItWhenLogoutFails(t *testing.T) {
	const homeserver = "https://matrix.example"
	const password = "private-password-marker"
	const key = "private-recovery-key-marker"
	const mxid = "@login-id:matrix.example"
	const device = "MATRIX-DEVICE"
	logoutError := &core.HelperRPCError{Code: -32001}
	var logoutCalls int
	bridge := &BootstrapBridge{diagnostics: summarize(core.Diagnosis{
		Rust: core.RustDiagnostic{Status: core.StatusHealthy}, ControlPlane: core.ControlPlaneDiagnostic{Status: core.StatusHealthy},
	}, true), homeserver: Homeserver{DefaultURL: homeserver, DisplayName: "private-server-name", RecoveryGuidance: "private-recovery-guidance"}}
	bridge.matrix = matrixFixture(func(method string, params any, result any) error {
		switch method {
		case "auth.register":
			fields := params.(map[string]string)
			if fields["homeserverUrl"] != homeserver || fields["username"] != "login-id" ||
				fields["displayName"] != "login-id" || fields["registrationToken"] != "" {
				t.Fatal("legacy SignUp did not forward the expected fields")
			}
			return json.Unmarshal([]byte(`{"mxid":"`+mxid+`","deviceId":"`+device+`","displayName":"login-id","verificationState":"verified","needsRecoveryPrompt":true,"recoveryKey":"`+key+`"}`), result)
		case "auth.logout":
			logoutCalls++
			if logoutCalls == 1 {
				return logoutError
			}
			return json.Unmarshal([]byte(`{"loggedOut":true}`), result)
		case "recovery.claim_one_time_key":
			return json.Unmarshal([]byte(`{"recoveryKey":"`+key+`"}`), result)
		default:
			t.Fatalf("unexpected RPC %s", method)
			return nil
		}
	})
	if _, err := bridge.SignIn("  ", "password"); err == nil {
		t.Fatal("blank user was accepted")
	}
	if account, err := bridge.SignUp(" login-id ", password, " "); err != nil || account.DisplayName != "login-id" || account.MXID != mxid {
		t.Fatalf("blank display name did not default to username: %+v, %v", account, err)
	}
	if _, err := bridge.SetCustomHomeserver("https://other.example"); err == nil {
		t.Fatal("changed server during an active session")
	}
	if claimed, err := bridge.ClaimOneTimeRecoveryKey("ticket"); err != nil || claimed != key {
		t.Fatal("claim did not pass the recovery key directly to the caller")
	}
	if dismissed, err := bridge.DismissFirstDeviceRecoveryPrompt(); err != nil || dismissed.Account.NeedsRecoveryPrompt {
		t.Fatal("first-device prompt remained visible")
	}
	snapshot := bridge.GetSnapshot()
	snapshot.Account.DisplayName = "changed by caller"
	data, err := json.Marshal(bridge.GetSnapshot())
	if err != nil || !strings.Contains(string(data), `"displayName":"login-id"`) || strings.Contains(string(data), key) || strings.Contains(string(data), password) {
		t.Fatal("unsafe snapshot or shared account reference")
	}
	data, err = json.Marshal(bridge.GetSanitizedDiagnostics())
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{key, password, homeserver, mxid, device, "private-server-name", "private-recovery-guidance"} {
		if strings.Contains(string(data), value) {
			t.Fatal("diagnostic exposed private data")
		}
	}
	if err := bridge.SignOut(); !errors.Is(err, logoutError) || bridge.GetSnapshot().Account == nil {
		t.Fatal("remote logout failure did not preserve the active session")
	}
	if err := bridge.SignOut(); err != nil || bridge.GetSnapshot().Account != nil {
		t.Fatal("sign-out left a session")
	}
}

type matrixFixture func(string, any, any) error

func TestSignOutRetriesAfterSessionEndNotification(t *testing.T) {
	source := new(core.Helper)
	bridge := &BootstrapBridge{}
	bridge.setAccountLocked(&matrixAccount{Account: Account{MXID: "@alice:example.test", DeviceID: "D"}, Generation: 1})
	cleanupError := &core.HelperRPCError{Code: -32014}
	var logoutCalls int
	var fixture matrixFixture
	fixture = func(method string, _ any, result any) error {
		if method != "auth.logout" {
			t.Fatalf("unexpected RPC %s", method)
		}
		logoutCalls++
		if logoutCalls == 1 {
			bridge.matrix = source
			bridge.handleNotification(source, core.HelperNotification{
				Method: "event.session_changed",
				Params: json.RawMessage(`{"sessionGeneration":1,"loggedOut":true,"cleanupPending":true}`),
			})
			bridge.matrix = fixture
			return cleanupError
		}
		return json.Unmarshal([]byte(`{"loggedOut":true}`), result)
	}
	bridge.matrix = fixture
	if err := bridge.SignOut(); !errors.Is(err, cleanupError) || bridge.GetSnapshot().Account != nil {
		t.Fatalf("cleanup failure = %v, account = %+v", err, bridge.GetSnapshot().Account)
	}
	if err := bridge.SignOut(); err != nil || logoutCalls != 2 {
		t.Fatalf("retry = %v, logout calls = %d, want 2", err, logoutCalls)
	}
	if err := bridge.SignOut(); err != nil || logoutCalls != 2 {
		t.Fatalf("completed sign-out = %v, logout calls = %d, want 2", err, logoutCalls)
	}
}

func TestVerificationBurstFixtureProjectsToTheActiveSession(t *testing.T) {
	params, err := os.ReadFile("../../../core/go/testdata/verification-updated.json")
	if err != nil {
		t.Fatal(err)
	}
	source := new(core.Helper)
	bridge := &BootstrapBridge{matrix: source}
	bridge.setAccountLocked(&matrixAccount{Account: Account{MXID: "@alice:example.test", DeviceID: "D"}, Generation: 1})
	bridge.handleNotification(source, core.HelperNotification{Method: "event.verification_updated", Params: params})
	state := bridge.GetSnapshot().ActiveVerification
	if state == nil || state.FlowID != "test-flow" || state.Stage != "requested" {
		t.Fatalf("burst fixture projected to %+v, want requested test-flow", state)
	}
}

func TestSnapshotSequenceFollowsHostCaptureAcrossMethods(t *testing.T) {
	source := new(core.Helper)
	bridge := &BootstrapBridge{matrix: source}
	bridge.setAccountLocked(&matrixAccount{Account: Account{MXID: "@fixture:example.test", DeviceID: "A"}, Generation: 1})
	bridge.setVerificationLocked(VerificationState{FlowID: "current", Stage: "requested"})
	retry := bridge.Retry()
	bridge.handleNotification(source, core.HelperNotification{Method: "event.verification_updated",
		Params: json.RawMessage(`{"sessionGeneration":1,"flowId":"current","stage":"cancelled"}`)})
	fresh := bridge.GetSnapshot()
	if retry.SnapshotSequence == 0 || fresh.SnapshotSequence <= retry.SnapshotSequence ||
		fresh.SessionRevision != retry.SessionRevision || retry.ActiveVerification.Stage != "requested" ||
		fresh.ActiveVerification.Stage != "cancelled" {
		t.Fatalf("unexpected captures: retry %+v, fresh %+v", retry.ActiveVerification, fresh.ActiveVerification)
	}
}

func TestVerificationProjectionKeepsInitiatorAndCurrentFlow(t *testing.T) {
	source := new(core.Helper)
	bridge := &BootstrapBridge{matrix: source}
	bridge.setAccountLocked(&matrixAccount{Account: Account{MXID: "@fixture:example.test", DeviceID: "A"}, Generation: 2})
	deliver := func(params string) {
		bridge.handleNotification(source, core.HelperNotification{Method: "event.verification_updated", Params: json.RawMessage(params)})
	}
	deliver(`{"sessionGeneration":2,"flowId":"incoming","stage":"requested"}`)
	deliver(`{"sessionGeneration":2,"flowId":"incoming","stage":"ready"}`)
	if flow := bridge.GetSnapshot().ActiveVerification; flow == nil || flow.InitiatedHere || flow.Stage != "ready" {
		t.Fatal("responder lost its role after accepting the request")
	}
	deliver(`{"sessionGeneration":2,"flowId":"incoming","stage":"cancelled"}`)
	deliver(`{"sessionGeneration":2,"flowId":"retry","stage":"created"}`)
	deliver(`{"sessionGeneration":2,"flowId":"retry","stage":"ready"}`)
	deliver(`{"sessionGeneration":2,"flowId":"incoming","stage":"cancelled"}`)
	deliver(`{"sessionGeneration":2,"flowId":"retry","stage":"created"}`)
	if flow := bridge.GetSnapshot().ActiveVerification; flow == nil || !flow.InitiatedHere || flow.FlowID != "retry" || flow.Stage != "ready" {
		t.Fatal("a stale notification replaced or regressed the retry flow")
	}
}

func TestRecoveryRevealRequiresVerifiedSessionAndRejectsLateKey(t *testing.T) {
	bridge := &BootstrapBridge{}
	account := Account{MXID: "@fixture:example.test", DeviceID: "A", VerificationState: "verified"}
	bridge.setAccountLocked(&matrixAccount{Account: account, Generation: 1})
	calls := 0
	bridge.matrix = matrixFixture(func(method string, params, result any) error {
		calls++
		switch method {
		case "recovery.setup":
			return json.Unmarshal([]byte(`{"revealToken":"synthetic-reveal-ticket"}`), result)
		case "recovery.claim_one_time_key":
			bridge.setAccountLocked(&matrixAccount{Account: account, Generation: 2})
			return json.Unmarshal([]byte(`{"recoveryKey":"synthetic-recovery-key"}`), result)
		default:
			t.Fatal("unexpected recovery operation")
			return nil
		}
	})
	ticket, err := bridge.SetupRecoveryKey()
	if err != nil || ticket.RevealToken == "" {
		t.Fatal("verified session did not get a reveal ticket")
	}
	if key, err := bridge.ClaimOneTimeRecoveryKey(ticket.RevealToken); key != "" || !errors.Is(err, errMatrixSessionEnded) {
		t.Fatal("claim did not discard a key after session replacement")
	}
	account.VerificationState = "unverified"
	bridge.setAccountLocked(&matrixAccount{Account: account, Generation: 2})
	if _, err := bridge.ResetRecoveryKey(); !errors.Is(err, errMatrixSessionEnded) || calls != 2 {
		t.Fatal("unverified session reached the helper for rotation")
	}
	for _, output := range []any{bridge.GetSnapshot(), bridge.GetSanitizedDiagnostics()} {
		body, err := json.Marshal(output)
		if err != nil || strings.Contains(string(body), "synthetic-") || strings.Contains(string(body), "revealToken") {
			t.Fatal("a snapshot or diagnostic included recovery data")
		}
	}
}

func TestRevocationProjectionRejectsStaleAccounts(t *testing.T) {
	current, previous := new(core.Helper), new(core.Helper)
	bridge := &BootstrapBridge{matrix: current}
	account := func(generation uint64) *matrixAccount {
		return &matrixAccount{
			Account:    Account{MXID: "@alice:example.test", DeviceID: "D", NeedsRecoveryPrompt: true},
			Generation: generation,
		}
	}
	deliver := func(source *core.Helper, method string, params any) {
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		bridge.handleNotification(source, core.HelperNotification{Method: method, Params: raw})
	}
	end := func(source *core.Helper, generation uint64) {
		deliver(source, "event.session_changed", map[string]any{"sessionGeneration": generation, "loggedOut": true})
	}
	assertSignedOut := func() {
		t.Helper()
		if snapshot := bridge.GetSnapshot(); snapshot.Account != nil || snapshot.ActiveVerification != nil {
			t.Fatalf("signed-out snapshot retained session state: %+v", snapshot)
		}
	}

	end(current, 1)
	bridge.setAccountLocked(account(1))
	assertSignedOut()

	bridge.setAccountLocked(account(2))
	end(previous, 2)
	end(current, 1)
	deliver(current, "event.verification_updated", map[string]any{"sessionGeneration": 2, "flowId": "flow", "stage": "ready"})
	if snapshot := bridge.GetSnapshot(); snapshot.Account == nil || snapshot.ActiveVerification == nil {
		t.Fatal("old Helper or generation cleared the active session")
	}
	end(current, 2)
	deliver(current, "event.session_changed", account(2))
	deliver(current, "event.backup_state_changed", map[string]any{"sessionGeneration": 2, "backupState": "enabled"})
	deliver(current, "event.verification_updated", map[string]any{"sessionGeneration": 2, "flowId": "flow", "stage": "done"})
	bridge.setAccountLocked(account(2))
	assertSignedOut()

	bridge.setAccountLocked(account(3))
	if snapshot := bridge.GetSnapshot(); snapshot.Account == nil || !snapshot.Account.NeedsRecoveryPrompt {
		t.Fatal("new login did not establish a fresh account projection")
	}
}

func TestTrustDowngradeRejectsInFlightRecoveryAndClearsDoneFlow(t *testing.T) {
	bridge := &BootstrapBridge{}
	verified := matrixAccount{Account: Account{
		MXID: "@alice:example.test", DeviceID: "D", VerificationState: "verified",
	}, Generation: 1}
	bridge.setAccountLocked(&verified)
	bridge.setVerificationLocked(VerificationState{FlowID: "previous", Stage: "done"})
	before := bridge.GetSnapshot()
	bridge.matrix = matrixFixture(func(method string, _ any, result any) error {
		if method != "recovery.reset_identity" {
			t.Fatalf("unexpected RPC: %s", method)
		}
		downgraded := verified
		downgraded.VerificationState = "unverified"
		bridge.mu.Lock()
		bridge.setAccountLocked(&downgraded)
		bridge.mu.Unlock()
		*result.(*matrixAccount) = verified
		return nil
	})
	if _, err := bridge.ResetCryptoIdentity("synthetic-password"); !errors.Is(err, errMatrixSessionEnded) {
		t.Fatalf("stale recovery result: %v", err)
	}
	snapshot := bridge.GetSnapshot()
	if snapshot.Account.VerificationState != "unverified" || snapshot.SessionRevision <= before.SessionRevision ||
		snapshot.ActiveVerification != nil {
		t.Fatalf("downgrade was not retained: %+v", snapshot)
	}
}

func TestVerificationReplyCannotRestoreFlowAfterTrustDowngrade(t *testing.T) {
	for _, replyStage := range []string{"confirmed", "done"} {
		t.Run(replyStage, func(t *testing.T) {
			bridge := &BootstrapBridge{}
			session := matrixAccount{Account: Account{
				MXID: "@fixture:example.test", DeviceID: "A", VerificationState: "verified",
			}, Generation: 1}
			bridge.setAccountLocked(&session)
			bridge.setVerificationLocked(VerificationState{FlowID: "old", Stage: "keys_exchanged"})
			bridge.matrix = matrixFixture(func(method string, _ any, result any) error {
				bridge.mu.Lock()
				defer bridge.mu.Unlock()
				bridge.setVerificationLocked(VerificationState{FlowID: "old", Stage: "done"})
				downgraded := session
				downgraded.VerificationState = "unverified"
				bridge.setAccountLocked(&downgraded)
				*result.(*VerificationState) = VerificationState{FlowID: "old", Stage: replyStage}
				return nil
			})

			_, err := bridge.ConfirmSasVerification("old")
			snapshot := bridge.GetSnapshot()
			if err == nil || snapshot.ActiveVerification != nil || snapshot.Account.VerificationState != "unverified" {
				t.Fatalf("late %s reply restored a flow after downgrade: %+v, error %v", replyStage, snapshot.ActiveVerification, err)
			}
		})
	}
}

func TestVerificationReplyCannotReplaceNewerIncomingFlow(t *testing.T) {
	bridge := &BootstrapBridge{}
	bridge.setAccountLocked(&matrixAccount{Account: Account{MXID: "@fixture:example.test", DeviceID: "A"}, Generation: 1})
	bridge.setVerificationLocked(VerificationState{FlowID: "previous", Stage: "cancelled"})
	bridge.matrix = matrixFixture(func(method string, _ any, result any) error {
		bridge.mu.Lock()
		defer bridge.mu.Unlock()
		bridge.setVerificationLocked(VerificationState{FlowID: "incoming", Stage: "requested"})
		*result.(*VerificationState) = VerificationState{FlowID: "older-request", Stage: "created"}
		return nil
	})

	_, err := bridge.RequestSelfVerification()
	if flow := bridge.GetSnapshot().ActiveVerification; err == nil || flow == nil || flow.FlowID != "incoming" {
		t.Fatalf("late request replaced the incoming flow: %+v, error %v", flow, err)
	}
}

func TestVerificationReplyKeepsTerminalFlow(t *testing.T) {
	bridge := &BootstrapBridge{}
	bridge.setAccountLocked(&matrixAccount{Account: Account{MXID: "@fixture:example.test", DeviceID: "A"}, Generation: 1})
	bridge.setVerificationLocked(VerificationState{FlowID: "current", Stage: "keys_exchanged"})
	bridge.matrix = matrixFixture(func(method string, _ any, result any) error {
		bridge.mu.Lock()
		defer bridge.mu.Unlock()
		bridge.setVerificationLocked(VerificationState{FlowID: "current", Stage: "done"})
		*result.(*VerificationState) = VerificationState{FlowID: "current", Stage: "cancelled"}
		return nil
	})

	state, err := bridge.CancelVerification("current")
	if err != nil || state.Stage != "done" || bridge.GetSnapshot().ActiveVerification.Stage != "done" {
		t.Fatalf("late cancellation changed a completed flow: %+v, error %v", state, err)
	}
}

func TestVerificationReplyAcceptsCompletionWithTrustUpgrade(t *testing.T) {
	for _, notified := range []bool{false, true} {
		testName := "reply_projects_done"
		if notified {
			testName = "notification_projects_done"
		}
		t.Run(testName, func(t *testing.T) {
			bridge := &BootstrapBridge{}
			session := matrixAccount{Account: Account{
				MXID: "@fixture:example.test", DeviceID: "A", VerificationState: "unverified",
			}, Generation: 1}
			bridge.setAccountLocked(&session)
			bridge.setVerificationLocked(VerificationState{FlowID: "current", Stage: "keys_exchanged", InitiatedHere: true})
			bridge.matrix = matrixFixture(func(method string, _ any, result any) error {
				bridge.mu.Lock()
				defer bridge.mu.Unlock()
				replyStage := "done"
				if notified {
					bridge.setVerificationLocked(VerificationState{FlowID: "current", Stage: "done"})
					replyStage = "confirmed"
				}
				upgraded := session
				upgraded.VerificationState = "verified"
				bridge.setAccountLocked(&upgraded)
				*result.(*VerificationState) = VerificationState{FlowID: "current", Stage: replyStage}
				return nil
			})

			state, err := bridge.ConfirmSasVerification("current")
			snapshot := bridge.GetSnapshot()
			if err != nil || state.Stage != "done" || !state.InitiatedHere ||
				snapshot.ActiveVerification == nil || snapshot.ActiveVerification.Stage != "done" ||
				snapshot.Account.VerificationState != "verified" {
				t.Fatalf("successful SAS completion was lost: %+v, error %v", state, err)
			}
		})
	}
}

func TestDevicesChangedProjectsRevisionForCurrentHelper(t *testing.T) {
	current, previous := new(core.Helper), new(core.Helper)
	bridge := &BootstrapBridge{matrix: current}
	bridge.setAccountLocked(&matrixAccount{Account: Account{MXID: "@alice:example.test", DeviceID: "D"}, Generation: 1})
	before := bridge.GetSnapshot()
	event := core.HelperNotification{Method: "event.devices_changed", Params: json.RawMessage(`{}`)}
	bridge.handleNotification(previous, event)
	if bridge.GetSnapshot().DevicesRevision != before.DevicesRevision {
		t.Fatal("old Helper invalidated the current device list")
	}
	bridge.handleNotification(current, event)
	if snapshot := bridge.GetSnapshot(); snapshot.DevicesRevision != before.DevicesRevision+1 ||
		snapshot.SessionRevision != before.SessionRevision {
		t.Fatal("current Helper did not invalidate just the device list")
	}
}

func (fixture matrixFixture) Call(_ context.Context, method string, params, result any) error {
	return fixture(method, params, result)
}

func TestBoundMethods(t *testing.T) {
	service := reflect.TypeFor[*BootstrapBridge]()
	var methods []string
	for i := range service.NumMethod() {
		methods = append(methods, service.Method(i).Name)
	}
	data, err := os.ReadFile("testdata/bridge-methods.txt")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Fields(string(data))
	slices.Sort(want)
	if !slices.Equal(methods, want) {
		t.Fatalf("MyGo method set = %v, want %v", methods, want)
	}
}

const probeWait = 3 * time.Second

func awaitProbe(t *testing.T, bridge *BootstrapBridge) Snapshot {
	t.Helper()
	return awaitProbeWithin(t, bridge, probeWait)
}

func awaitProbeWithin(t *testing.T, bridge *BootstrapBridge, timeout time.Duration) Snapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if snapshot := bridge.GetSnapshot(); !snapshot.Checking {
			return snapshot
		}
		select {
		case <-ctx.Done():
			t.Fatal("bootstrap probe did not finish")
		case <-ticker.C:
		}
	}
}

type fixtureHelper struct {
	closeErr error
	reaped   atomic.Bool
}

func (h *fixtureHelper) Close() error { return h.closeErr }
func (h *fixtureHelper) Reaped() bool { return h.reaped.Load() }

func TestBridgeDelaysAuthenticationUntilBothProbesAreHealthy(t *testing.T) {
	bridge := &BootstrapBridge{diagnostics: summarize(core.Diagnosis{}, true), recheck: make(chan struct{}, 1)}
	probeStarted := make(chan struct{})
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		bridge.run(ctx, func() managedHelper { return &fixtureHelper{} }, func(managedHelper) core.Diagnosis {
			close(probeStarted)
			select {
			case <-ctx.Done():
				return core.Diagnosis{}
			case <-release:
				return healthyDiagnosis()
			}
		})
	}()
	select {
	case <-probeStarted:
	case <-time.After(time.Second):
		t.Fatal("probe did not start")
	}
	if snapshot := bridge.GetSnapshot(); snapshot.ConnectionState != "connecting" || !snapshot.Checking {
		t.Fatalf("snapshot during probe = %+v", snapshot)
	}
	if _, err := bridge.SignIn("Alice", "password"); err == nil {
		t.Error("sign-in succeeded during the probe")
	}
	if _, err := bridge.SignUp("Alice", "password", ""); err == nil {
		t.Error("sign-up succeeded during the probe")
	}
	close(release)
	snapshot := awaitProbe(t, bridge)
	if snapshot.ConnectionState != "online" || snapshot.LatencyMillis == nil || *snapshot.LatencyMillis != 12.5 {
		t.Fatalf("ready snapshot = %+v", snapshot)
	}
	var summary DiagnosticSummary
	if err := json.Unmarshal([]byte(snapshot.DiagnosticsText), &summary); err != nil || summary.ConnectionState != "online" || summary.ClientVersion != clientVersion {
		t.Fatalf("formatted consumer summary = %+v (%v)", summary, err)
	}
	if _, err := bridge.SignIn("Alice", "password"); err == nil {
		t.Error("healthy probes alone authenticated without a Matrix RPC")
	}
}

func TestBridgeRetainsUnreapedHelperAcrossRetries(t *testing.T) {
	bridge := &BootstrapBridge{diagnostics: summarize(core.Diagnosis{}, true), recheck: make(chan struct{}, 1)}
	bridge.diagnostics.Checking = true
	previous := &fixtureHelper{closeErr: core.ErrHelperReap}
	replacement := &fixtureHelper{}
	var starts atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		bridge.run(ctx, func() managedHelper {
			if starts.Add(1) == 1 {
				return previous
			}
			return replacement
		}, func(helper managedHelper) core.Diagnosis {
			report := healthyDiagnosis()
			if helper != replacement {
				report.Rust.Status = core.StatusError
			}
			return report
		})
	}()
	assertUnreaped := func(snapshot Snapshot) {
		t.Helper()
		if !snapshot.HelperUnreaped || snapshot.ConnectionState != "core-error" || starts.Load() != 1 {
			t.Fatalf("unreaped snapshot = %+v, starts = %d", snapshot, starts.Load())
		}
	}
	assertUnreaped(awaitProbe(t, bridge))
	bridge.Retry()
	assertUnreaped(awaitProbe(t, bridge))
	previous.reaped.Store(true)
	bridge.Retry()
	if snapshot := awaitProbe(t, bridge); snapshot.HelperUnreaped || snapshot.ConnectionState != "online" || starts.Load() != 2 {
		t.Fatalf("reaped snapshot = %+v, starts = %d", snapshot, starts.Load())
	}
}

type matrixFixtureHelper struct {
	fixtureHelper
	matrixFixture
}

func TestBridgeRetainsPendingLogoutAcrossHelperReplacement(t *testing.T) {
	for _, confirmedBy := range []string{"restore", "logout"} {
		t.Run(confirmedBy, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			bridge := &BootstrapBridge{
				ctx: ctx, diagnostics: summarize(core.Diagnosis{}, true), recheck: make(chan struct{}, 1),
			}
			bridge.diagnostics.Checking = true
			source := new(core.Helper)
			bridge.matrix = source
			bridge.setAccountLocked(&matrixAccount{Account: Account{MXID: "@alice:example.test", DeviceID: "D"}, Generation: 1})
			bridge.handleNotification(source, core.HelperNotification{
				Method: "event.session_changed",
				Params: json.RawMessage(`{"sessionGeneration":1,"loggedOut":true,"cleanupPending":true}`),
			})

			previous := &fixtureHelper{closeErr: core.ErrHelperReap}
			cleanupError := &core.HelperRPCError{Code: -32014}
			var cleanupAvailable atomic.Bool
			var logoutCalls int
			replacement := &matrixFixtureHelper{matrixFixture: func(method string, _ any, result any) error {
				switch method {
				case "auth.restore_session":
					if cleanupAvailable.Load() {
						return json.Unmarshal([]byte(`null`), result)
					}
					return cleanupError
				case "auth.logout":
					logoutCalls++
					if cleanupAvailable.Load() {
						return json.Unmarshal([]byte(`{"loggedOut":true}`), result)
					}
					return cleanupError
				default:
					return fmt.Errorf("unexpected test RPC %s", method)
				}
			}}
			done := make(chan struct{})
			defer func() { cancel(); <-done }()
			go func() {
				defer close(done)
				bridge.run(ctx, func() managedHelper {
					if previous.Reaped() {
						return replacement
					}
					return previous
				}, func(helper managedHelper) core.Diagnosis {
					report := healthyDiagnosis()
					if helper != replacement {
						report.Rust.Status = core.StatusError
					}
					return report
				})
			}()
			if snapshot := awaitProbe(t, bridge); !snapshot.HelperUnreaped {
				t.Fatal("original Helper was not awaiting reap")
			}
			previous.reaped.Store(true)
			bridge.Retry()
			if snapshot := awaitProbe(t, bridge); snapshot.HelperUnreaped || snapshot.LocalCore != core.StatusHealthy || snapshot.Account != nil {
				t.Fatalf("replacement snapshot = %+v", snapshot)
			}
			if err := bridge.SignOut(); !errors.Is(err, cleanupError) || logoutCalls != 1 {
				t.Fatalf("retry while replacement restore failed = %v, logout RPCs = %d, want storage error and 1 RPC", err, logoutCalls)
			}
			cleanupAvailable.Store(true)
			wantCalls := 1
			if confirmedBy == "restore" {
				bridge.Retry()
				awaitProbe(t, bridge)
			} else {
				if err := bridge.SignOut(); err != nil {
					t.Fatal(err)
				}
				wantCalls++
			}
			if err := bridge.SignOut(); err != nil || logoutCalls != wantCalls {
				t.Fatalf("confirmed cleanup = %v, logout RPCs = %d, want %d", err, logoutCalls, wantCalls)
			}
		})
	}
}

func TestSignOutRetriesCleanupWithoutNotifications(t *testing.T) {
	for _, scenario := range []string{"replacement", "fresh-host", "unknown-outcome", "unknown-unconfirmed"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			bridge := &BootstrapBridge{ctx: ctx, recheck: make(chan struct{}, 1)}
			bridge.diagnostics.Checking = true
			pending := &core.HelperRPCError{Code: -32014}
			var replace, allowCleanup atomic.Bool
			var restoreCalls, logoutCalls atomic.Int32
			original := &matrixFixtureHelper{matrixFixture: func(method string, _ any, result any) error {
				switch method {
				case "auth.restore_session":
					return json.Unmarshal([]byte(`{"mxid":"@alice:example.test","deviceId":"A","sessionGeneration":1}`), result)
				case "auth.logout":
					logoutCalls.Add(1)
					if scenario != "replacement" {
						return core.ErrHelperExited
					}
					return pending
				default:
					return fmt.Errorf("unexpected original RPC %s", method)
				}
			}}
			replacement := &matrixFixtureHelper{matrixFixture: func(method string, _ any, result any) error {
				switch method {
				case "auth.restore_session":
					restoreCalls.Add(1)
					if scenario == "unknown-unconfirmed" {
						if allowCleanup.Load() {
							return json.Unmarshal([]byte(`null`), result)
						}
						return core.ErrHelperExited
					}
					return pending
				case "auth.logout":
					logoutCalls.Add(1)
					if allowCleanup.Load() {
						return json.Unmarshal([]byte(`{"loggedOut":true}`), result)
					}
					return pending
				default:
					return fmt.Errorf("unexpected replacement RPC %s", method)
				}
			}}
			fresh := scenario == "fresh-host"
			replace.Store(fresh)
			done := make(chan struct{})
			defer func() { cancel(); <-done }()
			go func() {
				defer close(done)
				bridge.run(ctx, func() managedHelper {
					if replace.Load() {
						return replacement
					}
					return original
				}, func(helper managedHelper) core.Diagnosis {
					report := healthyDiagnosis()
					if helper == original && replace.Load() {
						report.Rust.Status = core.StatusError
					}
					return report
				})
			}()
			initial := awaitProbe(t, bridge)
			if !fresh {
				if initial.Account == nil {
					t.Fatal("original Helper did not restore the account")
				}
				want := error(pending)
				if scenario != "replacement" {
					want = core.ErrHelperExited
				}
				if err := bridge.SignOut(); !errors.Is(err, want) {
					t.Fatalf("first SignOut = %v, want %v", err, want)
				}
				replace.Store(true)
				bridge.Retry()
				awaitProbe(t, bridge)
				bridge.Retry()
				awaitProbe(t, bridge)
			}
			if restoreCalls.Load() == 0 {
				t.Fatal("replacement did not attempt restore")
			}
			before := logoutCalls.Load()
			if scenario == "unknown-unconfirmed" {
				if err := bridge.SignOut(); !errors.Is(err, core.ErrHelperExited) || logoutCalls.Load() != before {
					t.Fatalf("SignOut with unverified outcome = %v, logout RPCs = %d", err, logoutCalls.Load())
				}
				allowCleanup.Store(true)
				bridge.Retry()
				awaitProbe(t, bridge)
				if err := bridge.SignOut(); err != nil || logoutCalls.Load() != before {
					t.Fatalf("SignOut after empty restore = %v, logout RPCs = %d", err, logoutCalls.Load())
				}
				return
			}
			for attempt := int32(1); attempt <= 2; attempt++ {
				if err := bridge.SignOut(); !errors.Is(err, pending) || logoutCalls.Load() != before+attempt {
					t.Fatalf("pending SignOut %d = %v, logout RPCs = %d", attempt, err, logoutCalls.Load())
				}
			}
			allowCleanup.Store(true)
			if err := bridge.SignOut(); err != nil || logoutCalls.Load() != before+3 || bridge.GetSnapshot().Account != nil {
				t.Fatalf("confirmed SignOut = %v, logout RPCs = %d", err, logoutCalls.Load())
			}
		})
	}
}

func TestFreshHostSignOutRequiresConfirmedRestore(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		restoreError error
	}{
		{name: "profile-lock", restoreError: &core.HelperRPCError{Code: -32003}},
		{name: "lost-reply", restoreError: core.ErrHelperExited},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			bridge := &BootstrapBridge{ctx: ctx, recheck: make(chan struct{}, 1)}
			bridge.diagnostics.Checking = true
			pending := &core.HelperRPCError{Code: -32014}
			var profileAvailable, cleanupAvailable atomic.Bool
			var logoutCalls int
			helper := &matrixFixtureHelper{matrixFixture: func(method string, _ any, result any) error {
				switch method {
				case "auth.restore_session":
					if profileAvailable.Load() {
						return pending
					}
					return scenario.restoreError
				case "auth.logout":
					logoutCalls++
					if cleanupAvailable.Load() {
						return json.Unmarshal([]byte(`{"loggedOut":true}`), result)
					}
					return pending
				default:
					return fmt.Errorf("unexpected test RPC %s", method)
				}
			}}
			done := make(chan struct{})
			defer func() { cancel(); <-done }()
			go func() {
				defer close(done)
				bridge.run(ctx, func() managedHelper { return helper }, func(managedHelper) core.Diagnosis {
					return healthyDiagnosis()
				})
			}()
			if snapshot := awaitProbe(t, bridge); snapshot.Account != nil {
				t.Fatal("unconfirmed restore projected an account")
			}
			for range 2 {
				if err := bridge.SignOut(); !errors.Is(err, scenario.restoreError) || logoutCalls != 0 {
					t.Fatalf("unconfirmed SignOut = %v, logout RPCs = %d", err, logoutCalls)
				}
			}
			profileAvailable.Store(true)
			if err := bridge.SignOut(); !errors.Is(err, pending) || logoutCalls != 1 {
				t.Fatalf("SignOut after confirming pending cleanup = %v, logout RPCs = %d", err, logoutCalls)
			}
			cleanupAvailable.Store(true)
			if err := bridge.SignOut(); err != nil || logoutCalls != 2 {
				t.Fatalf("SignOut after cleanup became available = %v, logout RPCs = %d", err, logoutCalls)
			}
			if err := bridge.SignOut(); err != nil || logoutCalls != 2 {
				t.Fatalf("repeated SignOut = %v, logout RPCs = %d", err, logoutCalls)
			}
		})
	}
}

func TestSignOutConfirmsSessionAfterLostAuthenticationReply(t *testing.T) {
	for _, auth := range []struct {
		method string
		call   func(*BootstrapBridge) (Account, error)
	}{
		{"auth.login", func(bridge *BootstrapBridge) (Account, error) {
			return bridge.SignIn("alice", "fixture-password")
		}},
		{"auth.register", func(bridge *BootstrapBridge) (Account, error) {
			return bridge.SignUp("alice", "fixture-password", "Alice")
		}},
	} {
		for _, outcome := range []struct {
			name  string
			saved bool
		}{{"saved", true}, {"no-session", false}} {
			t.Run(auth.method+"/"+outcome.name, func(t *testing.T) {
				bridge := &BootstrapBridge{
					sessionAdmission: sessionAdmission{logout: logoutNeedsRestore},
					homeserver:       Homeserver{DefaultURL: "https://matrix.example"},
					diagnostics:      summarize(healthyDiagnosis(), true),
				}
				var sessionSaved, loseRestoreReply bool
				bridge.matrix = matrixFixture(func(method string, _ any, result any) error {
					switch method {
					case auth.method:
						sessionSaved = outcome.saved
						loseRestoreReply = true
						return context.DeadlineExceeded
					case "auth.restore_session":
						if loseRestoreReply {
							loseRestoreReply = false
							return context.DeadlineExceeded
						}
						if sessionSaved {
							return json.Unmarshal([]byte(`{"mxid":"@alice:matrix.example","deviceId":"A","sessionGeneration":1}`), result)
						}
						return json.Unmarshal([]byte(`null`), result)
					case "auth.logout":
						if !sessionSaved {
							t.Fatal("logout RPC sent without a session")
						}
						sessionSaved = false
						return json.Unmarshal([]byte(`{"loggedOut":true}`), result)
					default:
						t.Fatalf("unexpected test RPC %s", method)
						return nil
					}
				})
				if err := bridge.SignOut(); err != nil {
					t.Fatalf("initial SignOut with no session = %v", err)
				}
				if _, err := auth.call(bridge); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("authentication with lost reply = %v", err)
				}
				if err := bridge.SignOut(); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("SignOut with unconfirmed session = %v, want deadline exceeded", err)
				}
				if err := bridge.SignOut(); err != nil || sessionSaved || bridge.GetSnapshot().Account != nil {
					t.Fatalf("confirmed SignOut = %v, saved session = %t", err, sessionSaved)
				}
				if err := bridge.SignOut(); err != nil {
					t.Fatalf("repeated SignOut = %v", err)
				}
			})
		}
	}
}

func healthyDiagnosis() core.Diagnosis {
	return core.Diagnosis{
		Rust: core.RustDiagnostic{Status: core.StatusHealthy},
		ControlPlane: core.ControlPlaneDiagnostic{
			Status: core.StatusHealthy,
			Health: core.HTTPProbe{Status: core.StatusHealthy, ElapsedMillis: 12.5},
		},
	}
}

func TestDesktopPersistentDiagnostics(t *testing.T) {
	root := t.TempDir()
	t.Setenv("EVERNET_DATA_DIR", root)
	t.Setenv("EVERNET_PROFILE_ID", "diagnostic-test")
	t.Setenv("EVERNET_CONTROL_PLANE_URL", "http://127.0.0.1:1")
	bridge, stop := Start(t.Context(), "")
	defer stop()
	awaitProbe(t, bridge)
	if _, err := bridge.ProbeHomeserver(); err == nil {
		t.Fatal("accepted empty homeserver")
	}
	bridge.mu.Lock()
	bridge.homeserver.DefaultURL = "https://private-host.example"
	bridge.matrix = matrixFixture(func(string, any, any) error { return &core.HelperRPCError{Code: -32001} })
	bridge.mu.Unlock()
	if _, err := bridge.ProbeHomeserver(); err == nil {
		t.Fatal("expected probe error")
	}
	for component, markers := range map[string][]string{
		"host":        {"helper_path_missing", "not_running", "invalid_url", `"rpc_code":-32001`},
		"system-mesh": {"recover"},
		"easytier":    {"recover"},
		"rust-helper": {"startup"},
	} {
		data, err := os.ReadFile(filepath.Join(root, "logs", "diagnostic-test", component+".log"))
		if err != nil || strings.Contains(string(data), "private-host") {
			t.Fatalf("%s: %v", component, err)
		}
		for _, marker := range markers {
			if !strings.Contains(string(data), marker) {
				t.Errorf("missing %s in %s", marker, data)
			}
		}
	}
}

func TestProbeLocalFailureCategories(t *testing.T) {
	bridge := newBootstrapBridge(t.Context(), true)
	bridge.homeserver.DefaultURL = "https://private-host.example"
	for _, want := range []string{"helper_unavailable", "keyring_locked"} {
		if want == "keyring_locked" {
			bridge.keyringLocked.Store(true)
			bridge.matrix = matrixFixture(func(string, any, any) error { t.Fatal("called locked helper"); return nil })
		}
		if _, err := bridge.ProbeHomeserver(); err == nil {
			t.Fatal("expected local rejection")
		}
		data, err := bridge.diagnosticBundle(false)
		if err != nil {
			t.Fatal(err)
		}
		archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		summary, err := fs.ReadFile(archive, "summary.json")
		if err != nil || !bytes.Contains(summary, []byte(`"probeError":"`+want+`"`)) {
			t.Fatalf("missing %s: %s %v", want, summary, err)
		}
	}
}

// StartHelper owns both streams. Handle its requests before the test runner starts.
func init() {
	fault := os.Getenv("EVERNET_TEST_RETRY_HELPER")
	if os.Getenv("EVERNET_HELPER_PARENT_PID") == "" || fault == "" {
		return
	}
	if fault == "early-exit" {
		os.Exit(7)
	}
	in := json.NewDecoder(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for {
		var request struct {
			ID     uint64
			Method string
		}
		if in.Decode(&request) != nil {
			os.Exit(1)
		}
		var result any
		switch request.Method {
		case "system.ping":
			if fault == "ping-timeout" {
				continue
			}
			result = map[string]any{"pong": true, "version": "0.1.0", "ipcProtocolVersion": "0.2.0"}
		case "system.capabilities":
			if fault == "incompatible" {
				result = map[string]string{"ipcProtocolVersion": "0.1.0"}
				break
			}
			result = map[string]any{
				"matrixEngine": "matrix-sdk-0.20.0", "ipcProtocolVersion": "0.2.0",
				"sqlcipherVersion": "4.0", "secretStore": "unsupported",
				"methods": []string{
					"system.ping", "system.capabilities", "system.shutdown",
					"auth.probe_homeserver", "auth.restore_session", "auth.login", "auth.register", "auth.logout",
					"session.status", "devices.list", "devices.confirm_password", "devices.delete", "devices.retry_delete",
					"verification.request_self", "verification.accept", "verification.start_sas",
					"verification.confirm_sas", "verification.mismatch_sas", "verification.cancel",
					"recovery.setup", "recovery.reset_key", "recovery.claim_one_time_key",
					"recovery.recover_with_key", "recovery.reset_identity",
				},
			}
		case "auth.restore_session":
		case "system.shutdown":
			result = map[string]bool{"shutdown": true}
		default:
			os.Exit(2)
		}
		if out.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}) != nil {
			os.Exit(3)
		}
		if request.Method == "system.shutdown" {
			os.Exit(0)
		}
	}
}

func TestDesktopHelperRetry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			fmt.Fprint(w, `{"ready":true,"serverTime":"2026-12-08T00:00:00Z","protocolVersion":"0.2.0","componentVersions":{"control-plane":"0.1.2"}}`)
		case "/v1/bootstrap":
			fmt.Fprint(w, `{"transport":"http","push":["ws","sse"],"capabilities":[],"defaultHomeserverUrl":"https://matrix.example"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("EVERNET_CONTROL_PLANE_URL", server.URL)
	t.Setenv("EVERNET_PROFILE_ID", "retry")
	t.Setenv("EVERNET_DESKTOP_DEV", "")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, fault := range []string{"missing", "early-exit", "ping-timeout", "incompatible"} {
		t.Run(fault, func(t *testing.T) {
			root, install := t.TempDir(), t.TempDir()
			t.Setenv("EVERNET_DATA_DIR", root)
			t.Setenv("EVERNET_TEST_RETRY_HELPER", fault)
			override := binary
			if fault == "missing" {
				override = ""
			}
			bridge, stop, err := StartDesktop(t.Context(), install, override, "")
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			if s := awaitProbe(t, bridge); s.LocalCore != core.StatusError || s.ConnectionState != "core-error" || s.HelperUnreaped {
				t.Fatalf("initial core=%s state=%s unreaped=%t", s.LocalCore, s.ConnectionState, s.HelperUnreaped)
			}
			logPath := filepath.Join(root, "logs", "retry", "host.log")
			if fault == "missing" {
				line := awaitHelperEvent(t, logPath, "path", 1, `"err_kind":"helper_path_missing"`)
				var fields map[string]any
				key := "os_errno"
				if runtime.GOOS == "windows" {
					key = "win32_err"
				}
				if err := json.Unmarshal([]byte(line), &fields); err != nil || fields[key] != float64(syscall.ENOENT) {
					t.Fatalf("missing discovery error: %s", line)
				}
				if elapsed, ok := fields["dur_ms"].(float64); !ok || elapsed < 0 {
					t.Fatalf("missing discovery duration: %s", line)
				}
				name := "evernet-matrix-helper"
				if filepath.Ext(binary) == ".exe" {
					name += ".exe"
				}
				executable, err := os.ReadFile(binary)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(install, name), executable, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				// StartHelper records the exit code only after waiting for the child.
				awaitHelperEvent(t, logPath, "exit", 1, `"exit_code":`)
				switch fault {
				case "early-exit":
					awaitHelperEvent(t, logPath, "exit", 1, `"exit_code":7`)
				case "ping-timeout":
					awaitHelperEvent(t, logPath, "ping", 0, `"err_kind":"timeout"`)
				case "incompatible":
					awaitHelperEvent(t, logPath, "capabilities", 0, `"err_kind":"ipc_error"`)
				}
			}
			t.Setenv("EVERNET_TEST_RETRY_HELPER", "healthy")
			retryWait := probeWait
			if fault == "missing" && runtime.GOOS == "windows" {
				// Spawning the freshly copied executable alone can take three seconds.
				retryWait = 10 * time.Second
			}
			bridge.Retry()
			if s := awaitProbeWithin(t, bridge, retryWait); s.LocalCore != core.StatusHealthy || s.ConnectionState != "online" || s.HelperUnreaped {
				t.Fatalf("retry: core=%s state=%s unreaped=%t", s.LocalCore, s.ConnectionState, s.HelperUnreaped)
			}
			awaitHelperEvent(t, logPath, "spawn", 2, `"outcome":"ok"`)
		})
	}
}

func TestHelperEventMatchesExactAttempt(t *testing.T) {
	line := `{"op":"helper","stage":"spawn","attempt":10,"outcome":"ok"}`
	if !matchesHelperEvent(line, "spawn", 10, `"outcome":"ok"`) || matchesHelperEvent(line, "spawn", 1, `"outcome":"ok"`) {
		t.Fatal("attempt 10 must match only its own launch")
	}
}

func matchesHelperEvent(line, stage string, attempt int, marker string) bool {
	var event struct {
		Op, Stage string
		Attempt   int
	}
	return json.Unmarshal([]byte(line), &event) == nil && event.Op == "helper" &&
		event.Stage == stage && event.Attempt == attempt && strings.Contains(line, marker)
}

// The error snapshot can precede completion of helper shutdown.
func awaitHelperEvent(t *testing.T, path, stage string, attempt int, marker string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if matchesHelperEvent(line, stage, attempt, marker) {
				return line
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing helper %s attempt %d %s", stage, attempt, marker)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
