//go:build linux || darwin

package meshtun

import (
	"errors"
	"net"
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
		if err := recoverLease(dir, func() error { return nil }); err != nil {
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
	if err := recoverLease(dir, func() error { return errors.New("scheduled cleanup for active session") }); err != nil {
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
	if trusted(filepath.Join(dir, "helper"), 0100) {
		t.Fatal("accepted user install")
	}
}

func TestHandshakeReportsLeaseCleanup(t *testing.T) {
	if marker := os.Getenv("MESH_TEST_LEASE"); marker != "" {
		c, err := net.Dial("unix", marker)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err = os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		if err = os.Mkdir(marker, 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(marker, "foreign"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		os.Exit(1)
	}
	dir := t.TempDir() + "/d"
	cmd := exec.Command(os.Args[0], "-test.run=^TestHandshakeReportsLeaseCleanup$")
	cmd.Env = append(os.Environ(), "MESH_TEST_LEASE="+dir+"/lease")
	_, _, err := launch(t.Context(), dir, cmd)
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || !errors.Is(err, ErrSetup) {
		t.Fatal(err)
	}
}
