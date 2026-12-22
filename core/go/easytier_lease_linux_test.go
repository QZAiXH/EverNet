package core

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

type guestTCP struct {
	listeners map[string]uint16 // socket inode to port
	active    int
}

func readGuestTCP(t *testing.T, pid int, phase string, entry *net.TCPAddr) guestTCP {
	t.Helper()
	proc := fmt.Sprintf("/proc/%d/", pid)
	fds, err := os.ReadDir(proc + "fd")
	if err != nil {
		t.Fatalf("visitor %s TCP descriptors unavailable", phase)
	}
	owned := map[string]bool{}
	loopback := fmt.Sprintf("%08X", binary.NativeEndian.Uint32(net.IPv4(127, 0, 0, 1).To4()))
	var entryAddr string
	if entry != nil {
		entryAddr = fmt.Sprintf("%08X", binary.NativeEndian.Uint32(entry.IP.To4()))
	}
	for _, fd := range fds {
		link, err := os.Readlink(proc + "fd/" + fd.Name())
		if os.IsNotExist(err) {
			continue
		} // descriptor closed during enumeration
		if err != nil {
			t.Fatalf("visitor %s TCP descriptor unreadable", phase)
		}
		owned[link] = true
	}
	s := guestTCP{listeners: map[string]uint16{}}
	for _, proto := range []string{"tcp", "tcp6"} {
		table, err := os.ReadFile(proc + "net/" + proto)
		if err != nil || !strings.Contains(string(table), "inode") {
			t.Fatalf("visitor %s %s table unavailable", phase, proto)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(table)), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 10 {
				t.Fatalf("visitor %s %s invalid row", phase, proto)
			}
			inode := fields[9]
			if !owned["socket:["+inode+"]"] {
				continue
			}
			addr, port, ok := strings.Cut(fields[1], ":")
			n, err := strconv.ParseUint(port, 16, 16)
			if !ok || err != nil || n == 0 {
				t.Fatalf("visitor %s %s invalid endpoint", phase, proto)
			}
			isEntry := entry != nil && int(n) == entry.Port && addr == entryAddr
			switch fields[3] {
			case "01":
				if isEntry {
					s.active++
				}
			case "0A":
				if !isEntry && addr != loopback {
					kind := "non-loopback"
					if strings.Trim(addr, "0") == "" {
						kind = "wildcard"
					}
					t.Errorf("visitor %s %s %s LISTEN", phase, kind, proto)
				}
				s.listeners[inode] = uint16(n)
			}
		}
	}
	return s
}

func TestEasyTierOverlayTCPPortLeaseLoopback(t *testing.T) {
	t.Run("transfer", func(t *testing.T) { checkOverlayLeases(t, false) })
	t.Run("failed_handshake", func(t *testing.T) { checkOverlayLeases(t, true) })
}

