//go:build darwin || linux

package meshtun

import (
	"errors"
	"os"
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
