package bootstrap

import (
	"cmp"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	core "github.com/QZAiXH/EverNet/core/go"
	"github.com/egoist/mygo"
)

func saveDiagnosticFile() (string, error) {
	return mygo.Dialog.Save(mygo.SaveDialogOptions{Title: "导出诊断包", DefaultPath: "EverNet.zip"})
}

func diagnosticScope(raw json.RawMessage) (uint64, bool) {
	var input struct {
		Generation *uint64 `json:"session_generation"`
	}
	if jsonv2.Unmarshal(raw, &input, jsonv2.RejectUnknownMembers(true)) != nil || input.Generation == nil {
		return 0, false
	}
	return *input.Generation, true
}

func (b *BootstrapBridge) diagnosticCurrentLocked(generation uint64) bool {
	return !b.host.draining.Load() && b.activeS3Locked() == generation && (generation == 0 || b.fileDeviceLocked() != "")
}

func (b *BootstrapBridge) diagnosticBundle(crash bool) ([]byte, error) {
	d := b.GetSanitizedDiagnostics()
	h := b.GetHostState()
	mesh := b.host.mesh.Load()
	return b.events.Bundle(core.DiagnosticState{
		LocalCore: d.LocalCore, Service: d.Service, ConfigurationValid: d.Configuration == "valid",
		AwaitingUnlock: h.Keyring == "awaiting_unlock", SystemMesh: mesh != nil && mesh.ctx.Err() == nil,
		Reconnecting: h.Reconnecting, PreviousCrash: crash,
	})
}

func (b *BootstrapBridge) ExportDiagnosticBundle(raw json.RawMessage) (result S2Result[string]) {
	defer func() { b.events.Host(cmp.Or(result.Reason, "exported")) }()
	generation, ok := diagnosticScope(raw)
	b.mu.Lock()
	current, revision := ok && b.diagnosticCurrentLocked(generation), b.sessionRevision
	b.mu.Unlock()
	if !current {
		return S2Result[string]{Reason: "stale_session"}
	}
	path, err := b.saveDiagnostic()
	if err != nil {
		return S2Result[string]{Reason: "export_failed"}
	}
	if path == "" {
		return S2Result[string]{Reason: "cancelled"}
	}
	data, err := b.diagnosticBundle(false)
	if err != nil {
		return S2Result[string]{Reason: "export_failed"}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if revision != b.sessionRevision || !b.diagnosticCurrentLocked(generation) {
		return S2Result[string]{Reason: "stale_session"}
	}
	if !b.saveBundle(path, data) {
		return S2Result[string]{Reason: "export_failed"}
	}
	return S2Result[string]{OK: true}
}

// Publish atomically. A suffix added after the dialog must never replace
// a different file that the user did not select.
func (b *BootstrapBridge) saveBundle(path string, data []byte) (saved bool) {
	f, err := os.CreateTemp(filepath.Dir(path), ".evernet-*")
	if err != nil {
		return false
	}
	renamed := false
	defer func() {
		if !renamed {
			if err := b.removeTemp(f.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Warn("无法清理诊断包临时文件")
				saved = false
			}
		}
	}()
	_, err = f.Write(data)
	if f.Close() != nil || err != nil {
		return false
	}
	if !strings.EqualFold(filepath.Ext(path), ".zip") {
		return os.Link(f.Name(), path+".zip") == nil
	}
	renamed = os.Rename(f.Name(), path) == nil
	return renamed
}

func (b *BootstrapBridge) UploadDiagnosticBundle(raw json.RawMessage) S2Result[string] {
	generation, _ := diagnosticScope(raw)
	return b.uploadDiagnostic(generation, false)
}

func (b *BootstrapBridge) uploadDiagnostic(generation uint64, crash bool) (result S2Result[string]) {
	defer func() { b.events.Host(cmp.Or(result.Reason, "uploaded")) }()
	b.operations.Lock()
	defer b.operations.Unlock()
	b.mu.Lock()
	current := generation != 0 && b.diagnosticCurrentLocked(generation) && (!crash || b.GetHostState().AutoUpload)
	if !current {
		b.mu.Unlock()
		return S2Result[string]{Reason: "stale_session"}
	}
	owner, mxid, deviceID := b.s3, b.account.MXID, b.account.DeviceID
	b.mu.Unlock()
	data, err := b.diagnosticBundle(crash)
	if err != nil {
		return S2Result[string]{Reason: "upload_failed"}
	}
	result = s2CallLocked(b, false, nil, func(session *s2Session) (string, error) {
		return session.client.UploadDiagnosticBundle(owner.ctx, data, mxid, deviceID)
	})
	if result.OK {
		b.mu.Lock()
		current = b.s3 == owner && b.diagnosticCurrentLocked(generation)
		b.mu.Unlock()
		if !current {
			return S2Result[string]{Reason: "stale_session"}
		}
	}
	return result
}

// The cache key includes profile, origin, account and device. Absence or an
// unreadable marker always means no consent. Only an interrupted run leaves
// "running" behind; a normal session end preserves consent as "enabled".
func (b *BootstrapBridge) startDiagnosticsLocked(cache string, generation uint64) {
	if cache == "" {
		return
	}
	b.crashMarker = cache + ".diagnostic"
	data, err := os.ReadFile(b.crashMarker)
	crashed := err == nil && string(data) == "running"
	enabled := crashed || err == nil && string(data) == "enabled"
	if enabled && !b.writeMarker("running") {
		enabled = false
	}
	b.host.mu.Lock()
	b.host.state.AutoUpload = enabled
	b.host.state.DiagnosticGeneration = generation
	b.host.mu.Unlock()
	if crashed && enabled {
		b.events.Host("crash")
		go func() {
			result := b.uploadDiagnostic(generation, true)
			b.host.mu.Lock()
			defer b.host.mu.Unlock()
			if result.OK && b.host.state.DiagnosticGeneration == generation {
				b.host.state.CrashReport = *result.Value
			}
		}()
	}
}

func (b *BootstrapBridge) writeMarker(value string) bool {
	if b.crashMarker == "" || os.MkdirAll(filepath.Dir(b.crashMarker), 0700) != nil {
		return false
	}
	return os.WriteFile(b.crashMarker, []byte(value), 0600) == nil
}

func (b *BootstrapBridge) stopDiagnosticsLocked() {
	b.host.mu.Lock()
	enabled := b.host.state.AutoUpload
	b.host.state.AutoUpload = false
	b.host.state.CrashReport = ""
	b.host.state.DiagnosticGeneration = 0
	b.host.mu.Unlock()
	if enabled && !b.writeMarker("enabled") {
		slog.Warn("无法保存诊断设置")
	}
	b.crashMarker = ""
}

func (b *BootstrapBridge) SetCrashUpload(raw json.RawMessage, enabled bool) bool {
	generation, _ := diagnosticScope(raw)
	b.operations.Lock()
	defer b.operations.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if generation == 0 || !b.diagnosticCurrentLocked(generation) || b.crashMarker == "" {
		return false
	}
	if enabled {
		if !b.writeMarker("running") {
			return false
		}
	} else if err := os.Remove(b.crashMarker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	b.host.mu.Lock()
	b.host.state.AutoUpload = enabled
	b.host.mu.Unlock()
	return true
}
