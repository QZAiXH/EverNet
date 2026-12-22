package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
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

func TestDialS4FileGateViaEasyTierRejectsInvalidInput(t *testing.T) {
	const valid = "198.18.77.2:9000"
	for _, tc := range []struct {
		tier      *EasyTier
		addr, ref string
	}{
		{nil, valid, "seed"},
		{&EasyTier{}, valid, ""},
		{&EasyTier{}, "127.0.0.1:9000", "seed"},
		{&EasyTier{}, "198.18.77.2:0", "seed"},
		{&EasyTier{}, "198.18.77.2:65536", "seed"},
		{&EasyTier{}, "localhost:9000", "seed"},
	} {
		p, err := DialS4FileGateViaEasyTier(t.Context(), tc.tier, tc.addr, tc.ref, "permit", func([32]byte) ([]byte, error) { return make([]byte, 64), nil }, make([]byte, 32), false)
		if p != nil || err == nil || errors.Is(err, net.ErrClosed) {
			t.Errorf("expected validation before forwarding %q, got %v", tc.addr, err)
		}
	}
}

func startS4OverlayPair(t *testing.T) (*EasyTier, *EasyTier, *OverlayGateListener, netip.AddrPort) {
	t.Helper()
	core, cli := easyTierTestPair(t)
	nonce := s2Nonce()
	network, secret := "evernet-test-"+s2Base64(nonce[:8]), s2Base64(nonce[8:])
	relay := startTestRelay(t, easyTierTestRelay(t, core), network, secret, "--ipv4", "198.18.77.1/24", "--private-mode", "true")
	listener, err := ListenOverlayGate()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// ServeOverlay closes the underlying listener when its context is canceled.
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("close S4 overlay listener: %v", err)
		}
	})
	start := func(ip string, gates ...*OverlayGateListener) *EasyTier {
		t.Helper()
		tier, err := StartEasyTier(t.Context(), EasyTierConfig{CorePath: core, CLIPath: cli, NetworkName: network, NetworkSecret: secret, VirtualIPv4: ip, Relay: relay, Gates: gates})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := tier.Close(); err != nil {
				t.Errorf("close EasyTier node %s: %v", ip, err)
			}
		})
		return tier
	}
	seeder := start("198.18.77.2/24", listener)
	visitor := start("198.18.77.3/24")
	dst := netip.AddrPortFrom(netip.MustParseAddr("198.18.77.2"), listener.Port())
	waitEasyTierTest(t, 10*time.Second, func() bool {
		return seeder.Status(t.Context()).RelayConnected && visitor.Status(t.Context()).RelayConnected && visitor.checkGateRoute(t.Context(), dst) == nil
	})
	return seeder, visitor, listener, dst
}

func TestDialS4FileGateViaEasyTierAcrossRelay(t *testing.T) {
	seeder, visitor, listener, dst := startS4OverlayPair(t)

	data := bytes.Repeat([]byte("ciphertext"), 5000)
	seed := mustS4Seed(t, data)
	id := seed.ContentID()
	pub, control, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	dev, device, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	syncer := readyS4TestSynchronizer(t, id)
	t.Cleanup(func() { syncer.Close() })
	gate := NewS4FileGate(S4FileGateConfig{PermitPublicKey: pub, PermitIssuer: "issuer", SeederRef: "seed", BlockStore: seed, Synchronizer: syncer})
	done := make(chan error, 1)
	go func() { done <- gate.ServeOverlay(t.Context(), listener, seeder) }()
	t.Cleanup(func() {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("overlay gate failed to stop")
		}
	})
	permit := signS4PermitForDevice(control, id, dev, time.Now().Add(time.Minute), time.Now().Add(time.Hour))
	sign := func(n [32]byte) ([]byte, error) {
		return ed25519.Sign(device, v1.S4FilePoPSigningText("seed", id, "priv:x", n, permit)), nil
	}
	dial := func(ref string) (*S4Peer, error) {
		return DialS4FileGateViaEasyTier(t.Context(), visitor, dst.String(), ref, permit, sign, mustDecodeHex(id), false)
	}
	if p, err := dial("wrong"); err == nil || p != nil || err.Error() != "S4 overlay proof mismatch" {
		t.Fatalf("expected proof mismatch, got %v", err)
	}
	visitor.mu.Lock()
	remaining := len(visitor.forwards)
	visitor.mu.Unlock()
	if remaining != 0 {
		t.Fatal("failed handshake leaked forward")
	}
	peer, err := dial("seed")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	bind := peer.RemoteAddr().String()
	obj, err := BuildS4CanonicalObject(data)
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := OpenS4Blocks(t.TempDir(), uint64(len(data)), obj.PiecesRoot)
	if err != nil {
		t.Fatal(err)
	}
	d := S4FileDownloader{Blocks: blocks, SHA256: sha256.Sum256(data)}
	got, err := d.Download(t.Context(), []S4Source{{Dial: func(context.Context, bool) (*S4Peer, error) { return peer, nil }}}, S4DownloadOptions{})
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal("ENF1 download failed", err)
	}
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	rebound, err := net.Listen("tcp4", bind)
	if err != nil {
		t.Fatal("forward still listening", err)
	}
	rebound.Close()
}

func TestS4OverlayHandshakeReportsForwardReleaseFailure(t *testing.T) {
	client, server := net.Pipe()
	server.Close()
	releaseErr := errors.New("forward removal failed")
	calls := 0
	release := func() error {
		calls++
		return releaseErr
	}
	peer, err := handshakeS4OverlayConn(t.Context(), client, release, []byte("test"), "seed", "permit", nil, nil, false)
	if peer != nil || !errors.Is(err, io.EOF) || !errors.Is(err, releaseErr) || calls != 1 {
		t.Fatalf("expected EOF and release failure, got %v (%d releases)", err, calls)
	}
}

func TestS4OverlayHandshakePreservesLegacyError(t *testing.T) {
	client, server := net.Pipe()
	server.Close()
	_, err := handshakeS4OverlayConn(t.Context(), client, nil, []byte("test"), "seed", "permit", nil, nil, false)
	if err != io.EOF {
		t.Fatalf("want unwrapped EOF, got %v", err)
	}
}
