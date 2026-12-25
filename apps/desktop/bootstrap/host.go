package bootstrap

import (
	"crypto/rand"
	"errors"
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
	Close, Quit          func() bool
	Activate, EndSession func()
	TrayChanged          func(bool)
}

type HostPlatform interface {
	Listen(HostEvents)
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
	Busy       bool `json:"busy"`
}

type HostState struct {
	QuitImpact
	Confirmation    string `json:"confirmation"`
	QuitOnClose     bool   `json:"quitOnClose"`
	TrayUnavailable bool   `json:"trayUnavailable"`
	Draining        bool   `json:"draining"`
}

type desktopHost struct {
	mu          sync.Mutex
	draining    atomic.Bool
	uploads     atomic.Int32
	state       HostState
	preference  string
	platform    HostPlatform
	hidden      bool // UI thread only
	stop, force func()
	done        chan struct{}
}

func (h *desktopHost) load(path string) {
	h.state.TrayUnavailable = true
	if path != "" {
		h.preference = path + ".quit-on-close"
		_, err := os.Stat(h.preference)
		h.state.QuitOnClose = err == nil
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
	h.platform, h.force = p, force
	h.stop = func() {
		b.checkpointTransfers()
		stop()
	}
	p.Listen(HostEvents{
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

func (b *BootstrapBridge) quitImpact() QuitImpact {
	b.mu.Lock()
	s, chat := b.s2, b.s3
	b.mu.Unlock()
	impact := QuitImpact{Transfers: b.host.uploads.Load() > 0}
	if s != nil {
		s.mu.Lock()
		impact.Services = len(s.gates)+len(s.closing) > 0
		mesh := s.mesh.status().State
		impact.SystemMesh = mesh != "off" && mesh != "failed"
		s.mu.Unlock()
	}
	if chat != nil {
		chat.files.init.Lock()
		service := chat.files.service
		chat.files.init.Unlock()
		if service != nil && service.ctx.Err() == nil {
			impact.Transfers = impact.Transfers || service.chat.GetS4TransferSnapshot().Capsule.Active > 0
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
		// An in-flight RPC can hold a session lock. Ask for confirmation
		// conservatively instead of hanging the native close callback.
		result := make(chan QuitImpact, 1)
		go func() { result <- b.quitImpact() }()
		select {
		case h.state.QuitImpact = <-result:
		case <-time.After(100 * time.Millisecond):
			h.state.Busy = true
		}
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
	b.mu.Lock()
	chat := b.s3
	b.mu.Unlock()
	if chat == nil {
		return
	}
	chat.files.init.Lock()
	service := chat.files.service
	chat.files.init.Unlock()
	if service == nil || service.ctx.Err() != nil {
		return
	}
	for _, task := range service.chat.GetS4TransferSnapshot().Tasks {
		if task.Status == "active" {
			// Pause persists the verified bitfield before joining the worker.
			reportFileWorkerError(service.ctx, "pause_transfer", service.chat.SetFileTaskAction(service.ctx, task.ID, "pause"))
		}
	}
}
