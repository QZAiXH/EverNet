package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

type s4SnapshotSink struct {
	s4MapStore
	saved chan struct{}
}

func (s s4SnapshotSink) Put(ctx context.Context, state S4FileState) error {
	select {
	case s.saved <- struct{}{}:
	default:
	}
	return nil
}

func sharingFixture(t *testing.T, b *S4Blocks) (S4DownloadOptions, *atomic.Int32) {
	saved := make(chan struct{}, 1)
	syncer := NewS4RevocationSynchronizer(S4RevocationConfig{Store: s4SnapshotSink{saved: saved}})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() { cancel(); syncer.Close() })
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-saved:
				syncer.mu.Lock()
				cursor := maxS4(1, syncer.cursor)
				syncer.mu.Unlock()
				if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: cursor, Head: cursor}); err != nil {
					t.Error(err)
				}
			}
		}
	}()
	var phase atomic.Int32
	var index uint64
	client := s4HTTP(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/s4/seederChallenges":
			var req v1.CreateSeederChallengeRequest
			if err := protojson.Unmarshal(raw, &req); err != nil || req.ContentId != b.id || (req.ClaimedBlockIndex != nil) != (phase.Load() == 0) {
				t.Error("challenge", err)
			}
			index = req.GetClaimedBlockIndex()
			if req.ClaimedBlockIndex == nil {
				index = uint64(b.count - 1)
			}
			testWriteProto(t, w, &v1.CreateSeederChallengeResponse{ContentId: b.id, ChallengeId: "once", Nonce: "nonce", BlockIndex: index})
		case "/v1/s4/seeders":
			var req v1.RegisterSeederRequest
			if err := protojson.Unmarshal(raw, &req); err != nil {
				t.Error(err)
				return
			}
			proof := req.GetProof()
			decode := base64.RawURLEncoding.DecodeString
			leaf, _ := decode(proof.Block)
			p := S4MerkleProof{Leaf: leaf, Index: int(index)}
			for _, hash := range proof.SiblingHashes {
				h, _ := decode(hash)
				p.Siblings = append(p.Siblings, [32]byte(h))
			}
			if proof.Nonce != "nonce" || proof.ChallengeId != "once" || !VerifyS4MerkleProof(b.root, p) {
				t.Error("invalid seeder proof")
			}
			partial := phase.Add(1) == 1
			testWriteProto(t, w, &v1.RegisterSeederResponse{Seeder: &v1.S4Seeder{SeederId: "seed", Partial: partial}, Snapshot: &v1.S4ContentRevocationSnapshot{ContentId: b.id, SnapshotCursor: "0", HeadCursor: "1"}})
		case "/v1/s4/seeders/seed":
			phase.Store(-1)
			testWriteProto(t, w, &v1.UnregisterSeederResponse{})
		default:
			t.Error(r.URL.Path)
		}
	})
	return S4DownloadOptions{SharingEnabled: true, Seeding: &S4Seeding{Client: client, Endpoints: &v1.S4SeederEndpoints{}, Self: v1.S4FilePermitClaims{VisitorDeviceRef: "self"}, Sync: syncer}}, &phase
}

type observedSeed struct {
	*S4Blocks
	before  func(uint32)
	corrupt bool
}

func (s observedSeed) ReadBlock(id string, i uint32) (S4MerkleProof, bool) {
	s.before(i)
	p, ok := s.S4Blocks.ReadBlock(id, i)
	if s.corrupt {
		p.Siblings[0][0] ^= 1
	}
	return p, ok
}

