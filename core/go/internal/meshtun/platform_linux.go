package meshtun

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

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

func configureLinux(run func(string, ...string) error, name string, emit reporter) (bool, error) {
	start := time.Now()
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
			emit.result("route", start, err)
			return false, err
		}
	}
	emit.result("route", start, nil)
	start = time.Now()
	// An unavailable resolver is safe to skip before any per-link mutation.
	if err := run(resolver, "status"); err != nil {
		emit.result("dns", start, err)
		return false, nil
	}
	// Install the server last so even a partial setup cannot become default DNS.
	for _, args := range [][]string{
		{"default-route", name, "no"},
		{"domain", name, "~" + Domain},
		{"dns", name, DNS},
	} {
		if err := run(resolver, args...); err != nil {
			emit.result("dns", start, err)
			start = time.Now()
			rollback := run(resolver, "revert", name)
			emit.result("dns_rollback", start, rollback)
			if rollback != nil {
				return false, errors.Join(err, rollback)
			}
			return false, nil
		}
	}
	emit.result("dns", start, nil)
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

func configure(uid int, emit reporter) (io.ReadWriteCloser, bool, error) {
	start := time.Now()
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		emit.result("device", start, err)
		return nil, false, errors.Join(ErrDevice, err)
	}
	file := os.NewFile(uintptr(fd), "tun")
	req, err := unix.NewIfreq("evernet%d")
	if err != nil {
		emit.result("device", start, err)
		file.Close()
		return nil, false, err
	}
	req.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI | unix.IFF_TUN_EXCL)
	if err = unix.IoctlIfreq(fd, unix.TUNSETIFF, req); err != nil {
		file.Close()
		emit.result("device", start, err)
		return nil, false, errors.Join(ErrDevice, err)
	}
	emit.result("device", start, nil)
	name := req.Name()
	dns, err := configureLinux(run, name, emit)
	if err == nil {
		start = time.Now()
		err = dropPrivileges(uid)
		emit.result("drop_privileges", start, err)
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
