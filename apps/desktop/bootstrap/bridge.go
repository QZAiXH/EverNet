// Package bootstrap owns the desktop startup probe and Matrix session bridge.
package bootstrap

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const (
	clientVersion          = core.DesktopVersion
	defaultControlPlaneURL = "http://127.0.0.1:8080"
	probeInterval          = 15 * time.Second
	s3ProbeInterval        = 4 * time.Second
	probeTimeout           = 2 * time.Second
)

// BootstrapBridge is the complete EverNet service exposed to the WebView.
type BootstrapBridge struct {
	sessionAdmission
	mu              sync.Mutex
	ctx             context.Context
	matrix          matrixCaller
	diagnostics     DiagnosticSummary
	snapshotSeq     uint64
	devicesRevision uint64
	homeserver      Homeserver
	homeserverPath  string
	probedURL       string
	verification    *VerificationState
	promptDismissed bool
	recheck         chan struct{}
	s2Config        S2Config
	s2              *s2Session
	s2Sessions      sync.WaitGroup
	s2Withdrawal    *s2ServiceWithdrawal
	crashMarker     string
	events          core.DiagnosticEvents
	removeTemp      func(string) error
	saveDiagnostic  func() (string, error)
	s4Open, s4Save  func() (string, error)
	s3Core          core.S3Core
	s3              *desktopS3Session
	s3Capable       bool
	s3Suspended     bool
	s3Blocked       bool
	matrixHealth    *http.Client

	pendingIdentityResetReason string
	pendingMatrixSignOuts      []string

	ensureUnlockHelper func() // guarded by operations
}

type Readiness struct {
	Checking            bool                  `json:"checking"`
	LocalCore           core.DiagnosticStatus `json:"localCore"`
	Service             core.DiagnosticStatus `json:"service"`
	Configuration       string                `json:"configuration"`
	HelperUnreaped      bool                  `json:"helperUnreaped,omitempty"`
	ServerConfigInvalid bool                  `json:"serverConfigInvalid,omitempty"`
}

type Snapshot struct {
	PendingIdentityResetReason string   `json:"pendingIdentityResetReason,omitempty"`
	PendingMatrixSignOuts      []string `json:"pendingMatrixSignOuts,omitempty"`
	Diagnostics
	Account            *Account           `json:"account"`
	SessionState       string             `json:"sessionState"`
	SessionGeneration  uint64             `json:"sessionGeneration,omitzero"`
	SessionRevision    uint64             `json:"sessionRevision"`
	SnapshotSequence   uint64             `json:"snapshotSequence"`
	DevicesRevision    uint64             `json:"devicesRevision"`
	Homeserver         Homeserver         `json:"homeserver"`
	ActiveVerification *VerificationState `json:"activeVerification"`
}

// DiagnosticSummary contains only whitelisted statuses, versions, and measured latency.
type DiagnosticSummary struct {
	Readiness
	AppVersion        string            `json:"appVersion"`
	ClientVersion     string            `json:"clientVersion"`
	ConnectionState   string            `json:"connectionState"`
	RustVersion       string            `json:"rustVersion,omitempty"`
	ProtocolVersion   string            `json:"protocolVersion,omitempty"`
	ComponentVersions map[string]string `json:"componentVersions,omitempty"`
	LatencyMillis     *float64          `json:"latencyMillis,omitempty"`
}

type Diagnostics struct {
	DiagnosticSummary
	DiagnosticsText string `json:"diagnosticsText"`
}

type managedHelper interface {
	Close() error
	Reaped() bool
}

// Start starts the probe loop. The returned stop function waits for helper cleanup
// and is kept by the native host, outside the bound method set.
func Start(ctx context.Context, helperPath string) (*BootstrapBridge, func()) {
	return StartWithHelperOptions(ctx, helperPath, core.HelperOptions{
		RequestTimeout: probeTimeout, ShutdownTimeout: 3 * time.Second,
	})
}

func StartWithHelperOptions(ctx context.Context, helperPath string, options core.HelperOptions) (*BootstrapBridge, func()) {
	return desktopBridge(ctx).start(func() string { return helperPath }, options, S2Config{})
}

