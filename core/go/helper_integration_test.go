package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func buildRustHelper(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "cargo", "build", "--locked", "--bin", "evernet-matrix-helper", "--message-format=json")
	build.Dir = "../rust"
	build.Env = os.Environ()
	if os.Getenv("CARGO_TARGET_DIR") == "" {
		build.Env = append(build.Env, "CARGO_TARGET_DIR="+t.TempDir())
	}
	output, err := build.Output()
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
		helper := startRustHelper(t, binary, core.HelperOptions{})
		ping, err := helper.Ping(t.Context())
		if err != nil || !ping.Pong || ping.Version != "0.1.0" || ping.IPCProtocolVersion != "0.1.0" {
			t.Fatalf("ping = %+v, %v", ping, err)
		}
		capabilities, err := helper.Capabilities(t.Context())
		if err != nil || capabilities.MatrixEngine != "skeleton" || capabilities.IPCProtocolVersion != "0.1.0" ||
			strings.Join(capabilities.Methods, ",") != "system.ping,system.capabilities,system.shutdown" {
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
