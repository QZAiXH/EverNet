//go:build linux || darwin

package meshtun

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
	"golang.org/x/sys/unix"
)

func TestKillParent(t *testing.T) {
	if path := os.Getenv("MESH_TEST_SOCKET"); path != "" {
		listener, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout.WriteString("ready\n")
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		conn.Write([]byte{1})
		var status [1]byte
		if _, err = io.ReadFull(conn, status[:]); err != nil || status[0] != ipOnly {
			t.Fatal(status, err)
		}
		dup, err := conn.(*net.UnixConn).File()
		if err != nil {
			t.Fatal(err)
		}
		defer dup.Close()
		if err := unix.Sendmsg(3, []byte{1}, unix.UnixRights(int(dup.Fd())), nil, 0); err != nil {
			t.Fatal(err)
		}
		os.Stdout.WriteString("active\n")
		time.Sleep(time.Minute)
		return
	}
	// Hold another reference so EOF alone cannot pass this test.
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pair[0])
	sender := os.NewFile(uintptr(pair[1]), "sender")
	defer sender.Close()
	path := t.TempDir() + "/s"
	cmd := exec.Command(os.Args[0], "-test.run=^TestKillParent$")
	cmd.ExtraFiles = []*os.File{sender}
	cmd.Env = append(os.Environ(), "MESH_TEST_SOCKET="+path)
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	lines := bufio.NewScanner(output)
	if !lines.Scan() || lines.Text() != "ready" {
		t.Fatal(lines.Text())
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if authenticated(conn, os.Getuid(), os.Getpid()) {
		t.Fatal("accepted wrong parent")
	}
	device, host := net.Pipe()
	defer host.Close()
	done := make(chan error, 1)
	go func() {
		done <- serve(conn, os.Getuid(), cmd.Process.Pid, func(reporter) (io.ReadWriteCloser, bool, error) { return device, false, nil })
	}()
	if !lines.Scan() || lines.Text() != "active" {
		t.Fatal(lines.Text())
	}
	oob := make([]byte, unix.CmsgSpace(4))
	_, n, _, _, err := unix.Recvmsg(pair[0], make([]byte, 1), oob, 0)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := unix.ParseSocketControlMessage(oob[:n])
	if err != nil || len(messages) != 1 {
		t.Fatal(err)
	}
	rights, err := unix.ParseUnixRights(&messages[0])
	if err != nil || len(rights) != 1 {
		t.Fatal(err)
	}
	defer unix.Close(rights[0])
	cmd.Process.Kill()
	cmd.Wait()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("orphan helper")
	}
	if _, err := host.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal(err)
	}
}

type failingDevice struct {
	net.Conn
	writeErr error
}

func (d failingDevice) Write(b []byte) (int, error) {
	if d.writeErr != nil {
		return 0, d.writeErr
	}
	return len(b) - 1, nil
}

func TestRelayFailures(t *testing.T) {
	for _, test := range []struct {
		name      string
		deviceErr error
		want      error
	}{
		{name: "short", want: io.ErrShortWrite},
		{name: "device EOF", want: io.EOF},
		{name: "desktop EOF"},
		{name: "desktop EPIPE"},
		{name: "device EPIPE", deviceErr: unix.EPIPE, want: unix.EPIPE},
	} {
		t.Run(test.name, func(t *testing.T) {
			l, err := acquire(t.TempDir() + "/d")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			helper, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: l.marker, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			parent, err := l.listener.AcceptUnix()
			if err != nil {
				t.Fatal(err)
			}
			defer parent.Close()
			tun, host := net.Pipe()
			defer host.Close()
			result := make(chan error, 1)
			go func() {
				result <- serve(helper, os.Getuid(), os.Getpid(), func(reporter) (io.ReadWriteCloser, bool, error) { return failingDevice{tun, test.deviceErr}, true, nil })
			}()
			parent.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := parent.Write([]byte{1}); err != nil {
				t.Fatal(err)
			}
			var code [1]byte
			if _, err := io.ReadFull(parent, code[:]); err != nil || code[0] != ready {
				t.Fatal(err, code)
			}
			switch test.name {
			case "desktop EPIPE":
				// Close the receiving half first to force the socket write to fail
				// before the helper can observe desktop EOF in its other goroutine.
				if err := parent.CloseRead(); err != nil {
					t.Fatal(err)
				}
				frame := []byte{0x45, 0, 0, 28, 0, 0, 0, 0, 64, 17, 0, 0, 100, 118, 0, 1, 100, 118, 1, 5, 0, 53, 0, 53, 0, 8, 0, 0}
				if _, err := host.Write(frame); err != nil {
					t.Fatal(err)
				}
			case "short", "device EPIPE":
				frame := []byte{0x45, 0, 0, 28, 0, 0, 0, 0, 64, 17, 0, 0, 100, 118, 1, 5, 100, 118, 0, 1, 0, 53, 0, 53, 0, 8, 0, 0}
				if _, err := (packets{parent}).Write(frame); err != nil {
					t.Fatal(err)
				}
			case "device EOF":
				host.Close()
			case "desktop EOF":
				parent.Close()
			}
			select {
			case err := <-result:
				if !errors.Is(err, test.want) {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("relay hung")
			}
		})
	}
}

func TestLeaseSetupDiagnostics(t *testing.T) {
	l, err := acquire(t.TempDir() + "/d")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	helper, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: l.marker, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := l.listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	parent.SetDeadline(time.Now().Add(2 * time.Second))
	done := make(chan error, 1)
	go func() {
		done <- serve(helper, os.Getuid(), os.Getpid(), func(reporter) (io.ReadWriteCloser, bool, error) {
			return nil, false, &os.PathError{Op: "secret", Path: "/private/token", Err: unix.EACCES}
		})
	}()
	if _, err := parent.Write([]byte{2}); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(parent)
	if err != nil || len(b) == 0 || b[len(b)-1] != denied {
		t.Fatalf("missing lease response: %x %v", b, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("secret")) || bytes.Contains(b, []byte("token")) {
		t.Fatal("raw error over lease")
	}
	var events []diaglog.Event
	code, err := readSetup(bytes.NewReader(b), func(e diaglog.Event) { events = append(events, e) })
	if err != nil || code != denied || len(events) != 2 || events[0].Stage != "auth" || events[0].Outcome != "ok" ||
		events[1].Stage != "configure" || events[1].Outcome != "error" || events[1].ErrKind != "denied" || events[1].OSErrno != uint32(unix.EACCES) || !events[1].Valid() {
		t.Fatal(code, events, err)
	}
}

func TestMalformedLeaseDiagnostics(t *testing.T) {
	for _, frame := range [][]byte{{128}, {128, 255, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}, {128, 0, 255, 0, 0, 0, 0, 0, 0, 0, 0, 1}} {
		if _, err := readSetup(bytes.NewReader(frame), func(diaglog.Event) { t.Fatal("published malformed event") }); err == nil {
			t.Fatal("accepted malformed event")
		}
	}
}
