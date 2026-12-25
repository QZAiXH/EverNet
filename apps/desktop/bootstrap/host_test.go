package bootstrap

import (
	"context"
	"fmt"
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
)

type testHost struct {
	HostEvents
	window  string
	changed chan HostState
	exited  chan bool
}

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

func TestHostQuitConfirmation(t *testing.T) {
	t.Setenv("EVERNET_DATA_DIR", t.TempDir())
	b := newS2TestBridge(t, matrixFixture(func(string, any, any) error { return nil }))
	gate := attachS2TestGate(b)
	p := newTestHost()
	AttachHost(b, p, func() { gate.cancel(); <-gate.done }, func() {})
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
	if !b.ResolveQuit(state.Confirmation, false) || gate.ctx.Err() != nil {
		t.Fatal("cancel interrupted service")
	}
	p.Quit()
	next := b.GetHostState()
	if b.ResolveQuit(state.Confirmation, true) || !b.ResolveQuit(next.Confirmation, true) || b.ResolveQuit(next.Confirmation, true) {
		t.Fatal("confirmation must be single-use")
	}
	select {
	case forced := <-p.exited:
		if forced || gate.ctx.Err() == nil {
			t.Fatal("did not drain gate")
		}
	case <-time.After(time.Second):
		t.Fatal("quit hung")
	}
}

func TestHostStalledShutdown(t *testing.T) {
	root := t.TempDir()
	t.Setenv("EVERNET_DATA_DIR", root)
	b := newS2TestBridge(t, matrixFixture(func(string, any, any) error { return context.DeadlineExceeded }))
	gate := attachS2TestGate(b)
	p := newTestHost()
	release := make(chan struct{})
	defer close(release)
	childCtx, force := context.WithCancel(t.Context())
	defer force()
	helperPath := filepath.Join(root, "stuck-helper")
	if err := os.WriteFile(helperPath, []byte("#!/bin/sh\nexec sleep 60\n"), 0700); err != nil {
		t.Fatal(err)
	}
	child, err := core.StartHelper(childCtx, helperPath, core.HelperOptions{ShutdownTimeout: hostHelperTimeout})
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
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
	if gate.ctx.Err() == nil {
		t.Fatal("gate left open")
	}
	dir := fileCacheDir("https://control.example.test", "@tester:example.test", "DEVICE") + ".withdrawals"
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("missing compensation: %v %v", entries, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil || string(data) != `{"deviceRef":"device-ref","resourceRef":"published-service"}` {
		t.Fatalf("bad compensation %s %v", data, err)
	}
}

func TestHostGracefulQuit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux test certificate pool")
	}
	if os.Getenv("EVERNET_HOST_TEST_SESSION") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHostGracefulQuit$")
		cmd.Env = append(os.Environ(), "EVERNET_HOST_TEST_SESSION=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
		return
	}
	uploadStarted := make(chan struct{})
	continueUpload := make(chan struct{})
	resume := sync.OnceFunc(func() { close(continueUpload) })
	var closed atomic.Bool
	feed := &feedFixture{handle: func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/v1/s4/chatAttachmentSources":
			close(uploadStarted)
			<-continueUpload
			return false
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
	b, _, _ := fileTestSession(t, feed)
	defer resume()
	p := newTestHost()
	AttachHost(b, p, b.stopS2, func() {})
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
	if !state.Services || !state.SystemMesh || !b.ResolveQuit(state.Confirmation, true) {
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
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("acknowledged service still pending: %v %v", entries, err)
	}
}
