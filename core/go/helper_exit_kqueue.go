//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package core

import (
	"errors"
	"syscall"
)

func observeHelperExit(pid int) bool {
	syscall.ForkLock.RLock()
	queue, err := syscall.Kqueue()
	if err == nil {
		syscall.CloseOnExec(queue)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return false
	}
	defer syscall.Close(queue)

	var change syscall.Kevent_t
	syscall.SetKevent(&change, pid, syscall.EVFILT_PROC, syscall.EV_ADD|syscall.EV_ONESHOT)
	change.Fflags = syscall.NOTE_EXIT
	if _, err := syscall.Kevent(queue, []syscall.Kevent_t{change}, nil, nil); err != nil {
		return false
	}

	var events [1]syscall.Kevent_t
	for {
		n, err := syscall.Kevent(queue, nil, events[:], nil)
		if !errors.Is(err, syscall.EINTR) {
			return err == nil && n == 1 && events[0].Flags&syscall.EV_ERROR == 0 && events[0].Fflags&syscall.NOTE_EXIT != 0
		}
	}
}
