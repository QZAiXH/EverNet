package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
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
			})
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
		if _, err := bridge.SignIn("Alice", "password"); err != nil {
			t.Fatal(err)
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

func TestBridgeSessionKeepsOnlyDisplayName(t *testing.T) {
	bridge := &BootstrapBridge{diagnostics: summarize(core.Diagnosis{
		Rust: core.RustDiagnostic{Status: core.StatusHealthy}, ControlPlane: core.ControlPlaneDiagnostic{Status: core.StatusHealthy},
	}, true)}
	if _, err := bridge.SignIn("  ", "password"); err == nil {
		t.Fatal("blank user was accepted")
	}
	if account, err := bridge.SignUp(" login-id ", "password", " "); err != nil || account.DisplayName != "login-id" {
		t.Fatalf("blank display name did not default to username: %+v, %v", account, err)
	}
	if _, err := bridge.SignIn(" 小明 ", "password"); err != nil {
		t.Fatal(err)
	}
	if bridge.GetSnapshot().Account.DisplayName != "小明" {
		t.Fatal("sign-in did not activate the local account")
	}
	bridge.SignOut()
	if _, err := bridge.SignUp("login-id", "password", " 登山者 "); err != nil {
		t.Fatal(err)
	}
	snapshot := bridge.GetSnapshot()
	snapshot.Account.DisplayName = "changed by caller"
	data, err := json.Marshal(bridge.GetSnapshot())
	if err != nil || !strings.Contains(string(data), `"displayName":"登山者"`) || strings.Contains(string(data), "login-id") || strings.Contains(string(data), "password") {
		t.Fatalf("unexpected account projection: %s (%v)", data, err)
	}
	bridge.SignOut()
	if bridge.GetSnapshot().Account != nil {
		t.Fatal("sign-out left a session")
	}
}

func TestBoundMethods(t *testing.T) {
	service := reflect.TypeFor[*BootstrapBridge]()
	var methods []string
	for i := range service.NumMethod() {
		methods = append(methods, service.Method(i).Name)
	}
	want := []string{"GetSanitizedDiagnostics", "GetSnapshot", "Retry", "SignIn", "SignOut", "SignUp"}
	if !slices.Equal(methods, want) {
		t.Fatalf("MyGo method set = %v, want %v", methods, want)
	}
}

func awaitProbe(t *testing.T, bridge *BootstrapBridge) Snapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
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
	if _, err := bridge.SignIn("Alice", "password"); err != nil {
		t.Error(err)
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

func healthyDiagnosis() core.Diagnosis {
	return core.Diagnosis{
		Rust: core.RustDiagnostic{Status: core.StatusHealthy},
		ControlPlane: core.ControlPlaneDiagnostic{
			Status: core.StatusHealthy,
			Health: core.HTTPProbe{Status: core.StatusHealthy, ElapsedMillis: 12.5},
		},
	}
}
