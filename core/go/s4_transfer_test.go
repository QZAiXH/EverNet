package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type testGate struct {
	scheduler            *S4GateUploadScheduler
	wrongID              bool
	addr, pin, id, token string
	key                  []byte
	visitor, control     ed25519.PrivateKey
	syncer               *S4RevocationSynchronizer
}

func startGate(t *testing.T, store S4BlockStore, id string, overlay bool, s *S4RevocationSynchronizer) *testGate {
	t.Helper()
	pub, control, _ := ed25519.GenerateKey(rand.Reader)
	dev, visitor, _ := ed25519.GenerateKey(rand.Reader)
	if s == nil {
		s = readyS4TestSynchronizer(t, id)
	}
	g := NewS4FileGate(S4FileGateConfig{PermitPublicKey: pub, PermitIssuer: "issuer", SeederRef: "seed", BlockStore: store, Synchronizer: s})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &testGate{scheduler: g.cfg.Scheduler, addr: l.Addr().String(), id: id, token: signS4PermitForDevice(control, id, dev, time.Now().Add(time.Minute), time.Now().Add(time.Hour)), visitor: visitor, control: control, syncer: s}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	if overlay {
		listener := &OverlayGateListener{listener: l.(*net.TCPListener)}
		tier := &EasyTier{}
		tier.config.Gates = []*OverlayGateListener{listener}
		tier.config.NetworkSecret = "test"
		h.key = tier.gateKey()
		go func() { done <- g.ServeOverlay(ctx, listener, tier) }()
	} else {
		cert, err := NewGateCertificate()
		if err != nil {
			t.Fatal(err)
		}
		h.pin, err = GateTLSFingerprint(cert)
		if err != nil {
			t.Fatal(err)
		}
		go func() { done <- g.ServeDirect(ctx, l, cert) }()
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("gate handlers leaked")
		}
		s.Close()
	})
	return h
}

func (h *testGate) dial(ctx context.Context, sharing bool) (*S4Peer, error) {
	sign := func(n [32]byte) ([]byte, error) {
		return ed25519.Sign(h.visitor, v1.S4FilePoPSigningText("seed", h.id, "priv:x", n, h.token)), nil
	}
	raw := mustDecodeHex(h.id)
	if h.wrongID {
		raw[31] ^= 1
	}
	if h.key != nil {
		return DialS4FileGateOverlay(ctx, h.addr, h.key, "seed", h.token, sign, raw, sharing)
	}
	return DialS4FileGateDirect(ctx, h.addr, h.pin, h.token, sign, raw, sharing)
}

func TestS4ENF1RoundTrip(t *testing.T) {
	for _, size := range []int{10, 48*1024 - 512, 80*1024 - 512, 300 * 1024} {
		plain := bytes.Repeat([]byte{7}, size)
		ct, key, err := EncryptS4Content(plain)
		if err != nil || len(key) != 32 {
			t.Fatal(err)
		}
		obj, err := BuildS4CanonicalObject(ct)
		if err != nil {
			t.Fatal(err)
		}
		seed, err := NewS4Seed(ct)
		if err != nil {
			t.Fatal(err)
		}
		for _, overlay := range []bool{false, true} {
			h := startGate(t, seed, obj.ContentID, overlay, nil)
			b, err := OpenS4Blocks(t.TempDir(), uint64(len(ct)), obj.PiecesRoot)
			if err != nil {
				t.Fatal(err)
			}
			d := S4FileDownloader{Blocks: b, SHA256: sha256.Sum256(ct)}
			got, err := d.Download(t.Context(), []S4Source{{Dial: h.dial}}, S4DownloadOptions{})
			if err != nil || b.Has(obj.ContentID) {
				t.Fatal("private download", err)
			}
			out, err := DecryptS4Content(got, key)
			if err != nil || !bytes.Equal(out, plain) {
				t.Fatal("round trip", err)
			}
		}
	}
}

func expectClosed(t *testing.T, p *S4Peer) {
	t.Helper()
	defer p.Close()
	if err := p.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set peer read deadline: %v", err)
	}
	var b [1]byte
	_, err := io.ReadFull(p, b[:])
	var ne net.Error
	if err == nil || errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("connection still open: %v", err)
	}
}

