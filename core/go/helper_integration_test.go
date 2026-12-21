package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func buildRustHelper(t *testing.T) string {
	t.Helper()
	if binary := os.Getenv("EVERNET_TEST_HELPER_BIN"); binary != "" {
		if _, err := os.Stat(binary); err != nil {
			t.Fatalf("EVERNET_TEST_HELPER_BIN: %v", err)
		}
		return binary
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "cargo", "build", "--locked", "--bin", "evernet-matrix-helper", "--message-format=json")
	build.Dir = "../rust"
	build.Env = os.Environ()
	if os.Getenv("CARGO_TARGET_DIR") == "" {
		target := os.Getenv("EVERNET_TEST_HELPER_TARGET_DIR")
		if target == "" {
			target = filepath.Join(os.TempDir(), "evernet-matrix-helper-target")
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatalf("create helper cargo cache: %v", err)
		}
		build.Env = append(build.Env, "CARGO_TARGET_DIR="+target)
	}
	output, err := build.CombinedOutput()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Log(string(exit.Stderr))
		}
		t.Fatalf("build helper: %v\n%s", err, output)
	}
	for line := range strings.SplitSeq(string(output), "\n") {
		var artifact struct {
			Reason     string
			Executable string
			Target     struct{ Name string }
		}
		if json.Unmarshal([]byte(line), &artifact) == nil && artifact.Reason == "compiler-artifact" &&
			artifact.Target.Name == "evernet-matrix-helper" && artifact.Executable != "" {
			return artifact.Executable
		}
	}
	t.Fatal("cargo did not report the helper executable")
	return ""
}

func startRustHelper(t *testing.T, path string, opts core.HelperOptions) *core.Helper {
	t.Helper()
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 6 * time.Second
	}
	helper, err := core.StartHelper(t.Context(), path, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = helper.Close() })
	return helper
}

