package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func checkRustProbes(t *testing.T, rust core.RustDiagnostic, status core.DiagnosticStatus, kind string) {
	t.Helper()
	for name, probe := range map[string]core.RustProbe{"ping": rust.Ping, "capabilities": rust.Capabilities} {
		ms := probe.ElapsedMillis
		if rust.Status != status || probe.Status != status || probe.ErrorKind != kind ||
			ms < 0 || math.IsNaN(ms) || math.IsInf(ms, 0) {
			t.Fatalf("%s: expected %s (%q), got %+v", name, status, kind, rust)
		}
	}
}

func checkBootstrapDiagnostics(t *testing.T, binary string) {
	helper := startRustHelper(t, binary, core.HelperOptions{})

	t.Run("expired helper deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		report := core.Diagnose(ctx, helper, "", time.Second)
		checkRustProbes(t, report.Rust, core.StatusError, "timeout")
	})

	// Drop each accepted connection before a response. The listener retains its port.
	unreachable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer unreachable.Close()

	for _, tt := range []struct {
		name, endpoint, healthBody string
		status                     int
		want, httpLayer            core.DiagnosticStatus
		healthError                core.HTTPErrorKind
	}{
		{"healthy", "", healthJSON, 200, core.StatusHealthy, core.StatusHealthy, ""},
		{"http_503", "", unavailableJSON, 503, core.StatusDegraded, core.StatusDegraded, core.HTTPStatus},
		{"http_200_not_ready", "", strings.Replace(healthJSON, `"ready":true`, `"ready":false`, 1), 200, core.StatusDegraded, core.StatusDegraded, ""},
		{"http_302", "", "", 302, core.StatusDegraded, core.StatusDegraded, core.HTTPRedirect},
		{"unreachable", unreachable.URL, "", 0, core.StatusDegraded, core.StatusDegraded, core.HTTPNetwork},
		{"unconfigured", "", "", 0, core.StatusUnconfigured, core.StatusUnconfigured, ""},
		{"illegal_url", "https://user:secret-token@invalid", "", 0, core.StatusError, core.StatusError, core.HTTPInvalidURL},
		{"non_loopback_http", "http://127.0.0.1.evil.com", "", 0, core.StatusError, core.StatusError, core.HTTPInvalidURL},
	} {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := tt.endpoint
			if tt.status != 0 {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/secret-token/v1/health":
						w.Header().Set("Location", "/target")
						w.WriteHeader(tt.status)
						fmt.Fprint(w, tt.healthBody)
					case "/secret-token/v1/bootstrap":
						fmt.Fprint(w, `{"transport":"http","push":["ws","sse"],"capabilities":["health","files","secret-token","https://secret-token.invalid"],"defaultHomeserverUrl":"https://matrix.example/private","serverDisplayName":"private display name","accountRecoveryGuidance":"private recovery guidance"}`)
					default:
						t.Error("unexpected probe path")
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				endpoint = server.URL + "/secret-token"
			}
			report := core.Diagnose(t.Context(), helper, endpoint, time.Second)
			if report.Status != tt.want || report.ControlPlane.Status != tt.httpLayer || report.ControlPlane.Health.ErrorKind != tt.healthError {
				t.Fatalf("report = %+v", report)
			}
			rust := report.Rust
			checkRustProbes(t, rust, core.StatusHealthy, "")
			if report.GoHost.Status != core.StatusHealthy || report.GoHost.GoVersion == "" ||
				rust.Version != "0.1.0" || rust.IPCProtocolVersion != "0.2.0" ||
				rust.MatrixEngine != "matrix-sdk-0.20.0" || rust.SecretStore == "" || rust.SQLCipherVersion == "" ||
				!slices.Contains(rust.Methods, "recovery.claim_one_time_key") {
				t.Fatalf("native probes = %+v, %+v", report.GoHost, report.Rust)
			}
			if tt.status != 0 && (report.ControlPlane.BootstrapProbe.Status != core.StatusHealthy || report.ControlPlane.Transport != "http") {
				t.Fatalf("bootstrap = %+v", report.ControlPlane)
			}
			if tt.name == "healthy" && (!reflect.DeepEqual(report.ControlPlane.ComponentVersions, map[string]string{"control-plane": "0.1.2"}) ||
				!reflect.DeepEqual(report.ControlPlane.Capabilities, []string{"health", "files"}) ||
				!reflect.DeepEqual(report.ControlPlane.Push, []string{"ws", "sse"})) {
				t.Fatalf("incomplete control plane summary: %+v", report.ControlPlane)
			}
			if tt.status == 503 && (report.ControlPlane.Health.HTTPStatus != 503 || report.ControlPlane.Health.Reason != "REASON_UNAVAILABLE") {
				t.Fatalf("structured error = %+v", report.ControlPlane.Health)
			}
			payload, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			for _, private := range []string{"secret-token", "retry later", "matrix.example", "private display name", "private recovery guidance", "capabilitiesProbe"} {
				if strings.Contains(string(payload), private) {
					t.Errorf("report exposed %q: %s", private, payload)
				}
			}
		})
	}

	for _, tt := range []struct{ name, body, reason string }{
		{"grpc_push", `{"transport":"http","push":["grpc"]}`, "grpc_advertised"},
		{"mixed_case_grpc", `{"transport":"http","push":["ws","sse","gRPC"]}`, "grpc_advertised"},
		{"grpc_capability", `{"transport":"http","push":["ws","sse"],"capabilities":["gRPC"]}`, "grpc_advertised"},
		{"wrong_transport", `{"transport":"grpc","push":["ws","sse"]}`, "unsupported_transport"},
		{"duplicate_ws_missing_sse", `{"transport":"http","push":["ws","ws"]}`, "required_push_modes_missing"},
		{"uppercase_push", `{"transport":"http","push":["WS","SSE"]}`, "unsupported_push_mode"},
		{"uppercase_alias", `{"transport":"http","push":["ws","sse","WS"]}`, "unsupported_push_mode"},
		{"unknown_push", `{"transport":"http","push":["ws","sse","secret-token"]}`, "unsupported_push_mode"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/health":
					fmt.Fprint(w, healthJSON)
				case "/v1/bootstrap":
					fmt.Fprint(w, tt.body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			report := core.Diagnose(t.Context(), helper, server.URL, time.Second)
			probe := report.ControlPlane.BootstrapProbe
			if report.Status != core.StatusDegraded || report.ControlPlane.Status != core.StatusDegraded ||
				report.ControlPlane.Health.Status != core.StatusHealthy || probe.Status != core.StatusDegraded ||
				probe.ErrorKind != core.HTTPInvalidBootstrapConfig || probe.Reason != tt.reason || report.ControlPlane.ServerConfigInvalid {
				t.Fatalf("report = %+v", report)
			}
		})
	}

	for _, test := range []struct {
		name, body, customURL, reason string
		status                        core.DiagnosticStatus
		invalidConfig                 bool
	}{
		{name: "missing default", body: missingDefaultJSON, status: core.StatusError, invalidConfig: true, reason: "default_homeserver_missing"},
		{name: "invalid default", body: invalidDefaultJSON, status: core.StatusError, invalidConfig: true, reason: "invalid_default_homeserver_url"},
		{name: "invalid override cannot cover missing default", body: missingDefaultJSON, customURL: "http://unsafe.example", status: core.StatusError, invalidConfig: true, reason: "default_homeserver_missing"},
		{name: "override covers missing default", body: missingDefaultJSON, customURL: "https://custom.example/private", status: core.StatusHealthy},
		{name: "override covers invalid default", body: invalidDefaultJSON, customURL: "https://custom.example/private", status: core.StatusHealthy},
		{name: "override still requires HTTP transport", body: `{"transport":"other","push":["ws","sse"]}`, customURL: "https://custom.example", reason: "unsupported_transport", status: core.StatusDegraded},
		{name: "override still rejects gRPC", body: `{"transport":"http","push":["ws","sse"],"capabilities":["gRpC"]}`, customURL: "https://custom.example", reason: "grpc_advertised", status: core.StatusDegraded},
		{name: "override still requires both push modes", body: `{"transport":"http","push":["ws"]}`, customURL: "https://custom.example", reason: "required_push_modes_missing", status: core.StatusDegraded},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/health":
					fmt.Fprint(w, healthJSON)
				case "/v1/bootstrap":
					fmt.Fprint(w, test.body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			report := core.DiagnoseWithOptions(t.Context(), helper, server.URL, time.Second, core.DiagnoseOptions{CustomHomeserverURL: test.customURL})
			plane := report.ControlPlane
			if report.Status != test.status || plane.Status != test.status || plane.Health.Status != core.StatusHealthy ||
				plane.BootstrapProbe.Status != test.status || plane.ServerConfigInvalid != test.invalidConfig || plane.BootstrapProbe.Reason != test.reason {
				t.Fatalf("report = %+v", report)
			}
			payload, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			for _, private := range []string{"secret-token", "matrix.example", "custom.example", "unsafe.example", server.URL} {
				if strings.Contains(string(payload), private) {
					t.Errorf("report exposed %q: %s", private, payload)
				}
			}
			if strings.Contains(string(payload), `"serverConfigInvalid":true`) != test.invalidConfig || !strings.Contains(string(payload), `"bootstrapProbe":`) {
				t.Errorf("incorrect diagnostic JSON: %s", payload)
			}
		})
	}

	t.Run("rust_fault_is_error_even_with_live_control_plane", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/health":
				fmt.Fprint(w, healthJSON)
			case "/v1/bootstrap":
				fmt.Fprint(w, bootstrapJSON)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		process, err := os.FindProcess(helper.PID())
		if err != nil {
			t.Fatal(err)
		}
		defer process.Release()
		if err := process.Kill(); err != nil {
			t.Fatal(err)
		}
		waitForExit(t, helper, core.ErrHelperExited)
		report := core.Diagnose(t.Context(), helper, server.URL, time.Second)
		checkRustProbes(t, report.Rust, core.StatusError, "not_running")
		if report.Status != core.StatusError || report.ControlPlane.Status != core.StatusHealthy {
			t.Fatalf("report = %+v", report)
		}
		missing := core.Diagnose(t.Context(), nil, "", time.Second)
		checkRustProbes(t, missing.Rust, core.StatusError, "not_running")
		if missing.Status != core.StatusError {
			t.Fatalf("missing helper = %+v", missing)
		}
	})
}
