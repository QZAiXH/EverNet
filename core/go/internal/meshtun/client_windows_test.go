package meshtun

import (
	"context"
	"errors"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsMeshClient(t *testing.T) {
	if windows.GetCurrentProcessToken().IsElevated() {
		if !errors.Is(Recover(), ErrDenied) {
			t.Fatal("privileged recovery")
		}
		if _, _, err := Open(t.Context()); !errors.Is(err, ErrDenied) {
			t.Fatal(err)
		}
		return
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := Open(ctx); !errors.Is(err, ErrCancelled) {
		t.Fatal(err)
	}
	for _, want := range []error{ErrCancelled, ErrDenied, ErrDevice, ErrInstall, ErrSetup, ErrBusy} {
		if _, got := decodeStatus(statusFor(false, want)); !errors.Is(got, want) {
			t.Fatal(got, want)
		}
	}
	if _, err := decodeStatus(255); !errors.Is(err, ErrSetup) {
		t.Fatal(err)
	}
}
