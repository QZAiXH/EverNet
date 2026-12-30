package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	dns "golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

func meshSource(protocol string) *v1.Source {
	return &v1.Source{ResourceRef: "service", SourceId: "source", MeshLabel: "svc-source", Access: &v1.ServiceAccess{Protocol: protocol, Ports: []uint32{25565, 25566}}}
}

func TestSystemMeshAdmission(t *testing.T) {
	src := meshSource("TCP+UDP")
	_, client := directService(t, src.Access, time.Now().Unix()+60)
	adapter := NewMemoryMeshAdapter()
	mesh, err := client.OpenSystemMesh(t.Context(), adapter, nil, MeshAddressDirectory(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	src.MeshLabel = "svc-other"
	if _, err = mesh.Map(t.Context(), src, "grant"); err == nil {
		t.Fatal("accepted mismatched label")
	}
	src.MeshLabel = "svc-source"
	mapping, err := mesh.Map(t.Context(), src, "grant")
	if err != nil {
		t.Fatal(err)
	}
	if mapping.Hostname != "svc-source.evernet.internal" || !netip.MustParsePrefix(MeshRoute).Contains(mapping.IP) {
		t.Fatal(mapping)
	}
	client.Close()
	select {
	case <-mesh.Done():
	case <-time.After(time.Second):
		t.Fatal("session ended with active TUN")
	}
	if _, ok := mesh.Lookup("source"); ok {
		t.Fatal("retained mapping")
	}
}

// A second stack plays the OS. Only raw packets cross the adapter.
func meshHost(t *testing.T, host TunDriver) *stack.Stack {
	t.Helper()
	s := stack.New(stack.Options{NetworkProtocols: []stack.NetworkProtocolFactory{ipv4.NewProtocol}, TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol}})
	link := channel.New(128, MeshMTU, "")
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
	t.Cleanup(func() { host.Close(); wg.Wait(); s.Destroy(); link.Close() })
	return s
}

func TestSystemMeshPackets(t *testing.T) {
	for _, cut := range []string{"revoked", "expired", "stale"} {
		t.Run(cut, func(t *testing.T) { testMeshPackets(t, cut) })
	}
}

// Exercise the shared example on its original ports when available.
// Parallel worktrees or a local game may already own either port.
func meshEchoPort(t *testing.T, preferred int) uint32 {
	t.Helper()
	addr := "127.0.0.1:" + strconv.Itoa(preferred)
	listener, err := net.Listen("tcp4", addr)
	if err == nil {
		packets, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: preferred})
		if err == nil {
			t.Cleanup(func() { listener.Close() })
			serveTestEcho(t, listener)
			serveUDPEcho(t, packets)
			return uint32(preferred)
		}
		listener.Close()
	}
	target := startTestEcho(t)
	port := target.Addr().(*net.TCPAddr).Port
	startUDPEcho(t, port)
	t.Logf("port %d occupied, using %d", preferred, port)
	return uint32(port)
}