func StartWithS2(ctx context.Context, helperPath string, config S2Config) (*BootstrapBridge, func()) {
	return desktopBridge(ctx).startWithS2(func() string { return helperPath }, config)
}

// StartDesktop records a single session even when configuration prevents
// the native window and helper from starting.
func StartDesktop(ctx context.Context, installDir, helperPath, corePath string) (*BootstrapBridge, func(), error) {
	bridge := desktopBridge(ctx)
	started := time.Now()
	config, err := LoadDesktopConfig(installDir)
	if err != nil {
		bridge.events.ConfigFailure(started, err)
		bridge.events.Stop()
		return nil, nil, err
	}
	config.CorePath = corePath
	active, shutdown := bridge.startWithS2(func() string {
		if helperPath != "" {
			return helperPath
		}
		return FindHelper(installDir)
	}, config)
	return active, shutdown, nil
}

func (bridge *BootstrapBridge) startWithS2(helperPath func() string, config S2Config) (*BootstrapBridge, func()) {
	return bridge.start(helperPath, core.HelperOptions{
		RequestTimeout: probeTimeout, ShutdownTimeout: hostHelperTimeout,
	}, config)
}

func desktopBridge(ctx context.Context) *BootstrapBridge {
	bridge := newBootstrapBridge(ctx, false)
	if err := bridge.events.Start(desktopDataDir(), desktopProfile()); err != nil {
		slog.Warn("无法写入本地诊断日志")
	}
	bridge.events.Host("starting")
	bridge.events.Helper("unconfigured")
	bridge.events.EasyTier("stopped")
	bridge.events.Mesh("off")
	return bridge
}

func (bridge *BootstrapBridge) start(helperPath func() string, options core.HelperOptions, config S2Config) (*BootstrapBridge, func()) {
	started := time.Now()
	endpoint, valid := controlPlaneURL(os.LookupEnv, config.origin)
	ctx, cancel := context.WithCancel(bridge.ctx)
	bridge.ctx = ctx
	bridge.configure(valid)
	options.Events = &bridge.events
	if !valid {
		bridge.events.ConfigFailure(started, nil)
	}
	if valid {
		bridge.matrixHealth = newMatrixHealthClient()
	}
	config.origin = endpoint
	if err := bridge.events.RecoverEasyTier(); err != nil {
		bridge.events.EasyTier("error")
		slog.Warn("未能清理上次的联机临时目录")
	}
	// Recovery is unprivileged. Retry a failed recovery on explicit activation.
	adapter, err := bridge.events.NewPlatformMeshAdapter()
	if err != nil {
		bridge.events.Mesh("error")
		reportMeshFailure("系统组网启动清理失败", err)
	}
	config.meshAdapter = adapter
	bridge.s2Config = config
	return bridge, bridge.startRuntime(cancel, func() {
		if valid {
			defer bridge.matrixHealth.CloseIdleConnections()
			bridge.run(ctx, func() managedHelper {
				helper, err := core.StartHelper(ctx, helperPath(), options)
				if err != nil {
					return nil
				}
				return helper
			}, func(helper managedHelper) core.Diagnosis {
				native, _ := helper.(*core.Helper)
				bridge.mu.Lock()
				custom := bridge.homeserver.CustomURL
				bridge.mu.Unlock()
				return core.DiagnoseWithOptions(ctx, native, endpoint, probeTimeout, core.DiagnoseOptions{
					Events:              &bridge.events,
					CustomHomeserverURL: custom,
					OnBootstrap:         bridge.updateBootstrap,
				})
			})
		}
	})
}

func (bridge *BootstrapBridge) startRuntime(cancel context.CancelFunc, probe func()) func() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		probe()
	}()
	return func() {
		bridge.operations.Lock()
		bridge.mu.Lock()
		bridge.s3Suspended = true
		bridge.endS3Locked()
		bridge.mu.Unlock()
		bridge.stopS2()
		cancel()
		bridge.operations.Unlock()
		<-done
		bridge.events.Stop()
	}
}

