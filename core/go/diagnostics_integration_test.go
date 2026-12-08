package core_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func checkBootstrapDiagnostics(t *testing.T, binary string) {
	helper := startRustHelper(t, binary, core.HelperOptions{})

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
					case "/secret-token/v1/capabilities":
						fmt.Fprint(w, `{"transport":"http","push":["ws","sse"],"capabilities":["health","files","secret-token","https://secret-token.invalid"]}`)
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
			if report.GoHost.Status != core.StatusHealthy || report.GoHost.GoVersion == "" || report.Rust.Status != core.StatusHealthy ||
				report.Rust.MatrixEngine != "skeleton" || report.Rust.Ping.ElapsedMillis <= 0 || report.Rust.Capabilities.ElapsedMillis <= 0 {
				t.Fatalf("native probes = %+v, %+v", report.GoHost, report.Rust)
			}
			if tt.status != 0 && (report.ControlPlane.CapabilitiesProbe.Status != core.StatusHealthy || report.ControlPlane.Transport != "http") {
				t.Fatalf("capabilities = %+v", report.ControlPlane)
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
			if err != nil || strings.Contains(string(payload), "secret-token") || strings.Contains(string(payload), "retry later") {
				t.Fatalf("report leaked native details: %s, %v", payload, err)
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
				case "/v1/capabilities":
					fmt.Fprint(w, tt.body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			report := core.Diagnose(t.Context(), helper, server.URL, time.Second)
			probe := report.ControlPlane.CapabilitiesProbe
			if report.Status != core.StatusDegraded || report.ControlPlane.Status != core.StatusDegraded ||
				report.ControlPlane.Health.Status != core.StatusHealthy || probe.Status != core.StatusDegraded ||
				probe.ErrorKind != core.HTTPIncompatibleCapabilities || probe.Reason != tt.reason {
				t.Fatalf("report = %+v", report)
			}
		})
	}

	t.Run("rust_fault_is_error_even_with_live_control_plane", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/health":
				fmt.Fprint(w, healthJSON)
			case "/v1/capabilities":
				fmt.Fprint(w, capabilitiesJSON)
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
		if report.Status != core.StatusError || report.Rust.Status != core.StatusError || report.ControlPlane.Status != core.StatusHealthy {
			t.Fatalf("report = %+v", report)
		}
		if missing := core.Diagnose(t.Context(), nil, "", time.Second); missing.Status != core.StatusError || missing.Rust.Ping.ErrorKind != "not_running" {
			t.Fatalf("missing helper = %+v", missing)
		}
	})
}
