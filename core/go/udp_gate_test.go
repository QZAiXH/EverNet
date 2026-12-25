package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func startUDPEcho(t *testing.T, port int) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	serveUDPEcho(t, conn)
	return conn
}

func serveUDPEcho(t *testing.T, conn *net.UDPConn) {
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 65535)
		for {
			n, peer, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if _, err = conn.WriteToUDP(buf[:n], peer); err != nil {
				return
			}
		}
	}()

}

func directService(t *testing.T, access *v1.ServiceAccess, hardExp int64) (*TCPGate, *S2Client) {
	t.Helper()
	gate, issuer, endpoints := directGate(t, access)
	rpc := makeTestBusinessRPC("DEV-A", 2)
	compact := issuer.issue(t, rpc.identity(), "permit", "source", "provider", "service", "0", hardExp, hardExp)
	return gate, testVisitorClient(t, rpc, issuer, compact, endpoints)
}

func directGate(t *testing.T, access *v1.ServiceAccess) (*TCPGate, testPermitIssuer, func() *v1.ServiceEndpoints) {
	t.Helper()
	state, feed := startTestRevocations(t, 30*time.Second)
	issuer := makeTestPermitIssuer(t)
	issuer.protocol, issuer.port, issuer.extraPorts = access.Protocol, access.Ports[0], access.Ports[1:]
	gate, err := NewServiceGate(state, issuer.keys, "service", "127.0.0.1:"+strconv.Itoa(int(access.Ports[0])), access)
	if err != nil {
		t.Fatal(err)
	}
	listener := testListenLoopback(t)
	cert, err := NewGateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	pin, err := GateTLSFingerprint(cert)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if err := gate.ServeDirect(t.Context(), listener, cert); err != nil {
			t.Error(err)
		}
	}()
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	return gate, issuer, func() *v1.ServiceEndpoints {
		return &v1.ServiceEndpoints{Direct: &v1.DirectServiceEndpoint{GateAddress: listener.Addr().String(), TlsSpkiSha256: pin}}
	}
}

func TestServiceGateRejectsRawUDP(t *testing.T) {
	target, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	port := target.LocalAddr().(*net.UDPAddr).Port
	_, client := directService(t, &v1.ServiceAccess{Protocol: "UDP", Ports: []uint32{uint32(port)}}, time.Now().Unix()+60)
	discovery, err := client.DiscoverService(t.Context(), "service", "grant")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := net.Dial("udp4", discovery.GetEndpoints().GetDirect().GetGateAddress())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Write([]byte("untrusted")); err != nil {
		t.Fatal(err)
	}
	if err := target.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := target.Read(make([]byte, 64)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("raw datagram reached target or read failed: %v", err)
	}
}

func TestServiceGateDatagrams(t *testing.T) {
	access := &v1.ServiceAccess{Protocol: "TCP+UDP", Ports: []uint32{25565, 25566}}
	// Keep the shared contract example independent of local port availability.
	_, client := directService(t, access, time.Now().Unix()+60)
	for _, proto := range []string{"TCP", "UDP"} {
		if denied, err := client.DialVisitorService(t.Context(), "service", "grant", proto, 25567, nil); err == nil {
			denied.Close()
			t.Fatal("admitted port 25567")
		}
	}
	var ports []uint32
	for range 2 {
		listener := startTestEcho(t)
		port := listener.Addr().(*net.TCPAddr).Port
		startUDPEcho(t, port)
		ports = append(ports, uint32(port))
	}
	_, client = directService(t, &v1.ServiceAccess{Protocol: "TCP+UDP", Ports: ports}, time.Now().Unix()+60)
	for _, port := range ports {
		tcp, err := client.DialVisitorService(t.Context(), "service", "grant", "TCP", uint16(port), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := tcp.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		expectEcho(t, tcp)
		tcp.Close()

		conn, err := client.DialVisitorService(t.Context(), "service", "grant", "UDP", uint16(port), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(make([]byte, 65508)); err == nil {
			t.Fatal("accepted oversize packet")
		}
		for _, size := range []int{0, 1, 16385, 65507, 7} {
			packet := bytes.Repeat([]byte{byte(size)}, size)
			if n, err := conn.Write(packet); err != nil || n != size {
				t.Fatalf("send %d: %d %v", size, n, err)
			}
			buf := make([]byte, 65535)
			if n, err := conn.Read(buf); err != nil || !bytes.Equal(buf[:n], packet) {
				t.Fatalf("receive %d: %d %v", size, n, err)
			}
		}
	}
}

func TestServiceGateCutoff(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event S4RevocationEvent
	}{
		{"source", S4RevocationEvent{Reason: v1.Reason_REASON_SOURCE_REVOKED}},
		{"grant", S4RevocationEvent{Reason: v1.Reason_REASON_GRANT_REVOKED, GrantID: "grant", VisitorDeviceRef: "visitor", PermitID: "previous"}},
		{"device", S4RevocationEvent{Reason: v1.Reason_REASON_DEVICE_REVOKED, VisitorDeviceRef: "visitor"}},
		{"visitor", S4RevocationEvent{Reason: v1.Reason_REASON_GRANT_REVOKED, GrantID: "grant", VisitorDeviceRef: "visitor"}},
		{"stale", S4RevocationEvent{}},
		{"expired", S4RevocationEvent{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hardExp := time.Now().Unix() + 60
			if tc.name == "expired" {
				hardExp = time.Now().Unix() + 2
			}
			port := startUDPEcho(t, 0).LocalAddr().(*net.UDPAddr).Port
			gate, client := directService(t, &v1.ServiceAccess{Protocol: "UDP", Ports: []uint32{uint32(port)}}, hardExp)
			dial := func() (net.Conn, error) {
				return client.DialVisitorService(t.Context(), "service", "grant", "UDP", uint16(port), nil)
			}
			conn, err := dial()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
				t.Fatal(err)
			}
			expectEcho(t, conn)
			state := gate.state
			if tc.name == "visitor" {
				state = client.subscription
			}
			within := time.Second
			switch tc.name {
			case "stale":
				state.Enforce(time.Now().Add(30 * time.Second))
			case "expired":
				within = 3 * time.Second
			default:
				e := tc.event
				e.Domain, e.SourceKind, e.SourceID, e.Cursor = "network", "direct_share", "source", 1
				apply := func() {
					t.Helper()
					if err := state.ApplyBatch(S4RevocationBatch{ScannedThrough: e.Cursor, Head: e.Cursor, Events: []S4RevocationEvent{e}}); err != nil {
						t.Fatal(err)
					}
				}
				if e.PermitID != "" {
					apply()
					expectEcho(t, conn)
					e.Cursor++
					e.PermitID = ""
				}
				apply()
			}
			expectDisconnected(t, conn, within)
			if _, err := conn.Write([]byte("late")); err == nil {
				t.Fatal("write after cutoff succeeded")
			}
			if next, err := dial(); err == nil {
				next.Close()
				t.Fatal("cutoff allowed reconnect")
			}
		})
	}
}