func waitSharing(t *testing.T, b *S4Blocks) {
	t.Helper()
	until := time.Now().Add(4 * time.Second)
	for !b.Has(b.id) {
		if time.Now().After(until) {
			t.Fatal("partial gate did not open")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestS4Swarm(t *testing.T) {
	plain := bytes.Repeat([]byte{4}, 7*s4MerkleBlockSize)
	ct, key, err := EncryptS4Content(plain)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := NewS4Seed(ct)
	b, err := OpenS4Blocks(t.TempDir(), a.size, a.root)
	if err != nil {
		t.Fatal(err)
	}
	next := make(chan struct{}, 8)
	source := startGate(t, observedSeed{S4Blocks: a, before: func(i uint32) {
		if i > 0 {
			<-next
		}
	}}, a.id, false, nil)
	defer close(next)
	opt, phase := sharingFixture(t, b)
	relay := startGate(t, b, b.id, true, opt.Seeding.Sync)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (S4FileDownloader{b, sha256.Sum256(ct)}).Download(ctx, []S4Source{{Dial: source.dial}}, opt)
		done <- err
	}()
	waitSharing(t, b)
	c, err := relay.dial(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	field, err := c.Subscribe()
	if err != nil || !c.Partial || !bytes.Equal(field, []byte{128}) || phase.Load() != 1 {
		t.Fatalf("initial %x %v", field, err)
	}
	if err = c.pull(1, 1, field, func(S4MerkleProof) error { return errors.New("unavailable block delivered") }); err != nil {
		t.Fatal(err)
	}
	var data []byte
	for i := range a.count {
		if i > 0 {
			next <- struct{}{}
			kind, got, err := c.header(field)
			if err != nil || kind != have || got != i {
				t.Fatalf("Have(%d) %d %v", i, got, err)
			}
		}
		if err = c.pull(i, 1, field, func(p S4MerkleProof) error {
			if !VerifyS4MerkleProof(a.root, p) {
				return errS4InvalidProof
			}
			data = append(data, p.Leaf...)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err = <-done; err != nil || phase.Load() != 2 || b.IsPartial(b.id) {
		t.Fatal("upgrade", err)
	}
	out, err := DecryptS4Content(data, key)
	if err != nil || !bytes.Equal(out, plain) {
		t.Fatal("relay", err)
	}
	if err = relay.syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 2, Head: 2, Events: []S4RevocationEvent{{Cursor: 2, VisitorDeviceRef: "visitor"}}}); err != nil {
		t.Fatal(err)
	}
	expectClosed(t, c)
}

func TestS4ResumeAfterRevocationOrCancel(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		data := make([]byte, 9*s4MerkleBlockSize)
		a, _ := NewS4Seed(data)
		dir := t.TempDir()
		b, err := OpenS4Blocks(dir, a.size, a.root)
		if err != nil {
			t.Fatal(err)
		}
		opt, phase := sharingFixture(t, b)
		unblock := make(chan struct{})
		h := startGate(t, observedSeed{S4Blocks: a, before: func(i uint32) {
			if i > 0 {
				<-unblock
			}
		}}, a.id, false, nil)
		defer close(unblock)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, e := (S4FileDownloader{b, sha256.Sum256(data)}).Download(ctx, []S4Source{{Dial: h.dial}}, opt)
			done <- e
		}()
		waitSharing(t, b)
		want := context.Canceled
		if revoke {
			want = errS4PermitRevoked
			if err = opt.Seeding.Sync.ApplyBatch(S4RevocationBatch{ScannedThrough: 2, Head: 2, Events: []S4RevocationEvent{{Cursor: 2, VisitorDeviceRef: "self"}}}); err != nil {
				t.Fatal(err)
			}
		} else {
			cancel()
		}
		if err = <-done; !errors.Is(err, want) || phase.Load() != -1 || b.Has(b.id) {
			t.Fatalf("cleanup %v %d", err, phase.Load())
		}
		b, err = OpenS4Blocks(dir, a.size, a.root)
		if err != nil {
			t.Fatal(err)
		}
		healthy := startGate(t, observedSeed{S4Blocks: a, before: func(i uint32) {
			if i == 0 {
				t.Error("duplicate block")
			}
		}}, a.id, false, nil)
		if _, err = (S4FileDownloader{b, sha256.Sum256(data)}).Download(t.Context(), []S4Source{{Dial: healthy.dial}}, S4DownloadOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestS4ConcurrentCorruptSource(t *testing.T) {
	data := bytes.Repeat([]byte{3}, 130*s4MerkleBlockSize)
	seed, _ := NewS4Seed(data)
	b, err := OpenS4Blocks("", seed.size, seed.root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started := make(chan struct{}, 1)
	var badCalls, goodCalls atomic.Int32
	bad := startGate(t, observedSeed{seed, func(i uint32) {
		if badCalls.Add(1) == 1 {
			started <- struct{}{}
		}
	}, true}, seed.id, false, nil)
	good := startGate(t, observedSeed{seed, func(i uint32) { goodCalls.Add(1) }, false}, seed.id, true, nil)
	opt, _ := sharingFixture(t, b)
	sources := []S4Source{{Dial: bad.dial}, {Dial: func(ctx context.Context, share bool) (*S4Peer, error) {
		select {
		case <-started:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return good.dial(ctx, share)
	}}}
	got, err := (S4FileDownloader{b, sha256.Sum256(data)}).Download(ctx, sources, opt)
	if err != nil || !bytes.Equal(got, data) || goodCalls.Load() != 130 || badCalls.Load() == 0 {
		t.Fatalf("sources %d %d %v", badCalls.Load(), goodCalls.Load(), err)
	}
}

func TestS4B1Competition(t *testing.T) {
	seed, _ := NewS4Seed(make([]byte, 128*s4MerkleBlockSize))
	order := make(chan uint32, 256)
	barrier := make(chan struct{})
	h := startGate(t, observedSeed{seed, func(i uint32) {
		order <- i
		if i == 64 {
			<-barrier
		}
	}, false}, seed.id, false, nil)
	slow, err := h.dial(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	fast, err := h.dial(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer fast.Close()
	done := make(chan error, 2)
	pull := func(p *S4Peer, start, n uint32) {
		done <- p.pull(start, n, nil, func(proof S4MerkleProof) error {
			if !VerifyS4MerkleProof(seed.root, proof) {
				return errS4InvalidProof
			}
			return nil
		})
	}
	go pull(slow, 64, 8)
	<-order
	go pull(fast, 0, 64)
	time.Sleep(50 * time.Millisecond)
	close(barrier)
	for range 2 {
		if err = <-done; err != nil {
			t.Fatal(err)
		}
	}
	for round := range 7 {
		for range 4 {
			if i := <-order; i >= 64 {
				t.Fatalf("shared turn lost in round %d", round)
			}
		}
		if i := <-order; i != uint32(65+round) {
			t.Fatalf("private turn lost: %d", i)
		}
	}
	for i := uint32(72); i < 128; i += 8 {
		pull(slow, i, 8)
		if err = <-done; err != nil {
			t.Fatal(err)
		}
	}
}
