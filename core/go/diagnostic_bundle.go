package core

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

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

func (r *eventRing) record(event string) {
	switch event {
	case "on", "off", "mesh_unavailable", "mesh_cancelled", "mesh_denied", "mesh_device", "mesh_install", "mesh_busy":
	case "ready", "starting", "stopped", "healthy", "unconfigured", "degraded", "error", "paused", "awaiting_unlock", "probing_keyring", "crash":
	case "LOGIN_RESET_UNCONFIRMED", "DEVICE_SIGN_OUT_FAILED", "DEVICE_SIGN_OUT_PENDING", "DEVICE_PASSWORD_REQUIRED":
	case "KEYRING_LOCKED", "stale_session", "exported", "uploaded", "export_failed", "upload_failed", "cancelled":
	default:
		if v1.Reason_value[event] == 0 {
			event = "unknown"
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines[r.next] = time.Now().UTC().Format(time.RFC3339) + " " + event + "\n"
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

type DiagnosticEvents struct{ host, helper, tier, mesh eventRing }

func (e *DiagnosticEvents) Host(event string)     { e.host.record(event) }
func (e *DiagnosticEvents) Helper(event string)   { e.helper.record(event) }
func (e *DiagnosticEvents) EasyTier(event string) { e.tier.record(event) }
func (e *DiagnosticEvents) Mesh(event string)     { e.mesh.record(event) }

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
	summary, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{"summary.json", summary}, {"host.log", e.host.snapshot()}, {"rust-helper.log", e.helper.snapshot()},
		{"easytier.log", e.tier.snapshot()}, {"system-mesh.log", e.mesh.snapshot()},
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
