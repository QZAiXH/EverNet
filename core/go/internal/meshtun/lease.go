//go:build linux || darwin

package meshtun

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func directory(uid int) string { return "/tmp/evernet-mesh-" + strconv.Itoa(uid) }

type lease struct {
	listener *net.UnixListener
	lock     *os.File
	marker   string
}

func (l *lease) Close() error {
	l.listener.Close()
	return errors.Join(os.Remove(l.marker), l.lock.Close())
}

// Lock the directory, so unlinking an abandoned socket cannot split the lock.
// The socket itself is the lease. Never follow a path supplied by a stale file.
func lockAndClearLease(dir string) (*lease, error) {
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	fd, err := unix.Open(dir, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), dir)
	info, err := f.Stat()
	if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) || info.Mode().Perm() != 0700 {
		f.Close()
		return nil, ErrDenied
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	marker := filepath.Join(dir, "lease")
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		f.Close()
		return nil, err
	}
	return &lease{lock: f, marker: marker}, nil
}

func recoverLease(dir string, recoverPlatform func() error) error {
	l, err := lockAndClearLease(dir)
	if errors.Is(err, ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.Join(recoverPlatform(), l.lock.Close())
}

func acquire(dir string) (*lease, error) {
	l, err := lockAndClearLease(dir)
	if err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: l.marker, Net: "unix"})
	if err != nil {
		l.lock.Close()
		return nil, err
	}
	listener.SetUnlinkOnClose(false)
	l.listener = listener
	return l, nil
}
