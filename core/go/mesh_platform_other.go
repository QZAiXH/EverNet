//go:build !linux && !darwin && !windows

package core

import "context"

type unsupportedMeshAdapter struct{}

// NewPlatformMeshAdapter has no leases to recover on unsupported platforms.
func NewPlatformMeshAdapter() (MeshSystemAdapter, error) {
	return unsupportedMeshAdapter{}, nil
}

func (*DiagnosticEvents) NewPlatformMeshAdapter() (MeshSystemAdapter, error) {
	return NewPlatformMeshAdapter()
}

func (unsupportedMeshAdapter) Open(context.Context) (TunDriver, bool, error) {
	return nil, false, ErrMeshDevice
}
