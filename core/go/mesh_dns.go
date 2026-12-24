package core

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"time"

	dns "golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

func (m *SystemMesh) startDNS() error {
	if err := m.addIP(meshDNSIP); err != nil {
		return err
	}
	addr := tcpip.FullAddress{NIC: 1, Addr: meshDNSIP, Port: 53}
	packets, err := gonet.DialUDP(m.network, &addr, nil, ipv4.ProtocolNumber)
	if err != nil {
		return err
	}
	listener, err := gonet.ListenTCP(m.network, addr, ipv4.ProtocolNumber)
	if err != nil {
		packets.Close()
		return err
	}
	context.AfterFunc(m.ctx, func() { packets.Close(); listener.Close() })
	m.workers.Go(func() {
		buf := make([]byte, MeshMTU)
		for {
			n, peer, err := packets.ReadFrom(buf)
			if err != nil {
				return
			}
			if answer := m.answer(buf[:n]); answer != nil {
				// A failed datagram has no session to tear down.
				_, _ = packets.WriteTo(answer, peer)
			}
		}
	})
	m.workers.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case m.slots <- struct{}{}:
				m.workers.Go(func() { m.serveDNS(conn) })
			default:
				conn.Close()
			}
		}
	})
	return nil
}

func (m *SystemMesh) serveDNS(conn net.Conn) {
	defer func() { <-m.slots }()
	defer conn.Close()
	defer context.AfterFunc(m.ctx, func() { conn.Close() })()
	var length [2]byte
	for m.ctx.Err() == nil {
		if conn.SetDeadline(time.Now().Add(5*time.Second)) != nil {
			return
		}
		if _, err := io.ReadFull(conn, length[:]); err != nil {
			return
		}
		query := make([]byte, binary.BigEndian.Uint16(length[:]))
		if _, err := io.ReadFull(conn, query); err != nil {
			return
		}
		answer := m.answer(query)
		if answer == nil {
			return
		}
		binary.BigEndian.PutUint16(length[:], uint16(len(answer)))
		if _, err := conn.Write(append(length[:], answer...)); err != nil {
			return
		}
	}
}

func (m *SystemMesh) answer(data []byte) []byte {
	var query dns.Message
	if query.Unpack(data) != nil || query.Response {
		return nil
	}
	reply := dns.Message{Header: dns.Header{ID: query.ID, Response: true, OpCode: query.OpCode, RecursionDesired: query.RecursionDesired}}
	if len(query.Questions) != 1 || query.Truncated || len(query.Answers) != 0 || len(query.Authorities) != 0 {
		reply.RCode = dns.RCodeFormatError
	} else {
		reply.Questions = query.Questions
		q := query.Questions[0]
		name := strings.TrimSuffix(strings.ToLower(q.Name.String()), ".")
		label, internal := strings.CutSuffix(name, "."+MeshDomain)
		switch {
		case !internal || q.Class != dns.ClassINET || query.OpCode != 0:
			reply.RCode = dns.RCodeRefused
		default:
			reply.Authoritative = true
			mapping, ok := m.Lookup(strings.TrimPrefix(label, "svc-"))
			if !ok || mapping.Hostname != name {
				reply.RCode = dns.RCodeNameError
			} else if q.Type == dns.TypeA {
				// TTL zero keeps hard expiry and revocation authoritative.
				reply.Answers = []dns.Resource{{Header: dns.ResourceHeader{Name: q.Name, Class: dns.ClassINET}, Body: &dns.AResource{A: mapping.IP.As4()}}}
			}
		}
	}
	out, err := reply.Pack()
	if err != nil {
		return nil
	}
	return out
}
