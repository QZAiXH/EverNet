package verifys5

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	dns "golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// Keep an independent packet peer here: the core package's _test.go
// fixtures cannot be imported by this black-box suite. Only raw packets
// cross the production adapter.
func meshHost(t *testing.T, host core.TunDriver) *stack.Stack {
	t.Helper()
	s := stack.New(stack.Options{NetworkProtocols: []stack.NetworkProtocolFactory{ipv4.NewProtocol}, TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol}})
	link := channel.New(128, core.MeshMTU, "")
	if err := s.CreateNIC(1, link); err != nil {
		t.Fatal(err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: netip.MustParsePrefix("100.118.0.1/16")}, stack.AddressProperties{}); err != nil {
		t.Fatal(err)
	}
	s.SetRouteTable([]tcpip.Route{{Destination: netip.MustParsePrefix("0.0.0.0/0"), NIC: 1}})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			packet := link.ReadContext(t.Context())
			if packet == nil {
				return
			}
			data := packet.ToView()
			packet.DecRef()
			_, err := host.Write(data.AsSlice())
			data.Release()
			if err != nil {
				return
			}
		}
	})
	wg.Go(func() {
		for {
			frame := make([]byte, 65535)
			n, err := host.Read(frame)
			if err != nil {
				return
			}
			packet := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame[:n])})
			link.InjectInbound(ipv4.ProtocolNumber, packet)
			packet.DecRef()
		}
	})
	t.Cleanup(func() {
		host.Close()
		wg.Wait()
		s.Destroy()
		link.Close()
	})
	return s
}

func meshQuery(t *testing.T, host *stack.Stack, stream bool, name string, kind dns.Type) dns.Message {
	t.Helper()
	address := tcpip.FullAddress{Addr: netip.MustParseAddr("100.118.0.2"), Port: 53}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var conn net.Conn
	var err error
	if stream {
		conn, err = gonet.DialContextTCP(ctx, host, address, ipv4.ProtocolNumber)
	} else {
		conn, err = gonet.DialUDP(host, nil, &address, ipv4.ProtocolNumber)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	query := dns.Message{Header: dns.Header{ID: 123, RecursionDesired: true}, Questions: []dns.Question{{Name: dns.MustNewName(name + "."), Type: kind, Class: dns.ClassINET}}}
	data, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if stream {
		data = append(binary.BigEndian.AppendUint16(nil, uint16(len(data))), data...)
	}
	if _, err = conn.Write(data); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 65535)
	var n int
	if stream {
		if _, err = io.ReadFull(conn, buf[:2]); err != nil {
			t.Fatal(err)
		}
		n, err = io.ReadFull(conn, buf[:binary.BigEndian.Uint16(buf)])
	} else {
		n, err = conn.Read(buf)
	}
	if err != nil {
		t.Fatal(err)
	}
	var reply dns.Message
	if err = reply.Unpack(buf[:n]); err != nil || !reply.Response || reply.ID != 123 || !reply.RecursionDesired || reply.RecursionAvailable || len(reply.Questions) != 1 || reply.Questions[0] != query.Questions[0] {
		t.Fatalf("DNS response %+v %v", reply, err)
	}
	return reply
}

type deniedAdapter struct{}

func (deniedAdapter) Open(context.Context) (core.TunDriver, bool, error) {
	return nil, false, core.ErrMeshDenied
}

func startDatagrams(t *testing.T, target *echoTarget, socket *net.UDPConn) {
	done := make(chan error, 1)
	go func() {
		done <- echoDatagrams(socket, target)
	}()
	t.Cleanup(func() {
		if err := socket.Close(); err != nil {
			t.Errorf("close UDP echo: %v", err)
		}
		if err := <-done; !errors.Is(err, net.ErrClosed) {
			t.Errorf("UDP echo failed: %v", err)
		}
	})
}

func echoDatagrams(socket *net.UDPConn, target *echoTarget) error {
	buf := make([]byte, 65535)
	for {
		n, peer, err := socket.ReadFromUDP(buf)
		if err != nil {
			return err
		}
		target.accepted.Add(1)
		if _, err = socket.WriteToUDP(buf[:n], peer); err != nil {
			return err
		}
	}
}

type liveMesh struct {
	*core.SystemMesh
	host *stack.Stack
}
type meshFlow struct {
	mapping  core.MeshMapping
	stream   *stream
	tcp, udp net.Conn
}

func openMesh(t *testing.T, guest *chatDevice, service *service) *liveMesh {
	driver := core.NewMemoryMeshAdapter()
	store := core.MeshAddressDirectory(filepath.Join(guest.cache, "mesh"))
	mesh, err := guest.client.OpenSystemMesh(t.Context(), driver, service.tier, store)
	require(t, "open packet driver", err)
	host := meshHost(t, driver.Host)
	t.Cleanup(func() { require(t, "close system mesh", mesh.Close()) })
	return &liveMesh{mesh, host}
}

