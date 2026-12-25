package bootstrap

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const hostHelperTimeout = 450 * time.Millisecond

// HostEvents are delivered serially by the native UI thread.
// Close and Quit return true when the native event must be canceled.
type HostEvents struct {
	Suspend, Resume, LockScreen, UnlockScreen func()
	NetworkChanged                            func(online bool)
	Close, Quit                               func() bool
	Activate, EndSession                      func()
	TrayChanged                               func(bool)
}

type HostPlatform interface {
	Listen(HostEvents)
	IsOnBattery() bool
	Metered() bool
	Hide()
	Minimize()
	Focus()
	Notify(HostState)
	Exit(force bool)
}

type QuitImpact struct {
	Transfers  bool `json:"transfers"`
	Services   bool `json:"services"`
	SystemMesh bool `json:"systemMesh"`
}

type HostState struct {
	QuitImpact
	AutoUpload           bool   `json:"autoUpload"`
	CrashReport          string `json:"crashReport"`
	DiagnosticGeneration uint64 `json:"diagnosticGeneration"`
	Reconnecting         bool   `json:"reconnecting"`
	Keyring              string `json:"keyring"`
	Confirmation         string `json:"confirmation"`
	QuitOnClose          bool   `json:"quitOnClose"`
	TrayUnavailable      bool   `json:"trayUnavailable"`
	Draining             bool   `json:"draining"`
}

type desktopHost struct {
	mu                 sync.Mutex
	locked             atomic.Bool
	paused             atomic.Bool
	suspended, offline bool
	cancelRecovery     context.CancelFunc
	draining           atomic.Bool
	uploads            atomic.Int32
	network            atomic.Pointer[s2Session]
	mesh               atomic.Pointer[desktopMesh]
	files              atomic.Pointer[fileService]
	state              HostState
	preference         string
	platform           HostPlatform
	hidden             bool // UI thread only
	stop, force        func()
	done               chan struct{}
}

func (h *desktopHost) load(path string) {
	h.state.Keyring = "ready"
	h.state.TrayUnavailable = true
	if path != "" {
		h.preference = path + ".quit-on-close"
		_, err := os.Stat(h.preference)
		switch {
		case err == nil:
			h.state.QuitOnClose = true
		case !errors.Is(err, os.ErrNotExist):
			slog.Warn("无法读取关窗设置，暂时保留后台运行")
			h.preference = ""
		}
	}
}

func (b *BootstrapBridge) GetHostState() HostState {
	b.host.mu.Lock()
	defer b.host.mu.Unlock()
	return b.host.state
}

