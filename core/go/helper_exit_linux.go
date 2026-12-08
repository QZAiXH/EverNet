package core

import (
	"errors"

	"golang.org/x/sys/unix"
)

// WNOWAIT observes exit while leaving the child PID reserved for cmd.Wait.
func observeHelperExit(pid int) bool {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err == nil
		}
	}
}
