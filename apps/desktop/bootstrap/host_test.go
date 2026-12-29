package bootstrap

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type testHost struct {
	HostEvents
	battery, metered atomic.Bool
	window           string
	changed          chan HostState
	exited           chan bool
}

func (p *testHost) IsOnBattery() bool   { return p.battery.Load() }
func (p *testHost) Metered() bool       { return p.metered.Load() }
func (p *testHost) Listen(e HostEvents) { p.HostEvents = e }
func (p *testHost) Hide()               { p.window = "hidden" }
func (p *testHost) Minimize()           { p.window = "minimized" }
func (p *testHost) Focus()              { p.window = "focused" }
func (p *testHost) Notify(s HostState)  { p.changed <- s }
func (p *testHost) Exit(force bool)     { p.exited <- force }

func newTestHost() *testHost {
	return &testHost{changed: make(chan HostState, 10), exited: make(chan bool, 1)}
}

func TestHostBackgroundAndIdleQuit(t *testing.T) {
	t.Setenv("EVERNET_DATA_DIR", t.TempDir())
	b := newBootstrapBridge(t.Context(), false)
	p := newTestHost()
	stopped := make(chan struct{})
	AttachHost(b, p, func() { close(stopped) }, func() {})
	if !p.Close() || p.window != "minimized" || !b.GetHostState().TrayUnavailable {
		t.Fatal("no tray must retain taskbar entry")
	}
	p.TrayChanged(true)
	if !p.Close() || p.window != "hidden" {
		t.Fatal("background close")
	}
	p.TrayChanged(false)
	if p.window != "minimized" {
		t.Fatal("lost tray stranded hidden window")
	}
	p.Activate()
	if p.window != "focused" {
		t.Fatal("second launch did not focus")
	}
	select {
	case <-stopped:
		t.Fatal("background close stopped services")
	default:
	}
	if !b.SetQuitOnClose(true) || !newBootstrapBridge(t.Context(), false).GetHostState().QuitOnClose {
		t.Fatal("preference lost")
	}
	if !p.Close() {
		t.Fatal("native close must wait for drain")
	}
	select {
	case forced := <-p.exited:
		if forced {
			t.Fatal("idle forced exit")
		}
		select {
		case <-stopped:
		default:
			t.Fatal("exit before drain")
		}
	case <-time.After(time.Second):
		t.Fatal("idle quit hung")
	}
}

// Expose the fixture gate through a real listener for the lifetime of
// the publication. A successful connection is the externally visible signal.
func hostTestGate(t *testing.T, b *BootstrapBridge) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	result := s2Call(b, false, func(session *s2Session) (any, error) {
		ctx, cancel := context.WithCancel(session.ctx)
		gate := &publishedGate{ctx: ctx, cancel: cancel, done: make(chan struct{})}
		session.registration = S2Registration{State: "registered", DeviceRef: "device-ref"}
		session.gates["published-service"] = gate
		go func() {
			defer close(gate.done)
			stop := context.AfterFunc(ctx, func() { listener.Close() })
			defer stop()
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				conn.Close()
			}
		}()
		return nil, nil
	})
	if !result.OK {
		listener.Close()
		t.Fatal(result.Reason)
	}
	if !gateAvailable(address) {
		t.Fatal("gate did not open")
	}
	return address
}

