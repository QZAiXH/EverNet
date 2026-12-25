package meshtun

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

const helperPath = "/usr/libexec/evernet-tun-helper"

func elevate(uid, pid string) *exec.Cmd {
	return exec.Command("/usr/bin/pkexec", "--disable-internal-agent", helperPath, uid, pid)
}

func peer(fd int) (int, int, error) {
	u, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, 0, err
	}
	return int(u.Uid), int(u.Pid), nil
}

func watchProcess(pid int) (int, error) { return unix.PidfdOpen(pid, 0) }

func permitted(uid string) bool { return os.Getenv("PKEXEC_UID") == uid }

const resolver = "/usr/bin/resolvectl"

func configureLinux(run func(string, ...string) error, name string) (bool, error) {
	ip := "/usr/sbin/ip"
	if _, err := os.Stat(ip); os.IsNotExist(err) {
		ip = "/usr/bin/ip"
	}
	for _, args := range [][]string{
		{"link", "set", "dev", name, "mtu", strconv.Itoa(MTU), "up"},
		{"-4", "addr", "add", Host + "/32", "dev", name},
		{"-4", "route", "add", Route, "dev", name, "src", Host},
	} {
		if err := run(ip, args...); err != nil {
			return false, err
		}
	}
	// An unavailable resolver is safe to skip before any per-link mutation.
	if err := run(resolver, "status"); err != nil {
		return false, nil
	}
	// Install the server last so even a partial setup cannot become default DNS.
	for _, args := range [][]string{
		{"default-route", name, "no"},
		{"domain", name, "~" + Domain},
		{"dns", name, DNS},
	} {
		if err := run(resolver, args...); err != nil {
			if rollback := run(resolver, "revert", name); rollback != nil {
				return false, errors.Join(err, rollback)
			}
			return false, nil
		}
	}
	return true, nil
}

// The open, nonpersistent TUN needs no capabilities to relay or tear down.
func dropPrivileges(uid int) error {
	if err := syscall.Setgroups(nil); err != nil {
		return err
	}
	const nobody = 65534
	if err := syscall.Setresgid(nobody, nobody, nobody); err != nil {
		return err
	}
	return syscall.Setresuid(uid, uid, uid)
}

func configure(uid int) (io.ReadWriteCloser, bool, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, false, errors.Join(ErrDevice, err)
	}
	file := os.NewFile(uintptr(fd), "tun")
	req, err := unix.NewIfreq("evernet%d")
	if err != nil {
		file.Close()
		return nil, false, err
	}
	req.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI | unix.IFF_TUN_EXCL)
	if err = unix.IoctlIfreq(fd, unix.TUNSETIFF, req); err != nil {
		file.Close()
		return nil, false, errors.Join(ErrDevice, err)
	}
	name := req.Name()
	dns, err := configureLinux(run, name)
	if err == nil {
		err = dropPrivileges(uid)
	}
	if err != nil {
		file.Close()
		return nil, false, err
	}
	// Nonpersistent TUN teardown also removes its routes and per-link DNS.
	return file, dns, nil
}

func cleanup() error { return ErrDenied }

// Nonpersistent interfaces and link-scoped DNS expire with the kernel.
func recoverPlatform() error { return nil }

func recoveryInstalled() bool { return true }