func newBootstrapBridge(ctx context.Context, valid bool) *BootstrapBridge {
	path := customHomeserverPath()
	var url string
	if path != "" {
		url, _ = core.LoadCustomHomeserverURL(path)
	}
	bridge := &BootstrapBridge{
		saveDiagnostic: saveDiagnosticFile,
		removeTemp:     os.Remove,
		s4Open:         chooseNativeFile,
		s4Save:         saveNativeFile,
		ctx:            ctx,

		sessionAdmission: sessionAdmission{logout: logoutNeedsRestore},
		homeserver:       Homeserver{CustomURL: url},
		homeserverPath:   path,
		recheck:          make(chan struct{}, 1),
	}
	bridge.host.load(path)
	bridge.configure(valid)
	return bridge
}

func (bridge *BootstrapBridge) configure(valid bool) {
	bridge.restoring = valid
	bridge.diagnostics = summarize(core.Diagnosis{}, valid)
	bridge.diagnostics.Checking = valid
}

func controlPlaneURL(lookup func(string) (string, bool), fallback string) (string, bool) {
	endpoint, overridden := lookup("EVERNET_CONTROL_PLANE_URL")
	if !overridden {
		endpoint = fallback
		if endpoint == "" {
			endpoint = defaultControlPlaneURL
		}
	}
	if core.ValidateBootstrapURL(endpoint) != nil {
		return "", false
	}
	return endpoint, true
}

func (b *BootstrapBridge) run(ctx context.Context, start func() managedHelper, diagnose func(managedHelper) core.Diagnosis) {
	var helper managedHelper
	var closing bool
	defer func() {
		if helper != nil {
			_ = helper.Close()
		}
	}()
	var capabilityChecked bool
	probeLocked := func() {
		if ctx.Err() != nil {
			return
		}
		b.mu.Lock()
		if b.canShowCheckingLocked() {
			b.diagnostics.Checking = true
		}
		b.mu.Unlock()
		if helper != nil && helper.Reaped() {
			helper, closing = nil, false
		}
		if helper == nil {
			capabilityChecked = false
			b.mu.Lock()
			b.matrix = nil
			b.s3Capable = false
			b.beginHelperLocked()
			b.mu.Unlock()
			helper = start()
			if native, ok := helper.(*core.Helper); ok {
				native.OnNotification(func(event core.HelperNotification) {
					b.handleNotification(native, event)
				})
			}
		}
		active := helper
		if closing {
			active = nil
		}
		report := diagnose(active)
		if active != nil && report.Rust.Status != core.StatusHealthy {
			b.mu.Lock()
			b.matrix = nil
			b.diagnostics.LocalCore = core.StatusError
			b.diagnostics.Checking = false
			b.invalidateSessionLocked()
			b.clearHomeserverProbeLocked()
			b.mu.Unlock()
			closeErr := helper.Close()
			if closeErr == nil || helper.Reaped() {
				helper = nil
			} else {
				closing = true
			}
		}
		if caller, ok := active.(matrixCaller); ok && report.Rust.Status == core.StatusHealthy {
			var supportsS3 bool
			var capabilityUpdated bool
			if native, ok := caller.(*core.Helper); ok && !capabilityChecked {
				capabilities, err := native.Capabilities(ctx)
				capabilityChecked = err == nil
				capabilityUpdated = capabilityChecked
				supportsS3 = slices.Contains(capabilities.MessagingMethods, "matrix.capabilities")
			}
			b.mu.Lock()
			if capabilityUpdated {
				b.s3Capable = supportsS3
			}
			previous := b.matrix
			b.matrix = caller
			if native, ok := caller.(*core.Helper); ok && previous != native {
				go b.watchHelper(ctx, native)
			}
			needsRestore := b.shouldRestoreLocked()
			b.mu.Unlock()
			if needsRestore {
				_ = b.restoreSession()
			}
		}
		b.mu.Lock()
		messaging := b.s3
		b.mu.Unlock()
		if messaging != nil && report.Rust.Status == core.StatusHealthy && report.ControlPlane.Status == core.StatusHealthy {
			b.checkS3MatrixHealth(messaging)
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if report.ControlPlane.BootstrapProbe.ErrorKind == core.HTTPInvalidBootstrapConfig {
			b.updateDefaultHomeserverLocked("")
		}
		reconnected := b.diagnostics.Service != core.StatusHealthy && report.ControlPlane.Status == core.StatusHealthy
		helperLost := b.matrix == nil && b.diagnostics.LocalCore == core.StatusError
		_, realHelper := active.(*core.Helper)
		b.events.Helper(string(report.Rust.Status))
		b.events.Host(string(report.ControlPlane.Status))
		b.diagnostics = summarize(report, true)
		b.diagnostics.HelperUnreaped = closing
		if realHelper && helperLost {
			b.diagnostics.LocalCore = core.StatusError
		}
		b.diagnostics.Checking = len(b.recheck) > 0 && b.canShowCheckingLocked()
		b.finishProbeLocked(reconnected)
	}
	// Only explicit unlock attempts may restart a lost helper while locked.
	// RetryUnlock owns the single restore call after the replacement starts.
	b.operations.Lock()
	b.ensureUnlockHelper = func() {
		if helper == nil || closing || helper.Reaped() {
			probeLocked()
		}
	}
	b.operations.Unlock()
	defer func() {
		b.operations.Lock()
		b.ensureUnlockHelper = nil
		b.operations.Unlock()
	}()
	probe := func() {
		b.operations.Lock()
		defer b.operations.Unlock()
		if !b.admissionPaused() {
			probeLocked()
		}
	}
	probe()
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	s3Ticker := time.NewTicker(s3ProbeInterval)
	defer s3Ticker.Stop()
	activeS3 := func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.s3Capable && b.account != nil
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !activeS3() {
				probe()
			}
		case <-s3Ticker.C:
			if activeS3() {
				probe()
			}
		case <-b.recheck:
			probe()
		}
	}
}

