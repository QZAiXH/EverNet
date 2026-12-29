package meshtun

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
	"golang.org/x/sys/windows"
)

func TestPipeRejectsImpostor(t *testing.T) {
	if !ordinary(windows.GetCurrentProcessToken()) {
		t.Skip("requires ordinary user")
	}
	name, _ := windows.UTF16PtrFromString(pipeName)
	pipe, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE, windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 4096, 4096, 0, nil)
	if err == windows.ERROR_ACCESS_DENIED || err == windows.ERROR_PIPE_BUSY {
		t.Skip("service owns pipe")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(pipe)
	if _, _, err := Open(t.Context()); err != ErrDenied {
		t.Fatalf("fake server: %v", err)
	}
}

// Install this test binary as EverNet.exe in an isolated test VM to exercise
// the actual service. A duplicated client handle keeps the pipe alive after
// the owner is killed, so an EOF-only watcher cannot pass.
func TestWindowsServiceLive(t *testing.T) {
	mode := os.Getenv("EVERNET_TEST_WINDOWS_SERVICE")
	if mode == "" {
		t.Skip("requires installed Windows fixture")
	}
	switch mode {
	case "unavailable", "unsafe":
		// Run once with a stopped service, then with the authenticated
		// service rejecting the installed desktop's ACL.
		if err := Recover(); err != ErrInstall {
			t.Fatalf("recovery with %s installation: got %v, want %v", mode, err, ErrInstall)
		}
	case "absent":
		if err := Recover(); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Open(t.Context()); err != ErrInstall {
			t.Fatal(err)
		}
	case "denied", "install":
		want := ErrDenied
		if mode == "install" {
			want = ErrInstall
		}
		if _, _, err := Open(t.Context()); err != want {
			t.Fatal(err, want)
		}
	case "recover":
		if err := Recover(); err != nil {
			t.Fatal(err)
		}
	case "identity":
		for _, badPID := range []bool{true, false} {
			f, err := connect(t.Context(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			f.SetDeadline(time.Now().Add(4 * time.Second))
			var hello [13]byte
			hello[0] = requestOpen
			pid := uint32(os.Getpid())
			start, err := creation(windows.CurrentProcess())
			if err != nil {
				t.Fatal(err)
			}
			if badPID {
				pid++
			} else {
				start++
			}
			binary.LittleEndian.PutUint32(hello[1:], pid)
			binary.LittleEndian.PutUint64(hello[5:], start)
			if _, err := f.Write(hello[:]); err != nil {
				t.Fatal(err)
			}
			var status [1]byte
			if _, err := io.ReadFull(f, status[:]); err != nil {
				t.Fatal(err)
			}
			if _, err := decodeStatus(status[0]); err != ErrDenied {
				t.Fatal("identity", err)
			}
			f.Write([]byte{1})
			f.Close()
		}
	case "cancel":
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan bool, 1)
		go func() {
			for ctx.Err() == nil {
				if _, err := net.InterfaceByName("EverNet"); err == nil {
					started <- true
					cancel()
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		if _, _, err := Open(ctx); err != ErrCancelled || len(started) == 0 {
			t.Fatal("cancel", err)
		}
		if _, err := net.InterfaceByName("EverNet"); err == nil {
			t.Fatal("returned before cleanup")
		}
	case "owner":
		f, dns, err := request(t.Context(), requestOpen, time.Second)
		if err != nil || !dns {
			t.Fatal(err, dns)
		}
		defer f.Close()
		parent, err := windows.OpenProcess(windows.PROCESS_DUP_HANDLE, false, uint32(os.Getppid()))
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(parent)
		var dup windows.Handle
		raw, err := f.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		if e := raw.Control(func(fd uintptr) {
			err = windows.DuplicateHandle(windows.CurrentProcess(), windows.Handle(fd), parent, &dup, 0, false, windows.DUPLICATE_SAME_ACCESS)
		}); e != nil || err != nil {
			t.Fatal(e, err)
		}
		t.Log("active duplicated", dup)
		time.Sleep(time.Minute)
	default:
		t.Fatal("unknown mode")
	}
}

func TestWindowsNetworkDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		output string
		dns    bool
		failed bool
		stages string
	}{
		{"route\r\ndns\r\n", true, false, "route:ok nrpt:ok"},
		{"route\r\n", false, false, "route:ok nrpt:error"},
		{"route\r\nrollback\r\n", false, false, "route:ok nrpt:error nrpt_rollback:ok"},
		{"", false, true, "route:error"},
		{"route\r\nsecret-token\r\n", false, true, "route:ok nrpt:error"},
	} {
		var got []string
		dns, err := networkStatus(strings.NewReader(tc.output), func(e diaglog.Event) {
			if !e.Valid() {
				t.Fatal(e)
			}
			got = append(got, e.Stage+":"+e.Outcome)
		}, time.Now())
		if dns != tc.dns || (err != nil) != tc.failed || strings.Join(got, " ") != tc.stages {
			t.Fatal(tc, got, err)
		}
	}
}
