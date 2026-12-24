package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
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
	return conn
}

func directService(t *testing.T, access *v1.ServiceAccess, hardExp int64) (*TCPGate, *testRevocationFeed, *S2Client) {
	t.Helper()
	state, feed := startTestRevocations(t, 30*time.Second)
	issuer := makeTestPermitIssuer(t)
	issuer.protocol, issuer.port, issuer.extraPorts = access.Protocol, access.Ports[0], access.Ports[1:]
	gate, err := NewServiceGate(state, issuer.keys, "service", "127.0.0.1:25565", access)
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
	rpc := makeTestBusinessRPC("DEV-A", 2)
	compact := issuer.issue(t, rpc.identity(), "permit", "source", "provider", "service", "0", hardExp, hardExp)
	client := testVisitorClient(t, rpc, issuer, compact, func() *v1.ServiceEndpoints {
		return &v1.ServiceEndpoints{Direct: &v1.DirectServiceEndpoint{GateAddress: listener.Addr().String(), TlsSpkiSha256: pin}}
	})
	return gate, feed, client
}

func TestServiceGateRejectsRawUDP(t *testing.T) {
	target, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 25565})
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	_, _, client := directService(t, &v1.ServiceAccess{Protocol: "UDP", Ports: []uint32{25565}}, time.Now().Unix()+60)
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
	target.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := target.Read(make([]byte, 64)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("raw datagram reached target or read failed: %v", err)
	}
}

func TestServiceGateDatagrams(t *testing.T) {
	access := &v1.ServiceAccess{Protocol: "TCP+UDP", Ports: []uint32{25565, 25566}}
	_, _, client := directService(t, access, time.Now().Unix()+60)
	for _, proto := range []string{"TCP", "UDP"} {
		if denied, err := client.DialVisitorService(t.Context(), "service", "grant", proto, 25567, nil); err == nil {
			denied.Close()
			t.Fatal("admitted port 25567")
		}
	}
	for _, port := range access.Ports {
		listener, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(int(port)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
		go func() {
			conn, err := listener.Accept()
			if err == nil {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}
		}()
		tcp, err := client.DialVisitorService(t.Context(), "service", "grant", "TCP", uint16(port), nil)
		if err != nil {
			t.Fatal(err)
		}
		tcp.SetDeadline(time.Now().Add(3 * time.Second))
		expectEcho(t, tcp)
		tcp.Close()
		startUDPEcho(t, int(port))
		conn, err := client.DialVisitorService(t.Context(), "service", "grant", "UDP", uint16(port), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(3 * time.Second))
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
			startUDPEcho(t, 25565)
			gate, _, client := directService(t, &v1.ServiceAccess{Protocol: "UDP", Ports: []uint32{25565}}, hardExp)
			dial := func() (net.Conn, error) {
				return client.DialVisitorService(t.Context(), "service", "grant", "UDP", 25565, nil)
			}
			conn, err := dial()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(4 * time.Second))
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
	startUDPEcho(t, 25565)
	_, _, client := directService(t, &v1.ServiceAccess{Protocol: "UDP", Ports: []uint32{25565}}, time.Now().Unix()+60)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, err := client.DialVisitorService(ctx, "service", "grant", "UDP", 25565, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := client.DialVisitorService(t.Context(), "service", "grant", "UDP", 25565, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	cancel()
	expectDisconnected(t, first, time.Second)
	second.SetDeadline(time.Now().Add(2 * time.Second))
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
	issuer.protocol, issuer.extraPorts = "TCP+UDP", []uint32{25566}
	compact := issuer.issue(t, visitor.identity(), "permit", "source", "provider", "service", "0", now+60, now+60)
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

func TestServiceGateBackpressureCutoff(t *testing.T) {
	startUDPEcho(t, 25565)
	gate, _, client := directService(t, &v1.ServiceAccess{Protocol: "UDP", Ports: []uint32{25565}}, time.Now().Unix()+60)
	conn, err := client.DialVisitorService(t.Context(), "service", "grant", "UDP", 25565, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(4 * time.Second))
	if _, err := conn.Write(make([]byte, 65508)); err == nil {
		t.Fatal("accepted oversize packet")
	}
	expectEcho(t, conn)
	sent := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		packet := make([]byte, 65507)
		for i := 0; ; i++ {
			if _, err := conn.Write(packet); err != nil {
				return
			}
			if i == 7 {
				close(sent)
			}
		}
	}()
	select {
	case <-sent:
	case <-time.After(3 * time.Second):
		t.Fatal("writer stalled before burst")
	}
	gate.state.Enforce(time.Now().Add(30 * time.Second))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("blocked writer survived cutoff")
	}
}
