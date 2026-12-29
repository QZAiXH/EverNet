package core

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"

	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const DesktopVersion = diaglog.AppVersion

// Only closed vocabularies cross the archive boundary. Never collect process output,
// RPC payloads, arbitrary metadata or formatted errors.
type DiagnosticState struct {
	LocalCore          DiagnosticStatus `json:"localCore"`
	Service            DiagnosticStatus `json:"service"`
	ConfigurationValid bool             `json:"configurationValid"`
	AwaitingUnlock     bool             `json:"awaitingUnlock"`
	SystemMesh         bool             `json:"systemMesh"`
	Reconnecting       bool             `json:"reconnecting"`
	PreviousCrash      bool             `json:"previousCrash"`
}

type eventRing struct {
	mu    sync.Mutex
	lines [64]string
	next  int
}

func (r *eventRing) record(component string, event diaglog.Event) {
	if !event.Valid() {
		return
	}
	var data []byte
	now := time.Now().UTC()
	if event.Op == "state" {
		// Legacy in-memory bundles expose state as a timestamp and a reason code.
		data = []byte(now.Format(time.RFC3339) + " " + event.Stage)
	} else {
		var err error
		data, err = json.Marshal(diaglog.Line{TS: now, Comp: component, Event: event})
		if err != nil {
			return
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines[r.next] = string(data) + "\n"
	r.next = (r.next + 1) % len(r.lines)
}

func (r *eventRing) snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out bytes.Buffer
	for i := range r.lines {
		out.WriteString(r.lines[(r.next+i)%len(r.lines)])
	}
	return out.Bytes()
}

type DiagnosticEvents struct {
	store                    *diaglog.Store
	helperAttempts           atomic.Uint64
	host, helper, tier, mesh eventRing
}

// Start enables per-profile persistence before the desktop starts workers.
// A zero value still provides bounded in-memory diagnostics.
func (e *DiagnosticEvents) Start(root, profile string) error {
	store, err := diaglog.Open(root, profile)
	if err == nil {
		e.store = store
	}
	return err
}

func (e *DiagnosticEvents) Stop() {
	e.record("host", diaglog.Event{Op: "session", Stage: "shutdown", Outcome: "ok"})
}

func (e *DiagnosticEvents) ring(component string) *eventRing {
	switch component {
	case "rust-helper":
		return &e.helper
	case "system-mesh":
		return &e.mesh
	case "easytier":
		return &e.tier
	default:
		return &e.host
	}
}

func (e *DiagnosticEvents) record(component string, events ...diaglog.Event) {
	if e == nil {
		return
	}
	if e.store != nil && e.store.Write(component, events...) == nil {
		return
	}
	for _, event := range events {
		e.ring(component).record(component, event)
	}
}

func (e *DiagnosticEvents) snapshot(component string) []byte {
	return e.store.Snapshot(component, e.ring(component).snapshot())
}

func (e *DiagnosticEvents) Host(event string)     { e.record("host", diaglog.State(event)) }
func (e *DiagnosticEvents) Helper(event string)   { e.record("rust-helper", diaglog.State(event)) }
func (e *DiagnosticEvents) EasyTier(event string) { e.record("easytier", diaglog.State(event)) }
func (e *DiagnosticEvents) Mesh(event string)     { e.record("system-mesh", diaglog.State(event)) }

func measured(op, stage string, started time.Time, err error) diaglog.Event {
	event := diaglog.Event{Op: op, Stage: stage, Outcome: "ok", DurMS: time.Since(started).Milliseconds()}
	if err == nil {
		return event
	}
	event.Outcome = "error"
	event.ErrKind = rustProbe(started, err).ErrorKind
	if code, ok := errors.AsType[syscall.Errno](err); ok {
		event.SetErrno(code)
	}
	if rpc, ok := errors.AsType[*HelperRPCError](err); ok {
		event.ErrKind = "rpc"
		event.RPCCode = int32(rpc.Code)
	}
	return event
}

func (e *DiagnosticEvents) Probe(stage string, started time.Time, err error) {
	event := measured("probe_homeserver", stage, started, err)
	if stage == "validate" && err == nil {
		event.Outcome = "start"
	}
	if err != nil {
		switch stage {
		case "keyring":
			event.ErrKind = "keyring_locked"
		case "request":
			if errors.Is(err, ErrHelperStart) || errors.Is(err, ErrHelperClosed) || errors.Is(err, ErrHelperExited) {
				event.ErrKind = "helper_unavailable"
			}
		case "validate":
			event.ErrKind = "invalid_url"
		case "state":
			event.ErrKind = "state_changed"
		}
	}
	e.record("host", event)
}

type diagnosticSummary struct {
	DiagnosticState
	LocalCoreStage string `json:"localCoreStage,omitempty"`
	LocalCoreError string `json:"localCoreError,omitempty"`
	ProbeError     string `json:"probeError,omitempty"`
	ProbeCode      int32  `json:"probeCode,omitempty"`
}

func summarizeFailures(state DiagnosticState, host []byte) diagnosticSummary {
	summary := diagnosticSummary{DiagnosticState: state}
	for raw := range bytes.SplitSeq(host, []byte{'\n'}) {
		var line diaglog.Line
		if json.Unmarshal(raw, &line) != nil || line.Outcome != "error" {
			continue
		}
		switch line.Op {
		case "helper":
			if line.ErrKind != "not_running" || summary.LocalCoreError == "" {
				summary.LocalCoreStage, summary.LocalCoreError = line.Stage, line.ErrKind
			}
		case "probe_homeserver":
			summary.ProbeError, summary.ProbeCode = line.ErrKind, line.RPCCode
		}
	}
	return summary
}

func diagnosticStatus(status DiagnosticStatus) DiagnosticStatus {
	switch status {
	case StatusHealthy, StatusDegraded, StatusError:
		return status
	}
	return StatusUnconfigured
}

func (e *DiagnosticEvents) Bundle(state DiagnosticState) ([]byte, error) {
	state.Service = diagnosticStatus(state.Service)
	state.LocalCore = diagnosticStatus(state.LocalCore)
	host := e.snapshot("host")
	summary, err := json.Marshal(summarizeFailures(state, host))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{"summary.json", summary}, {"host.log", host}, {"rust-helper.log", e.snapshot("rust-helper")},
		{"easytier.log", e.snapshot("easytier")}, {"system-mesh.log", e.snapshot("system-mesh")},
	} {
		f, err := writer.Create(entry.name)
		if err != nil {
			return nil, err
		}
		if _, err = f.Write(entry.data); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (client *S2Client) UploadDiagnosticBundle(ctx context.Context, data []byte, mxid, deviceID string) (string, error) {
	const media = "application/zip"
	if err := v1.ValidateDiagnosticHeaders(media, int64(len(data))); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, client.plane.timeout)
	defer cancel()
	device, err := client.registeredDevice(ctx, "")
	if err != nil {
		return "", err
	}
	if device.GetMxid() != mxid || device.GetDeviceId() != deviceID {
		return "", errS3StaleSession
	}
	request, err := client.newRequest(ctx, http.MethodPost, v1.DiagnosticUploadPath, data, "application/json", device)
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", media)
	var receipt v1.UploadDiagnosticBundleResponse
	if err = client.doRequest(request, &receipt, device); err != nil {
		return "", err
	}
	if err = receipt.Validate(); err != nil {
		return "", err
	}
	return receipt.ReportId, nil
}

func (e *DiagnosticEvents) helperProbe(stage string, probe RustProbe, protocol, backend string) {
	e.record("host", diaglog.Event{Op: "helper", Stage: stage, Outcome: string(probe.Status), ErrKind: probe.ErrorKind, DurMS: int64(probe.ElapsedMillis), Protocol: protocol, Backend: backend})
}

func (e *DiagnosticEvents) WatchHelper(started time.Time, err error) {
	event := measured("helper", "watch", started, err)
	if errors.Is(err, context.Canceled) {
		event.Outcome = "ok"
	}
	if errors.Is(err, ErrHelperExited) {
		event.ErrKind = "unexpected_exit"
	}
	e.record("host", event)
}

func (e *DiagnosticEvents) ConfigFailure(started time.Time, err error) {
	event := measured("config", "load", started, err)
	event.Outcome = "error"
	event.ErrKind = "config_invalid"
	if _, ok := errors.AsType[*os.PathError](err); ok {
		event.ErrKind = "config_unreadable"
	}
	e.record("host", event)
}
