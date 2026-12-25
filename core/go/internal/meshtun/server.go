//go:build linux || darwin

package meshtun

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Pin the kernel's process identity before accepting any setup request.
// A duplicated socket held by a descendant must not keep the route alive.
func serve(conn *net.UnixConn, uid, pid int, configure func() (io.ReadWriteCloser, bool, error)) error {
	defer conn.Close()
	fd, err := watchProcess(pid)
	if err != nil {
		return err
	}

	dead := make(chan struct{})
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer unix.Close(fd)
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		for {
			select {
			case <-stop:
				return
			default:
			}
			n, err := unix.Poll(poll, 200)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if n != 0 || err != nil {
				close(dead)
				conn.Close()
				return
			}
		}
	}()
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	var request [1]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil || request[0] != 1 || !authenticated(conn, uid, pid) {
		return ErrDenied
	}
	tun, dns, err := configure()
	if err != nil {
		code := failed
		if errors.Is(err, os.ErrPermission) || errors.Is(err, ErrDenied) {
			code = denied
		} else if errors.Is(err, ErrDevice) {
			code = missing
		}
		_, err = conn.Write([]byte{code})
		return err
	}

	code := ready
	if !dns {
		code = ipOnly
	}
	if _, err := conn.Write([]byte{code}); err != nil {
		return errors.Join(err, tun.Close())
	}
	conn.SetDeadline(time.Time{})
	channel := packets{conn}
	done := make(chan error, 2)
	go func() { done <- forward(tun, channel, true) }()
	go func() { done <- forward(channel, tun, false) }()
	var failure error
	select {
	case <-dead:
	case failure = <-done:
		if errors.Is(failure, net.ErrClosed) {
			select {
			case <-dead:
				failure = nil
			default:
			}
		}
	}
	conn.Close()
	return errors.Join(failure, tun.Close())
}

func forward(dst io.Writer, src io.Reader, toHost bool) error {
	buf := make([]byte, MTU)
	for {
		n, err := src.Read(buf)
		if toHost && (err == io.EOF || errors.Is(err, unix.ECONNRESET)) {
			return nil
		}
		if err != nil {
			return err
		}
		if !localPacket(buf[:n], toHost) {
			continue
		}
		count, err := dst.Write(buf[:n])
		// The desktop closes both halves together. Its socket writer may
		// observe the peer shutdown before the reader sees EOF. The same
		// errno from the device is a relay failure.
		if !toHost && (errors.Is(err, unix.EPIPE) || errors.Is(err, unix.ECONNRESET)) {
			return nil
		}
		if err != nil {
			return err
		}
		if count != n {
			return io.ErrShortWrite
		}
	}
}

var (
	localHost = netip.MustParseAddr(Host)
	subnet    = netip.MustParsePrefix(Route)
	broadcast = func() netip.Addr {
		addr := subnet.Masked().Addr().As4()
		mask := uint32(0xffffffff) >> subnet.Bits()
		binary.BigEndian.PutUint32(addr[:], binary.BigEndian.Uint32(addr[:])|mask)
		return netip.AddrFrom4(addr)
	}()
)

// Even the authenticated desktop may only inject local TCP/UDP replies.
func localPacket(b []byte, toHost bool) bool {
	if len(b) < 20 || b[0] != 0x45 || int(b[2])<<8|int(b[3]) != len(b) || b[6]&0x3f != 0 || b[7] != 0 || b[9] != 6 && b[9] != 17 {
		return false
	}
	host := netip.AddrFrom4([4]byte(b[12:16]))
	service := netip.AddrFrom4([4]byte(b[16:20]))
	if toHost {
		host, service = service, host
	}
	return host == localHost && subnet.Contains(service) && service != localHost && service != subnet.Addr() && service != broadcast
}
