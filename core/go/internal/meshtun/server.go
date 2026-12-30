//go:build linux || darwin

package meshtun

import (
	"errors"
	"io"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Pin the kernel's process identity before accepting any setup request.
// A duplicated socket held by a descendant must not keep the route alive.
func serve(conn *net.UnixConn, uid, pid int, configure func(reporter) (io.ReadWriteCloser, bool, error)) error {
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
	start := time.Now()
	var request [1]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil || (request[0] != 1 && request[0] != requestEvents) || !authenticated(conn, uid, pid) {
		return ErrDenied
	}
	var emit reporter
	var sendErr error
	if request[0] == requestEvents {
		emit = forwardEvents(conn, &sendErr)
	}
	emit.result("auth", start, nil)
	if sendErr != nil {
		return sendErr
	}
	start = time.Now()
	tun, dns, err := configure(emit)
	emit.result("configure", start, err)
	if sendErr != nil {
		if tun != nil {
			return errors.Join(sendErr, tun.Close())
		}
		return sendErr
	}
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
