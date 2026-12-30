package core

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type DiagnosticStatus string

const (
	StatusUnconfigured DiagnosticStatus = "unconfigured"
	StatusHealthy      DiagnosticStatus = "healthy"
	StatusDegraded     DiagnosticStatus = "degraded"
	StatusError        DiagnosticStatus = "error"
)

type Diagnosis struct {
	Status       DiagnosticStatus       `json:"status"`
	GoHost       HostDiagnostic         `json:"goHost"`
	Rust         RustDiagnostic         `json:"rust"`
	ControlPlane ControlPlaneDiagnostic `json:"controlPlane"`
}

type HostDiagnostic struct {
	Status    DiagnosticStatus `json:"status"`
	GoVersion string           `json:"goVersion"`
	OS        string           `json:"os"`
	Arch      string           `json:"arch"`
}

// RustProbe reports nonnegative elapsed time. Calls within one clock tick
// can take zero milliseconds, so Status and ErrorKind describe the outcome.
type RustProbe struct {
	Status        DiagnosticStatus `json:"status"`
	ElapsedMillis float64          `json:"elapsedMillis"`
	ErrorKind     string           `json:"errorKind,omitempty"`
}

type RustDiagnostic struct {
	Status             DiagnosticStatus `json:"status"`
	Ping               RustProbe        `json:"ping"`
	Capabilities       RustProbe        `json:"capabilities"`
	Version            string           `json:"version,omitempty"`
	IPCProtocolVersion string           `json:"ipcProtocolVersion,omitempty"`
	ProcessingMicros   uint64           `json:"processingMicros"`
	MatrixEngine       string           `json:"matrixEngine,omitempty"`
	SQLCipherVersion   string           `json:"sqlcipherVersion,omitempty"`
	SecretStore        string           `json:"secretStore,omitempty"`
	Methods            []string         `json:"methods,omitempty"`
}

type HTTPProbe struct {
	Status        DiagnosticStatus `json:"status"`
	ElapsedMillis float64          `json:"elapsedMillis"`
	HTTPStatus    int              `json:"httpStatus,omitempty"`
	ErrorKind     HTTPErrorKind    `json:"errorKind,omitempty"`
	Reason        string           `json:"reason,omitempty"`
}

type ControlPlaneDiagnostic struct {
	Status              DiagnosticStatus  `json:"status"`
	Health              HTTPProbe         `json:"health"`
	BootstrapProbe      HTTPProbe         `json:"bootstrapProbe"`
	ServerConfigInvalid bool              `json:"serverConfigInvalid,omitempty"`
	ProtocolVersion     string            `json:"protocolVersion,omitempty"`
	ComponentVersions   map[string]string `json:"componentVersions,omitempty"`
	Capabilities        []string          `json:"capabilities,omitempty"`
	Transport           string            `json:"transport,omitempty"`
	Push                []string          `json:"push,omitempty"`
}

type DiagnoseOptions struct {
	Events              *DiagnosticEvents
	CustomHomeserverURL string
	OnBootstrap         func(*v1.GetBootstrapResponse)
}

// Diagnose collects a redacted summary for BootstrapBridge. A WebView confirms
// its own hop by receiving the bridge result. A nil helper represents a failed
// or missing local process. A blank URL represents an unconfigured control plane.
func Diagnose(ctx context.Context, helper *Helper, bootstrapURL string, httpTimeout time.Duration) Diagnosis {
	return DiagnoseWithOptions(ctx, helper, bootstrapURL, httpTimeout, DiagnoseOptions{})
}

func DiagnoseWithOptions(ctx context.Context, helper *Helper, bootstrapURL string, httpTimeout time.Duration, opts DiagnoseOptions) Diagnosis {
	rust := diagnoseRust(ctx, helper)
	if helper == nil {
		opts.Events.helperProbe("ping", rust.Ping, "", "")
		opts.Events.helperProbe("capabilities", rust.Capabilities, "", "")
	}
	report := Diagnosis{
		GoHost:       HostDiagnostic{Status: StatusHealthy, GoVersion: runtime.Version(), OS: runtime.GOOS, Arch: runtime.GOARCH},
		Rust:         rust,
		ControlPlane: diagnoseControlPlane(ctx, bootstrapURL, httpTimeout, opts),
	}
	report.Status = report.ControlPlane.Status
	if report.Rust.Status == StatusError {
		report.Status = StatusError
	}
	return report
}

func diagnoseRust(ctx context.Context, helper *Helper) RustDiagnostic {
	if helper == nil {
		unavailable := RustProbe{Status: StatusError, ErrorKind: "not_running"}
		return RustDiagnostic{Status: StatusError, Ping: unavailable, Capabilities: unavailable}
	}
	started := time.Now()
	ping, pingErr := helper.Ping(ctx)
	pingProbe := rustProbe(started, pingErr)
	started = time.Now()
	capabilities, capabilitiesErr := helper.Capabilities(ctx)
	cipherVersion, _, _ := strings.Cut(capabilities.SQLCipherVersion, " ")
	result := RustDiagnostic{
		Status: StatusHealthy, Ping: pingProbe, Capabilities: rustProbe(started, capabilitiesErr),
		Version: reportVersion(ping.Version), IPCProtocolVersion: ping.IPCProtocolVersion,
		ProcessingMicros: ping.ProcessingMicros, MatrixEngine: capabilities.MatrixEngine, Methods: capabilities.Methods,
		SQLCipherVersion: reportVersion(cipherVersion), SecretStore: capabilities.SecretStore,
	}
	if pingErr != nil || capabilitiesErr != nil {
		result.Status = StatusError
	}
	return result
}

