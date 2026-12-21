package core

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

type s4DirectGateFrame struct {
	permit    string
	pop       []byte
	handshake []byte
	err       error
}

func TestDialS4FileGateDirectSignsFilePopWithSeederNonce(t *testing.T) {
	certificate, err := NewGateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	spkiPin, err := GateTLSFingerprint(certificate)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	seederNonce := [32]byte{1, 2, 3, 4}
	permit := "compact-permit"
	handshake := bytes.Repeat([]byte{0x68}, 32)
	pop := bytes.Repeat([]byte{0x70}, 64)
	proof := make(chan s4DirectGateFrame, 1)
	go func() {
		raw, acceptErr := listener.Accept()
		if acceptErr != nil {
			proof <- s4DirectGateFrame{err: acceptErr}
			return
		}
		defer raw.Close()
		fail := func(err error) {
			proof <- s4DirectGateFrame{err: err}
		}
		conn := tls.Server(raw, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}})
		if err := conn.Handshake(); err != nil {
			fail(err)
			return
		}
		if _, err := conn.Write(seederNonce[:]); err != nil {
			fail(err)
			return
		}
		var prefix [5]byte
		if _, err := io.ReadFull(conn, prefix[:]); err != nil || string(prefix[:]) != "ENF1\x00" {
			t.Error("missing ENF1")
			return
		}
		var length [2]byte
		if _, err := io.ReadFull(conn, length[:]); err != nil {
			fail(err)
			return
		}
		permitBytes := make([]byte, binary.BigEndian.Uint16(length[:]))
		if _, err := io.ReadFull(conn, permitBytes); err != nil {
			fail(err)
			return
		}
		popBytes := make([]byte, 64)
		rawID := make([]byte, 32)
		_, popErr := io.ReadFull(conn, popBytes)
		_, handshakeErr := io.ReadFull(conn, rawID)
		conn.Write([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 64, 0})
		if popErr != nil {
			fail(popErr)
			return
		}
		proof <- s4DirectGateFrame{permit: string(permitBytes), pop: popBytes, handshake: rawID, err: handshakeErr}
	}()

	conn, err := DialS4FileGateDirect(context.Background(), listener.Addr().String(), spkiPin, permit,
		func(got [32]byte) ([]byte, error) {
			if got != seederNonce {
				t.Fatalf("file_pop signer received nonce %x, want %x", got, seederNonce)
			}
			return pop, nil
		}, handshake, false)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	select {
	case got := <-proof:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.permit != permit || !bytes.Equal(got.pop, pop) || !bytes.Equal(got.handshake, handshake) {
			t.Fatalf("unexpected direct gate frame permit=%q pop=%x handshake=%x", got.permit, got.pop, got.handshake)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for direct gate proof")
	}
}
