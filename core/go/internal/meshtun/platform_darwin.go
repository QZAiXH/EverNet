package meshtun

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

const helperPath = "/Library/PrivilegedHelperTools/evernet-tun-helper"

// Only decimal IDs generated locally enter the script. The elevated shell
// retries resolver cleanup even if the child is killed without running defers.
func elevate(uid, pid string) *exec.Cmd {
	script := `try
 do shell script "` + helperPath + " " + uid + " " + pid + `; result=$?; ` + helperPath + ` cleanup; exit $result" with administrator privileges
on error number -128
 return "cancelled"
end try`
	return exec.Command("/usr/bin/osascript", "-e", script)
}

func permitted(uid string) bool { return true }

func peer(fd int) (int, int, error) {
	u, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return 0, 0, err
	}
	pid, err := unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	return int(u.Uid), pid, err
}

func watchProcess(pid int) (int, error) {
	fd, err := unix.Kqueue()
	if err != nil {
		return -1, err
	}
	unix.CloseOnExec(fd)
	var event unix.Kevent_t
	unix.SetKevent(&event, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	event.Fflags = unix.NOTE_EXIT
	if _, err = unix.Kevent(fd, []unix.Kevent_t{event}, nil, nil); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

const resolverDir = "/private/etc/resolver"

var split = resolverLease{"/private/etc/.evernet-resolver-lease", resolverDir + "/" + Domain}

func lockResolver() (*os.File, error) {
	if err := os.Mkdir(resolverDir, 0755); err != nil && !os.IsExist(err) {
		return nil, err
	}
	if !trustedDirectory(resolverDir) {
		return nil, ErrDenied
	}
	return split.lock()
}

func recoverPlatform() error {
	return split.requestCleanup("/private/var/run/evernet-mesh-cleanup.sock")
}

func recoveryInstalled() bool {
	return trusted("/Library/LaunchDaemons/internal.evernet.mesh-cleanup.plist", 0400) &&
		trusted("/Library/LaunchDaemons/internal.evernet.mesh-cleanup-request.plist", 0400)
}

// launchd runs this at boot and on a desktop cleanup request. Skip a clean machine entirely and
// take the same exclusive lock as setup before touching an owned resolver.
func cleanup() error {
	if _, err := os.Lstat(split.marker); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	lock, err := lockResolver()
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil // A live helper still owns the resolver.
	}
	if err != nil {
		return err
	}
	return lock.Close()
}

type utun struct {
	file, lock *os.File
	rx, tx     [MTU + 4]byte
}

func (u *utun) Read(b []byte) (int, error) {
	for {
		n, err := u.file.Read(u.rx[:])
		if err != nil {
			return 0, err
		}
		if n > 4 && binary.BigEndian.Uint32(u.rx[:4]) == unix.AF_INET {
			return copy(b, u.rx[4:n]), nil
		}
	}
}

func (u *utun) Write(b []byte) (int, error) {
	binary.BigEndian.PutUint32(u.tx[:4], unix.AF_INET)
	copy(u.tx[4:], b)
	n, err := u.file.Write(u.tx[:len(b)+4])
	return max(0, n-4), err
}

func (u *utun) Close() error {
	// Closing the last control socket destroys utun and its interface route.
	return errors.Join(u.file.Close(), split.remove(), u.lock.Close())
}

func configure(_ int, emit reporter) (io.ReadWriteCloser, bool, error) {
	start := time.Now()
	lock, err := lockResolver()
	emit.result("cleanup", start, err)
	if err != nil {
		return nil, false, err
	}
	start = time.Now()
	const control = 2 // SYSPROTO_CONTROL
	fd, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, control)
	if err != nil {
		lock.Close()
		emit.result("device", start, err)
		return nil, false, errors.Join(ErrDevice, err)
	}
	unix.CloseOnExec(fd)
	if err = unix.SetNonblock(fd, true); err != nil {
		emit.result("device", start, err)
		unix.Close(fd)
		lock.Close()
		return nil, false, err
	}
	u := &utun{file: os.NewFile(uintptr(fd), "utun"), lock: lock}
	var info unix.CtlInfo
	copy(info.Name[:], "com.apple.net.utun_control")
	if err = unix.IoctlCtlInfo(fd, &info); err == nil {
		err = unix.Connect(fd, &unix.SockaddrCtl{ID: info.Id})
	}
	if err != nil {
		u.Close()
		emit.result("device", start, err)
		return nil, false, errors.Join(ErrDevice, err)
	}
	emit.result("device", start, nil)
	start = time.Now()
	const interfaceName = 2 // UTUN_OPT_IFNAME
	name, err := unix.GetsockoptString(fd, control, interfaceName)
	if err == nil {
		err = run("/sbin/ifconfig", name, "inet", Host, DNS, "netmask", "255.255.255.255", "mtu", strconv.Itoa(MTU), "up")
	}
	if err == nil {
		err = run("/sbin/route", "-n", "add", "-net", Route, "-interface", name)
	}
	emit.result("route", start, err)
	if err == nil {
		start = time.Now()
		err = split.install()
		emit.result("dns", start, err)
	}
	if err != nil {
		start = time.Now()
		rollback := u.Close()
		emit.result("cleanup", start, rollback)
		return nil, false, errors.Join(err, rollback)
	}
	return u, true, nil
}
