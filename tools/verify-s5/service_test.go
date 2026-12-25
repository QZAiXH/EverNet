package verifys5

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const tcpWait = 8 * time.Second

type service struct {
	owner    *chatDevice
	resource string
	access   *v1.ServiceAccess
	tier     *core.EasyTier
	target   *echoTarget
}

type stream struct {
	metadata *v1.Source
	grant    string
	source   string
	conn     net.Conn
	proxy    *core.VisitorProxy
	target   *echoTarget
}

func publishService(t *testing.T, owner *chatDevice, overlay bool) *service {
	ctx := t.Context()
	target := startEcho(t, ctx)
	access := &v1.ServiceAccess{Protocol: "TCP+UDP", Ports: []uint32{uint32(netip.MustParseAddrPort(target.address).Port())}}
	ep := &v1.ServiceEndpoints{}
	var serve func(*core.TCPGate) error
	var tier *core.EasyTier
	if overlay {
		n := overlayNetwork(t, ctx)
		ep.EasyTierGateAddress = &n.address
		tier = n.visitor
		serve = func(g *core.TCPGate) error { return g.ServeOverlay(ctx, n.listener, n.node) }
	} else {
		l, cert, pin := directGate(t)
		ep.Direct = &v1.DirectServiceEndpoint{GateAddress: l.Addr().String(), TlsSpkiSha256: pin}
		serve = func(g *core.TCPGate) error { return g.ServeDirect(ctx, l, cert) }
	}
	res, err := owner.client.PublishService(ctx, &v1.PublishServiceRequest{Access: access, Name: "S5 echo", Endpoints: ep})
	require(t, "publish TCP+UDP", err)
	resource := res.Service.ResourceRef
	keys, err := owner.client.PermitSigningKeys(ctx)
	require(t, "service signing keys", err)
	gate, err := core.NewServiceGate(owner.syncer, keys, resource, target.address, access)
	require(t, "TCP gate", err)
	done := make(chan error, 1)
	go func() { done <- serve(gate) }()
	t.Cleanup(func() { require(t, "stop gate", <-done) })
	return &service{owner, resource, access, tier, target}
}

func (s *service) connect(t *testing.T, guest *chatDevice, space string) *stream {
	ctx := t.Context()
	scope := &v1.SourceScope{Scope: &v1.SourceScope_VisitorDeviceRef{VisitorDeviceRef: guest.ref}}
	if space != "" {
		scope.Scope = &v1.SourceScope_SpaceId{SpaceId: space}
	}
	src, err := s.owner.client.CreateSource(ctx, s.resource, scope)
	require(t, "service source", err)
	id := src.Source.SourceId
	request, err := guest.client.RequestGrant(ctx, &v1.RequestGrantRequest{Access: s.access, SourceId: id})
	require(t, "request grant", err)
	grant := request.Grant.GrantId
	_, err = s.owner.client.ApproveGrant(ctx, grant, &v1.GrantApproval{Access: s.access, HardExp: timestamppb.New(time.Now().Truncate(time.Second).Add(5 * time.Minute))})
	require(t, "approve grant", err)
	proxy, err := guest.client.OpenVisitorProxy(ctx, s.resource, grant, s.tier)
	require(t, "visitor proxy", err)
	t.Cleanup(func() { require(t, "stop proxy", proxy.Close()) })
	if s.tier != nil && proxy.Path() != "easytier" {
		t.Fatal("expected EasyTier")
	}
	conn := waitForEcho(t, ctx, proxy)
	t.Cleanup(func() { conn.Close() })
	return &stream{src.Source, grant, id, conn, proxy, s.target}
}

func (s *stream) alive(t *testing.T) { require(t, "surviving TCP stream", echo(s.conn)) }
func (s *stream) cut(t *testing.T, deadline time.Time) {
	expectClose(t, s.conn, deadline)
	s.denied(t)
}

func (s *stream) denied(t *testing.T) {
	before := s.target.accepted.Load()
	expectProxyDenial(t, s.proxy, tcpWait)
	if s.target.accepted.Load() != before {
		t.Fatal("revoked TCP reached target")
	}
}

type echoTarget struct {
	address  string
	accepted atomic.Uint64
}

func startEcho(t *testing.T, ctx context.Context) *echoTarget {
	t.Helper()
	// A free TCP port may already be in use by an unrelated UDP socket.
	var listener net.Listener
	var socket *net.UDPConn
	for range 10 {
		listener = mustListen(t)
		var err error
		socket, err = net.ListenUDP("udp4", net.UDPAddrFromAddrPort(listener.Addr().(*net.TCPAddr).AddrPort()))
		if !errors.Is(err, syscall.EADDRINUSE) {
			require(t, "bind UDP echo", err)
			break
		}
		listener.Close()
	}
	if socket == nil {
		t.Fatal("no shared TCP and UDP port available")
	}
	ctx, cancel := context.WithCancel(ctx)
	target := &echoTarget{address: listener.Addr().String()}
	startDatagrams(t, target, socket)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var flows sync.WaitGroup
		defer flows.Wait()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			target.accepted.Add(1)
			flows.Go(func() {
				defer conn.Close()
				stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
				defer stop()
				_, _ = io.Copy(conn, conn)
			})
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		<-done
	})
	return target
}

func openEcho(ctx context.Context, proxy *core.VisitorProxy) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: tcpWait}).DialContext(ctx, "tcp", proxy.Address())
	if err != nil {
		return nil, err
	}
	if err := echo(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func waitForEcho(t *testing.T, ctx context.Context, proxy *core.VisitorProxy) net.Conn {
	t.Helper()
	var conn net.Conn
	eventually(t, ctx, 20*time.Second, "echo through the production VisitorProxy and Gate", func() error {
		var err error
		conn, err = openEcho(ctx, proxy)
		return err
	})
	return conn
}

func echo(conn net.Conn) error {
	payload := []byte(randomHex(4096))
	if err := conn.SetDeadline(time.Now().Add(tcpWait)); err != nil {
		return err
	}
	if _, err := conn.Write(payload); err != nil {
		return err
	}
	result := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, result); err != nil {
		return err
	}
	if !bytes.Equal(payload, result) {
		return errors.New("echo payload mismatch")
	}
	return conn.SetDeadline(time.Time{})
}

func expectClose(t *testing.T, conn net.Conn, deadline time.Time) {
	t.Helper()
	require(t, "bound the TCP disconnect observation", conn.SetReadDeadline(deadline))
	var data [1]byte
	count, err := conn.Read(data[:])
	at := time.Now()
	if count != 0 || !remoteDisconnect(err) {
		t.Fatalf("expected peer disconnect, got %d bytes and %v", count, err)
	}
	if at.After(deadline) {
		t.Fatalf("peer disconnect observed %s after the deadline", at.Sub(deadline))
	}
}

func expectProxyDenial(t *testing.T, proxy *core.VisitorProxy, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	conn, err := net.DialTimeout("tcp", proxy.Address(), within)
	// Unified revocation can close the visitor listener before this dial.
	if errors.Is(err, syscall.ECONNREFUSED) {
		return
	}
	require(t, "dial revoked proxy", err)
	defer conn.Close()
	require(t, "bound denied TCP write", conn.SetWriteDeadline(deadline))
	if _, err := conn.Write([]byte(randomHex(64))); err != nil && !remoteDisconnect(err) && !errors.Is(err, syscall.EPIPE) {
		require(t, "send denied TCP payload", err)
	}
	expectClose(t, conn, deadline)
}
