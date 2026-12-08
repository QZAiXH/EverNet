//go:build unix

package core_test

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func assertReaped(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("PID %d was not reaped: %v", pid, err)
	}
}

func pauseHelper(t *testing.T, helper *core.Helper) *os.Process {
	t.Helper()
	if _, err := helper.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	process, err := os.FindProcess(helper.PID())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Release() })
	if err := process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	return process
}

func checkHelperProcessFailures(t *testing.T, binary string) {
	t.Run("parent_kill_exits_real_helper_with_stdin_still_open", func(t *testing.T) { checkRealHelperParentDeath(t, binary) })
	t.Run("parent_pid_mismatch_exits_with_stdin_still_open", func(t *testing.T) { checkMismatchedHelperParent(t, binary) })
	t.Run("starting_thread_can_exit_while_host_stays_alive", func(t *testing.T) { checkHelperSurvivesStartingThreadExit(t, binary) })
	t.Run("paused_real_helper_times_out_and_accepts_calls_after_resume", func(t *testing.T) {
		helper := startRustHelper(t, binary, core.HelperOptions{RequestTimeout: time.Second})
		process := pauseHelper(t, helper)
		if _, err := helper.Ping(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ping on paused helper = %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() { _, err := helper.Capabilities(ctx); canceled <- err }()
		select {
		case err := <-canceled:
			t.Fatalf("paused request finished before cancellation: %v", err)
		case <-time.After(25 * time.Millisecond):
			cancel()
		}
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled call = %v", err)
		}
		if err := process.Signal(syscall.SIGCONT); err != nil {
			t.Fatal(err)
		}
		if ping, err := helper.Ping(t.Context()); err != nil || !ping.Pong {
			t.Fatalf("ping after resume = %+v, %v", ping, err)
		}
	})
	t.Run("external_kill_wakes_all_inflight_requests", func(t *testing.T) {
		helper := startRustHelper(t, binary, core.HelperOptions{RequestTimeout: 10 * time.Second})
		process := pauseHelper(t, helper)
		results := make(chan error, 4)
		for range cap(results) {
			go func() { _, err := helper.Ping(t.Context()); results <- err }()
		}
		select {
		case err := <-results:
			t.Fatalf("paused request finished before the kill: %v", err)
		case <-time.After(25 * time.Millisecond):
		}
		if err := process.Kill(); err != nil {
			t.Fatal(err)
		}
		deadline := time.NewTimer(time.Second)
		defer deadline.Stop()
		for range cap(results) {
			select {
			case err := <-results:
				if !errors.Is(err, core.ErrHelperExited) && !errors.Is(err, core.ErrHelperWrite) {
					t.Errorf("inflight call = %v", err)
				}
			case <-deadline.C:
				t.Fatal("process exit did not wake inflight calls")
			}
		}
		waitForExit(t, helper, core.ErrHelperExited)
	})
	t.Run("close_force_kills_and_reaps_unresponsive_helper", func(t *testing.T) {
		helper := startRustHelper(t, binary, core.HelperOptions{ShutdownTimeout: 100 * time.Millisecond})
		pauseHelper(t, helper)
		closed := make(chan error, 1)
		go func() { closed <- helper.Close() }()
		select {
		case err := <-closed:
			if !errors.Is(err, core.ErrHelperExited) {
				t.Fatalf("forced close = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Close did not kill and reap the paused helper")
		}
		waitForExit(t, helper, core.ErrHelperExited)
	})
}
