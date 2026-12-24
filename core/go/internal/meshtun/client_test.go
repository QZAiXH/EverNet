//go:build linux || darwin

package meshtun

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRecoverOnlyAbandonedSession(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "lease")
	if err := os.WriteFile(marker, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := recoverLease(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	l, err := acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := recoverLease(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal(err)
	}
	if _, err := acquire(dir); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
}

func TestOpenFailuresReleaseLease(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	for code, want := range map[string]error{"126": ErrCancelled, "127": ErrDenied} {
		cmd := exec.Command("/bin/sh", "-c", "exit "+code)
		driver, dns, err := launch(t.Context(), dir, cmd)
		if driver != nil || dns || !errors.Is(err, want) {
			t.Fatal(driver, dns, err)
		}
	}
	if trusted(filepath.Join(dir, "helper")) {
		t.Fatal("accepted user install")
	}
}
