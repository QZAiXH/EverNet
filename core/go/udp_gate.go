package core

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// A zero Permit length introduces an explicit IP protocol number and
// big-endian destination port, followed by the standard Gate proof.
type serviceSelection [3]byte

func (s serviceSelection) port() uint16 { return binary.BigEndian.Uint16(s[1:]) }

func (s serviceSelection) protocol() string {
	switch s[0] {
	case 6:
		return "TCP"
	case 17:
		return "UDP"
	}
	return ""
}

// Bind the selection to the fresh challenge before invoking the existing
// control-stream PoP signer. The Permit hash still covers the exact JWS.
func (s serviceSelection) challenge(nonce [32]byte) [32]byte {
	input := append([]byte("evernet.s5.service.v1\n"), nonce[:]...)
	return sha256.Sum256(append(input, s[:]...))
}

const maxDatagram = 65507 // IPv4 total length minus IPv4 and UDP headers

type datagramConn struct {
	net.Conn
	readMu, writeMu sync.Mutex
}

func (c *datagramConn) Read(packet []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	var header [2]byte
	if _, err := io.ReadFull(c.Conn, header[:]); err != nil {
		c.Close()
		return 0, err
	}
	size := int(binary.BigEndian.Uint16(header[:]))
	if size > maxDatagram {
		c.Close()
		return 0, errors.New("oversize service datagram")
	}
	n, err := io.ReadFull(c.Conn, packet[:min(size, len(packet))])
	if err == nil && n < size {
		_, err = io.CopyN(io.Discard, c.Conn, int64(size-n))
	}
	if err != nil {
		c.Close()
		return 0, err
	}
	return n, nil
}

func (c *datagramConn) Write(packet []byte) (int, error) {
	if len(packet) > maxDatagram {
		return 0, errors.New("oversize service datagram")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	var header [2]byte
	binary.BigEndian.PutUint16(header[:], uint16(len(packet)))
	if _, err := c.Conn.Write(header[:]); err != nil {
		c.Close()
		return 0, err
	}
	if len(packet) == 0 {
		return 0, nil
	}
	n, err := c.Conn.Write(packet)
	if err != nil {
		c.Close()
		return 0, err
	}
	return n, nil
}

func relayDatagrams(ctx context.Context, stream, target net.Conn) {
	framed := &datagramConn{Conn: stream}
	// Each direction holds one packet, with no work queue or per-packet goroutines.
	pump := func(dst, src net.Conn) {
		defer target.Close()
		defer stream.Close()
		buf := make([]byte, maxDatagram+1)
		for {
			n, err := src.Read(buf)
			if err != nil || ctx.Err() != nil {
				return
			}
			if n > maxDatagram {
				continue
			}
			if dst.SetWriteDeadline(time.Now().Add(5*time.Second)) != nil {
				return
			}
			if _, err = dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	var workers sync.WaitGroup
	workers.Go(func() { pump(framed, target) })
	pump(target, framed)
	workers.Wait()
}
