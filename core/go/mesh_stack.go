package core

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

type meshStack struct {
	network *stack.Stack
	link    *channel.Endpoint
	workers sync.WaitGroup
	slots   chan struct{}
}

var (
	meshHostIP = netip.MustParseAddr(MeshHost)
	meshDNSIP  = netip.MustParseAddr(MeshDNS)
)

func (m *SystemMesh) start() error {
	m.network = stack.New(stack.Options{NetworkProtocols: []stack.NetworkProtocolFactory{ipv4.NewProtocol}, TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol}})
	m.link = channel.New(256, MeshMTU, "")
	m.slots = make(chan struct{}, 256)
	m.network.SetTransportProtocolHandler(udp.ProtocolNumber, udp.NewForwarder(m.network, m.forwardUDP).HandlePacket)
	if err := m.network.CreateNIC(1, m.link); err != nil {
		return errors.New(err.String())
	}
	m.network.SetRouteTable([]tcpip.Route{{Destination: netip.PrefixFrom(meshHostIP, 32), NIC: 1}})
	if m.dns {
		if err := m.startDNS(); err != nil {
			return err
		}
	}
	m.run(m.ctx, m.readFrames)
	m.run(m.ctx, m.writeFrames)
	return nil
}

func (m *SystemMesh) addIP(ip netip.Addr) error {
	addr := tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: netip.PrefixFrom(ip, 32)}
	if err := m.network.AddProtocolAddress(1, addr, stack.AddressProperties{}); err != nil {
		return errors.New(err.String())
	}
	return nil
}

// A listener exit is expected only after its owner has been cancelled.
// Otherwise tear down the mesh and surface the failure through Close.
func (m *SystemMesh) run(owner context.Context, serve func() error) {
	m.workers.Go(func() {
		err := serve()
		m.mu.Lock()
		defer m.mu.Unlock()
		if owner.Err() == nil && m.ctx.Err() == nil {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			m.err = errors.Join(m.err, err)
			m.cancel()
		}
	})
}

func (m *SystemMesh) accept(owner context.Context, listener net.Listener, handle func(net.Conn)) {
	m.run(owner, func() error {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return err
			}
			select {
			case m.slots <- struct{}{}:
				m.workers.Go(func() { handle(conn) })
			default:
				conn.Close()
			}
		}
	})
}

func (m *SystemMesh) shutdown() {
	<-m.ctx.Done()
	err := m.tun.Close()
	m.mu.Lock()
	m.err = errors.Join(m.err, err)
	for _, s := range m.services {
		s.stop()
	}
	m.mu.Unlock()
	m.workers.Wait()
	m.network.Destroy()
	m.link.Close()
	close(m.done)
}

// The TUN peer is the local OS. Admit only ordinary IPv4 unicast packets
// for a live endpoint. Never pass fragments, options or other L3 traffic.
func (m *SystemMesh) allowed(frame []byte, out bool) bool {
	if len(frame) < 28 || frame[0] != 0x45 || int(binary.BigEndian.Uint16(frame[2:])) != len(frame) || binary.BigEndian.Uint16(frame[6:]) & ^uint16(0x4000) != 0 {
		return false
	}
	host := netip.AddrFrom4([4]byte(frame[12:16]))
	ip := netip.AddrFrom4([4]byte(frame[16:20]))
	port := binary.BigEndian.Uint16(frame[22:])
	if out {
		host, ip = ip, host
		port = binary.BigEndian.Uint16(frame[20:])
	}
	if host != meshHostIP {
		return false
	}
	var protocol string
	switch frame[9] {
	case 6:
		protocol = "TCP"
	case 17:
		protocol = "UDP"
	default:
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ip == meshDNSIP {
		return m.DNSAvailable() && port == 53
	}
	// Deliver teardown even after removal, but never queued payload.
	if out && protocol == "TCP" && m.owners[ip] != "" && len(frame) >= 40 && frame[33]&0x05 != 0 {
		return 20+int(frame[32]>>4)*4 == len(frame)
	}
	if !out && protocol == "TCP" && m.paused.Load() && len(frame) >= 40 && frame[33]&0x02 != 0 {
		return false
	}
	s := m.services[ip]
	return s.live() && s.claims.Access.Allows(protocol, uint32(port))
}

func (m *SystemMesh) readFrames() error {
	frame := make([]byte, MeshMTU+1)
	for m.ctx.Err() == nil {
		n, err := m.tun.Read(frame)
		if err != nil {
			return err
		}
		if n > MeshMTU || !m.allowed(frame[:n], false) {
			continue
		}
		packet := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame[:n])})
		m.link.InjectInbound(ipv4.ProtocolNumber, packet)
		packet.DecRef()
	}
	return nil
}

