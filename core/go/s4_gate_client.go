package core

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"time"
)

const s4OverlayGateDomain = "evernet.s4.easytier-file-gate.v1\n"

// S4FilePopSigner signs the file_pop binding after the seeder has supplied its
// per-connection nonce.
type S4FilePopSigner func(seederNonce [32]byte) ([]byte, error)

// DialS4FileGateDirect authenticates a direct File Gate and returns the
// connection after the permit proof and raw BT handshake have been accepted.
func DialS4FileGateDirect(ctx context.Context, address, spkiPin, permit string, signFilePop S4FilePopSigner, handshake []byte) (net.Conn, error) {
	cfg, err := S4PinnedTLSConfig(spkiPin)
	if err != nil {
		return nil, err
	}
	dialer := &tls.Dialer{Config: cfg}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(gateHandshakeTimeout))
	var seederNonce [32]byte
	if _, err := io.ReadFull(conn, seederNonce[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := completeS4GateHandshake(conn, permit, signFilePop, seederNonce, handshake); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// DialS4FileGateOverlay authenticates an EasyTier File Gate using its
// per-connection nonce and domain-separated HMAC proof.
func DialS4FileGateOverlay(ctx context.Context, address string, gateKey []byte, seederRef, permit string, signFilePop S4FilePopSigner, handshake []byte) (net.Conn, error) {
	if len(gateKey) == 0 || seederRef == "" {
		return nil, errors.New("invalid S4 overlay credentials")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(gateHandshakeTimeout))
	var seederNonce [32]byte
	if _, err = io.ReadFull(conn, seederNonce[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var visitorNonce [32]byte
	if _, err = io.ReadFull(randReader{}, visitorNonce[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if _, err = conn.Write(visitorNonce[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	got := make([]byte, sha256.Size)
	if _, err = io.ReadFull(conn, got); err != nil {
		_ = conn.Close()
		return nil, err
	}
	mac := hmac.New(sha256.New, gateKey)
	mac.Write([]byte(s4OverlayGateDomain))
	mac.Write(seederNonce[:])
	mac.Write(visitorNonce[:])
	mac.Write([]byte(seederRef))
	if !hmac.Equal(got, mac.Sum(nil)) {
		_ = conn.Close()
		return nil, errors.New("S4 overlay proof mismatch")
	}
	if err := completeS4GateHandshake(conn, permit, signFilePop, seederNonce, handshake); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func completeS4GateHandshake(conn net.Conn, permit string, signFilePop S4FilePopSigner, seederNonce [32]byte, handshake []byte) error {
	if strings.TrimSpace(permit) == "" || signFilePop == nil || len(handshake) != 68 {
		return errors.New("invalid S4 gate handshake")
	}
	if len(permit) > maxPermitBytes {
		return errors.New("S4 permit too large")
	}
	filePop, err := signFilePop(seederNonce)
	if err != nil {
		return err
	}
	if len(filePop) != 64 {
		return errors.New("invalid S4 file_pop")
	}
	var size [2]byte
	size[0] = byte(len(permit) >> 8)
	size[1] = byte(len(permit))
	if _, err := conn.Write(size[:]); err != nil {
		return err
	}
	if _, err := io.WriteString(conn, permit); err != nil {
		return err
	}
	if _, err := conn.Write(filePop); err != nil {
		return err
	}
	_, err = conn.Write(handshake)
	if err == nil {
		_ = conn.SetDeadline(time.Time{})
	}
	return err
}

// randReader adapts crypto/rand without exposing a mutable package variable.
type randReader struct{}

func (randReader) Read(p []byte) (int, error) { return cryptoRandRead(p) }

var cryptoRandRead = func(p []byte) (int, error) { return rand.Read(p) }
