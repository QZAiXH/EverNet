//go:build linux || darwin

package meshtun

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const (
	ready byte = iota + 1
	ipOnly
	denied
	missing
	failed
)

// Installation is a package-manager operation. Never elevate a sibling of
// the running desktop, a PATH lookup, or anything from a user-writable tree.
func trusted(path string, required os.FileMode) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&required != required {
		return false
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid|0022) != 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return false
	}
	return trustedDirectory(filepath.Dir(path))
}

func trustedDirectory(path string) bool {
	for part := path; ; part = filepath.Dir(part) {
		info, err := os.Lstat(part)
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
			return false
		}
		if !info.IsDir() {
			return false
		}
		if part == "/" {
			return true
		}
	}
}

func recoverMesh(emit reporter) error {
	if os.Geteuid() == 0 {
		return ErrDenied
	}
	return recoverLease(directory(os.Getuid()), func() error {
		start := time.Now()
		err := recoverPlatform()
		emit.result("cleanup", start, err)
		return err
	})
}

func openMesh(ctx context.Context) (io.ReadWriteCloser, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if os.Geteuid() == 0 || os.Getuid() != os.Geteuid() {
		return nil, false, ErrDenied
	}
	if !trusted(helperPath, 0100) || !recoveryInstalled() {
		return nil, false, ErrInstall
	}
	cmd := elevate(strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getpid()))
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	return launch(ctx, directory(os.Getuid()), cmd)
}

type driver struct {
	packets
	close func() error
}

func (d *driver) Close() error { return d.close() }

func launch(ctx context.Context, dir string, cmd *exec.Cmd) (io.ReadWriteCloser, bool, error) {
	emit := diagnostics(ctx)
	start := time.Now()
	l, err := acquire(dir)
	emit.result("lease", start, err)
	if err != nil {
		return nil, false, err
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	start = emit.start("elevate")
	if err = cmd.Start(); err != nil {
		emit.result("elevate", start, err)
		return nil, false, errors.Join(ErrDenied, l.Close())
	}
	done := make(chan struct{})
	var result error
	go func() {
		result = cmd.Wait()
		close(done)
		l.listener.Close()
	}()
	startup, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	stop := context.AfterFunc(startup, func() { l.listener.Close() })
	defer stop()
	conn, err := l.listener.AcceptUnix()
	l.listener.Close()
	if err != nil {
		if startup.Err() != nil {
			cmd.Process.Kill()
			emit.result("elevate", start, startup.Err())
			return nil, false, errors.Join(startup.Err(), l.Close())
		}
		<-done
		failure := ErrDenied
		if cmd.ProcessState.ExitCode() == 126 || output.String() == "cancelled\n" {
			failure = ErrCancelled
		}
		emit.result("elevate", start, failure)
		return nil, false, errors.Join(failure, l.Close())
	}
	emit.result("elevate", start, nil)
	var relay time.Time
	closeDriver := sync.OnceValue(func() error {
		closed := time.Now()
		conn.Close()
		var failure error
		select {
		case <-done:
			if result != nil {
				failure = ErrSetup
			}
		case <-time.After(6 * time.Second):
			failure = ErrSetup
		}
		if !relay.IsZero() {
			emit.result("relay", relay, failure)
		}
		failure = errors.Join(failure, l.Close())
		emit.result("close", closed, failure)
		return failure
	})
	status, err := handshake(startup, conn)
	if err != nil {
		return nil, false, errors.Join(err, closeDriver())
	}
	relay = emit.start("relay")
	return &driver{packets{conn}, closeDriver}, status == ready, nil
}

func handshake(ctx context.Context, conn *net.UnixConn) (byte, error) {
	emit := diagnostics(ctx)
	start := time.Now()
	if !authenticated(conn, 0, 0) {
		emit.result("auth", start, ErrDenied)
		return 0, ErrDenied
	}
	emit.result("auth", start, nil)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	request := byte(1)
	if emit != nil {
		request = requestEvents
	}
	if _, err := conn.Write([]byte{request}); err != nil {
		return 0, ErrSetup
	}
	status, err := readSetup(conn, emit)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, ErrSetup
	}
	switch status {
	case ready, ipOnly:
		return status, conn.SetDeadline(time.Time{})
	case missing:
		return 0, ErrDevice
	case denied:
		return 0, ErrDenied
	default:
		return 0, ErrSetup
	}
}

func authenticated(conn *net.UnixConn, uid, pid int) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var ok bool
	err = raw.Control(func(fd uintptr) {
		user, process, err := peer(int(fd))
		ok = err == nil && user == uid && (pid == 0 || process == pid)
	})
	return err == nil && ok
}
