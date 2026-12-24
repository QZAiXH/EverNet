//go:build linux || darwin

package meshtun

import (
	"bytes"
	"errors"
	"io"
	"net"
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
	done := make(chan struct{}, 2)
	forward := func(dst io.Writer, src io.Reader, toHost bool) {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, MTU)
		for {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			if !localPacket(buf[:n], toHost) {
				continue
			}
			if count, err := dst.Write(buf[:n]); err != nil || count != n {
				return
			}
		}
	}
	go forward(tun, channel, true)
	go forward(channel, tun, false)
	select {
	case <-dead:
	case <-done:
	}
	conn.Close()
	return tun.Close()
}

// Even the authenticated desktop may only inject local TCP/UDP replies.
func localPacket(b []byte, toHost bool) bool {
	if len(b) < 20 || b[0] != 0x45 || int(b[2])<<8|int(b[3]) != len(b) || b[6]&0x3f != 0 || b[7] != 0 || b[9] != 6 && b[9] != 17 {
		return false
	}
	host, service := b[12:16], b[16:20]
	if toHost {
		host, service = service, host
	}
	return bytes.Equal(host, []byte{100, 118, 0, 1}) && service[0] == 100 && service[1] == 118 &&
		(service[2] != 0 || service[3] > 1) && (service[2] != 255 || service[3] != 255)
}