func gateAvailable(address string) bool {
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func TestHostQuitConfirmation(t *testing.T) {
	t.Setenv("EVERNET_DATA_DIR", t.TempDir())
	b := newS2TestBridge(t, matrixFixture(func(string, any, any) error { return nil }))
	gateAddress := hostTestGate(t, b)
	p := newTestHost()
	AttachHost(b, p, b.stopS2, func() {})
	p.TrayChanged(true)
	<-p.changed
	p.Close()
	if !p.Quit() {
		t.Fatal("quit bypassed confirmation")
	}
	state := <-p.changed
	if state.Confirmation == "" || !state.Services || p.window != "focused" {
		t.Fatal(state)
	}
	if !b.ResolveQuit(state.Confirmation, false) || !gateAvailable(gateAddress) {
		t.Fatal("cancel interrupted service")
	}
	p.Quit()
	next := b.GetHostState()
	if b.ResolveQuit(state.Confirmation, true) || !b.ResolveQuit(next.Confirmation, true) || b.ResolveQuit(next.Confirmation, true) {
		t.Fatal("confirmation must be single-use")
	}
	select {
	case forced := <-p.exited:
		if forced || gateAvailable(gateAddress) {
			t.Fatal("did not drain gate")
		}
	case <-time.After(time.Second):
		t.Fatal("quit hung")
	}
}

// StartHelper launches the executable without test flags and captures both
// output streams. Stall before the test runner can start a nested suite.
func init() {
	if os.Getenv("EVERNET_TEST_STALLED_HELPER") == "1" && os.Getenv("EVERNET_HELPER_PARENT_PID") != "" {
		time.Sleep(time.Minute)
		os.Exit(1)
	}
}

func TestHostStalledShutdown(t *testing.T) {
	root := t.TempDir()
	t.Setenv("EVERNET_DATA_DIR", root)
	b := newS2TestBridge(t, matrixFixture(func(string, any, any) error { return context.DeadlineExceeded }))
	gateAddress := hostTestGate(t, b)
	p := newTestHost()
	release := make(chan struct{})
	defer close(release)
	childCtx, force := context.WithCancel(t.Context())
	defer force()
	helperPath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVERNET_TEST_STALLED_HELPER", "1")
	child, err := core.StartHelper(childCtx, helperPath, core.HelperOptions{ShutdownTimeout: hostHelperTimeout})
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if child.Reaped() {
		t.Fatal("stalled helper exited before shutdown")
	}
	AttachHost(b, p, func() {
		b.stopS2()
		<-release
	}, force)
	p.Quit()
	start := time.Now()
	if !b.ResolveQuit(b.GetHostState().Confirmation, true) {
		t.Fatal("confirmation rejected")
	}
	select {
	case hard := <-p.exited:
		if elapsed := time.Since(start); !hard || elapsed < 8*time.Second || elapsed > 10*time.Second {
			t.Fatalf("force=%v after %v", hard, elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("quit exceeded hard deadline")
	}
	if !child.Reaped() {
		t.Fatal("stuck helper survived deadline")
	}
	if gateAvailable(gateAddress) {
		t.Fatal("gate left open")
	}
	dir := fileCacheDir("https://control.example.test", "@tester:example.test", "DEVICE") + ".withdrawals"
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("missing compensation: %v %v", entries, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	var record pendingWithdrawal
	if err != nil || json.Unmarshal(data, &record) != nil || record.DeviceRef != "device-ref" || record.ResourceRef != "published-service" {
		t.Fatalf("bad compensation %s %v", data, err)
	}
}

func isolatedHostSession(t *testing.T) bool {
	if runtime.GOOS != "linux" {
		t.Skip("Linux test certificate pool")
	}
	if os.Getenv("EVERNET_HOST_TEST_SESSION") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), "EVERNET_HOST_TEST_SESSION=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
		return false
	}
	return true
}

func quitWithStalledSnapshot(t *testing.T, b *BootstrapBridge, p *testHost) HostState {
	t.Helper()
	quitReturned := make(chan struct{})
	go func() {
		p.Quit()
		close(quitReturned)
	}()
	select {
	case <-quitReturned:
		return b.GetHostState()
	case <-time.After(time.Second):
		t.Fatal("quit blocked on the transfer lock")
		return HostState{}
	}
}

func quitDuringPolicyWrite(t *testing.T, b *BootstrapBridge, p *testHost, writing, release chan struct{}) HostState {
	t.Helper()
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	result := make(chan S2Result[any], 1)
	go func() {
		result <- b.SetS4TransferPolicy([]byte(`{"session_generation":1,"policy":{"contribute":false,"rate_limit_bytes_per_second":null,"cache_quota_bytes":1073741824,"allow_on_battery":false,"allow_metered_network":true}}`))
	}()
	select {
	case <-writing:
	case <-time.After(3 * time.Second):
		t.Fatal("policy write did not start")
	}
	state := quitWithStalledSnapshot(t, b, p)
	resume()
	<-result
	return state
}

func TestHostIdleQuitDuringPolicyWrite(t *testing.T) {
	if !isolatedHostSession(t) {
		return
	}
	writing := make(chan struct{})
	release := make(chan struct{})
	feed := &feedFixture{helper: func(method string, in, reply map[string]any) error {
		if method == "file.put_policy" {
			close(writing)
			<-release
		}
		return nil
	}}
	b, _, _ := fileTestSession(t, feed)
	p := newTestHost()
	AttachHost(b, p, b.stopS2, func() {})
	state := quitDuringPolicyWrite(t, b, p, writing, release)
	if state.Confirmation != "" || !state.Draining {
		t.Fatalf("idle quit during policy write: %+v", state)
	}
	select {
	case <-p.exited:
	case <-time.After(3 * time.Second):
		t.Fatal("idle quit stalled")
	}
}

func TestHostGracefulQuit(t *testing.T) {
	if !isolatedHostSession(t) {
		return
	}
	uploadStarted := make(chan struct{})
	continueUpload := make(chan struct{})
	resume := sync.OnceFunc(func() { close(continueUpload) })
	writing := make(chan struct{})
	release := make(chan struct{})
	persisting := make(chan struct{})
	continueWrite := make(chan struct{})
	releaseWrite := sync.OnceFunc(func() { close(continueWrite) })
	downloadStarted := make(chan struct{})
	releaseDownload := make(chan struct{})
	paused := make(chan string, 1)
	var closed atomic.Bool
	feed := &feedFixture{handle: func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/v1/s4/chatAttachmentSources":
			close(uploadStarted)
			<-continueUpload
			return false
		case "/v1/s4/chatAttachmentPermits":
			if err := json.NewDecoder(r.Body).Decode(&map[string]any{}); err != nil {
				t.Error(err)
			}
			close(downloadStarted)
			select {
			case <-r.Context().Done():
			case <-releaseDownload:
			}
		case "/v1/s2/services":
			fmt.Fprint(w, `{"service":{"name":"Game","providerDeviceRef":"fixture","resourceRef":"game","access":{"protocol":"TCP","ports":[25565]}}}`)
		case "/v1/s2/services/game":
			closed.Store(r.Method == http.MethodDelete)
			fmt.Fprint(w, "{}")
		default:
			return false
		}
		return true
	}}
	feed.helper = func(method string, in, reply map[string]any) error {
		if method == "file.put_policy" {
			close(writing)
			<-release
		}
		if method == "file.put_transfer" && in["status"] == "active" {
			close(persisting)
			<-continueWrite
		}
		if method == "file.put_transfer" && in["status"] == "paused" {
			paused <- in["transfer_id"].(string)
		}
		return nil
	}
	var stop func()
	var child *core.Helper
	feed.start = func(bridge *BootstrapBridge) {
		ctx, cancel := context.WithCancel(bridge.ctx)
		bridge.ctx = ctx
		path := filepath.Join(t.TempDir(), "helper")
		const script = `#!/usr/bin/env python3
import json,sys
request=json.loads(sys.stdin.readline())
assert request["method"]=="system.shutdown"
print(json.dumps({"jsonrpc":"2.0","id":request["id"],"result":{"shutdown":True}}),flush=True)
`
		if err := os.WriteFile(path, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		var err error
		child, err = core.StartHelper(ctx, path, core.HelperOptions{ShutdownTimeout: hostHelperTimeout})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		// The file fixture supplies Matrix RPCs. Keep the real probe loop and
		// process supervisor responsible for shutdown and reaping.
		stop = sync.OnceFunc(bridge.startRuntime(cancel, func() {
			bridge.run(ctx, func() managedHelper {
				return struct{ managedHelper }{child}
			}, func(managedHelper) core.Diagnosis {
				return healthyDiagnosis()
			})
		}))
		t.Cleanup(stop)
		awaitProbe(t, bridge)
	}
	b, _, _ := fileTestSession(t, feed)
	defer resume()
	defer close(releaseDownload)
	defer releaseWrite()
	p := newTestHost()
	AttachHost(b, p, stop, func() {})
	choose := b.ChooseS4File([]byte(`{"session_generation":1,"media_kind":"image"}`))
	if !choose.OK {
		t.Fatal(choose.Reason)
	}
	token := (*choose.Value).(map[string]any)["selection_token"]
	send := fmt.Appendf(nil, `{"session_generation":1,"media_kind":"image","selection_token":"%s","room_id":"!room:test","operation_id":"image"}`, token)
	sent := make(chan S2Result[any], 1)
	go func() { sent <- b.SendChatAttachment(send) }()
	select {
	case <-uploadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("upload did not start")
	}
	p.Quit()
	pending := b.GetHostState()
	if !pending.Transfers || !b.ResolveQuit(pending.Confirmation, false) {
		t.Fatal(pending)
	}
	resume()
	if result := <-sent; !result.OK {
		t.Fatal(result.Reason)
	}
	// The first durable write holds the snapshot lock before the worker launches.
	started := make(chan S2Result[any], 1)
	go func() {
		started <- b.StartFileDownload([]byte(`{"session_generation":1,"resource_ref":"chat:src1","source_id":"src1"}`))
	}()
	select {
	case <-persisting:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not reach first checkpoint")
	}
	pending = quitWithStalledSnapshot(t, b, p)
	if !pending.Transfers || !b.ResolveQuit(pending.Confirmation, false) {
		t.Fatalf("quit during download startup: %+v", pending)
	}
	releaseWrite()
	download := <-started
	if !download.OK {
		t.Fatal(download.Reason)
	}
	taskID := (*download.Value).(map[string]string)["task_id"]
	select {
	case <-downloadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}
	pending = quitDuringPolicyWrite(t, b, p, writing, release)
	if !pending.Transfers || !b.ResolveQuit(pending.Confirmation, false) {
		t.Fatalf("quit after download startup: %+v", pending)
	}
	if !b.GetS2Registration().OK {
		t.Fatal("registration failed")
	}
	if result := b.PublishService(S2PublishInput{Name: "Game", LocalTarget: "127.0.0.1:25565"}); !result.OK {
		t.Fatal(result.Reason)
	}
	adapter := core.NewMemoryMeshAdapter()
	b.s2.meshAdapter = adapter
	dir := b.s2.fileCacheDir + ".withdrawals"
	if result := b.SetSystemMesh([]byte(`{"session_generation":1,"enabled":true}`)); !result.OK {
		t.Fatal(result.Reason)
	}
	p.Quit()
	state := b.GetHostState()
	if !state.Transfers || !state.Services || !state.SystemMesh || !b.ResolveQuit(state.Confirmation, true) {
		t.Fatal(state)
	}
	select {
	case forced := <-p.exited:
		if forced || !closed.Load() || !feed.withdrawn.Load() {
			t.Fatalf("forced=%v closed=%v seed withdrawn=%v", forced, closed.Load(), feed.withdrawn.Load())
		}
	case <-time.After(8 * time.Second):
		t.Fatal("graceful shutdown stalled")
	}
	if !child.Reaped() || child.Close() != nil {
		t.Fatal("helper shutdown was not acknowledged and reaped")
	}
	select {
	case id := <-paused:
		if id != taskID {
			t.Fatal("wrong download paused")
		}
	default:
		t.Fatal("missing persisted download checkpoint")
	}
	if result := b.ListRooms([]byte(`{"session_generation":1}`)); result.Reason != "stale_session" {
		t.Fatal("S3 still active", result.Reason)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("acknowledged service still pending: %v %v", entries, err)
	}
}

func TestHostQuitDuringRegistration(t *testing.T) {
	t.Run("idle", func(t *testing.T) { quitDuringRegistration(t, false) })
	t.Run("published", func(t *testing.T) { quitDuringRegistration(t, true) })
}

func quitDuringRegistration(t *testing.T, published bool) {
	t.Helper()
	t.Setenv("EVERNET_DATA_DIR", t.TempDir())
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	b := newS2TestBridge(t, matrixFixture(func(string, any, any) error {
		select {
		case <-release:
			return context.Canceled
		default:
		}
		close(started)
		<-release
		return context.Canceled
	}))
	if published {
		hostTestGate(t, b)
	}
	p := newTestHost()
	AttachHost(b, p, b.stopS2, unblock)
	go b.RegisterS2Device()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("registration did not start")
	}
	go p.Quit()
	select {
	case state := <-p.changed:
		if published {
			if !state.Services || !b.ResolveQuit(state.Confirmation, true) {
				t.Fatalf("published service missed during registration: %+v", state)
			}
		} else if !state.Draining || state.Confirmation != "" {
			t.Fatalf("idle registration prompted for quit: %+v", state)
		}
	case <-time.After(time.Second):
		t.Fatal("quit waited on registration")
	}
	unblock()
	select {
	case <-p.exited:
	case <-time.After(time.Second):
		t.Fatal("quit stalled")
	}
}