func rustProbe(started time.Time, err error) RustProbe {
	probe := RustProbe{Status: StatusHealthy, ElapsedMillis: millisSince(started)}
	if err == nil {
		return probe
	}
	probe.Status = StatusError
	switch {
	case errors.Is(err, context.Canceled):
		probe.ErrorKind = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		probe.ErrorKind = "timeout"
	case errors.Is(err, ErrHelperExited), errors.Is(err, ErrHelperClosed):
		probe.ErrorKind = "not_running"
	default:
		probe.ErrorKind = "ipc_error"
	}
	return probe
}

func diagnoseControlPlane(ctx context.Context, endpoint string, timeout time.Duration, opts DiagnoseOptions) ControlPlaneDiagnostic {
	if endpoint == "" {
		missing := HTTPProbe{Status: StatusUnconfigured}
		return ControlPlaneDiagnostic{Status: StatusUnconfigured, Health: missing, BootstrapProbe: missing}
	}
	client, err := NewControlPlaneClient(endpoint, timeout)
	if err != nil {
		invalid := HTTPProbe{Status: StatusError, ErrorKind: HTTPInvalidURL}
		return ControlPlaneDiagnostic{Status: StatusError, Health: invalid, BootstrapProbe: invalid}
	}
	defer client.Close()
	started := time.Now()
	health, healthErr := client.Health(ctx)
	healthProbe := httpProbe(started, healthErr)
	if healthErr == nil && !health.GetReady() {
		healthProbe.Status, healthProbe.Reason = StatusDegraded, "not_ready"
	}
	started = time.Now()
	hasCustomHomeserver := ValidateBootstrapURL(opts.CustomHomeserverURL) == nil
	bootstrap, bootstrapErr := client.bootstrap(ctx, hasCustomHomeserver)
	bootstrapProbe := httpProbe(started, bootstrapErr)
	if !hasCustomHomeserver && bootstrapErr == nil && bootstrap.GetDefaultHomeserverUrl() == "" {
		bootstrapProbe.Status, bootstrapProbe.Reason = StatusError, "default_homeserver_missing"
	}
	if bootstrapProbe.ErrorKind == HTTPInvalidBootstrapConfig && bootstrapProbe.Reason == invalidDefaultHomeserverReason {
		bootstrapProbe.Status = StatusError
	}
	result := ControlPlaneDiagnostic{
		Status: StatusHealthy, Health: healthProbe, BootstrapProbe: bootstrapProbe,
		ServerConfigInvalid: bootstrapProbe.Status == StatusError,
		ProtocolVersion:     reportVersion(health.GetProtocolVersion()),
		Transport:           bootstrap.GetTransport(),
	}
	if bootstrapErr == nil {
		result.Push = []string{"ws", "sse"}
		if opts.OnBootstrap != nil {
			opts.OnBootstrap(bootstrap)
		}
	}
	for name, version := range health.GetComponentVersions() {
		switch name {
		case "control-plane", "controlPlane", "gateway", "protocol", "matrixCore", "evernetHelper":
		default:
			continue
		}
		if reportVersion(version) != "" {
			if result.ComponentVersions == nil {
				result.ComponentVersions = make(map[string]string)
			}
			result.ComponentVersions[name] = version
		}
	}
	seen := make(map[string]bool)
	for _, capability := range bootstrap.GetCapabilities() {
		switch capability {
		case "health", "capabilities", "bootstrap", "messaging", "files", "mesh":
			if !seen[capability] {
				result.Capabilities = append(result.Capabilities, capability)
				seen[capability] = true
			}
		}
	}
	if result.ServerConfigInvalid {
		result.Status = StatusError
	} else if result.Health.Status != StatusHealthy || result.BootstrapProbe.Status != StatusHealthy {
		result.Status = StatusDegraded
	}
	return result
}

func httpProbe(started time.Time, err error) HTTPProbe {
	probe := HTTPProbe{Status: StatusHealthy, ElapsedMillis: millisSince(started), HTTPStatus: http.StatusOK}
	if err != nil {
		failure := err.(*HTTPError) // The control-plane client classifies every failure.
		probe.Status = StatusDegraded
		probe.ErrorKind, probe.HTTPStatus = failure.Kind, failure.StatusCode
		if _, known := v1.Reason_value[failure.Reason]; failure.Kind == HTTPInvalidBootstrapConfig || known {
			probe.Reason = failure.Reason
		}
	}
	return probe
}

var numericVersion = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}$`)

func reportVersion(input string) string {
	if numericVersion.MatchString(input) {
		return input
	}
	return ""
}

func millisSince(started time.Time) float64 {
	return float64(time.Since(started)) / float64(time.Millisecond)
}