func (b *BootstrapBridge) watchHelper(ctx context.Context, helper *core.Helper) {
	started := time.Now()
	err := helper.Wait(ctx)
	b.events.WatchHelper(started, err)
	if ctx.Err() != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.matrix == helper {
		b.matrix = nil
		b.invalidateSessionLocked()
		b.diagnostics.LocalCore = core.StatusError
		b.requestProbeLocked()
		b.diagnostics.Checking = false
	}
}

func (b *BootstrapBridge) updateBootstrap(config *v1.GetBootstrapResponse) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.updateDefaultHomeserverLocked(config.GetDefaultHomeserverUrl())
	b.homeserver.DisplayName = config.GetServerDisplayName()
	b.homeserver.RecoveryGuidance = config.GetAccountRecoveryGuidance()
}

func (b *BootstrapBridge) updateDefaultHomeserverLocked(rawURL string) {
	if core.ValidateBootstrapURL(rawURL) != nil {
		rawURL = ""
	}
	previous := b.effectiveHomeserverLocked()
	if b.homeserver.DefaultURL != rawURL {
		b.endS3Locked()
	}
	b.homeserver.DefaultURL = rawURL
	if b.effectiveHomeserverLocked() != previous {
		b.clearHomeserverProbeLocked()
	}
}

func summarize(report core.Diagnosis, valid bool) DiagnosticSummary {
	readiness := Readiness{
		Configuration: "valid", LocalCore: report.Rust.Status, Service: report.ControlPlane.Status,
		ServerConfigInvalid: report.ControlPlane.ServerConfigInvalid,
	}
	if readiness.LocalCore == "" {
		readiness.LocalCore = core.StatusUnconfigured
	}
	if readiness.Service == "" {
		readiness.Service = core.StatusUnconfigured
	}
	if !valid {
		readiness.Configuration = "invalid"
		readiness.Service = core.StatusError
	}
	summary := DiagnosticSummary{
		Readiness: readiness, AppVersion: clientVersion, ClientVersion: clientVersion,
		RustVersion: report.Rust.Version, ProtocolVersion: report.ControlPlane.ProtocolVersion,
		ComponentVersions: report.ControlPlane.ComponentVersions,
	}
	if report.ControlPlane.Status == core.StatusHealthy {
		latency := report.ControlPlane.Health.ElapsedMillis
		summary.LatencyMillis = &latency
	}
	return summary
}