func (m *SystemMesh) writeFrames() error {
	for {
		p := m.link.ReadContext(m.ctx)
		if p == nil {
			return nil
		}
		v := p.ToView()
		p.DecRef()
		frame := v.AsSlice()
		if m.allowed(frame, true) {
			n, err := m.tun.Write(frame)
			v.Release()
			if err != nil {
				return err
			}
			if n != len(frame) {
				return io.ErrShortWrite
			}
		} else {
			v.Release()
		}
	}
}

func (s *meshService) stop() {
	s.cancel()
	for _, listener := range s.listeners {
		listener.Close()
	}
	s.listeners = nil
}

func (m *SystemMesh) listen(s *meshService) error {
	for _, port := range s.claims.Access.Ports {
		if !s.claims.Access.Allows("TCP", port) {
			continue
		}
		addr := tcpip.FullAddress{NIC: 1, Addr: s.mapping.IP, Port: uint16(port)}
		// Re-adding a withdrawn VIP must work while old TCP connections
		// on its port are still completing their teardown.
		var queue waiter.Queue
		ep, err := m.network.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &queue)
		if err != nil {
			return errors.New(err.String())
		}
		ep.SocketOptions().SetReuseAddress(true)
		if err = ep.Bind(addr); err == nil {
			err = ep.Listen(128)
		}
		if err != nil {
			ep.Close()
			return errors.New(err.String())
		}
		listener := gonet.NewTCPListener(m.network, &queue, ep)
		s.listeners = append(s.listeners, listener)
		m.accept(s.ctx, listener, func(local net.Conn) { m.forward(s, local, "TCP", addr.Port) })
	}
	return nil
}

func (m *SystemMesh) forwardUDP(request *udp.ForwarderRequest) bool {
	local := request.ID().Local
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.services[local.Addr()]
	if m.paused.Load() || !s.live() || !s.claims.Access.Allows("UDP", uint32(local.Port())) {
		return false
	}
	select {
	case m.slots <- struct{}{}:
	default:
		return false
	}
	var q waiter.Queue
	ep, err := request.CreateEndpoint(&q)
	if err != nil {
		<-m.slots
		return false
	}
	conn := gonet.NewUDPConn(&q, ep)
	m.workers.Go(func() { m.forward(s, conn, "UDP", local.Port()) })
	return true
}

func (m *SystemMesh) forward(s *meshService, local net.Conn, protocol string, port uint16) {
	defer func() { <-m.slots }()
	defer local.Close()
	stop := context.AfterFunc(s.ctx, func() { local.Close() })
	defer stop()
	if m.paused.Load() || !s.live() {
		return
	}
	c := s.claims
	remote, err := m.client.dialVisitorService(s.ctx, c.ResourceRef, c.GrantID, protocol, port, m.tier.Load(), &c)
	if err != nil {
		return
	}
	// Cancellation and either pump can interrupt I/O first. Only the flow
	// owner records the cached visitor close result, before workers.Wait returns.
	defer func() {
		if err := remote.Close(); err != nil {
			m.mu.Lock()
			m.err = errors.Join(m.err, err)
			m.mu.Unlock()
		}
	}()
	if m.paused.Load() {
		return
	}
	if protocol == "TCP" {
		relayTCP(local, remote)
		return
	}
	// The visitor connection already frames UDP. Bound idle associations
	// and unblock the other direction when either side goes away.
	pump := func(dst, src net.Conn) {
		defer local.Close()
		defer remote.Close()
		buf := make([]byte, maxDatagram)
		for s.live() {
			if local.SetReadDeadline(time.Now().Add(2*time.Minute)) != nil {
				return
			}
			n, err := src.Read(buf)
			if err != nil || !s.live() {
				return
			}
			if dst.SetWriteDeadline(time.Now().Add(5*time.Second)) != nil {
				return
			}
			if _, err = dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { pump(remote, local) })
	pump(local, remote)
	wg.Wait()
}
