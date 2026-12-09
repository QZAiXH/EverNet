// Package bootstrap owns the desktop startup probe and the S0a local session.
package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	core "github.com/QZAiXH/EverNet/core/go"
)

const (
	clientVersion          = "0.1.0-s0a"
	defaultControlPlaneURL = "http://127.0.0.1:8080"
	probeInterval          = 15 * time.Second
	probeTimeout           = 2 * time.Second
)

// BootstrapBridge is the complete EverNet service exposed to the WebView.
// Its methods never take a URL, a file path, or a helper RPC method.
type BootstrapBridge struct {
	mu          sync.Mutex
	diagnostics DiagnosticSummary
	account     *Account
	recheck     chan struct{}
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
	Diagnostics
	Account *Account `json:"account"`
}

type Account struct {
	DisplayName string `json:"displayName"`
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
	endpoint, valid := controlPlaneURL(os.LookupEnv)
	ctx, cancel := context.WithCancel(ctx)
	bridge := &BootstrapBridge{
		diagnostics: summarize(core.Diagnosis{}, valid),
		recheck:     make(chan struct{}, 1),
	}
	bridge.diagnostics.Checking = valid
	done := make(chan struct{})
	go func() {
		defer close(done)
		if valid {
			bridge.run(ctx, func() managedHelper {
				helper, err := core.StartHelper(ctx, helperPath, core.HelperOptions{RequestTimeout: probeTimeout})
				if err != nil {
					return nil
				}
				return helper
			}, func(helper managedHelper) core.Diagnosis {
				native, _ := helper.(*core.Helper)
				return core.Diagnose(ctx, native, endpoint, probeTimeout)
			})
		}
	}()
	return bridge, func() {
		cancel()
		<-done
	}
}

func controlPlaneURL(lookup func(string) (string, bool)) (string, bool) {
	endpoint, overridden := lookup("EVERNET_CONTROL_PLANE_URL")
	if !overridden {
		endpoint = defaultControlPlaneURL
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
	probe := func() {
		b.mu.Lock()
		b.diagnostics.Checking = true
		b.mu.Unlock()

		if closing && helper.Reaped() {
			helper, closing = nil, false
		}
		if helper == nil {
			helper = start()
		}
		active := helper
		if closing {
			active = nil
		}
		report := diagnose(active)
		if active != nil && report.Rust.Status != core.StatusHealthy {
			closeErr := helper.Close()
			if closeErr == nil || helper.Reaped() {
				helper = nil
			} else {
				closing = true
			}
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		b.diagnostics = summarize(report, true)
		b.diagnostics.HelperUnreaped = closing
		b.diagnostics.Checking = len(b.recheck) > 0
	}
	probe()
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probe()
		case <-b.recheck:
			probe()
		}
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
	snapshot := Snapshot{Diagnostics: b.diagnosticsLocked()}
	if b.account != nil {
		account := *b.account
		snapshot.Account = &account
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
	if b.diagnostics.Configuration == "valid" {
		select {
		case b.recheck <- struct{}{}:
			b.diagnostics.Checking = true
		default:
		}
	}
	return b.snapshotLocked()
}

func (b *BootstrapBridge) GetSanitizedDiagnostics() Diagnostics {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.diagnosticsLocked()
}

func (b *BootstrapBridge) diagnosticsLocked() Diagnostics {
	summary := b.diagnostics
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

func (b *BootstrapBridge) SignIn(username, password string) (Account, error) {
	return b.signIn(username, password, username)
}

func (b *BootstrapBridge) SignUp(username, password, displayName string) (Account, error) {
	return b.signIn(username, password, displayName)
}

func (b *BootstrapBridge) signIn(username, password, displayName string) (Account, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ready := b.diagnostics.Readiness
	if ready.connectionState() != "online" {
		return Account{}, errors.New("服务暂不可用，请重试后再登录")
	}
	username = strings.TrimSpace(username)
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = username
	}
	if !validName(username) || !validName(displayName) || len(password) == 0 || len(password) > 4096 {
		return Account{}, errors.New("请检查填写的账号信息")
	}
	// S0a keeps only the display name in memory. There is no remote account API.
	account := Account{DisplayName: displayName}
	b.account = &account
	return account, nil
}

func validName(value string) bool {
	return value != "" && len([]rune(value)) <= 64 && !strings.ContainsFunc(value, unicode.IsControl)
}

func (b *BootstrapBridge) SignOut() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.account = nil
}
