//go:build linux || darwin || windows

package core

import (
	"context"

	"github.com/QZAiXH/EverNet/core/go/internal/meshtun"
)

type platformMeshAdapter struct{}

// NewPlatformMeshAdapter reaps stale local leases at startup without elevation.
// Only pass the adapter to OpenSystemMesh on explicit user request.
func NewPlatformMeshAdapter() (MeshSystemAdapter, error) {
	if err := meshtun.Recover(); err != nil {
		return nil, err
	}
	return platformMeshAdapter{}, nil
}

func (platformMeshAdapter) Open(ctx context.Context) (TunDriver, bool, error) {
	return meshtun.Open(ctx)
}