func testMeshPackets(t *testing.T, cut string) {
	until := time.Now().Unix() + 60
	if cut == "expired" {
		until = time.Now().Unix() + 2
	}
	src := meshSource("TCP+UDP")
	src.Access.Ports = []uint32{meshEchoPort(t, 25565), meshEchoPort(t, 25566)}
	_, client := directService(t, src.Access, until)
	adapter := NewMemoryMeshAdapter()
	mesh, err := client.OpenSystemMesh(t.Context(), adapter, nil, MeshAddressDirectory(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	mapping, err := mesh.Map(t.Context(), src, "grant")
	if err != nil {
		t.Fatal(err)
	}
	host := meshHost(t, adapter.Host)
	var stream, packet net.Conn
	for _, port := range src.Access.Ports {
		addr := tcpip.FullAddress{Addr: mapping.IP, Port: uint16(port)}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		stream, err = gonet.DialContextTCP(ctx, host, addr, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		if err := stream.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		expectEcho(t, stream)
		packet, err = gonet.DialUDP(host, nil, &addr, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatal(err)
		}
		defer packet.Close()
		if err := packet.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		expectEcho(t, packet)
	}
	if again, err := mesh.Map(t.Context(), src, "grant"); err != nil || again.IP != mapping.IP {
		t.Fatalf("repeat map: %v %v", again, err)
	}
	expectEcho(t, stream)
	expectEcho(t, packet)
	if cut == "revoked" {
		for _, size := range []int{1473, 4096, 65507} {
			payload := bytes.Repeat([]byte{byte(size)}, size)
			if _, err := packet.Write(payload); err != nil {
				t.Fatal(err)
			}
			reply := make([]byte, 65535)
			n, err := packet.Read(reply)
			if err != nil || !bytes.Equal(reply[:n], payload) {
				t.Fatalf("UDP size %d: got %d, %v", size, n, err)
			}
		}
	}
	if cut == "stale" {
		mesh.SetPaused(true)
		expectEcho(t, stream)
		expectEcho(t, packet)
		if _, err := mesh.Map(t.Context(), src, "grant"); err == nil {
			t.Fatal("mapped while locked")
		}
		addr := tcpip.FullAddress{Addr: mapping.IP, Port: uint16(src.Access.Ports[0])}
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		if c, err := gonet.DialContextTCP(ctx, host, addr, ipv4.ProtocolNumber); err == nil {
			c.Close()
			t.Fatal("new TCP connection while locked")
		}
		fresh, err := gonet.DialUDP(host, nil, &addr, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatal(err)
		}
		defer fresh.Close()
		if err = fresh.SetDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if _, err = fresh.Write([]byte("locked")); err != nil {
			t.Fatal(err)
		}
		if _, err = fresh.Read(make([]byte, 64)); err == nil {
			t.Fatal("new UDP flow while locked")
		}
		mesh.SetPaused(false)
		if err = fresh.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		expectEcho(t, fresh)
	}
	switch cut {
	case "revoked":
		revokeMeshSource(t, client, "source")
	case "expired":
		time.Sleep(time.Until(mapping.HardExp))
	case "stale":
		client.subscription.Enforce(time.Now().Add(30 * time.Second))
	}
	if _, ok := mesh.Lookup("source"); ok {
		t.Fatal("mapping survived", cut)
	}
	if meshQuery(t, host, false, mapping.Hostname, dns.TypeA).RCode != dns.RCodeNameError {
		t.Fatal("DNS survived", cut)
	}
	expectDisconnected(t, stream, time.Second)
	if err := packet.SetDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := packet.Write([]byte("after")); err != nil {
		t.Fatal(err)
	}
	if _, err := packet.Read(make([]byte, 64)); err == nil {
		t.Fatal("UDP survived", cut)
	}
	if _, err := mesh.Map(t.Context(), src, "grant"); err == nil {
		t.Fatal("readmitted after", cut)
	}
	if err := mesh.Close(); err != nil {
		t.Fatalf("normal flow teardown after %s: %v", cut, err)
	}
}

func revokeMeshSource(t *testing.T, client *S2Client, source string) {
	t.Helper()
	event := RevocationEvent{Reason: v1.Reason_REASON_SOURCE_REVOKED, Domain: "network", SourceKind: "direct_share", SourceID: source, Cursor: 1}
	if err := client.subscription.ApplyBatch(RevocationBatch{ScannedThrough: 1, Head: 1, Events: []RevocationEvent{event}}); err != nil {
		t.Fatal(err)
	}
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

func TestSystemMeshDNS(t *testing.T) {
	src := meshSource("TCP+UDP")
	_, client := directService(t, src.Access, time.Now().Unix()+60)
	adapter := NewMemoryMeshAdapter()
	mesh, err := client.OpenSystemMesh(t.Context(), adapter, nil, MeshAddressDirectory(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	mapping, err := mesh.Map(t.Context(), src, "grant")
	if err != nil {
		t.Fatal(err)
	}
	host := meshHost(t, adapter.Host)
	for _, stream := range []bool{false, true} {
		reply := meshQuery(t, host, stream, "SvC-source.Evernet.internal", dns.TypeA)
		if !reply.Authoritative || reply.RCode != dns.RCodeSuccess || len(reply.Answers) != 1 || reply.Answers[0].Header.TTL != 0 || reply.Answers[0].Body.(*dns.AResource).A != mapping.IP.As4() {
			t.Fatal(reply)
		}
	}
	for name, code := range map[string]dns.RCode{"public.example": dns.RCodeRefused, "svc-source.evernet.internal.example": dns.RCodeRefused, "other.evernet.internal": dns.RCodeNameError} {
		reply := meshQuery(t, host, false, name, dns.TypeA)
		if reply.RCode != code || len(reply.Answers) > 0 {
			t.Fatal(reply)
		}
	}
	reply := meshQuery(t, host, false, mapping.Hostname, dns.TypeAAAA)
	if reply.RCode != dns.RCodeSuccess || len(reply.Answers) > 0 {
		t.Fatal(reply)
	}
	mesh.Unmap("source")
	if meshQuery(t, host, false, mapping.Hostname, dns.TypeA).RCode != dns.RCodeNameError {
		t.Fatal("stale record")
	}
}

func TestSystemMeshSourceCollision(t *testing.T) {
	issuer := makeTestPermitIssuer(t)
	issuer.protocol, issuer.port = "TCP", 25565
	rpc := makeTestBusinessRPC("DEV-A", 2)
	var current atomic.Value
	client := testVisitorPermits(t, rpc, issuer, func() string { return current.Load().(string) }, func() *v1.ServiceEndpoints { return nil })
	profile := t.TempDir()

	adapter := NewMemoryMeshAdapter()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	mesh, err := client.OpenSystemMesh(ctx, adapter, nil, MeshAddressDirectory(profile))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	host := meshHost(t, adapter.Host)
	mapSource := func(id string) MeshMapping {
		t.Helper()
		src := meshSource("TCP")
		src.SourceId, src.MeshLabel = id, "svc-"+id
		until := time.Now().Unix() + 60
		current.Store(issuer.issue(t, rpc.identity(), "permit-"+id, id, "provider", "service", "0", until, until))
		mapped, err := mesh.Map(ctx, src, "grant")
		if err != nil {
			t.Fatal(err)
		}
		return mapped
	}
	// These sources share the same first-choice address.
	first := mapSource("source-592")
	second := mapSource("source-606")
	if first.IP.String() != "100.118.245.123" || first.IP == second.IP {
		t.Fatal(first, second)
	}
	if err := mesh.Close(); err != nil {
		t.Fatal(err)
	}
	client.Close()
	client = testVisitorPermits(t, rpc, issuer, func() string { return current.Load().(string) }, func() *v1.ServiceEndpoints { return nil })
	adapter = NewMemoryMeshAdapter()
	mesh, err = client.OpenSystemMesh(ctx, adapter, nil, MeshAddressDirectory(profile))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	host = meshHost(t, adapter.Host)
	if _, ok := mesh.Lookup("source-592"); ok {
		t.Fatal("restored authorization from address store")
	}
	if mapSource("source-606").IP != second.IP || mapSource("source-592").IP != first.IP {
		t.Fatal("VIP changed after reverse-order restart")
	}
	revokeMeshSource(t, client, "source-592")
	if meshQuery(t, host, false, first.Hostname, dns.TypeA).RCode != dns.RCodeNameError {
		t.Fatal("withdrawn source resolved")
	}
	if answer := meshQuery(t, host, false, second.Hostname, dns.TypeA); len(answer.Answers) != 1 || answer.Answers[0].Body.(*dns.AResource).A != second.IP.As4() {
		t.Fatal(answer)
	}
	mesh.Unmap("source-606")
	if mapSource("source-606").IP != second.IP {
		t.Fatal("address changed on remap")
	}
	cancel()
	select {
	case <-mesh.Done():
	case <-time.After(time.Second):
		t.Fatal("TUN retained after logout")
	}
}

func TestSystemMeshSiblingDevice(t *testing.T) {
	issuer := makeTestPermitIssuer(t)
	issuer.protocol, issuer.port = "TCP", 25565
	until := time.Now().Unix() + 60
	compact := issuer.issue(t, makeTestBusinessRPC("DEV-B", 3).identity(), "permit", "source", "provider", "service", "0", until, until)
	client := testVisitorClient(t, makeTestBusinessRPC("DEV-A", 2), issuer, compact, func() *v1.ServiceEndpoints { return nil })
	mesh, err := client.OpenSystemMesh(t.Context(), NewMemoryMeshAdapter(), nil, MeshAddressDirectory(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	if _, err := mesh.Map(t.Context(), meshSource("TCP"), "grant"); err == nil {
		t.Fatal("accepted sibling device permit")
	}
}

func TestSystemMeshDenyPackets(t *testing.T) {
	for _, protocol := range []string{"TCP+UDP", "TCP"} {
		t.Run(protocol, func(t *testing.T) {
			issuer := makeTestPermitIssuer(t)
			issuer.protocol, issuer.port, issuer.extraPorts = protocol, 25565, []uint32{25566}
			rpc := makeTestBusinessRPC("DEV-A", 2)
			until := time.Now().Unix() + 60
			compact := issuer.issue(t, rpc.identity(), "permit", "source", "provider", "service", "0", until, until)
			var calls atomic.Int32
			client := testVisitorClient(t, rpc, issuer, compact, func() *v1.ServiceEndpoints { calls.Add(1); return nil })
			adapter := NewMemoryMeshAdapter()
			mesh, err := client.OpenSystemMesh(t.Context(), adapter, nil, MeshAddressDirectory(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			defer mesh.Close()
			mapping, err := mesh.Map(t.Context(), meshSource(protocol), "grant")
			if err != nil {
				t.Fatal(err)
			}
			host := meshHost(t, adapter.Host)
			for _, port := range []uint16{25565, 25566} {
				if !mapping.Access.Allows("TCP", uint32(port)) || mapping.Access.Allows("UDP", uint32(port)) != (protocol == "TCP+UDP") {
					t.Fatal(mapping)
				}
			}
			send := func(ip netip.Addr, port uint16) {
				t.Helper()
				// Inject directly so the host socket cannot suppress broadcasts.
				frame := make([]byte, 29)
				h := header.IPv4(frame)
				h.Encode(&header.IPv4Fields{TotalLength: 29, TTL: 64, Protocol: 17, SrcAddr: netip.MustParseAddr("100.118.0.1"), DstAddr: ip})
				h.SetChecksum(^h.CalculateChecksum())
				header.UDP(frame[20:]).Encode(&header.UDPFields{SrcPort: 40000, DstPort: port, Length: 9})
				if _, err := adapter.Host.Write(frame); err != nil {
					t.Fatal(err)
				}
			}
			send(mapping.IP, 25567)
			if protocol == "TCP" {
				send(mapping.IP, 25565)
			}
			for _, ip := range []string{"100.118.33.44", "224.0.0.1", "255.255.255.255", "100.118.255.255", "192.168.1.1"} {
				send(netip.MustParseAddr(ip), 25565)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			stream, err := gonet.DialContextTCP(ctx, host, tcpip.FullAddress{Addr: mapping.IP, Port: 25567}, ipv4.ProtocolNumber)
			if err == nil {
				stream.Close()
				t.Fatal("unapproved TCP port connected")
			}
			if calls.Load() != 1 {
				t.Fatalf("denied traffic triggered discovery: %d calls", calls.Load())
			}
		})
	}
}

type meshIPOnly struct{ *MemoryMeshAdapter }

func (a meshIPOnly) Open(ctx context.Context) (TunDriver, bool, error) {
	tun, _, err := a.MemoryMeshAdapter.Open(ctx)
	return tun, false, err
}

func TestSystemMeshDriverLifetime(t *testing.T) {
	src := meshSource("TCP")
	_, client := directService(t, src.Access, time.Now().Unix()+60)
	adapter := meshIPOnly{NewMemoryMeshAdapter()}
	mesh, err := client.OpenSystemMesh(t.Context(), adapter, nil, MeshAddressDirectory(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	if mesh.DNSAvailable() {
		t.Fatal("reported resolver in IP-only mode")
	}
	if _, err := mesh.Map(t.Context(), src, "grant"); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Host.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-mesh.Done():
	case <-time.After(time.Second):
		t.Fatal("driver failure retained mesh")
	}
	if _, ok := mesh.Lookup("source"); ok || mesh.Close() == nil {
		t.Fatal("driver failure was lost")
	}
	if !client.subscription.ActiveFor("visitor") {
		t.Fatal("driver failure interrupted shared feed")
	}
}

func TestSystemMeshHalfClose(t *testing.T) {
	target := testListenLoopback(t)
	go func() {
		c, err := target.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		request, err := io.ReadAll(c)
		if err == nil && string(request) == "request" {
			_, _ = c.Write([]byte("reply"))
		}
	}()
	src := meshSource("TCP")
	port := target.Addr().(*net.TCPAddr).Port
	src.Access.Ports = []uint32{uint32(port)}
	_, client := directService(t, src.Access, time.Now().Unix()+60)
	adapter := NewMemoryMeshAdapter()
	mesh, err := client.OpenSystemMesh(t.Context(), adapter, nil, MeshAddressDirectory(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	mapping, err := mesh.Map(t.Context(), src, "grant")
	if err != nil {
		t.Fatal(err)
	}
	host := meshHost(t, adapter.Host)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	stream, err := gonet.DialContextTCP(ctx, host, tcpip.FullAddress{Addr: mapping.IP, Port: uint16(port)}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err = stream.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err = stream.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err = stream.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(stream)
	if err != nil || string(reply) != "reply" {
		t.Fatalf("reply after FIN = %q, %v", reply, err)
	}
}

type failedMeshAdapter struct{ err error }

func (a failedMeshAdapter) Open(context.Context) (TunDriver, bool, error) { return nil, false, a.err }

func checkMeshFailureIsolation(t *testing.T, client *S2Client, syncer *RevocationSync) {
	t.Helper()
	proxy, err := client.OpenVisitorProxy(t.Context(), "service", "grant", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	if client.subscription != syncer {
		t.Fatal("loopback and chat have separate revocation coordinators")
	}
	conn, err := net.DialTimeout("tcp", proxy.Address(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(4 * time.Second))
	expectEcho(t, conn)
	for _, want := range []error{ErrMeshCancelled, ErrMeshDenied, ErrMeshDevice} {
		mesh, err := client.OpenSystemMesh(t.Context(), failedMeshAdapter{want}, nil, MeshAddressDirectory(t.TempDir()))
		if client.subscription != syncer || mesh != nil || err != want {
			t.Fatal(mesh, err)
		}
		expectEcho(t, conn)
	}
}

func TestSystemMeshSwitchTransport(t *testing.T) {
	src := meshSource("TCP")
	src.Access.Ports = []uint32{meshEchoPort(t, 25565)}
	_, client := directService(t, src.Access, time.Now().Unix()+60)
	adapter := NewMemoryMeshAdapter()
	mesh, err := client.OpenSystemMesh(t.Context(), adapter, nil, MeshAddressDirectory(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	mapping, err := mesh.Map(t.Context(), src, "grant")
	if err != nil {
		t.Fatal(err)
	}
	host := meshHost(t, adapter.Host)
	dial := func() net.Conn {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		stream, err := gonet.DialContextTCP(ctx, host, tcpip.FullAddress{Addr: mapping.IP, Port: uint16(src.Access.Ports[0])}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stream.Close() })
		if err := stream.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		return stream
	}
	direct := dial()
	expectEcho(t, direct)
	// A direct-only service cannot be reached over the newly selected overlay.
	mesh.SetEasyTier(&EasyTier{})
	expectDisconnected(t, dial(), time.Second)
	expectEcho(t, direct)
	mesh.SetEasyTier(nil)
	expectEcho(t, dial())
}

// Exercise the real overlay after the relay switch, then lose both the
// management CLI and the executable used for fallback restart.
func checkMeshForwardRelease(t *testing.T, client *S2Client, visitor *EasyTier, port uint32) {
	t.Helper()
	adapter := NewMemoryMeshAdapter()
	mesh, err := client.OpenSystemMesh(t.Context(), adapter, visitor, MeshAddressDirectory(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	src := meshSource("TCP+UDP")
	src.Access.Ports = []uint32{port}
	mapping, err := mesh.Map(t.Context(), src, "grant")
	if err != nil {
		t.Fatal(err)
	}
	addr := tcpip.FullAddress{Addr: mapping.IP, Port: uint16(port)}
	packet, err := gonet.DialUDP(meshHost(t, adapter.Host), nil, &addr, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	defer packet.Close()
	if err := packet.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	expectEcho(t, packet)
	// Keep a valid manifest so both failures identify the missing executable.
	core, cli, _, _ := writeBundleFixture(t, t.TempDir())
	for _, path := range []string{core, cli} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	visitor.mu.Lock()
	visitor.config.CLIPath = cli
	visitor.config.CorePath = core
	visitor.mu.Unlock()
	err = mesh.Close()
	if !errors.Is(err, os.ErrNotExist) || strings.Count(err.Error(), cli) != 1 || strings.Count(err.Error(), core) != 1 {
		t.Fatalf("expected both release failures exactly once, got %v", err)
	}
}