func checkOverlayLeases(t *testing.T, failHandshake bool) {
	t.Helper()
	_, visitor, listener, dst := startS4OverlayPair(t)
	closeTCP := func(c io.Closer) {
		t.Helper()
		if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error("TCP close failed")
		}
	}
	requireLeaseSubset := func(phase string, subset, superset map[string]uint16) {
		t.Helper()
		for id, port := range subset {
			if superset[id] != port {
				t.Fatalf("visitor %s TCP LISTEN identity mismatch", phase)
			}
		}
	}
	pid := visitor.Status(t.Context()).PID
	baseline := readGuestTCP(t, pid, "baseline", nil).listeners
	bind, release, err := visitor.forwardGate(t.Context(), dst)
	if err != nil {
		t.Fatal("visitor TCP forward failed")
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error("visitor TCP release failed")
		}
	})
	ep, err := net.ResolveTCPAddr("tcp4", bind)
	if err != nil || !ep.IP.IsLoopback() {
		t.Fatal("visitor TCP invalid entry")
	}
	port := uint16(ep.Port)
	sample := func(phase string) guestTCP {
		s := readGuestTCP(t, pid, phase, ep)
		requireLeaseSubset(phase, baseline, s.listeners)
		for inode := range baseline {
			delete(s.listeners, inode)
		}
		return s
	}
	var entrance string
	waitEasyTierTest(t, 5*time.Second, func() bool {
		s := sample("entry")
		for id, p := range s.listeners {
			if p == port {
				entrance = id
			}
		}
		return entrance != "" && len(s.listeners) == 1
	})
	leases := map[string]uint16{}
	phases := []string{"single", "concurrent"}
	if failHandshake {
		phases = []string{"handshake"}
	}
	var streams []*net.TCPConn
	for i, phase := range phases {
		deadline := time.Now().Add(8 * time.Second)
		c, err := visitor.dialGate(t.Context(), dst, bind)
		if err != nil {
			t.Fatal("visitor TCP dial failed")
		}
		t.Cleanup(func() { closeTCP(c) })
		if err := c.SetDeadline(deadline); err != nil {
			t.Fatal("visitor TCP deadline failed")
		}
		if err := listener.listener.SetDeadline(deadline); err != nil {
			t.Fatal("provider TCP accept deadline failed")
		}
		peer, err := listener.listener.AcceptTCP()
		if err != nil {
			t.Fatal("provider TCP accept failed")
		}
		t.Cleanup(func() { closeTCP(peer) })
		if err := peer.SetDeadline(deadline); err != nil {
			t.Fatal("provider TCP deadline failed")
		}
		if !failHandshake {
			if _, err := c.Write([]byte{1}); err != nil {
				t.Fatal("visitor TCP write failed")
			}
			var b [1]byte
			if _, err := io.ReadFull(peer, b[:]); err != nil || b[0] != 1 {
				t.Fatal("provider TCP read failed")
			}
		}
		streams = append(streams, c.(*net.TCPConn), peer)
		s := sample(phase)
		if s.active != i+1 || s.listeners[entrance] != port || len(s.listeners) != i+2 {
			t.Fatalf("visitor %s TCP missing ESTABLISHED or LISTEN", phase)
		}
		delete(s.listeners, entrance)
		requireLeaseSubset(phase, leases, s.listeners)
		seen := map[uint16]bool{port: true}
		for _, p := range s.listeners {
			if seen[p] {
				t.Fatal("visitor TCP duplicate LISTEN")
			}
			seen[p] = true
		}
		leases = s.listeners
	}
	client, provider := streams[0], streams[1]
	if failHandshake {
		// A nonce followed by an invalid proof exercises the real failure cleanup.
		if _, err := provider.Write(make([]byte, 64)); err != nil {
			t.Fatal("provider handshake TCP write failed")
		}
		peer, err := handshakeS4OverlayConn(t.Context(), client, release, visitor.gateKey(), "seed", "permit", nil, nil, false)
		if err == nil || peer != nil || err.Error() != "S4 overlay proof mismatch" {
			t.Fatal("visitor TCP handshake rejection missed")
		}
		closeTCP(provider)
	} else {
		if err := client.CloseWrite(); err != nil {
			t.Fatal("visitor TCP half-close failed")
		}
		var b [1]byte
		if n, err := provider.Read(b[:]); n != 0 || err != io.EOF {
			t.Fatal("provider TCP FIN missed")
		}
		// The reverse direction is still open. Sample before either peer
		// completes teardown so independent FIN timers cannot race the check.
		closing := sample("closing")
		requireLeaseSubset("closing", leases, closing.listeners)
		for _, conn := range streams {
			closeTCP(conn)
		}
		if err := release(); err != nil {
			t.Fatal("visitor TCP release failed")
		}
	}
	rebound, err := net.Listen("tcp4", bind)
	if err != nil {
		t.Fatal("visitor TCP entry still bound")
	}
	defer closeTCP(rebound)
	waitEasyTierTest(t, 45*time.Second, func() bool {
		s := sample("release")
		requireLeaseSubset("release", s.listeners, leases)
		return len(s.listeners) == 0 && s.active == 0
	})
	if visitor.Status(t.Context()).PID != pid {
		t.Fatal("visitor TCP process lost")
	}
}
