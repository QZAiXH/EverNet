//go:build linux || darwin || windows

package core

import (
	"context"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
	"github.com/QZAiXH/EverNet/core/go/internal/meshtun"
)

type platformMeshAdapter struct{ emit func(diaglog.Event) }

// NewPlatformMeshAdapter reaps stale local leases at startup without elevation.
// Only pass the adapter to OpenSystemMesh on explicit user request.
func NewPlatformMeshAdapter() (MeshSystemAdapter, error) {
	return (*DiagnosticEvents)(nil).NewPlatformMeshAdapter()
}

func (e *DiagnosticEvents) NewPlatformMeshAdapter() (MeshSystemAdapter, error) {
	var emit func(diaglog.Event)
	if e != nil {
		emit = func(event diaglog.Event) { e.record("system-mesh", event) }
	}
	if err := meshtun.RecoverWithDiagnostics(emit); err != nil {
		return nil, err
	}
	return platformMeshAdapter{emit: emit}, nil
}

func (adapter platformMeshAdapter) Open(ctx context.Context) (TunDriver, bool, error) {
	return meshtun.Open(meshtun.WithDiagnostics(ctx, adapter.emit))
}