func (b *BootstrapBridge) SetQuitOnClose(enabled bool) bool {
	h := &b.host
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.preference == "" || h.state.Draining {
		return false
	}
	if enabled {
		if os.MkdirAll(filepath.Dir(h.preference), 0700) != nil {
			return false
		}
		file, err := os.OpenFile(h.preference, os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil || file.Close() != nil {
			return false
		}
	} else if err := os.Remove(h.preference); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	h.state.QuitOnClose = enabled
	return true
}

func AttachHost(b *BootstrapBridge, p HostPlatform, stop, force func()) {
	h := &b.host
	h.mu.Lock()
	h.platform, h.force = p, force
	h.mu.Unlock()
	h.stop = func() {
		b.checkpointTransfers()
		stop()
	}
	p.Listen(HostEvents{
		Suspend: func() { b.changeConnectivity(systemSuspended) },
		Resume:  func() { b.changeConnectivity(systemResumed) },
		NetworkChanged: func(online bool) {
			if online {
				b.changeConnectivity(networkOnline)
			} else {
				b.changeConnectivity(networkOffline)
			}
		},
		LockScreen: func() { SetSystemMeshPaused(b, true) },
		UnlockScreen: func() {
			SetSystemMeshPaused(b, false)
			if h.locked.Load() {
				go b.RetryUnlock()
			}
		},
		Activate: h.activate,
		EndSession: func() {
			// The OS cannot cancel session termination or wait on the UI loop.
			h.mu.Lock()
			if !h.state.Draining {
				h.beginDrain()
			}
			done := h.done
			h.mu.Unlock()
			<-done
		},
		Quit: b.quit,
		Close: func() bool {
			state := b.GetHostState()
			if state.QuitOnClose || state.Draining || state.Confirmation != "" {
				return b.quit()
			}
			if state.TrayUnavailable {
				p.Minimize()
				p.Notify(state)
			} else {
				h.hidden = true
				p.Hide()
			}
			return true
		},
		TrayChanged: func(available bool) {
			h.mu.Lock()
			h.state.TrayUnavailable = !available
			state := h.state
			h.mu.Unlock()
			if !available && h.hidden {
				h.hidden = false
				p.Minimize()
			}
			p.Notify(state)
		},
	})
}

func (h *desktopHost) activate() {
	h.hidden = false
	h.platform.Focus()
}

func (h *desktopHost) trackUpload() func() {
	h.uploads.Add(1)
	return func() { h.uploads.Add(-1) }
}

// Cold restoration can precede window creation. Read the attached
// platform at sampling time so the same file session picks it up.
func (h *desktopHost) onBattery() (bool, error) {
	h.mu.Lock()
	p := h.platform
	h.mu.Unlock()
	return p != nil && p.IsOnBattery(), nil
}
func (h *desktopHost) metered() (bool, error) {
	h.mu.Lock()
	p := h.platform
	h.mu.Unlock()
	return p != nil && p.Metered(), nil
}

func (h *desktopHost) activeFiles() *fileService {
	service := h.files.Load()
	if service == nil || service.ctx.Err() != nil {
		return nil
	}
	return service
}

// Quit runs on the UI thread. Session locks may be held across unrelated
// RPCs, so read activity published by the owners of the live resources.
func (h *desktopHost) quitImpact() QuitImpact {
	network := h.network.Load()
	mesh := h.mesh.Load()
	impact := QuitImpact{
		Services:   network != nil && network.published.Load(),
		SystemMesh: mesh != nil && mesh.ctx.Err() == nil,
		Transfers:  h.uploads.Load() > 0,
	}
	if service := h.activeFiles(); service != nil && !impact.Transfers {
		if service.starting.Load() > 0 {
			impact.Transfers = true
			return impact
		}
		// Prefer a current snapshot. If a worker holds the chat lock during
		// an RPC, include starts still handing off to the snapshot.
		active := make(chan bool, 1)
		go func() { active <- service.chat.GetS4TransferSnapshot().Capsule.Active > 0 }()
		select {
		case impact.Transfers = <-active:
		case <-time.After(100 * time.Millisecond):
			impact.Transfers = service.starting.Load() > 0 || service.downloading.Load()
		}
	}
	return impact
}

func (b *BootstrapBridge) quit() bool {
	h := &b.host
	h.mu.Lock()
	if h.state.Draining {
		h.mu.Unlock()
		return true
	}
	if h.state.Confirmation == "" {
		h.state.QuitImpact = h.quitImpact()
		if h.state.QuitImpact == (QuitImpact{}) {
			h.beginDrain()
		} else {
			h.state.Confirmation = rand.Text()
		}
	}
	state := h.state
	h.mu.Unlock()
	if state.Confirmation != "" {
		h.activate()
	}
	h.platform.Notify(state)
	return true
}

func (b *BootstrapBridge) ResolveQuit(confirmation string, accept bool) bool {
	h := &b.host
	h.mu.Lock()
	if confirmation == "" || h.state.Confirmation != confirmation {
		h.mu.Unlock()
		return false
	}
	h.state.Confirmation = ""
	h.state.QuitImpact = QuitImpact{}
	if accept {
		h.beginDrain()
	}
	state := h.state
	h.mu.Unlock()
	h.platform.Notify(state)
	return true
}

func (h *desktopHost) beginDrain() {
	h.state.Confirmation = ""
	h.state.Draining = true
	h.draining.Store(true)
	if h.cancelRecovery != nil {
		h.cancelRecovery()
	}
	h.done = make(chan struct{})
	go h.drain()
}

// Reserve the final 1.7s for context-owned EasyTier processes and the
// helper's bounded drain, shutdown and wait phases (450ms each).
func (h *desktopHost) drain() {
	grace := time.AfterFunc(8*time.Second, h.force)
	defer grace.Stop()
	hard := time.AfterFunc(9700*time.Millisecond, func() { h.platform.Exit(true) })
	defer hard.Stop()
	h.stop()
	close(h.done)
	// The native adapter waits for the event loop to return, so the hard
	// deadline also covers a wedged UI thread after successful cleanup.
	h.platform.Exit(false)
}

func (b *BootstrapBridge) checkpointTransfers() {
	service := b.host.activeFiles()
	if service == nil {
		return
	}
	for _, task := range service.chat.GetS4TransferSnapshot().Tasks {
		if task.Status == "active" {
			// Pause persists the verified bitfield before joining the worker.
			reportFileWorkerError(service.ctx, "pause_transfer", service.chat.SetFileTaskAction(service.ctx, task.ID, "pause"))
		}
	}
}

func (b *BootstrapBridge) setKeyring(state string) {
	h := &b.host
	h.mu.Lock()
	if h.state.Keyring == state {
		h.mu.Unlock()
		return
	}
	if state == "awaiting_unlock" {
		b.events.Helper("KEYRING_LOCKED")
	} else {
		b.events.Helper(state)
	}
	h.state.Keyring = state
	h.locked.Store(state != "ready")
	snapshot, platform := h.state, h.platform
	h.mu.Unlock()
	b.syncSystemMeshPaused()
	if platform != nil {
		platform.Notify(snapshot)
	}
}

func (b *BootstrapBridge) finishUnlock() {
	if !b.host.locked.Load() {
		return
	}
	b.setKeyring("ready")
	b.host.mu.Lock()
	b.scheduleRecoveryLocked()
	b.host.mu.Unlock()
}

func (b *BootstrapBridge) RetryUnlock() HostState {
	b.operations.Lock()
	defer b.operations.Unlock()
	if b.host.locked.Load() && !b.host.draining.Load() {
		b.setKeyring("probing_keyring")
		if b.ensureUnlockHelper != nil {
			b.ensureUnlockHelper()
		}
		if err := b.restoreSession(); err != nil {
			b.setKeyring("awaiting_unlock")
		} else {
			b.finishUnlock()
			b.mu.Lock()
			b.startS3Locked()
			b.mu.Unlock()
		}
	}
	return b.GetHostState()
}
