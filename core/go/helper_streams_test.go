package core_test

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

//go:embed testdata/verification-updated.json
var verificationUpdateFixture []byte

// Use the test executable as a pipe fault fixture. The lifecycle and diagnostic
// integration tests start the real Rust helper from Cargo's compiler artifact.
func TestMain(m *testing.M) {
	mode := os.Getenv("EVERNET_TICKET02_STREAM_FIXTURE")
	switch mode {
	case "diagnostic_failure":
		for _, line := range []string{
			`{"event":"stdout_write_error"}`, `{"event":"stdout_stalled"}`, `{"event":"profile_cleanup_failed"}`,
			`{"event":"gateway","stage":"reply","outcome":"error","dur_ms":17,"win32_err":109,"err_kind":"ipc","secret":"private-token"}`,
			`{"event":"gateway","stage":"drain","outcome":"error","dur_ms":5000,"err_kind":"timeout"}`,
			`{"event":"probe","stage":"register_request","outcome":"ok","dur_ms":0,"http_status":401}`,
			`{"event":"probe","stage":"private-token","outcome":"ok","dur_ms":0}`,
		} {
			fmt.Fprintln(os.Stderr, line)
		}
		os.Exit(42)
	case "noisy_stderr":
		os.Exit(noisyStderr(64))
	case "persistent_burst":
		os.Exit(noisyStderr(burstEvents))
	case "oversized_stdout":
		if bufio.NewScanner(os.Stdin).Scan() {
			fmt.Fprintln(os.Stdout, strings.Repeat(" ", 256*1024)+`{"jsonrpc":"2.0","id":1,"result":true}`)
		}
		os.Exit(0)
	case "notifications_and_errors":
		os.Exit(notificationsAndErrors())
	case "closed_stdin":
		_ = os.Stdin.Close()
		fmt.Fprintln(os.Stderr, `{"event":"started"}`)
		time.Sleep(10 * time.Second)
		os.Exit(1)
	case "blocked_stdin":
		os.Exit(blockedStdin())
	case "bad_shutdown", "wrong_shutdown_id", "wrong_shutdown_id_waits_for_eof", "missing_shutdown_reply",
		"shutdown_waits_for_eof", "late_shutdown_reply":
		reader := bufio.NewScanner(os.Stdin)
		if reader.Scan() {
			var request struct {
				ID     uint64 `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(reader.Bytes(), &request) == nil && request.Method == "system.shutdown" {
				switch mode {
				case "bad_shutdown":
					fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"shutdown\":\"invalid\"}}\n", request.ID)
				case "wrong_shutdown_id", "wrong_shutdown_id_waits_for_eof":
					fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"shutdown\":true}}\n", request.ID+1)
					if mode == "wrong_shutdown_id_waits_for_eof" {
						for reader.Scan() {
						}
					}
				case "shutdown_waits_for_eof":
					for reader.Scan() {
					}
				case "late_shutdown_reply":
					// Close sends EOF after the RPC deadline. Write a valid acknowledgment then.
					for reader.Scan() {
					}
					if _, err := fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"shutdown\":true}}\n", request.ID); err != nil {
						os.Exit(1)
					}
				}
				os.Exit(0)
			}
		}
		os.Exit(1)
	}
	if status, handled := runUnixHelperFixture(mode); handled {
		os.Exit(status)
	}
	os.Exit(m.Run())
}

func notificationsAndErrors() int {
	if os.Getenv("EVERNET_PROFILE_ID") != "go-fixture-profile" ||
		os.Getenv("EVERNET_KEYCHAIN_SERVICE") != "go-fixture-service" ||
		os.Getenv("EVERNET_DATA_DIR") == "" {
		return 1
	}
	reader := bufio.NewScanner(os.Stdin)
	for reader.Scan() {
		var request struct {
			ID     uint64            `json:"id"`
			Method string            `json:"method"`
			Params map[string]string `json:"params"`
		}
		if json.Unmarshal(reader.Bytes(), &request) != nil {
			return 1
		}
		switch request.Method {
		case "auth.login":
			if request.Params["password"] != "fixture-password" {
				return 1
			}
			if request.Params["burst"] == "mixed" {
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"event.session_changed","params":{"sequence":0}}`)
				for sequence := 1; sequence <= 512; sequence++ {
					fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","method":"event.session_changed","params":{"sequence":%d}}`+"\n", sequence)
				}
			}
			writeVerificationBurst(0, 79)
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32004,"message":"fixture-password"}}`+"\n", request.ID)
		case "verification.request_self":
			switch request.Params["burst"] {
			case "start":
				writeVerificationBurst(0, 0)
			case "backlog":
				writeVerificationBurst(1, 129)
			case "overflow":
				writeVerificationBurst(1, 512)
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"event.session_changed","params":{"sessionGeneration":1}}`)
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"event.backup_state_changed","params":{"backupState":"enabling","sessionGeneration":1}}`)
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"event.devices_changed","params":{}}`)
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"event.backup_state_changed","params":{"backupState":"enabled","sessionGeneration":1}}`)
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"event.session_changed","params":null}`)
			case "resume":
				writeVerificationBurst(513, 513)
			case "notification_with_id":
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":0,"method":"event.verification_updated","params":{}}`)
				continue
			case "notification_with_null_error":
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"event.verification_updated","params":{},"error":null}`)
			case "result_with_null_error":
				fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%d,"result":{},"error":null}`+"\n", request.ID)
				continue
			case "error_without_message":
				fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32004}}`+"\n", request.ID)
				continue
			case "error_without_code", "error_with_null_code", "error_with_zero_code":
				code := map[string]string{
					"error_without_code": "", "error_with_null_code": `"code":null,`, "error_with_zero_code": `"code":0,`,
				}[request.Params["burst"]]
				fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%d,"error":{%s"message":"fixture"}}`+"\n", request.ID, code)
				continue
			default:
				return 1
			}
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%d,"result":{}}`+"\n", request.ID)
		case "session.status":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%d,"result":null}`+"\n", request.ID)
		case "system.shutdown":
			writeVerificationBurst(900, 900)
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%d,"result":{"shutdown":true}}`+"\n", request.ID)
			return 0
		}
	}
	return 1
}

func writeVerificationBurst(first, last int) {
	var params map[string]any
	if err := json.Unmarshal(verificationUpdateFixture, &params); err != nil {
		panic(err)
	}
	encoder := json.NewEncoder(os.Stdout)
	for sequence := first; sequence <= last; sequence++ {
		params["sequence"] = sequence
		if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "event.verification_updated", "params": params}); err != nil {
			return
		}
	}
}

func startNotificationFixture(t *testing.T) *core.Helper {
	t.Helper()
	t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", "notifications_and_errors")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("EVERNET_PROFILE_ID", "go-fixture-profile")
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "go-fixture-service")
	t.Setenv("EVERNET_DATA_DIR", t.TempDir())
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return startRustHelper(t, binary, core.HelperOptions{})
}

func sendNotificationBurst(t *testing.T, helper *core.Helper, burst string) {
	t.Helper()
	if err := helper.Call(t.Context(), "verification.request_self", map[string]string{"burst": burst}, nil); err != nil {
		t.Fatalf("RPC after %s notification burst = %v", burst, err)
	}
}

func holdFirstNotification(t *testing.T, helper *core.Helper) (<-chan core.HelperNotification, func()) {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	events := make(chan core.HelperNotification, 1)
	first := sync.OnceFunc(func() {
		close(started)
		<-release
	})
	helper.OnNotification(func(event core.HelperNotification) {
		first()
		select {
		case events <- event:
		case <-t.Context().Done():
		}
	})
	sendNotificationBurst(t, helper, "start")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first notification callback did not start")
	}
	return events, unblock
}

func nextNotification(t *testing.T, deadline <-chan time.Time, events <-chan core.HelperNotification) core.HelperNotification {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-deadline:
		t.Fatal("timed out waiting for a notification")
		return core.HelperNotification{}
	}
}

func expectVerificationNotification(t *testing.T, deadline <-chan time.Time, events <-chan core.HelperNotification, sequence int) {
	t.Helper()
	event := nextNotification(t, deadline, events)
	params := struct {
		Sequence          int
		SessionGeneration uint64
		FlowID            string
		Stage             string
	}{Sequence: -1}
	if err := json.Unmarshal(event.Params, &params); err != nil || event.Method != "event.verification_updated" || params.Sequence != sequence {
		t.Fatalf("notification = %s sequence %d (%v), want verification sequence %d", event.Method, params.Sequence, err, sequence)
	}
	if params.SessionGeneration != 1 || params.FlowID != "test-flow" || params.Stage != "requested" {
		t.Fatalf("verification notification cannot project to the fixture session: %s", event.Params)
	}
}

func TestHelperPreservesVerificationBacklogWhileRPCContinues(t *testing.T) {
	helper := startNotificationFixture(t)
	events, release := holdFirstNotification(t, helper)
	sendNotificationBurst(t, helper, "backlog")
	if err := helper.Call(t.Context(), "session.status", nil, nil); err != nil {
		t.Fatalf("session.status while the callback was blocked = %v", err)
	}
	release()

	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for sequence := 0; sequence <= 129; sequence++ {
		expectVerificationNotification(t, deadline.C, events, sequence)
	}
	if dropped := helper.DroppedNotifications(); dropped != 0 {
		t.Fatalf("dropped %d notifications within the backlog limit", dropped)
	}
	if err := helper.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHelperDropsOverflowAndKeepsLatestStatus(t *testing.T) {
	helper := startNotificationFixture(t)
	events, release := holdFirstNotification(t, helper)
	sendNotificationBurst(t, helper, "overflow")
	if dropped := helper.DroppedNotifications(); dropped != 256 {
		t.Fatalf("dropped %d notifications, want 256", dropped)
	}
	if err := helper.Call(t.Context(), "session.status", nil, nil); err != nil {
		t.Fatalf("session.status while the queue was full = %v", err)
	}
	release()

	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for sequence := 0; sequence <= 256; sequence++ {
		expectVerificationNotification(t, deadline.C, events, sequence)
	}
	for _, want := range []struct{ method, params string }{
		{"event.devices_changed", `{}`},
		{"event.backup_state_changed", `{"backupState":"enabled","sessionGeneration":1}`},
		{"event.session_changed", `null`},
	} {
		event := nextNotification(t, deadline.C, events)
		if event.Method != want.method || string(event.Params) != want.params {
			t.Fatalf("notification = %s %s, want %s %s", event.Method, event.Params, want.method, want.params)
		}
	}
	sendNotificationBurst(t, helper, "resume")
	expectVerificationNotification(t, deadline.C, events, 513)
	if dropped := helper.DroppedNotifications(); dropped != 256 {
		t.Fatalf("dropped count after resuming = %d, want 256", dropped)
	}
	if err := helper.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHelperStopsDispatchingQueuedNotificationsOnClose(t *testing.T) {
	helper := startNotificationFixture(t)
	events, release := holdFirstNotification(t, helper)
	sendNotificationBurst(t, helper, "backlog")
	if err := helper.Close(); err != nil {
		t.Fatal(err)
	}
	if !helper.Reaped() {
		t.Fatal("Close returned before reaping the Helper")
	}
	release()

	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	expectVerificationNotification(t, deadline.C, events, 0)
	select {
	case event := <-events:
		t.Fatalf("notification ran after Close: %s %s", event.Method, event.Params)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestHelperRejectsInvalidFramesWithFullNotificationQueue(t *testing.T) {
	for _, frame := range []string{
		"notification_with_id", "notification_with_null_error", "result_with_null_error",
		"error_without_message", "error_without_code", "error_with_null_code",
	} {
		t.Run(frame, func(t *testing.T) {
			helper := startNotificationFixture(t)
			holdFirstNotification(t, helper)
			sendNotificationBurst(t, helper, "overflow")
			err := helper.Call(t.Context(), "verification.request_self", map[string]string{"burst": frame}, nil)
			if !errors.Is(err, core.ErrHelperProtocol) {
				t.Fatalf("invalid frame returned %v, want ErrHelperProtocol", err)
			}
			waitForExit(t, helper, core.ErrHelperProtocol)
		})
	}
}

func TestHelperAcceptsExplicitZeroErrorCode(t *testing.T) {
	helper := startNotificationFixture(t)
	err := helper.Call(t.Context(), "verification.request_self", map[string]string{"burst": "error_with_zero_code"}, nil)
	var business *core.HelperRPCError
	if !errors.As(err, &business) || business.Code != 0 {
		t.Fatalf("explicit zero error code returned %v, want business error 0", err)
	}
	if err := helper.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHelperNotificationCallbackCanCallRPCWhileResponsesContinue(t *testing.T) {
	helper := startNotificationFixture(t)
	observed := make(chan error, 80)
	sequence := 0
	helper.OnNotification(func(event core.HelperNotification) {
		var params struct {
			FlowID   string `json:"flowId"`
			Sequence int    `json:"sequence"`
		}
		if event.Method != "event.verification_updated" || json.Unmarshal(event.Params, &params) != nil ||
			params.FlowID != "test-flow" || params.Sequence != sequence {
			observed <- errors.New("unexpected verification notification")
			return
		}
		sequence++
		if sequence == 1 {
			observed <- helper.Call(t.Context(), "session.status", nil, nil)
		} else {
			observed <- nil
		}
	})
	err := helper.Call(t.Context(), "auth.login", map[string]string{"password": "fixture-password"}, nil)
	var rpc *core.HelperRPCError
	if !errors.As(err, &rpc) || rpc.Code != -32004 || strings.Contains(err.Error(), "fixture-password") {
		t.Fatal("business error code or redaction was lost")
	}
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	for range 80 {
		select {
		case callbackErr := <-observed:
			if callbackErr != nil {
				t.Fatal(callbackErr)
			}
		case <-timeout.C:
			t.Fatal("notification burst was not delivered")
		}
	}
	if err := helper.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHelperCoalescesStatusAndPreservesVerificationOrder(t *testing.T) {
	helper := startNotificationFixture(t)
	release := make(chan struct{})
	events := make(chan core.HelperNotification, 82)
	first := sync.OnceFunc(func() { <-release })
	helper.OnNotification(func(event core.HelperNotification) {
		first()
		events <- event
	})
	err := helper.Call(t.Context(), "auth.login", map[string]string{"password": "fixture-password", "burst": "mixed"}, nil)
	close(release)
	var rpc *core.HelperRPCError
	if !errors.As(err, &rpc) || rpc.Code != -32004 {
		t.Fatalf("status traffic blocked the response: %v", err)
	}
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	lastStatus, nextVerification := -1, 0
	for nextVerification < 80 {
		select {
		case event := <-events:
			var params struct{ Sequence int }
			if err := json.Unmarshal(event.Params, &params); err != nil {
				t.Fatal(err)
			}
			switch event.Method {
			case "event.session_changed":
				lastStatus = params.Sequence
			case "event.verification_updated":
				if params.Sequence != nextVerification {
					t.Fatalf("verification sequence %d, want %d", params.Sequence, nextVerification)
				}
				nextVerification++
			}
		case <-timeout.C:
			t.Fatal("missing verification notifications")
		}
	}
	if lastStatus != 512 {
		t.Fatalf("last delivered status was %d, want 512", lastStatus)
	}
}

func blockedStdin() int {
	gate := os.Getenv("EVERNET_TICKET02_STDIN_GATE")
	deadline := time.Now().Add(8 * time.Second)
	for {
		if _, err := os.Stat(gate); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return 1
		}
		time.Sleep(5 * time.Millisecond)
	}

	reader := bufio.NewScanner(os.Stdin)
	for reader.Scan() {
		if !strings.Contains(reader.Text(), `"method":"system.ping"`) {
			// A shutdown frame on the wire defeats the pre-write test.
			return 1
		}
	}
	if reader.Err() != nil {
		return 1
	}
	return 0
}

func TestHelperReportsBrokenStdinBeforeTheRequestDeadline(t *testing.T) {
	t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", "closed_stdin")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := startRustHelper(t, binary, core.HelperOptions{RequestTimeout: 10 * time.Second, ShutdownTimeout: 250 * time.Millisecond})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for len(helper.Logs()) == 0 {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("fixture did not close stdin")
		}
	}
	if _, err := helper.Ping(ctx); !errors.Is(err, core.ErrHelperWrite) {
		t.Fatalf("write to broken stdin = %v", err)
	}
}

func TestHelperClosePreservesMalformedShutdownResultOnCleanExit(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		mode string
		wait error
	}{
		{"bad_shutdown", nil},
		{"wrong_shutdown_id", core.ErrHelperProtocol},
		{"wrong_shutdown_id_waits_for_eof", core.ErrHelperProtocol},
		{"missing_shutdown_reply", nil},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", tt.mode)
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			helper := startRustHelper(t, binary, core.HelperOptions{ShutdownTimeout: time.Second})
			if err := helper.Close(); !errors.Is(err, core.ErrHelperProtocol) {
				t.Fatalf("Close without a matching shutdown acknowledgment = %v", err)
			}
			waitForExit(t, helper, tt.wait)
		})
	}
}

func TestHelperClosePreservesShutdownTimeoutOnCleanExit(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"late_shutdown_reply", "shutdown_waits_for_eof"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", mode)
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			helper := startRustHelper(t, binary, core.HelperOptions{ShutdownTimeout: time.Second})
			if err := helper.Close(); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, core.ErrHelperProtocol) {
				t.Fatalf("Close after waiting for the shutdown acknowledgment = %v, want deadline exceeded", err)
			}
			waitForExit(t, helper, nil)
		})
	}
}

func TestHelperClosePreservesTimeoutBeforeWritingShutdown(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "read-stdin")
	t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", "blocked_stdin")
	t.Setenv("EVERNET_TICKET02_STDIN_GATE", gate)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const shutdownTimeout = time.Second
	helper := startRustHelper(t, binary, core.HelperOptions{ShutdownTimeout: shutdownTimeout})

	// Keep the peer from reading while probe frames fill the stdin pipe.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var probes sync.WaitGroup
	for range 4096 {
		probes.Go(func() { _, _ = helper.Ping(ctx) })
	}
	probes.Wait()

	drain := make(chan error, 1)
	timer := time.AfterFunc(3*shutdownTimeout/2, func() { drain <- os.WriteFile(gate, nil, 0o600) })
	defer timer.Stop()
	err = helper.Close()
	if gateErr := <-drain; gateErr != nil {
		t.Fatal(gateErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, core.ErrHelperProtocol) {
		t.Fatalf("Close before writing the shutdown frame = %v, want deadline exceeded", err)
	}
	waitForExit(t, helper, nil)
}

const burstEvents = 2048

func noisyStderr(count int) int {
	for range count {
		fmt.Fprintln(os.Stderr, `{"event":"started","secret":"secret-token"}`)
	}
	fmt.Fprintln(os.Stderr, strings.Repeat("secret-token", 16*1024))
	reader := bufio.NewScanner(os.Stdin)
	for reader.Scan() {
		var request struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(reader.Bytes(), &request) != nil {
			return 1
		}
		switch request.Method {
		case "system.ping":
			fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"pong\":true,\"version\":\"0.1.0\",\"ipcProtocolVersion\":\"0.2.0\",\"processingMicros\":0}}\n", request.ID)
		case "system.shutdown":
			fmt.Fprintln(os.Stderr, `{"event":"shutdown","secret":"secret-token"}`)
			fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"shutdown\":true}}\n", request.ID)
			return 0
		default:
			return 1
		}
	}
	return 0
}

func TestHelperPersistentBurstBeforePing(t *testing.T) {
	t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", "persistent_burst")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	var events core.DiagnosticEvents
	if err := events.Start(root, "burst"); err != nil {
		t.Fatal(err)
	}
	// Use the production probe deadline. The child writes more than a pipe
	// can buffer before it reads the ping.
	helper, err := core.StartHelper(t.Context(), binary, core.HelperOptions{Events: &events})
	if err != nil {
		t.Fatal(err)
	}
	defer helper.Close()
	start := time.Now()
	_, err = helper.Ping(t.Context())
	t.Logf("persistent burst ping took %v", time.Since(start))
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "logs", "burst", "rust-helper.log"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(data, []byte(`"stage":"started"`)) != burstEvents ||
		bytes.Count(data, []byte("log_redacted")) != 1 || bytes.Contains(data, []byte("secret-token")) ||
		!bytes.Contains(data, []byte(`"stage":"shutdown"`)) {
		t.Fatal("incomplete or unsanitized persisted burst")
	}
}

func TestHelperDrainsAndRedactsStderrWithoutBlockingRPC(t *testing.T) {
	t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", "noisy_stderr")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	helper := startRustHelper(t, binary, core.HelperOptions{
		RequestTimeout: 4 * time.Second, ShutdownTimeout: 3 * time.Second, FixtureStderr: &raw,
	})
	if ping, err := helper.Ping(t.Context()); err != nil || !ping.Pong {
		t.Fatalf("ping = %+v, %v", ping, err)
	}
	if err := helper.Close(); err != nil {
		t.Fatal(err)
	}
	logs := helper.Logs()
	if len(logs) != 32 || logs[30].Event != "log_redacted" || logs[31].Event != "shutdown" {
		t.Fatalf("expected bounded logs in order, got %+v", logs)
	}
	if data, err := json.Marshal(logs); err != nil || strings.Contains(string(data), "secret-token") {
		t.Fatalf("logs leaked original input: %s, %v", data, err)
	}
	if count := bytes.Count(raw.Bytes(), []byte("secret-token")); count != 64+16*1024+1 {
		t.Fatalf("raw stderr captured %d of the fixture markers", count)
	}
}

func TestHelperRejectsOversizedStdoutAndReapsChild(t *testing.T) {
	t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", "oversized_stdout")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := startRustHelper(t, binary, core.HelperOptions{})
	if _, err := helper.Ping(t.Context()); !errors.Is(err, core.ErrHelperProtocol) {
		t.Fatalf("oversized reply = %v", err)
	}
	waitForExit(t, helper, core.ErrHelperProtocol)
}

func TestPersistentHelperDiagnostics(t *testing.T) {
	root := t.TempDir()
	var events core.DiagnosticEvents
	if err := events.Start(root, "default"); err != nil {
		t.Fatal(err)
	}
	opts := core.HelperOptions{Events: &events}
	if _, err := core.StartHelper(t.Context(), filepath.Join(root, "private-token"), opts); err == nil {
		t.Fatal("expected missing executable")
	}
	t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", "diagnostic_failure")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := startRustHelper(t, binary, opts)
	waitForExit(t, helper, core.ErrHelperExited)
	core.Diagnose(t.Context(), helper, "", time.Second)
	for name, markers := range map[string][]string{
		"host":        {"spawn_error", `"exit_code":42`, "unexpected_exit", "ping", "capabilities", "not_running"},
		"rust-helper": {"stdout_write_error", "stdout_stalled", "profile_cleanup_failed", "reply", `"stage":"drain"`, `"err_kind":"timeout"`, `"win32_err":109`, `"http_status":401`, "log_redacted"},
	} {
		data, err := os.ReadFile(filepath.Join(root, "logs", "default", name+".log"))
		if err != nil || bytes.Contains(data, []byte("private-token")) {
			t.Fatalf("unsafe %s %v", name, err)
		}
		for _, marker := range markers {
			if !bytes.Contains(data, []byte(marker)) {
				t.Errorf("missing %s: %s", marker, data)
			}
		}
	}
}

func TestPersistentProbeTimeout(t *testing.T) {
	root := t.TempDir()
	t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", "blocked_stdin")
	t.Setenv("EVERNET_TICKET02_STDIN_GATE", filepath.Join(root, "gate"))
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var events core.DiagnosticEvents
	if err = events.Start(root, "default"); err != nil {
		t.Fatal(err)
	}
	helper := startRustHelper(t, binary, core.HelperOptions{Events: &events, RequestTimeout: 100 * time.Millisecond, ShutdownTimeout: 200 * time.Millisecond})
	report := core.Diagnose(t.Context(), helper, "", time.Second)
	if report.Rust.Ping.ErrorKind != "timeout" || report.Rust.Capabilities.ErrorKind != "timeout" {
		t.Fatalf("wrong probes %+v", report.Rust)
	}
	data, err := os.ReadFile(filepath.Join(root, "logs", "default", "host.log"))
	if err != nil || bytes.Count(data, []byte(`"err_kind":"timeout"`)) != 2 || !bytes.Contains(data, []byte(`"stage":"ping"`)) || !bytes.Contains(data, []byte(`"stage":"capabilities"`)) {
		t.Fatalf("probe records %s %v", data, err)
	}
}

func TestHelperLaunchMeasuresDiscovery(t *testing.T) {
	root := t.TempDir()
	var events core.DiagnosticEvents
	if err := events.Start(root, "default"); err != nil {
		t.Fatal(err)
	}
	opts := core.HelperOptions{Events: &events, ResolvePath: func() (string, error) {
		time.Sleep(20 * time.Millisecond)
		_, err := os.Lstat(filepath.Join(root, "private-token"))
		return "", err
	}}
	if _, err := core.StartHelper(t.Context(), "", opts); !errors.Is(err, core.ErrHelperStart) {
		t.Fatalf("unexpected launch error: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "logs", "default", "host.log"))
	if err != nil || bytes.Contains(data, []byte("private-token")) {
		t.Fatalf("unsafe discovery log: %v", err)
	}
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		var event struct {
			Kind     string `json:"err_kind"`
			Duration int64  `json:"dur_ms"`
		}
		if json.Unmarshal(line, &event) == nil && event.Kind == "helper_path_missing" && event.Duration >= 10 {
			return
		}
	}
	t.Fatalf("discovery duration missing: %s", data)
}
