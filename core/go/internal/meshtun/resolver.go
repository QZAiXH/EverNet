//go:build darwin || linux

package meshtun

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// macOS resolver ownership is proved by a second link in a root-only
// directory. A replacement with identical contents belongs to its creator.
type resolverLease struct{ marker, path string }

func (r resolverLease) remove() error {
	owner, err := os.Lstat(r.marker)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	current, err := os.Lstat(r.path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if os.SameFile(owner, current) {
		if err := os.Remove(r.path); err != nil {
			return err
		}
	}
	return os.Remove(r.marker)
}

func (r resolverLease) install() error {
	f, err := os.OpenFile(r.marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = f.WriteString("nameserver " + DNS + "\n")
	if err = errors.Join(err, f.Chmod(0644), f.Close()); err == nil {
		err = os.Link(r.marker, r.path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(r.marker))
	}
	return nil
}

// Only signal demand. The unprivileged desktop supplies no paths or arguments
// to the installed cleanup command, which rechecks ownership under the lock.
func (r resolverLease) requestCleanup(socket string) error {
	if _, err := os.Lstat(r.marker); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return err
	}
	var status [1]byte
	if _, err := io.ReadFull(conn, status[:]); err != nil {
		return errors.Join(ErrSetup, err)
	}
	if status[0] != cleanupOK {
		return ErrSetup
	}
	return nil
}

func (r resolverLease) lock() (*os.File, error) {
	f, err := os.Open(filepath.Dir(r.path))
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	if err = r.remove(); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