func TestServiceGateIndependentFlows(t *testing.T) {
	port := startUDPEcho(t, 0).LocalAddr().(*net.UDPAddr).Port
	_, client := directService(t, &v1.ServiceAccess{Protocol: "UDP", Ports: []uint32{uint32(port)}}, time.Now().Unix()+60)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, err := client.DialVisitorService(ctx, "service", "grant", "UDP", uint16(port), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := client.DialVisitorService(t.Context(), "service", "grant", "UDP", uint16(port), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	cancel()
	expectDisconnected(t, first, time.Second)
	if err := second.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	expectEcho(t, second)
}

func TestServiceGateRejectsUnapprovedDatagrams(t *testing.T) {
	state, feed := startTestRevocations(t, 30*time.Second)
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	issuer := makeTestPermitIssuer(t)
	issuer.port = 25565
	access := &v1.ServiceAccess{Protocol: "TCP+UDP", Ports: []uint32{25565, 25566}}
	for _, addr := range []string{"127.255.255.255:25565", "[::ffff:127.255.255.255]:25565", "255.255.255.255:25565", "224.0.0.1:25565", "[ff02::1]:25565", "0.0.0.0:25565", "192.168.1.1:25565", "127.0.0.1:25567"} {
		if _, err := NewServiceGate(state, issuer.keys, "service", addr, access); err == nil {
			t.Fatalf("accepted target %s", addr)
		}
	}
	gate, err := NewServiceGate(state, issuer.keys, "service", "127.0.0.1:25565", access)
	if err != nil {
		t.Fatal(err)
	}
	visitor := makeTestBusinessRPC("DEV-A", 2)
	sibling := makeTestBusinessRPC("DEV-B", 4)
	now := time.Now().Unix()
	// Exercise the common two-port grant without reserving those ports.
	issuer.protocol, issuer.extraPorts = "TCP+UDP", []uint32{25566}
	compact := issuer.issue(t, visitor.identity(), "permit", "source", "provider", "service", "0", now+60, now+60)
	for _, protocol := range []byte{6, 17} {
		for _, port := range []uint16{25565, 25566} {
			wire := pipeGate(t, gate)
			selection := serviceSelection{protocol, byte(port >> 8), byte(port)}
			if err := proveService(t.Context(), wire, visitor, compact, "provider", "service", nil, selection); err != nil {
				t.Fatalf("protocol %d port %d: %v", protocol, port, err)
			}
			wire.Close()
		}
	}
	// A bare packet on the control stream must never reach the target.
	raw := pipeGate(t, gate)
	var nonce [32]byte
	if _, err := io.ReadFull(raw, nonce[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Write([]byte{0xff, 0xff}); err != nil {
		t.Fatal(err)
	}
	expectDisconnected(t, raw, time.Second)

	// Both ports are allowed. Changing the selected port in transit must
	// still invalidate the proof.
	wire := pipeGate(t, gate)
	if _, err := io.ReadFull(wire, nonce[:]); err != nil {
		t.Fatal(err)
	}
	original := serviceSelection{17, 0x63, 0xdd}.challenge(nonce)
	signature := ed25519.Sign(visitor.key, tcpPoPMessage("provider", "service", s2Base64(original[:]), s2Digest([]byte(compact))))
	if _, err := wire.Write([]byte{0, 0, 17, 0x63, 0xde}); err != nil {
		t.Fatal(err)
	}
	if err := writeGateProof(wire, compact, signature); err != nil {
		t.Fatal(err)
	}
	expectDisconnected(t, wire, time.Second)
	issuer.extraPorts = nil
	for _, tc := range []struct {
		name, protocol     string
		allowed, requested uint16
		rpc                testBusinessRPC
		expires            int64
	}{
		{"TCP only", "TCP", 25565, 25565, visitor, now + 60},
		{"grant subset", "UDP", 25565, 25566, visitor, now + 60},
		{"unpublished", "TCP+UDP", 25567, 25567, visitor, now + 60},
		{"sibling", "TCP+UDP", 25565, 25565, sibling, now + 60},
		{"expired", "UDP", 25565, 25565, visitor, now - 1},
	} {
		issuer.protocol, issuer.port = tc.protocol, uint32(tc.allowed)
		compact := issuer.issue(t, visitor.identity(), "permit", "source", "provider", "service", "0", tc.expires, now+60)
		selection := serviceSelection{17, byte(tc.requested >> 8), byte(tc.requested)}
		if err := proveService(t.Context(), pipeGate(t, gate), tc.rpc, compact, "provider", "service", nil, selection); err == nil {
			t.Fatalf("admitted %s", tc.name)
		}
	}
}

// net.Pipe has no send buffer. Observe the provider entering its payload
// write while the visitor reads only the frame length.
type observedGateStream struct {
	net.Conn
	authenticated chan struct{}
	offered       int
	writing       chan struct{}
	finished      chan struct{}
}

func (c *observedGateStream) Write(p []byte) (int, error) {
	select {
	case <-c.authenticated:
		// The reader consumes only the two length bytes. The first write
		// crossing that boundary must block, regardless of stream segmentation.
		const headerSize = 2
		before := c.offered
		c.offered += len(p)
		if before <= headerSize && c.offered > headerSize {
			close(c.writing)
			defer close(c.finished)
		}
	default:
	}

	return c.Conn.Write(p)
}

func TestServiceGateBackpressureCutoff(t *testing.T) {
	target := startUDPEcho(t, 0)
	state, feed := startTestRevocations(t, 30*time.Second)
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	issuer := makeTestPermitIssuer(t)
	issuer.protocol = "UDP"
	issuer.port = uint32(target.LocalAddr().(*net.UDPAddr).Port)
	access := &v1.ServiceAccess{Protocol: "UDP", Ports: []uint32{issuer.port}}
	gate, err := NewServiceGate(state, issuer.keys, "service", target.LocalAddr().String(), access)
	if err != nil {
		t.Fatal(err)
	}
	// One slot forces each subsequent admission to reuse the previous slot.
	gate.slots = make(chan struct{}, 1)
	rpc := makeTestBusinessRPC("DEV-A", 2)
	now := time.Now().Unix()
	compact := issuer.issue(t, rpc.identity(), "permit", "source", "provider", "service", "0", now+60, now+60)
	selection := serviceSelection{17, byte(issuer.port >> 8), byte(issuer.port)}
	for range 4 {
		visitor, server := net.Pipe()
		t.Cleanup(func() { visitor.Close() })
		if err := visitor.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		stream := &observedGateStream{
			Conn:          server,
			authenticated: make(chan struct{}),
			writing:       make(chan struct{}),
			finished:      make(chan struct{}),
		}
		stopped := make(chan struct{})
		var localAddr string
		go func() {
			defer close(stopped)
			defer server.Close()
			gate.handle(t.Context(), stream, nil, nil, func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
				if err == nil {
					localAddr = conn.LocalAddr().String()
				}
				return conn, err
			})
		}()
		if err := proveService(t.Context(), visitor, rpc, compact, "provider", "service", nil, selection); err != nil {
			t.Fatal(err)
		}
		close(stream.authenticated)
		framed := &datagramConn{Conn: visitor}
		if _, err := framed.Write(make([]byte, 65507)); err != nil {
			t.Fatal(err)
		}
		var header [2]byte
		if _, err := io.ReadFull(visitor, header[:]); err != nil || binary.BigEndian.Uint16(header[:]) != 65507 {
			t.Fatalf("missing echo header: %v", err)
		}
		select {
		case <-stream.writing:
		case <-time.After(time.Second):
			t.Fatal("provider never attempted payload write")
		}
		select {
		case <-stream.finished:
			t.Fatal("unread payload did not backpressure provider")
		case <-time.After(20 * time.Millisecond):
		}
		state.Enforce(time.Now().Add(30 * time.Second))
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("blocked provider relay survived cutoff")
		}
		visitor.Close()
		released, err := net.ListenPacket("udp4", localAddr)
		if err != nil {
			t.Fatalf("provider UDP socket still bound: %v", err)
		}
		released.Close()
		if err := state.ApplyBatch(S4RevocationBatch{}); err != nil {
			t.Fatal(err)
		}
	}
}
