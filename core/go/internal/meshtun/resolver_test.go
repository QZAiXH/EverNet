//go:build darwin || linux

package meshtun

import (
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestResolverRecovery(t *testing.T) {
	dir := t.TempDir()
	r := resolverLease{dir + "/owner", dir + "/evernet.internal"}
	if err := r.install(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(r.path)
	if err != nil || string(b) != "nameserver 100.118.0.2\n" {
		t.Fatal(string(b), err)
	}
	for range 2 {
		if err := r.remove(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(r.path); !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if err := r.install(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(r.path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.path, b, 0644); err != nil {
		t.Fatal(err)
	}
	if err := r.remove(); err != nil {
		t.Fatal(err)
	}
	if err := r.install(); err == nil {
		t.Fatal("replaced unrelated resolver")
	}
	if _, err := os.Stat(r.path); err != nil {
		t.Fatal("removed unrelated resolver")
	}
}

func TestSameBootResolverRecovery(t *testing.T) {
	dir := t.TempDir()
	r := resolverLease{dir + "/owner", dir + "/evernet.internal"}
	if err := r.install(); err != nil {
		t.Fatal(err)
	}
	// Keep the socket path within Darwin's limit even with a long TMPDIR.
	t.Chdir(dir)
	const socket = "cleanup.sock"
	request := func() error { return r.requestCleanup(socket) }
	if err := recoverLease(dir+"/desktop", request); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing cleanup job: %v", err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// Model launchd handing a connection to the fixed cleanup command.
	restart := func() {
		t.Helper()
		if err := recoverLease(dir+"/desktop", request); err != nil {
			t.Fatal(err)
		}
		if err := listener.SetDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		conn, err := listener.Accept()
		if err != nil {
			t.Fatalf("no cleanup request on restart: %v", err)
		}
		conn.Close()
		lock, err := r.lock()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		lock.Close()
	}
	active, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	if err := unix.Flock(int(active.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	restart()
	if _, err := os.Stat(r.path); err != nil {
		t.Fatal("removed active resolver", err)
	}
	if err := unix.Flock(int(active.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	restart()
	if _, err := os.Lstat(r.path); !os.IsNotExist(err) {
		t.Fatal("abandoned resolver survived restart")
	}
	listener.Close()
	if err := recoverLease(dir+"/desktop", request); err != nil {
		t.Fatalf("clean restart required the cleanup job: %v", err)
	}
}