func (b *BootstrapBridge) snapshotLocked() Snapshot {
	b.snapshotSeq++
	homeserver := b.homeserver
	homeserver.EffectiveURL = b.effectiveHomeserverLocked()
	if homeserver.DefaultURL == "" || homeserver.EffectiveURL != homeserver.DefaultURL {
		homeserver.DisplayName, homeserver.RecoveryGuidance = "", ""
	}
	if b.probedURL == "" || homeserver.EffectiveURL != b.probedURL {
		homeserver.RegistrationMode, homeserver.UIAAStages = "unknown", nil
	} else {
		homeserver.UIAAStages = cloneStages(homeserver.UIAAStages)
	}
	snapshot := Snapshot{Diagnostics: b.diagnosticsLocked(), Homeserver: homeserver, SessionState: b.sessionStateLocked(),
		SessionRevision: b.sessionRevision, SnapshotSequence: b.snapshotSeq, DevicesRevision: b.devicesRevision}
	if snapshot.SessionState != "ready" {
		return snapshot
	}
	if b.account != nil {
		account := *b.account
		account.NeedsRecoveryPrompt = account.NeedsRecoveryPrompt && !b.promptDismissed
		snapshot.Account = &account
		snapshot.PendingIdentityResetReason = b.pendingIdentityResetReason
		snapshot.PendingMatrixSignOuts = slices.Clone(b.pendingMatrixSignOuts)
		snapshot.SessionGeneration = b.activeS3Locked()
	}
	if b.verification != nil {
		verification := b.verification.clone()
		snapshot.ActiveVerification = &verification
	}
	return snapshot
}

func (b *BootstrapBridge) GetSnapshot() Snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snapshotLocked()
}

func (b *BootstrapBridge) Retry() Snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requestProbeLocked()
	return b.snapshotLocked()
}

func (b *BootstrapBridge) requestProbeLocked() {
	if !b.keyringLocked.Load() && b.diagnostics.Configuration == "valid" {
		select {
		case b.recheck <- struct{}{}:
			b.diagnostics.Checking = b.canShowCheckingLocked()
		default:
		}
	}
}

func (b *BootstrapBridge) canShowCheckingLocked() bool {
	return (b.s3 == nil || b.s3.generation == 0) && (!b.s3Capable || b.diagnostics.LocalCore != core.StatusError)
}

func (b *BootstrapBridge) GetSanitizedDiagnostics() Diagnostics {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.diagnosticsLocked()
}

func (b *BootstrapBridge) diagnosticsLocked() Diagnostics {
	summary := b.diagnostics
	if b.s3 != nil && b.s3.matrixOffline && summary.Service == core.StatusHealthy {
		summary.Service = core.StatusDegraded
	}
	summary.ConnectionState = summary.Readiness.connectionState()
	summary.ComponentVersions = maps.Clone(summary.ComponentVersions)
	if summary.ConnectionState == "online" && summary.LatencyMillis != nil {
		latency := *summary.LatencyMillis
		summary.LatencyMillis = &latency
	} else {
		summary.LatencyMillis = nil
	}
	text, _ := json.MarshalIndent(summary, "", "  ")
	return Diagnostics{DiagnosticSummary: summary, DiagnosticsText: string(text)}
}

func (r Readiness) connectionState() string {
	switch {
	case r.Configuration != "valid" || r.ServerConfigInvalid:
		return "offline"
	case r.HelperUnreaped:
		return "core-error"
	case r.Checking:
		return "connecting"
	case r.LocalCore == core.StatusError || r.LocalCore == core.StatusDegraded:
		return "core-error"
	case r.Service == core.StatusError || r.Service == core.StatusDegraded:
		return "offline"
	case r.LocalCore == core.StatusHealthy && r.Service == core.StatusHealthy:
		return "online"
	default:
		return "connecting"
	}
}