func TestGoRustSubprocess(t *testing.T) {
	binary := buildRustHelper(t)
	t.Run("ping_capabilities_and_shutdown", func(t *testing.T) {
		helper := startRustHelper(t, binary, core.HelperOptions{RequestTimeout: 6 * time.Second})
		ping, err := helper.Ping(t.Context())
		if err != nil || !ping.Pong || ping.Version != "0.1.0" || ping.IPCProtocolVersion != "0.2.0" {
			t.Fatalf("ping = %+v, %v, helper events = %v", ping, err, helper.Logs())
		}
		capabilities, err := helper.Capabilities(t.Context())
		if err != nil || capabilities.MatrixEngine != "matrix-sdk-0.20.0" || capabilities.IPCProtocolVersion != "0.2.0" ||
			capabilities.SQLCipherVersion == "" || capabilities.SecretStore == "" ||
			!strings.Contains(strings.Join(capabilities.Methods, ","), "recovery.claim_one_time_key") {
			t.Fatalf("capabilities = %+v, %v", capabilities, err)
		}
		if err := helper.Close(); err != nil {
			t.Fatal(err)
		}
		waitForExit(t, helper, nil)
		logs := helper.Logs()
		if len(logs) != 2 || logs[0].Event != "started" || logs[1].Event != "shutdown" {
			t.Fatalf("logs = %+v", logs)
		}
	})
	t.Run("s3_methods_reach_real_helper_and_require_session", func(t *testing.T) {
		helper := startRustHelper(t, binary, core.HelperOptions{})
		capabilities, err := helper.Capabilities(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var status json.RawMessage
		if err := helper.Call(t.Context(), "session.status", nil, &status); err != nil || string(status) != "null" {
			t.Fatal("expected null status without an active session", err)
		}
		for _, method := range []string{"matrix.capabilities", "contact.card", "room.invites", "room.confirm_members", "room.restore_local", "message.status"} {
			if !slices.Contains(capabilities.MessagingMethods, method) {
				t.Fatalf("missing real Helper capability %s", method)
			}
			var reply json.RawMessage
			err := helper.Call(t.Context(), method, map[string]any{"session_generation": 1}, &reply)
			var rejected *core.HelperRPCError
			if !errors.As(err, &rejected) || rejected.Code != -32002 || len(reply) != 0 {
				t.Fatalf("%s without a session = %s, %v", method, reply, err)
			}
		}
	})
	t.Run("s4_file_methods_reach_real_helper_and_require_session", func(t *testing.T) {
		helper := startRustHelper(t, binary, core.HelperOptions{})
		capabilities, err := helper.Capabilities(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		wantMethods := []string{
			"file.get_encryption_key", "file.sign_encryption_key_binding", "file.verify_peer_device_binding",
			"file.unwrap_key_envelope", "file.put_transfer", "file.get_transfer", "file.list_transfers",
			"file.delete_transfer", "file.put_cache", "file.touch_cache", "file.list_cache", "file.delete_cache",
			"file.put_key", "file.get_key", "file.revoke_key", "file.put_revocation_state",
			"file.get_revocation_state", "file.put_policy", "file.get_policy",
		}
		if !slices.Equal(capabilities.FileMethods, wantMethods) {
			t.Fatalf("FileMethods = %v, want %v", capabilities.FileMethods, wantMethods)
		}
		for _, method := range wantMethods {
			var reply json.RawMessage
			err := helper.Call(t.Context(), method, map[string]any{"session_generation": 1}, &reply)
			var rejected *core.HelperRPCError
			if !errors.As(err, &rejected) || rejected.Code != -32002 || len(reply) != 0 {
				t.Fatalf("%s without a session = %s, %v", method, reply, err)
			}
		}
		store := core.NewHelperS4RevocationStore(helper)
		err = store.Put(t.Context(), core.S4FileState{
			"stream": "global", "cursor": "1", "snapshot_cursor": "1", "head_cursor": "1",
			"snapshot": core.S4FileState{},
		})
		var rejected *core.HelperRPCError
		if !errors.As(err, &rejected) || rejected.Code != -32002 {
			t.Fatalf("HelperS4RevocationStore RPC = %v", err)
		}
	})
	t.Run("homeserver_probe_roundtrip", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			if request.Header.Get("Authorization") != "" {
				t.Error("probe sent authorization")
			}
			switch request.URL.Path {
			case "/_matrix/client/versions":
				fmt.Fprint(writer, `{"versions":["v1.16"]}`)
			case "/_matrix/client/v3/register":
				var body map[string]any
				decodeErr := json.NewDecoder(request.Body).Decode(&body)
				auth, _ := body["auth"].(map[string]any)
				if request.Method != http.MethodPost || decodeErr != nil || body["inhibit_login"] != true ||
					body["password"] != nil || body["username"] != nil || len(auth) != 1 || auth["session"] != "" {
					t.Error("unexpected registration probe body")
				}
				writer.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(writer, `{"flows":[{"stages":["m.login.dummy"]}],"session":"fixture-session"}`)
			default:
				t.Errorf("unexpected Matrix probe path: %s", request.URL.Path)
				writer.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()
		helper := startRustHelper(t, binary, core.HelperOptions{})
		var result struct {
			Mode   string     `json:"registrationMode"`
			Stages [][]string `json:"uiaaStages"`
		}
		if err := helper.Call(t.Context(), "auth.probe_homeserver", map[string]string{"homeserverUrl": server.URL}, &result); err != nil {
			t.Fatal(err)
		}
		if result.Mode != "open" || len(result.Stages) != 1 || len(result.Stages[0]) != 1 || result.Stages[0][0] != "m.login.dummy" {
			t.Fatalf("registration probe result = %+v", result)
		}
	})
	t.Run("direct_parent_eof_reaps_real_helper", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdin.Close()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		if err := stdin.Close(); err != nil {
			t.Error(err)
		}
		if err := cmd.Wait(); err != nil || cmd.ProcessState.ExitCode() != 0 {
			t.Fatalf("helper failed to exit cleanly on EOF: %v", err)
		}
		assertReaped(t, pid)
	})
	t.Run("host_context_cancellation_reaps_helper", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		helper, err := core.StartHelper(ctx, binary, core.HelperOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = helper.Close() })
		cancel()
		waitForExit(t, helper, nil)
	})
	t.Run("start_failure_is_safe", func(t *testing.T) {
		_, err := core.StartHelper(t.Context(), filepath.Join(t.TempDir(), "secret-not-found"), core.HelperOptions{})
		if !errors.Is(err, core.ErrHelperStart) || strings.Contains(err.Error(), "secret-not-found") {
			t.Fatalf("start error = %v", err)
		}
	})
	checkHelperProcessFailures(t, binary)
	t.Run("bootstrap_diagnostics", func(t *testing.T) { checkBootstrapDiagnostics(t, binary) })
}

func waitForExit(t *testing.T, helper *core.Helper, want error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := helper.Wait(ctx); !errors.Is(err, want) {
		t.Fatalf("Wait = %v, want %v", err, want)
	}
	assertReaped(t, helper.PID())
}
