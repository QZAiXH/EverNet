//go:build linux || darwin

package meshtun

import (
	"bytes"
	"errors"
	"io"
	"time"

	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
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
	for _, tc := range []struct {
		code, kind string
		want       error
	}{{"126", "cancelled", ErrCancelled}, {"127", "denied", ErrDenied}} {
		cmd := exec.Command("/bin/sh", "-c", "exit "+tc.code)
		var outcome diaglog.Event
		ctx := WithDiagnostics(t.Context(), func(e diaglog.Event) {
			if e.Stage == "elevate" {
				outcome = e
			}
		})
		driver, dns, err := launch(ctx, dir, cmd)
		if outcome.ErrKind != tc.kind || outcome.Outcome != "error" {
			t.Fatal(outcome)
		}
		if driver != nil || dns || !errors.Is(err, tc.want) {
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

func TestLeaseDiagnosticsAndPacketBoundary(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires a root peer")
	}
	lease, err := acquire(t.TempDir() + "/d")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	helper, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: lease.marker, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := lease.listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	store, err := diaglog.Open(t.TempDir(), "default")
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithDiagnostics(t.Context(), func(e diaglog.Event) {
		if err := store.Write("system-mesh", e); err != nil {
			t.Fatal(err)
		}
	})
	tun, host := net.Pipe()
	defer host.Close()
	done := make(chan error, 1)
	go func() {
		done <- serve(helper, os.Getuid(), os.Getpid(), func(emit reporter) (io.ReadWriteCloser, bool, error) {
			emit.result("dns", time.Now(), errors.New("secret-token"))
			return tun, false, nil
		})
	}()
	code, err := handshake(ctx, parent)
	if err != nil || code != ipOnly {
		t.Fatal(code, err)
	}
	data := store.Tail("system-mesh")
	if !bytes.Contains(data, []byte(`"stage":"dns"`)) || !bytes.Contains(data, []byte(`"stage":"configure"`)) || bytes.Contains(data, []byte("secret-token")) {
		t.Fatalf("unexpected log %s", data)
	}
	deadline := time.Now().Add(2 * time.Second)
	host.SetDeadline(deadline)
	parent.SetDeadline(deadline)
	frame := []byte{0x45, 0, 0, 28, 0, 0, 0, 0, 64, 17, 0, 0, 100, 118, 0, 1, 100, 118, 1, 5, 0, 53, 0, 53, 0, 8, 0, 0}
	if _, err := host.Write(frame); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, MTU)
	n, err := (packets{parent}).Read(buf)
	if err != nil || !bytes.Equal(buf[:n], frame) {
		t.Fatal(n, err)
	}
	parent.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
