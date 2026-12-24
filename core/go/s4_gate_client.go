package core

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

const s4OverlayGateDomain = "evernet.s4.easytier-file-gate.v1\n"

// S4FilePopSigner signs the file_pop binding after the seeder has supplied its
// per-connection nonce.
type S4FilePopSigner func(seederNonce [32]byte) ([]byte, error)

// DialS4FileGateDirect authenticates a direct File Gate and returns the
// connection after the permit proof and ENF1 request have been accepted.
func DialS4FileGateDirect(ctx context.Context, address, spkiPin, permit string, signFilePop S4FilePopSigner, rawID []byte, sharing bool) (*S4Peer, error) {
	if !validS4DirectAddress(address) {
		return nil, errInvalidS3Input
	}
	cfg, err := S4PinnedTLSConfig(spkiPin)
	if err != nil {
		return nil, err
	}
	dialer := &tls.Dialer{Config: cfg}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(gateHandshakeTimeout))
	var seederNonce [32]byte
	if _, err := io.ReadFull(conn, seederNonce[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	peer, err := completeS4GateHandshake(conn, permit, signFilePop, seederNonce, rawID, sharing)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return peer, nil
}

// DialS4FileGateOverlay authenticates an EasyTier File Gate using its
// per-connection nonce and domain-separated HMAC proof.
func DialS4FileGateOverlay(ctx context.Context, address string, gateKey []byte, seederRef, permit string, signFilePop S4FilePopSigner, rawID []byte, sharing bool) (*S4Peer, error) {
	if len(gateKey) == 0 || seederRef == "" {
		return nil, errors.New("invalid S4 overlay credentials")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	return handshakeS4OverlayConn(ctx, conn, nil, gateKey, seederRef, permit, signFilePop, rawID, sharing)
}

// DialS4FileGateViaEasyTier opens a route-checked forward for the lifetime of the peer.
func DialS4FileGateViaEasyTier(ctx context.Context, tier *EasyTier, overlayAddr, seederRef, permit string, signFilePop S4FilePopSigner, rawID []byte, sharing bool) (*S4Peer, error) {
	if tier == nil || seederRef == "" {
		return nil, errors.New("invalid S4 overlay tier or seeder")
	}
	destination, err := overlayAddress(overlayAddr)
	if err != nil {
		return nil, err
	}
	bind, release, err := tier.forwardGate(ctx, destination)
	if err != nil {
		return nil, err
	}
	conn, err := tier.dialGate(ctx, destination, bind)
	if err != nil {
		return nil, errors.Join(err, release())
	}
	return handshakeS4OverlayConn(ctx, conn, release, tier.gateKey(), seederRef, permit, signFilePop, rawID, sharing)
}

type s4ForwardConn struct {
	net.Conn
	closeOnce func() error
}

func (c *s4ForwardConn) Close() error { return c.closeOnce() }

func handshakeS4OverlayConn(ctx context.Context, conn net.Conn, release func() error, gateKey []byte, seederRef, permit string, signFilePop S4FilePopSigner, rawID []byte, sharing bool) (peer *S4Peer, err error) {
	if release != nil {
		raw := conn
		conn = &s4ForwardConn{Conn: raw, closeOnce: sync.OnceValue(func() error {
			return errors.Join(raw.Close(), release())
		})}
	}
	defer func() {
		if err != nil {
			// The original overlay API returns the handshake error unchanged.
			if closeErr := conn.Close(); release != nil && closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(gateHandshakeTimeout))
	var seederNonce [32]byte
	if _, err := io.ReadFull(conn, seederNonce[:]); err != nil {
		return nil, err
	}
	var visitorNonce [32]byte
	if _, err := io.ReadFull(randReader{}, visitorNonce[:]); err != nil {
		return nil, err
	}
	if _, err := conn.Write(visitorNonce[:]); err != nil {
		return nil, err
	}
	got := make([]byte, sha256.Size)
	if _, err := io.ReadFull(conn, got); err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, gateKey)
	mac.Write([]byte(s4OverlayGateDomain))
	mac.Write(seederNonce[:])
	mac.Write(visitorNonce[:])
	mac.Write([]byte(seederRef))
	if !hmac.Equal(got, mac.Sum(nil)) {
		return nil, errors.New("S4 overlay proof mismatch")
	}
	return completeS4GateHandshake(conn, permit, signFilePop, seederNonce, rawID, sharing)
}

type S4Peer struct {
	net.Conn
	Size    uint64
	Partial bool
	Sharing bool
}

func completeS4GateHandshake(conn net.Conn, permit string, signFilePop S4FilePopSigner, seederNonce [32]byte, rawID []byte, sharing bool) (*S4Peer, error) {
	if strings.TrimSpace(permit) == "" || signFilePop == nil || len(rawID) != 32 {
		return nil, errors.New("invalid S4 gate handshake")
	}
	if len(permit) > maxPermitBytes {
		return nil, errors.New("S4 permit too large")
	}
	filePop, err := signFilePop(seederNonce)
	if err != nil {
		return nil, err
	}
	if len(filePop) != 64 {
		return nil, errors.New("invalid S4 file_pop")
	}
	frame := []byte("ENF1\x00")
	if sharing {
		frame[4] = 1
	}
	frame = binary.BigEndian.AppendUint16(frame, uint16(len(permit)))
	frame = append(frame, permit...)
	frame = append(frame, filePop...)
	if _, err = conn.Write(append(frame, rawID...)); err != nil {
		return nil, err
	}
	var hdr [14]byte
	if _, err = io.ReadFull(conn, hdr[:1]); err != nil {
		return nil, err
	}
	if hdr[0] != 0 {
		return nil, fmt.Errorf("ENF1 status %d", hdr[0])
	}
	if _, err = io.ReadFull(conn, hdr[1:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint64(hdr[2:])
	if hdr[1] > 1 || size == 0 || size > uint64(^uint32(0))*s4MerkleBlockSize || binary.BigEndian.Uint32(hdr[10:]) != s4MerkleBlockSize {
		return nil, errors.New("invalid ENF1 metadata")
	}
	if err = conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return &S4Peer{conn, size, hdr[1] == 1, sharing}, nil
}

// randReader adapts crypto/rand without exposing a mutable package variable.
type randReader struct{}

func (randReader) Read(p []byte) (int, error) { return cryptoRandRead(p) }

var cryptoRandRead = func(p []byte) (int, error) { return rand.Read(p) }