func TestS4LiveRevocation(t *testing.T) {
	seed := mustS4Seed(t, []byte("ciphertext"))
	for _, overlay := range []bool{false, true} {
		for _, event := range []S4RevocationEvent{{Reason: v1.Reason_REASON_DEVICE_REVOKED}, {Reason: v1.Reason_REASON_GRANT_REVOKED, GrantID: "grant"}} {
			h := startGate(t, seed, seed.id, overlay, nil)
			p, err := h.dial(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = p.Subscribe(); err != nil {
				t.Fatal(err)
			}
			event.Cursor = 2
			event.Domain, event.SourceKind, event.SourceID, event.VisitorDeviceRef = "file", "private_file", "s", "visitor"
			event.ContentID = seed.id
			if err = h.syncer.ApplyBatch(S4RevocationBatch{Events: []S4RevocationEvent{event}, Head: 2, ScannedThrough: 2}); err != nil {
				t.Fatal(err)
			}
			expectClosed(t, p)
			if _, err = h.dial(t.Context(), false); err == nil || !strings.Contains(err.Error(), "status 3") {
				t.Fatalf("replay %v", err)
			}
		}
	}
}

func TestS4ENF1RejectsInvalidFrames(t *testing.T) {
	seed := mustS4Seed(t, make([]byte, 80*s4MerkleBlockSize))
	for _, overlay := range []bool{false, true} {
		h := startGate(t, seed, seed.id, overlay, nil)
		reject := func(bad testGate, status string) {
			t.Helper()
			p, err := bad.dial(t.Context(), false)
			if err == nil {
				p.Close()
				t.Fatal("accepted invalid credentials")
			}
			if !strings.Contains(err.Error(), status) {
				t.Fatal(err)
			}
		}
		bad := *h
		bad.wrongID = true
		reject(bad, "status 2")
		bad = *h
		bad.pin = base64.RawURLEncoding.EncodeToString(make([]byte, 32))
		if overlay {
			bad.key = []byte("wrong")
			reject(bad, "proof mismatch")
		} else {
			reject(bad, "pin mismatch")
		}
		bad = *h
		bad.visitor = h.control
		reject(bad, "status 1")
		bad = *h
		bad.token = h.token + "x"
		reject(bad, "status 1")
		bad.token = signS4PermitForDevice(h.control, h.id, h.visitor.Public().(ed25519.PublicKey), time.Now().Add(-time.Second), time.Now().Add(time.Minute))
		reject(bad, "status 1")
		bad.token = signS4Permit(h.control, S4Permit{ContentID: h.id, HardExp: time.Now().Add(time.Hour)})
		if _, err := VerifyS4Permit(h.control.Public().(ed25519.PublicKey), bad.token); err == nil {
			t.Fatal("missing visitor")
		}
		reject(bad, "status 1")
		for _, n := range []uint32{0, 9, 65, 99} {
			p, err := h.dial(t.Context(), n == 65)
			if err != nil {
				t.Fatal(err)
			}
			frame := enf.AppendUint32(indexedFrame(getBlocks, 0), n)
			if n == 99 {
				frame = []byte{99}
			}
			if _, err = p.Write(frame); err != nil {
				t.Fatal(err)
			}
			expectClosed(t, p)
		}
		h.syncer.FailClosed()
		reject(*h, "status 3")
	}
}

func TestS4ENF1Expiry(t *testing.T) {
	seed := mustS4Seed(t, []byte("encrypted"))
	for _, hard := range []bool{false, true} {
		h := startGate(t, seed, seed.id, hard, nil)
		if hard {
			expires := time.Now().Add(2 * time.Second)
			h.token = signS4PermitForDevice(h.control, h.id, h.visitor.Public().(ed25519.PublicKey), expires, expires)
		}
		p, err := h.dial(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = p.Subscribe(); err != nil {
			t.Fatal(err)
		}
		if !hard {
			h.syncer.Enforce(time.Now().Add(30 * time.Second))
		}
		expectClosed(t, p)
		if replay, err := h.dial(t.Context(), false); err == nil {
			replay.Close()
			t.Fatal("replay after expiry")
		}
	}
}

func mustS4Seed(t *testing.T, data []byte) *S4Blocks {
	t.Helper()
	seed, err := NewS4Seed(data)
	if err != nil {
		t.Fatal(err)
	}
	return seed
}

func waitS4Condition(t *testing.T, label string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal(label)
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *testGate) queued(class int) int {
	h.scheduler.mu.Lock()
	defer h.scheduler.mu.Unlock()
	return len(h.scheduler.queues[class])
}

func TestS4QueuedRevocation(t *testing.T) {
	seed := mustS4Seed(t, []byte("ciphertext"))
	h := startGate(t, seed, seed.id, false, nil)
	h.scheduler.mu.Lock()
	h.scheduler.busy = true
	h.scheduler.mu.Unlock()
	defer h.scheduler.release()
	p, err := h.dial(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err = p.Subscribe(); err != nil {
		t.Fatal(err)
	}
	if _, err = p.Write(enf.AppendUint32(indexedFrame(getBlocks, 0), 1)); err != nil {
		t.Fatal(err)
	}
	waitS4Condition(t, "not queued", func() bool { return h.queued(0) == 1 })
	if err = h.syncer.ApplyBatch(S4RevocationBatch{Head: 2, ScannedThrough: 2, Events: []S4RevocationEvent{{Cursor: 2, Domain: "file", SourceKind: "private_file", SourceID: "s", ContentID: seed.id, VisitorDeviceRef: "visitor", Reason: v1.Reason_REASON_DEVICE_REVOKED}}}); err != nil {
		t.Fatal(err)
	}
	expectClosed(t, p)
	waitS4Condition(t, "revoked waiter or subscription still active", func() bool {
		seed.mu.RLock()
		defer seed.mu.RUnlock()
		return len(seed.subs) == 0 && h.queued(0) == 0
	})
}