func (m *liveMesh) connect(t *testing.T, s *stream) *meshFlow {
	mapping, err := m.Map(t.Context(), s.metadata, s.grant)
	require(t, "map real source", err)
	if !strings.HasSuffix(mapping.Hostname, ".evernet.internal") || !netip.MustParsePrefix("100.118.0.0/16").Contains(mapping.IP) {
		t.Fatal("unexpected mesh address")
	}
	for _, tcp := range []bool{false, true} {
		reply := meshQuery(t, m.host, tcp, mapping.Hostname, dns.TypeA)
		if len(reply.Answers) != 1 {
			t.Fatal("missing split DNS result")
		}
		record, ok := reply.Answers[0].Body.(*dns.AResource)
		if !ok || netip.AddrFrom4(record.A) != mapping.IP {
			t.Fatal("wrong split DNS result")
		}
	}
	addr := tcpip.FullAddress{Addr: mapping.IP, Port: netip.MustParseAddrPort(s.target.address).Port()}
	ctx, cancel := context.WithTimeout(t.Context(), tcpWait)
	defer cancel()
	tcp, err := gonet.DialContextTCP(ctx, m.host, addr, ipv4.ProtocolNumber)
	require(t, "mesh TCP", err)
	t.Cleanup(func() { tcp.Close() })
	udp, err := gonet.DialUDP(m.host, nil, &addr, ipv4.ProtocolNumber)
	require(t, "mesh UDP", err)
	t.Cleanup(func() { udp.Close() })
	flow := &meshFlow{mapping, s, tcp, udp}
	flow.alive(t)
	return flow
}

func (flow *meshFlow) alive(t *testing.T) {
	require(t, "mesh TCP echo", echo(flow.tcp))
	payload := []byte(randomHex(64))
	require(t, "UDP deadline", flow.udp.SetDeadline(time.Now().Add(tcpWait)))
	_, err := flow.udp.Write(payload)
	require(t, "send UDP", err)
	buf := make([]byte, 2048)
	n, err := flow.udp.Read(buf)
	require(t, "read UDP", err)
	if !bytes.Equal(buf[:n], payload) {
		t.Fatal("UDP echo mismatch")
	}
}

func denyUDP(t *testing.T, conn net.Conn) {
	require(t, "bound denied UDP", conn.SetDeadline(time.Now().Add(400*time.Millisecond)))
	_, err := conn.Write([]byte(randomHex(32)))
	require(t, "send denied UDP", err)
	if _, err = conn.Read(make([]byte, 256)); err == nil || !(errors.Is(err, os.ErrDeadlineExceeded) || os.IsTimeout(err)) {
		t.Fatalf("expected dropped datagram: %v", err)
	}
}

func (m *liveMesh) denied(t *testing.T, flow *meshFlow) {
	other := startEcho(t, t.Context())
	addr := tcpip.FullAddress{Addr: flow.mapping.IP, Port: netip.MustParseAddrPort(other.address).Port()}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if c, err := gonet.DialContextTCP(ctx, m.host, addr, ipv4.ProtocolNumber); err == nil {
		c.Close()
		t.Fatal("unapproved TCP connected")
	}
	udp, err := gonet.DialUDP(m.host, nil, &addr, ipv4.ProtocolNumber)
	require(t, "denied port socket", err)
	defer udp.Close()
	denyUDP(t, udp)
	if other.accepted.Load() != 0 {
		t.Fatal("unauthorized traffic reached loopback")
	}
	flow.alive(t)
}

func (m *liveMesh) cut(t *testing.T, flow *meshFlow) {
	m.removed(t, flow)
	_, err := m.Map(t.Context(), flow.stream.metadata, flow.stream.grant)
	if failure, ok := errors.AsType[*core.HTTPError](err); !ok || failure.StatusCode != 410 || failure.Reason != "REASON_GRANT_REVOKED" {
		t.Fatalf("expected revoked grant remap denial, got %v", err)
	}
	require(t, "bound mesh disconnect", flow.tcp.SetReadDeadline(time.Now().Add(time.Second)))
	if n, err := flow.tcp.Read(make([]byte, 1)); n != 0 || err == nil || os.IsTimeout(err) {
		t.Fatal("mesh TCP survived")
	}
}

func (m *liveMesh) removed(t *testing.T, flow *meshFlow) {
	eventually(t, t.Context(), 3*time.Second, "remove mesh mapping", func() error {
		if _, ok := m.Lookup(flow.stream.source); ok {
			return errors.New("mapping still present")
		}
		return nil
	})
	if meshQuery(t, m.host, false, flow.mapping.Hostname, dns.TypeA).RCode != dns.RCodeNameError {
		t.Fatal("revoked mapping retained DNS")
	}
	denyUDP(t, flow.udp)
}
