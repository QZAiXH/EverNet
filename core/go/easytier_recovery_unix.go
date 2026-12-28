//go:build linux || darwin

package core

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// Keep the monitor in its own process group with the core. EOF means the
// host exited, even on SIGKILL. The monitor targets its own live group,
// never a PID read from disk. No config or secret is passed to the shell.
func startTierChild(cmd *exec.Cmd) (func() error, func() error, error) {
	monitor := exec.Command("/bin/sh", "-c", "read -r line; kill -KILL 0")
	monitor.Env = []string{"PATH=/usr/bin:/bin"}
	setHelperProcessGroup(monitor)
	pipe, err := monitor.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := monitor.Start(); err != nil {
		pipe.Close()
		return nil, nil, err
	}
	stop := func() { pipe.Close(); _ = monitor.Wait() }
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: monitor.Process.Pid}
	if err := cmd.Start(); err != nil {
		stop()
		return nil, nil, err
	}
	return func() error {
		defer stop()
		return cmd.Wait()
	}, cmd.Process.Kill, nil
}

func tierCLIOutput(_ context.Context, cmd *exec.Cmd) ([]byte, error) { return cmd.Output() }

const tierMarker = ".evernet-owner"

func lockTierDirectory(dir string) (*os.File, error) {
	lock, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func newTierDirectory() (string, func() error, error) {
	dir, err := os.MkdirTemp("", "evernet-easytier-")
	if err != nil {
		return "", nil, err
	}
	lock, err := lockTierDirectory(dir)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, tierMarker), nil, 0600)
	}
	if err != nil {
		if lock != nil {
			lock.Close()
		}
		return "", nil, errors.Join(err, os.RemoveAll(dir))
	}
	return dir, func() error { defer lock.Close(); return os.RemoveAll(dir) }, nil
}

// RecoverEasyTier skips other users, unmarked paths, links and live supervisors.
func RecoverEasyTier() error {
	root := os.TempDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var failures error
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "evernet-easytier-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		lock, err := lockTierDirectory(dir)
		if err != nil {
			if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, os.ErrNotExist) {
				failures = errors.Join(failures, err)
			}
			continue
		}
		current, err := lock.Stat()
		marker, markerErr := os.Lstat(filepath.Join(dir, tierMarker))
		if err == nil && os.SameFile(current, info) && markerErr == nil && marker.Mode().IsRegular() {
			failures = errors.Join(failures, os.RemoveAll(dir))
		}
		lock.Close()
	}
	return failures
}
