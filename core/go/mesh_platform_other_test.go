//go:build !linux && !darwin && !windows

package core_test

import (
	"errors"
	"testing"

	core "github.com/QZAiXH/EverNet/core/go"
)

func TestUnsupportedMeshStartsColdAndRejectsActivation(t *testing.T) {
	adapter, err := core.NewPlatformMeshAdapter()
	if err != nil || adapter == nil {
		t.Fatalf("cold startup: adapter=%v err=%v", adapter, err)
	}
	driver, dns, err := adapter.Open(t.Context())
	if driver != nil || dns || !errors.Is(err, core.ErrMeshDevice) {
		t.Fatalf("activation: driver=%v dns=%v err=%v", driver, dns, err)
	}
}