func TestHostUnreadablePreference(t *testing.T) {
	root := t.TempDir()
	if runtime.GOOS == "windows" {
		// An invalid path component forces Stat to fail without symlink privileges.
		root = filepath.Join(root, "invalid<directory")
	}
	t.Setenv("EVERNET_DATA_DIR", root)
	path := customHomeserverPath() + ".quit-on-close"
	if runtime.GOOS != "windows" {
		if err := os.Symlink(path, path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected a non-missing preference error, got %v", err)
	}
	b := newBootstrapBridge(t.Context(), false)
	// Remove can also fail on the invalid Windows path even if load kept it.
	if b.host.preference != "" {
		t.Fatal("unreadable preference path remained enabled")
	}
	if b.GetHostState().QuitOnClose || b.SetQuitOnClose(false) {
		t.Fatal("unreadable preference treated as an absent marker")
	}
}

func TestHostLockedColdLogoutPendingCleanup(t *testing.T) {
	b := newBootstrapBridge(t.Context(), true)
	AttachHost(b, newTestHost(), func() {}, func() {})
	pending := &core.HelperRPCError{Code: matrixLogoutCleanupPending}
	var attempts int
	b.matrix = matrixFixture(func(method string, _ any, out any) error {
		switch method {
		case "auth.restore_session":
			if attempts != 0 {
				t.Fatal("retried locked restore during explicit sign-out")
			}
			return &core.HelperRPCError{Code: matrixKeyringLocked}
		case "auth.logout":
			attempts++
			if attempts == 1 {
				return pending
			}
			return json.Unmarshal([]byte(`{"loggedOut":true}`), out)
		default:
			t.Fatalf("unexpected %s", method)
			return core.ErrHelperProtocol
		}
	})
	if err := b.restoreSession(); err != errKeyringLocked || b.GetHostState().Keyring != "awaiting_unlock" {
		t.Fatal("expected locked startup")
	}
	if err := b.SignOut(); err != pending || b.GetHostState().Keyring != "ready" || b.GetSnapshot().SessionState != "unavailable" {
		t.Fatal("explicit logout did not retain pending cleanup")
	}
	if err := b.SignOut(); err != nil || attempts != 2 || b.GetSnapshot().SessionState != "ready" {
		t.Fatal("logout never completed after cleanup")
	}
}

func TestHostLockedLogin(t *testing.T) {
	for _, action := range []string{"unlock", "manual", "logout", "transient"} {
		t.Run(action, func(t *testing.T) {
			b := newBootstrapBridge(t.Context(), false)
			b.diagnostics = summarize(healthyDiagnosis(), true)
			b.homeserver.DefaultURL = "https://matrix.example"
			p := newTestHost()
			AttachHost(b, p, func() {}, func() {})
			var calls atomic.Int32
			b.matrix = matrixFixture(func(method string, _ any, out any) error {
				calls.Add(1)
				switch method {
				case "auth.login":
					return &core.HelperRPCError{Code: -32022}
				case "auth.restore_session":
					if action == "transient" && calls.Load() == 2 {
						return context.DeadlineExceeded
					}
					return json.Unmarshal([]byte(`{"mxid":"@alice:example","deviceId":"D","sessionGeneration":1}`), out)
				case "auth.logout":
					return json.Unmarshal([]byte(`{"loggedOut":true}`), out)
				}
				return fmt.Errorf("unexpected %s", method)
			})
			if _, err := b.SignIn("alice", "pass"); err == nil || b.GetHostState().Keyring != "awaiting_unlock" {
				t.Fatal("locked login lost")
			}
			b.Retry()
			if _, err := b.SignIn("alice", "pass"); err == nil || calls.Load() != 1 {
				t.Fatal("duplicate login while waiting")
			}
			wantCalls := int32(2)
			switch action {
			case "transient":
				if state := b.RetryUnlock(); state.Keyring != "awaiting_unlock" {
					t.Fatalf("failed restore reopened admission: %+v", state)
				}
				wantCalls++
				b.RetryUnlock()
			case "logout":
				if err := b.SignOut(); err != nil {
					t.Fatal(err)
				}
			case "manual":
				b.RetryUnlock()
			case "unlock":
				p.UnlockScreen()
			}
			waitForKeyringReady(t, b, p)
			if calls.Load() != wantCalls || (b.GetSnapshot().Account == nil) != (action == "logout") {
				t.Fatal("incorrect recovery or logout")
			}
		})
	}
}

func TestHostBatteryPausesContribution(t *testing.T) {
	if !isolatedHostSession(t) {
		return
	}
	p := newTestHost()
	// A downloaded cache entry can contribute independently of sender-owned seeds.
	data := []byte("cached ciphertext")
	seed, err := core.NewS4Seed(data)
	if err != nil {
		t.Fatal(err)
	}
	feed := &feedFixture{start: func(b *BootstrapBridge) {
		AttachHost(b, p, b.stopS2, func() {})
		cache := fileCacheDir(b.s2Config.origin, "@fixture:matrix.example", "fixture")
		if err := os.MkdirAll(cache, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cache, seed.ContentID()+".age"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}, helper: func(method string, _, reply map[string]any) error {
		if method == "file.list_cache" {
			reply["items"] = []map[string]any{{"content_id": seed.ContentID(), "ciphertext_size": len(data), "accessed_at": 1}}
		}
		return nil
	}}
	b, _, _ := fileTestSession(t, feed)
	policy := []byte(`{"session_generation":1,"policy":{"contribute":true,"rate_limit_bytes_per_second":null,"cache_quota_bytes":1073741824,"allow_on_battery":false,"allow_metered_network":true}}`)
	if result := b.SetS4TransferPolicy(policy); !result.OK {
		t.Fatal(result.Reason)
	}
	wait := func(name string, ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for !ready() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", name)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait("seed publication", func() bool { return feed.registrations.Load() > 0 })
	p.battery.Store(true)
	wait("seed withdrawal on battery", feed.withdrawn.Load)
	before := feed.registrations.Load()
	p.battery.Store(false)
	wait("seed republication on AC", func() bool { return feed.registrations.Load() > before })
}

func TestHostTransferProbes(t *testing.T)      { hostTransfer(t, false) }
func TestHostInterruptedTransfer(t *testing.T) { hostTransfer(t, true) }
func hostTransfer(t *testing.T, restart bool) {
	if !isolatedHostSession(t) {
		return
	}
	p := newTestHost()
	p.metered.Store(true)
	paused := make(chan struct{}, 1)
	b, _, _ := fileTestSession(t, &feedFixture{helper: func(method string, in, _ map[string]any) error {
		if method == "file.put_transfer" && in["status"] == "paused" {
			paused <- struct{}{}
		}
		return nil
	}})
	AttachHost(b, p, b.stopS2, func() {})
	path := filepath.Join(t.TempDir(), "large.bin")
	if err := os.WriteFile(path, make([]byte, 11<<20), 0600); err != nil {
		t.Fatal(err)
	}
	b.s4Open = func() (string, error) { return path, nil }
	pick := b.ChooseS4File([]byte(`{"session_generation":1,"media_kind":"file"}`))
	if !pick.OK {
		t.Fatal(pick.Reason)
	}
	token := (*pick.Value).(map[string]any)["selection_token"]
	send := fmt.Appendf(nil, `{"session_generation":1,"media_kind":"file","selection_token":"%s","room_id":"!room:test","operation_id":"large"}`, token)
	if r := b.SendChatAttachment(send); !r.OK {
		t.Fatal(r.Reason)
	}
	if r := b.StartFileDownload([]byte(`{"session_generation":1,"resource_ref":"chat:src1","source_id":"src1"}`)); !r.OK {
		t.Fatal(r.Reason)
	}
	snapshot := func() core.S4TransferTask {
		r := b.GetS4TransferSnapshot([]byte(`{"session_generation":1}`))
		if !r.OK {
			t.Fatal(r.Reason)
		}
		return (*r.Value).(core.S4TransferSnapshot).Tasks[0]
	}
	if task := snapshot(); task.PauseReason != "metered_network" {
		t.Fatal(task)
	}
	if restart {
		// Stop the live session without invoking the graceful quit checkpoint.
		b.stopS2()
		b.mu.Lock()
		b.startS3Locked()
		b.mu.Unlock()
		gen := awaitS3TestGeneration(t, b)
		select {
		case <-paused:
		case <-time.After(3 * time.Second):
			t.Fatal("startup did not checkpoint interrupted transfer")
		}
		r := b.GetS4TransferSnapshot(fmt.Appendf(nil, `{"session_generation":%d}`, gen))
		if !r.OK {
			t.Fatal(r.Reason)
		}
		tasks := (*r.Value).(core.S4TransferSnapshot).Tasks
		if len(tasks) != 1 || tasks[0].Status != "paused" || tasks[0].PauseReason != "user" {
			t.Fatal(tasks)
		}
		return
	}
	p.metered.Store(false)
	deadline := time.Now().Add(3 * time.Second)
	for snapshot().PauseReason != "" {
		if time.Now().After(deadline) {
			t.Fatal("metered pause persisted")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHostRetriesUnreadableWithdrawal(t *testing.T) {
	if !isolatedHostSession(t) {
		return
	}
	var log bytes.Buffer
	var path string
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		if !bytes.Contains(log.Bytes(), []byte("待关闭服务记录")) || bytes.Contains(log.Bytes(), []byte("private-game")) || bytes.Contains(log.Bytes(), []byte(path)) {
			t.Error("missing or unsafe withdrawal diagnostic")
		}
	})
	var closed atomic.Bool
	b, _, _ := fileTestSession(t, &feedFixture{
		start: func(b *BootstrapBridge) {
			cache := fileCacheDir(b.s2Config.origin, "@fixture:matrix.example", "fixture")
			path = withdrawalPath(cache, "fixture", "private-game")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("private-game"), 0600); err != nil {
				t.Fatal(err)
			}
		},
		handle: func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodDelete || r.URL.Path != "/v1/s2/services/private-game" {
				return false
			}
			closed.Store(true)
			fmt.Fprint(w, "{}")
			return true
		},
	})
	if !b.GetS2Registration().OK {
		t.Fatal("registration")
	}
	if err := os.WriteFile(path, []byte(`{"deviceRef":"fixture","resourceRef":"private-game"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if !b.GetS4TransferSnapshot([]byte(`{"session_generation":1}`)).OK || !closed.Load() {
		t.Fatal("repaired withdrawal skipped")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("missing acknowledgement")
	}
}

func TestHostReplaysOnlyRegisteredDevice(t *testing.T) {
	if !isolatedHostSession(t) {
		return
	}
	var attempts atomic.Int32
	var cache, slow, fast string
	feed := &feedFixture{start: func(b *BootstrapBridge) {
		cache = fileCacheDir(b.s2Config.origin, "@fixture:matrix.example", "fixture")
		if err := os.MkdirAll(cache+".withdrawals", 0700); err != nil {
			t.Fatal(err)
		}
		slow, fast = "game", "second"
		if withdrawalPath(cache, "fixture", slow) > withdrawalPath(cache, "fixture", fast) {
			slow, fast = fast, slow
		}
		for _, item := range []pendingWithdrawal{{"fixture", slow}, {"fixture", fast}, {"other", "game"}} {
			data, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(withdrawalPath(cache, item.DeviceRef, item.ResourceRef), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}, handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/s2/services/"+slow {
			attempts.Add(1)
			<-r.Context().Done()
			return true
		}
		if r.URL.Path != "/v1/s2/services/"+fast {
			return false
		}
		if r.Method != http.MethodDelete {
			t.Error(r.Method)
		}
		attempts.Add(1)
		fmt.Fprint(w, "{}")
		return true
	}}
	b, _, _ := fileTestSession(t, feed)
	if r := b.GetS2Registration(); !r.OK {
		t.Fatal(r.Reason)
	}
	if r := b.GetS4TransferSnapshot([]byte(`{"session_generation":1}`)); !r.OK {
		t.Fatal(r.Reason)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts %d", attempts.Load())
	}
	if _, err := os.Stat(withdrawalPath(cache, "fixture", slow)); err != nil {
		t.Fatal("timed-out withdrawal lost")
	}
	if _, err := os.Stat(withdrawalPath(cache, "fixture", fast)); !os.IsNotExist(err) {
		t.Fatal("missing acknowledgment")
	}
	if _, err := os.Stat(withdrawalPath(cache, "other", "game")); err != nil {
		t.Fatal("unrelated device record removed")
	}
}

func TestHostLockedStartupKeepsHelper(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	b := newBootstrapBridge(ctx, true)
	p := newTestHost()
	AttachHost(b, p, func() {}, cancel)
	var starts, restores atomic.Int32
	var unlocked atomic.Bool
	helper := &matrixFixtureHelper{matrixFixture: func(method string, _ any, out any) error {
		if method != "auth.restore_session" {
			t.Errorf("unexpected %s", method)
			return core.ErrHelperProtocol
		}
		restores.Add(1)
		if !unlocked.Load() {
			return &core.HelperRPCError{Code: -32022}
		}
		return json.Unmarshal([]byte(`{"mxid":"@user:test","deviceId":"D","sessionGeneration":1}`), out)
	}}
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		b.run(ctx, func() managedHelper { starts.Add(1); return helper }, func(managedHelper) core.Diagnosis { return healthyDiagnosis() })
	}()
	awaitProbe(t, b)
	for range 3 {
		b.Retry()
	}
	if b.GetHostState().Keyring != "awaiting_unlock" || restores.Load() != 1 {
		t.Fatal("startup polled locked keyring")
	}
	if b.RetryUnlock().Keyring != "awaiting_unlock" {
		t.Fatal("still locked")
	}
	unlocked.Store(true)
	p.UnlockScreen()
	waitForKeyringReady(t, b, p)
	if starts.Load() != 1 || restores.Load() != 3 || b.GetSnapshot().Account == nil {
		t.Fatal("helper replaced or session lost")
	}
}

func assertConnectionRejected(t *testing.T, b *BootstrapBridge) {
	t.Helper()
	if result := b.ConnectService("grant"); result.OK || result.Reason != "REASON_DEVICE_AUTH_REQUIRED" {
		t.Fatalf("expected connection rejection while recovery is pending, got %+v", result)
	}
}

func waitForKeyringReady(t *testing.T, b *BootstrapBridge, p *testHost) {
	t.Helper()
	deadline := time.After(4 * time.Second)
	for b.GetHostState().Keyring != "ready" {
		select {
		case <-p.changed:
		case <-deadline:
			t.Fatal("unlock timed out")
		}
	}
}

func revokeRoomMembership(stream *core.RevocationSync) error {
	return stream.ApplyBatch(core.RevocationBatch{ScannedThrough: 1, Head: 1, Events: []core.RevocationEvent{{
		Cursor: 1, Domain: "chat", SourceKind: "room", SourceID: "room-binding", SpaceID: "space",
		VisitorDeviceRef: "fixture", Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED,
	}}})
}

func TestHostReconnectChatRevocations(t *testing.T) {
	if !isolatedHostSession(t) {
		return
	}
	for _, scenario := range []string{"registration retry", "stream replacement"} {
		t.Run(scenario, func(t *testing.T) {
			var unavailable, caughtUp, restored atomic.Bool
			unavailable.Store(scenario == "registration retry")
			b, _, _ := fileTestSession(t, &feedFixture{
				handle: func(w http.ResponseWriter, r *http.Request) bool {
					switch r.URL.Path {
					case "/v1/s2/registrationChallenges":
						if unavailable.Load() {
							http.Error(w, "unavailable", http.StatusServiceUnavailable)
							return true
						}
					case "/v1/s5/revocations":
						caughtUp.Store(true)
					}
					return false
				},
				helper: func(method string, _, out map[string]any) error {
					if method == "auth.restore_session" {
						if !caughtUp.Load() {
							t.Error("Matrix restored before revocation catch-up")
						}
						restored.Store(true)
						out["mxid"], out["deviceId"], out["sessionGeneration"] = "@fixture:matrix.example", "fixture", 1
						out["verificationState"], out["homeserverUrl"] = "verified", "https://matrix.example"
					}
					return nil
				},
			})
			p := newTestHost()
			AttachHost(b, p, b.stopS2, func() {})
			generation := b.GetSnapshot().SessionGeneration
			if registration := b.GetS2Registration(); registration.OK == unavailable.Load() {
				t.Fatal("unexpected initial registration", registration)
			}
			p.Suspend()
			if !unavailable.Load() {
				until := time.Now().Add(3 * time.Second)
				for !caughtUp.Load() {
					if time.Now().After(until) {
						t.Fatal("initial stream")
					}
					time.Sleep(time.Millisecond)
				}
				b.s2.mu.Lock()
				old := b.s2.revocations
				b.s2.mu.Unlock()
				if err := old.Close(); err != nil {
					t.Fatal(err)
				}
			}
			caughtUp.Store(false)
			unavailable.Store(false)
			p.Resume()
			deadline := time.After(5 * time.Second)
			for b.GetHostState().Reconnecting {
				select {
				case <-p.changed:
				case <-deadline:
					t.Fatal("reconnect timed out")
				}
			}
			if !caughtUp.Load() || !restored.Load() {
				t.Fatal("admission reopened before recovery")
			}
			if b.host.activeFiles() != nil {
				t.Fatal("unexpected file service")
			}
			b.s2.mu.Lock()
			stream := b.s2.revocations
			b.s2.mu.Unlock()
			before, _, _ := b.s3Core.Watch(generation)
			err := revokeRoomMembership(stream)
			if err != nil {
				t.Fatal(err)
			}
			if after, _, active := b.s3Core.Watch(generation); !active || after.Revision <= before.Revision {
				t.Fatal("room departure did not notify the existing chat generation")
			}
		})
	}
}

func TestHostReconnectAfterRestoreFailure(t *testing.T) {
	if !isolatedHostSession(t) {
		return
	}
	p := newTestHost()
	failed := make(chan struct{})
	var restores atomic.Int32
	permits := &visitorPermitFixture{}
	b := verifiedVisitorSession(t, permits, func() error {
		if restores.Add(1) == 1 {
			close(failed)
			return context.DeadlineExceeded
		}
		return nil
	})
	AttachHost(b, p, b.stopS2, func() {})
	checkMesh := enableVisitorMesh(t, b)
	if !b.ListGrants("").OK {
		t.Fatal("list grants")
	}
	var before MeshAddress
	for until := time.Now().Add(3 * time.Second); before.IP == ""; {
		if time.Now().After(until) {
			t.Fatal("missing active mapping")
		}
		time.Sleep(time.Millisecond)
		before = checkMesh("on").Addresses["grant"]
	}
	p.Suspend()
	p.Resume()
	deadline := time.After(5 * time.Second)
	select {
	case <-failed:
	case <-deadline:
		t.Fatal("restore timed out")
	}
	p.NetworkChanged(true)
	for {
		select {
		case state := <-p.changed:
			if !state.Reconnecting {
				if !permits.refreshed.Load() {
					t.Fatal("admission reopened before Matrix refresh")
				}
				after := checkMesh("on").Addresses["grant"]
				if after.IP != before.IP || after.HardExp != before.HardExp || !b.ConnectService("grant").OK {
					t.Fatal("active grant lost or renewed on retry")
				}
				return
			}
		case <-deadline:
			t.Fatal("recovery timed out")
		}
	}
}

type visitorPermitFixture struct {
	requests            atomic.Int32
	firstExpiry         atomic.Int64
	restored, refreshed atomic.Bool
}

// Publish a loopback greeting through the real service gate. A successful
// local dial alone cannot distinguish admission from an immediate close.
func verifiedVisitorSession(t *testing.T, permits *visitorPermitFixture, restore func() error) *BootstrapBridge {
	t.Helper()
	target, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { target.Close() })
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			if _, err := io.WriteString(conn, "hello"); err != nil {
				t.Error(err)
			}
			conn.Close()
		}
	}()
	public, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	pub := encode(public)
	binding := &v1.S4FileEncryptionKeyBinding{DeviceId: "fixture", DeviceRef: "fixture", Mxid: "@fixture:matrix.example", DevicePub: pub, DeviceAgePub: pub}
	access := &v1.ServiceAccess{Protocol: "TCP", Ports: []uint32{uint32(target.Addr().(*net.TCPAddr).Port)}}
	scope, err := json.Marshal(access)
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(time.Minute)
	var endpoints atomic.Value
	feed := &feedFixture{binding: binding, permitPub: pub}
	feed.handle = func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/v1/s2/services":
			var req struct{ Endpoints json.RawMessage }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return true
			}
			endpoints.Store(req.Endpoints)
			fmt.Fprintf(w, `{"service":{"name":"Game","providerDeviceRef":"fixture","resourceRef":"game","access":%s}}`, scope)
		case "/v1/s2/services/game:discover":
			fmt.Fprintf(w, `{"service":{"providerDeviceRef":"fixture","resourceRef":"game"},"endpoints":%s}`, endpoints.Load())
		case "/v1/s2/grants":
			fmt.Fprintf(w, `{"grants":[{"grantId":"grant","visitorDeviceRef":"fixture","sourceId":"source","resourceRef":"game","access":%s,"state":"GRANT_STATE_APPROVED","hardExp":"%s"}]}`, scope, exp.Format(time.RFC3339))
		case "/v1/s2/permits":
			until := exp
			if permits.requests.Add(1) == 1 {
				until = time.Now().Add(3 * time.Second)
				permits.firstExpiry.Store(until.Unix())
			}
			payload, err := json.Marshal(v1.PermitClaims{GrantID: "grant", VisitorDeviceRef: "fixture", Access: access, PermitID: "permit", SourceID: "source",
				MXID: binding.Mxid, DeviceID: "fixture", DevicePub: pub, Issuer: "https://" + r.Host, Aud: "fixture", ResourceRef: "game", StateVersion: "0", Exp: until.Unix(), HardExp: exp.Unix()})
			if err != nil {
				t.Error(err)
				return true
			}
			unsigned := encode([]byte(`{"typ":"evernet-permit-v1","alg":"Ed25519","kid":"key"}`)) + "." + encode(payload)
			fmt.Fprintf(w, `{"permit":"%s.%s"}`, unsigned, encode(ed25519.Sign(key, []byte(unsigned))))
		default:
			return false
		}
		return true
	}
	feed.helper = func(method string, in, out map[string]any) error {
		switch method {
		case "business.sign":
			if in["purpose"] == "tcp_pop" {
				message := fmt.Sprintf("evernet.s2.tcp-pop.v1\n%s\n%s\n%s\n%s\n", encode([]byte("fixture")), encode([]byte("game")), in["challenge_nonce"], in["permit_sha256"])
				out["business_signature"] = encode(ed25519.Sign(key, []byte(message)))
			}
		case "devices.list":
			return &core.HelperRPCError{Code: -32022}
		case "auth.restore_session":
			if err := restore(); err != nil {
				return err
			}
			permits.restored.Store(true)
			out["mxid"], out["deviceId"], out["sessionGeneration"] = binding.Mxid, "fixture", 1
			out["verificationState"], out["homeserverUrl"] = "verified", "https://matrix.example"
		case "rooms.list":
			if permits.restored.Load() {
				permits.refreshed.Store(true)
			}
		case "auth.logout":
			t.Error("unexpected logout")
		}
		return nil
	}
	b, _, _ := fileTestSession(t, feed)
	if !b.GetS4TransferSnapshot([]byte(`{"session_generation":1}`)).OK || !b.GetS2Registration().OK {
		t.Fatal("registration")
	}
	if result := b.PublishService(S2PublishInput{Name: "Game", LocalTarget: target.Addr().String(), Access: access}); !result.OK {
		t.Fatal(result)
	}
	return b
}

func enableVisitorMesh(t *testing.T, b *BootstrapBridge) func(string) *MeshStatus {
	t.Helper()
	b.s2.meshAdapter = core.NewMemoryMeshAdapter()
	scope := json.RawMessage(`{"session_generation":1}`)
	if result := b.SetSystemMesh([]byte(`{"session_generation":1,"enabled":true}`)); !result.OK {
		t.Fatal(result)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := b.GetSystemMesh(scope); !got.OK || got.Value.State != "starting" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	return func(want string) *MeshStatus {
		t.Helper()
		got := b.GetSystemMesh(scope)
		if !got.OK || got.Value.State != want {
			t.Fatalf("want mesh %s, got %+v %s", want, got.Value, got.Reason)
		}
		return got.Value
	}
}

func TestHostVerifiedUnlock(t *testing.T) {
	if !isolatedHostSession(t) {
		return
	}
	probing := make(chan struct{})
	resume := make(chan struct{})
	var attempts atomic.Int32
	var permits visitorPermitFixture
	b := verifiedVisitorSession(t, &permits, func() error {
		switch attempts.Add(1) {
		case 1:
			close(probing)
			select {
			case <-resume:
			case <-t.Context().Done():
				return context.Canceled
			}
			return &core.HelperRPCError{Code: -32022}
		case 2:
			return context.DeadlineExceeded
		case 3:
			return &core.HelperRPCError{Code: matrixRequestFailed}
		}
		return nil
	})
	p := newTestHost()
	AttachHost(b, p, b.stopS2, func() {})
	checkMesh := enableVisitorMesh(t, b)
	checkMesh("on")
	proxy := b.ConnectService("grant")
	if !proxy.OK {
		t.Fatal(proxy)
	}
	checkVisitor := func(allowed bool) {
		t.Helper()
		conn, err := net.DialTimeout("tcp", proxy.Value.LocalAddress, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var greeting [5]byte
		n, err := io.ReadFull(conn, greeting[:])
		if allowed {
			if err != nil || string(greeting[:]) != "hello" {
				t.Fatalf("visitor greeting %q: %v", greeting, err)
			}
		} else if n != 0 || err != io.EOF {
			t.Fatalf("visitor admitted during unlock wait: %q, %v", greeting, err)
		}
	}
	checkVisitor(true)
	checkWaiting := func() {
		t.Helper()
		if b.GetHostState().Keyring != "awaiting_unlock" {
			t.Fatal("left unlock wait")
		}
		b.mu.Lock()
		verified := b.account != nil && b.account.VerificationState == "verified" && b.account.DeviceID == "fixture" &&
			b.account.MXID == "@fixture:matrix.example" && b.logout == logoutIdle
		b.mu.Unlock()
		if !verified {
			t.Fatal("lost verified session")
		}
		assertConnectionRejected(t, b)
		checkVisitor(false)
		if permits.requests.Load() != 1 {
			t.Fatal("visitor requested a new permit while locked")
		}
		checkMesh("paused")
	}
	if _, err := b.ListDevices(); err == nil {
		t.Fatal("expected locked keyring")
	}
	checkWaiting()
	// The revocation stream also rejects paused flows. After the short
	// permit expires, an early visitor rejection must avoid renewal too.
	time.Sleep(time.Until(time.Unix(permits.firstExpiry.Load(), 0)))
	checkWaiting()
	p.LockScreen()
	p.UnlockScreen()
	timeout := time.After(3 * time.Second)
	select {
	case <-probing:
		checkMesh("paused")
		checkVisitor(false)
		close(resume)
	case <-timeout:
		t.Fatal("automatic retry did not start")
	}
	for b.GetHostState().Keyring != "awaiting_unlock" {
		select {
		case <-p.changed:
		case <-timeout:
			t.Fatal("automatic retry timed out")
		}
	}
	checkWaiting()
	b.RetryUnlock()
	checkWaiting()
	b.RetryUnlock()
	checkWaiting()
	p.LockScreen()
	if state := b.RetryUnlock(); state.Keyring != "ready" || attempts.Load() != 4 {
		t.Fatal(state)
	}
	checkMesh("paused")
	p.UnlockScreen()
	checkMesh("on")
	if result := b.ConnectService("grant"); !result.OK || result.Value.LocalAddress != proxy.Value.LocalAddress {
		t.Fatal(result)
	}
	checkVisitor(true)
	if permits.requests.Load() != 2 {
		t.Fatal("expected permit renewal on the unlocked visitor")
	}
}

type unlockBarrierHost struct {
	*testHost
	probing chan struct{}
	resume  chan struct{}
}

func (p *unlockBarrierHost) Notify(state HostState) {
	p.testHost.Notify(state)
	if state.Keyring == "probing_keyring" {
		close(p.probing)
		<-p.resume
	}
}

func TestHostRevocationDuringUnlockAndLogout(t *testing.T) {
	if !isolatedHostSession(t) {
		return
	}
	b, _, _ := fileTestSession(t, &feedFixture{helper: func(method string, _, out map[string]any) error {
		switch method {
		case "devices.list":
			return &core.HelperRPCError{Code: matrixKeyringLocked}
		case "auth.restore_session":
			out["mxid"], out["deviceId"], out["sessionGeneration"] = "@fixture:matrix.example", "fixture", 1
			out["verificationState"], out["homeserverUrl"] = "verified", "https://matrix.example"
		}
		return nil
	}})
	p := &unlockBarrierHost{newTestHost(), make(chan struct{}), make(chan struct{})}
	resume := sync.OnceFunc(func() { close(p.resume) })
	defer resume()
	AttachHost(b, p, b.stopS2, func() {})
	generation := b.GetSnapshot().SessionGeneration
	if !b.GetS4TransferSnapshot([]byte(`{"session_generation":1}`)).OK || !b.GetS2Registration().OK {
		t.Fatal("expected an active registered session")
	}
	b.s2.mu.Lock()
	stream := b.s2.revocations
	b.s2.mu.Unlock()
	if _, err := b.ListDevices(); err == nil || b.GetHostState().Keyring != "awaiting_unlock" {
		t.Fatal("expected locked keyring")
	}
	deadline := time.After(5 * time.Second)
	unlocked := make(chan HostState, 1)
	go func() { unlocked <- b.RetryUnlock() }()
	select {
	case <-p.probing:
	case <-deadline:
		t.Fatal("unlock did not start")
	}
	// Logout must wait for the probe. The stream must still notify chat.
	logout := make(chan error, 1)
	go func() { logout <- b.SignOut() }()
	before, _, _ := b.s3Core.Watch(generation)
	revoked := make(chan error, 1)
	go func() {
		revoked <- revokeRoomMembership(stream)
	}()
	select {
	case err := <-revoked:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-logout:
		t.Fatalf("logout overtook unlock: %v", err)
	case <-deadline:
		t.Fatal("revocation stalled behind unlock")
	}
	if after, _, active := b.s3Core.Watch(generation); !active || after.Revision <= before.Revision {
		t.Fatal("chat missed revocation during unlock")
	}
	resume()
	select {
	case state := <-unlocked:
		if state.Keyring != "ready" {
			t.Fatal(state)
		}
	case <-deadline:
		t.Fatal("unlock stalled")
	}
	select {
	case err := <-logout:
		if err != nil {
			t.Fatal(err)
		}
	case <-deadline:
		t.Fatal("logout stalled")
	}
	if snapshot := b.GetSnapshot(); snapshot.Account != nil || snapshot.SessionGeneration != 0 || snapshot.SessionState != "ready" {
		t.Fatal("session survived logout")
	}
}
