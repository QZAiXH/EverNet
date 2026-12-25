package verifys5

import (
	"errors"
	"net"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// No persistent interface, default route or resolver changes.
func TestS5KernelTun(t *testing.T) {
	if !*verifyS5Enabled {
		t.Skip("requires -verify-s5")
	}
	file, err := os.OpenFile("/dev/net/tun", os.O_RDWR|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("/dev/net/tun absent")
	}
	require(t, "open kernel TUN", err)
	defer file.Close()
	req, err := unix.NewIfreq("evs5%d")
	require(t, "TUN name", err)
	req.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI | unix.IFF_TUN_EXCL)
	require(t, "create temporary kernel TUN", unix.IoctlIfreq(int(file.Fd()), unix.TUNSETIFF, req))
	_, err = net.InterfaceByName(req.Name())
	require(t, "kernel interface visible", err)
	require(t, "close kernel TUN", file.Close())
	if _, err = net.InterfaceByName(req.Name()); err == nil {
		t.Fatal("TUN survived close")
	}
}
