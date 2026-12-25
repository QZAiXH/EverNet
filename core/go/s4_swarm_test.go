package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	testPartialLease   = 3 * time.Second
	testRenewedLease   = 2 * time.Minute
	testSwarmTimeout   = 10 * time.Second
	testSharingTimeout = 4 * time.Second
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

func sharingFixture(t *testing.T, b *S4Blocks, catchUp <-chan struct{}) (S4DownloadOptions, *atomic.Int32, <-chan struct{}, func(string) error) {
	saved := make(chan struct{}, 1)
	syncer := NewS4RevocationSynchronizer(S4RevocationConfig{Store: s4SnapshotSink{saved: saved}})
	ctx, cancel := context.WithCancel(t.Context())
	// Model a single ordered feed. A save can wake catch-up while the
	// revocation at cursor 2 is still being committed.
	var feedMu sync.Mutex
	var head uint64 = 1
	revokeDevice := func(ref string) error {
		feedMu.Lock()
		defer feedMu.Unlock()
		const revokedAt = 2
		err := syncer.ApplyBatch(S4RevocationBatch{
			ScannedThrough: revokedAt, Head: revokedAt,
			Events: []S4RevocationEvent{{
				Cursor: revokedAt, Domain: "file", SourceKind: "private_file", SourceID: "s",
				ContentID: b.id, VisitorDeviceRef: ref, Reason: v1.Reason_REASON_DEVICE_REVOKED,
			}},
		})
		if err == nil {
			head = revokedAt
		}
		return err
	}
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-stopped
		syncer.Close()
	})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-ctx.Done():
				return
			case <-saved:
				if catchUp != nil {
					select {
					case <-ctx.Done():
						return
					case <-catchUp:
					}
				}
				feedMu.Lock()
				err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: head, Head: head})
				feedMu.Unlock()
				if err != nil {
					t.Error(err)
				}
			}
		}
	}()
	var phase atomic.Int32
	var index uint64
	var claimed bool
	var lock sync.Mutex
	var sequence int
	var challenge string
	renewed := make(chan struct{}, 1)
	client := s4HTTP(t, func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		switch r.URL.Path {
		case "/v1/s4/seederChallenges":
			var req v1.CreateSeederChallengeRequest
			if err := protojson.Unmarshal(raw, &req); err != nil || req.ContentId != b.id || phase.Load() == 0 && req.ClaimedBlockIndex == nil {
				t.Error("challenge", err)
			}
			claimed = req.ClaimedBlockIndex != nil
			index = req.GetClaimedBlockIndex()
			if req.ClaimedBlockIndex == nil {
				index = uint64(b.count - 1)
			}
			sequence++
			challenge = strconv.Itoa(sequence)
			testWriteProto(t, w, &v1.CreateSeederChallengeResponse{ContentId: b.id, ChallengeId: challenge, Nonce: "nonce", BlockIndex: index})
		case "/v1/s4/seeders", "/v1/s4/seeders/seed:renew":
			renew := r.URL.Path == "/v1/s4/seeders/seed:renew"
			var proof *v1.S4SeederProof
			if renew {
				var req v1.RenewSeederRequest
				if err := protojson.Unmarshal(raw, &req); err != nil || req.SeederId != "seed" || phase.Load() != 1 {
					t.Error("renew", err)
					return
				}
				proof = req.Proof
			} else {
				var req v1.RegisterSeederRequest
				if err := protojson.Unmarshal(raw, &req); err != nil {
					t.Error(err)
					return
				}
				proof = req.Proof
			}
			if proof == nil || challenge == "" {
				t.Error("missing proof or fresh challenge")
				return
			}
			decode := base64.RawURLEncoding.DecodeString
			leaf, err := decode(proof.Block)
			if err != nil || len(leaf) == 0 || len(leaf) > s4MerkleBlockSize {
				t.Error("block", err, len(leaf))
				return
			}
			p := S4MerkleProof{Leaf: leaf, Index: int(index)}
			for _, hash := range proof.SiblingHashes {
				h, err := decode(hash)
				if err != nil || len(h) != 32 {
					t.Error("sibling", err, len(h))
					return
				}
				p.Siblings = append(p.Siblings, [32]byte(h))
			}
			if proof.Nonce != "nonce" || proof.ChallengeId != challenge || !VerifyS4MerkleProof(b.root, p) {
				t.Error("invalid seeder proof")
			}
			challenge = ""
			if renew {
				if !claimed {
					t.Error("renewal did not claim a verified block")
				}
				testWriteProto(t, w, &v1.RenewSeederResponse{LeaseExp: time.Now().Add(testRenewedLease).Unix()})
				renewed <- struct{}{}
				return
			}
			partial := phase.Add(1) == 1
			if partial != claimed {
				t.Error("unexpected challenge type")
			}
			testWriteProto(t, w, &v1.RegisterSeederResponse{Seeder: &v1.S4Seeder{SeederId: "seed", Partial: partial, LeaseExp: time.Now().Add(testPartialLease).Unix()}, Snapshot: &v1.S4ContentRevocationSnapshot{ContentId: b.id, SnapshotCursor: "0", HeadCursor: "1"}})
		case "/v1/s4/seeders/seed":
			phase.Store(-1)
			testWriteProto(t, w, &v1.UnregisterSeederResponse{})
		default:
			t.Error(r.URL.Path)
		}
	})
	return S4DownloadOptions{SharingEnabled: true, Seeding: &S4Seeding{Client: client, Endpoints: &v1.S4SeederEndpoints{OverlayAddress: "10.0.0.2:443"}, Self: v1.S4FilePermitClaims{VisitorDeviceRef: "self"}, Sync: syncer}}, &phase, renewed, revokeDevice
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
	until := time.Now().Add(testSharingTimeout)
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
	a := mustS4Seed(t, ct)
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
	catchUp := make(chan struct{})
	opt, phase, renewed, revokeDevice := sharingFixture(t, b, catchUp)
	relay := startGate(t, b, b.id, true, opt.Seeding.Sync)
	ctx, cancel := context.WithTimeout(t.Context(), testSwarmTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (S4FileDownloader{b, sha256.Sum256(ct)}).Download(ctx, []S4Source{{Dial: source.dial}}, opt)
		done <- err
	}()
	select {
	case <-renewed:
	case <-time.After(testPartialLease):
		t.Fatal("partial lease not renewed")
	}
	if b.Has(b.id) {
		t.Fatal("shared before catch-up")
	}
	close(catchUp)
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
	if err = revokeDevice("visitor"); err != nil {
		t.Fatal(err)
	}
	expectClosed(t, c)
}

func TestS4ResumeAfterRevocationOrCancel(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		data := make([]byte, 9*s4MerkleBlockSize)
		a := mustS4Seed(t, data)
		dir := t.TempDir()
		b, err := OpenS4Blocks(dir, a.size, a.root)
		if err != nil {
			t.Fatal(err)
		}
		opt, phase, _, revokeDevice := sharingFixture(t, b, nil)
		unblock := make(chan struct{})
		h := startGate(t, observedSeed{S4Blocks: a, before: func(i uint32) {
			if i > 0 {
				<-unblock
			}
		}}, a.id, false, nil)
		defer close(unblock)
		ctx, cancel := context.WithTimeout(t.Context(), testSwarmTimeout)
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
			if err = revokeDevice("self"); err != nil {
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
	seed := mustS4Seed(t, data)
	b, err := OpenS4Blocks("", seed.size, seed.root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testSwarmTimeout)
	defer cancel()
	started := make(chan struct{}, 1)
	var badCalls, goodCalls atomic.Int32
	bad := startGate(t, observedSeed{seed, func(i uint32) {
		if badCalls.Add(1) == 1 {
			started <- struct{}{}
		}
	}, true}, seed.id, false, nil)
	good := startGate(t, observedSeed{seed, func(i uint32) { goodCalls.Add(1) }, false}, seed.id, true, nil)
	opt, _, _, _ := sharingFixture(t, b, nil)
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
	plain := bytes.Repeat([]byte("B1"), 255*s4MerkleBlockSize/2)
	data, key, err := EncryptS4Content(plain)
	if err != nil {
		t.Fatal(err)
	}
	seed := mustS4Seed(t, data)
	ctx, cancel := context.WithTimeout(t.Context(), testSwarmTimeout)
	defer cancel()

	// Hold each granted read until the other peer is queued, including
	// across request boundaries. Measure grants, independent of TCP timing.
	compete, finish := context.WithCancel(ctx)
	defer finish()
	granted := make(chan struct{})
	resume := make(chan struct{})
	h := startGate(t, observedSeed{seed, func(uint32) {
		select {
		case granted <- struct{}{}:
			select {
			case <-resume:
			case <-compete.Done():
			}
		case <-compete.Done():
		}
	}, false}, seed.id, false, nil)
	done := make(chan error, 2)
	start := func(sharing bool, batch uint32) {
		p, err := h.dial(ctx, sharing)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { p.Close() })
		received, err := OpenS4Blocks("", seed.size, seed.root)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for i := uint32(0); i < seed.count; i += batch {
				if err := p.pull(i, min(batch, seed.count-i), nil, received.Put); err != nil {
					done <- err
					return
				}
			}
			got, err := (S4FileDownloader{received, sha256.Sum256(data)}).Download(ctx, nil, S4DownloadOptions{})
			if err == nil {
				got, err = DecryptS4Content(got, key)
				if err == nil && !bytes.Equal(got, plain) {
					err = errors.New("plaintext mismatch")
				}
			}
			done <- err
		}()
	}
	start(false, 8)
	var fast, slow uint32
	for fast < seed.count {
		select {
		case <-granted:
			if fast+slow == 0 {
				start(true, 64)
			}
		case err := <-done:
			t.Fatalf("early completion at %d:%d: %v", fast, slow, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		waitS4Condition(t, "missing competing request", func() bool { return h.queued(0)+h.queued(1) == 1 })
		// The queued peer is the one that did not get this turn.
		if h.queued(0) == 1 {
			fast++
		} else {
			slow++
		}
		if fast > 4*slow+4 || 4*slow > fast+4 {
			t.Fatalf("lost 4:1 allocation at %d:%d", fast, slow)
		}
		select {
		case resume <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// The private peer must also finish once the shared peer is done.
	finish()
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestS4HaveBurst(t *testing.T) {
	seed := mustS4Seed(t, make([]byte, 160*s4MerkleBlockSize))
	b, err := OpenS4Blocks("", seed.size, seed.root)
	if err != nil {
		t.Fatal(err)
	}
	events, stop := b.SubscribeHave(b.id)
	defer stop()
	for i := range seed.count {
		p, ok := seed.ReadBlock(seed.id, i)
		if !ok {
			t.Fatal(i)
		}
		if err := b.Put(p); err != nil {
			t.Fatal(err)
		}
	}
	for i := range seed.count {
		select {
		case got, ok := <-events:
			if !ok || i != got {
				t.Fatalf("missing Have(%d)", i)
			}
		case <-time.After(time.Second):
			t.Fatal("stalled", i)
		}
	}
}

func TestS4B1Idle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		seed := mustS4Seed(t, make([]byte, 24*s4MerkleBlockSize))
		gate := NewS4FileGate(S4FileGateConfig{BlockStore: seed})
		server, client := net.Pipe()
		defer client.Close()
		go gate.serveBlocks(t.Context(), server, seed.id, false)
		peer := S4Peer{Conn: client, Size: seed.size}
		start := time.Now()
		for i := uint32(0); i < seed.count; i += 8 {
			if err := peer.pull(i, 8, nil, func(p S4MerkleProof) error {
				if !VerifyS4MerkleProof(seed.root, p) {
					return errS4InvalidProof
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if delay := time.Since(start); delay != 0 {
			t.Fatalf("idle peer throttled for %s", delay)
		}
	})
}

func TestS4StopWhileVerifying(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		b := mustS4Seed(t, []byte("verified"))
		opt, phase, _, revokeDevice := sharingFixture(t, b, nil)
		ctx, cancel := context.WithTimeout(t.Context(), testSwarmTimeout)
		defer cancel()
		entered, release := make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := (S4FileDownloader{Blocks: b}).download(ctx, nil, opt, func(context.Context) ([]byte, error) {
				close(entered)
				<-release
				return nil, nil
			})
			done <- err
		}()
		select {
		case <-entered:
		case <-ctx.Done():
			close(release)
			t.Fatal(ctx.Err())
		}
		want := context.Canceled
		if revoke {
			want = errS4PermitRevoked
			if err := revokeDevice("self"); err != nil {
				close(release)
				t.Fatal(err)
			}
		} else {
			cancel()
		}
		func() {
			defer close(release)
			waitS4Condition(t, "still registered during blocked verification", func() bool { return phase.Load() == -1 && !b.Has(b.id) })
		}()
		if err := <-done; !errors.Is(err, want) {
			t.Fatal(err)
		}
	}
}

// Cancel deterministically after all leaf reads, during Merkle reduction.
type cancelDuringReduction struct {
	context.Context
	cancel    context.CancelCauseFunc
	remaining uint32
}

func (c *cancelDuringReduction) Err() error {
	if c.remaining == 0 {
		c.cancel(errS4PermitRevoked)
	} else {
		c.remaining--
	}
	return c.Context.Err()
}

func TestS4CancelDuringMerkleReduction(t *testing.T) {
	data := make([]byte, 17*s4MerkleBlockSize)
	b := mustS4Seed(t, data)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	got, err := (S4FileDownloader{b, sha256.Sum256(data)}).verify(&cancelDuringReduction{ctx, cancel, b.count + 2})
	if got != nil || !errors.Is(err, errS4PermitRevoked) {
		t.Fatalf("returned %d bytes, error %v", len(got), err)
	}
}

func TestS4EmptyDownloadRejected(t *testing.T) {
	_, err := (S4FileDownloader{Blocks: &S4Blocks{}}).Download(t.Context(), nil, S4DownloadOptions{})
	if !errors.Is(err, errS4Content) {
		t.Fatal(err)
	}
}

func TestS4SlowSeed(t *testing.T) {
	for _, scenario := range []string{"single", "revoke", "competing", "mixed"} {
		synctest.Test(t, func(t *testing.T) {
			seed := mustS4Seed(t, make([]byte, s4MerkleBlockSize))
			syncer := s4ReadySynchronizer(t, seed.id)
			defer syncer.Close()
			lease := &seedLease{ctx: t.Context(), blocks: seed, upload: new(transferRate)}
			lease.upload.set(512)
			lease.seeding.Sync = syncer
			lease.seeding.Self.VisitorDeviceRef = "self"
			pool := new(S4SeedPool)
			pool.active.Store(seed.id, lease)
			gate := NewS4FileGate(S4FileGateConfig{BlockStore: pool})
			pull := func(sharing bool) error {
				server, client := net.Pipe()
				defer client.Close()
				go gate.serveBlocks(t.Context(), server, seed.id, sharing)
				peer := S4Peer{Conn: client, Size: seed.size}
				return peer.pull(0, 1, nil, func(p S4MerkleProof) error {
					if !VerifyS4MerkleProof(seed.root, p) {
						return errS4InvalidProof
					}
					return nil
				})
			}
			if scenario == "revoke" {
				time.AfterFunc(5*time.Second, func() {
					if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 2, Head: 2, Events: []S4RevocationEvent{{Cursor: 2, Domain: "file", SourceKind: "private_file", SourceID: "s", ContentID: seed.id, VisitorDeviceRef: "self", Reason: v1.Reason_REASON_DEVICE_REVOKED}}}); err != nil {
						t.Error(err)
					}
				})
			}
			start := time.Now()
			if scenario == "competing" || scenario == "mixed" {
				peers := 2
				if scenario == "mixed" {
					// With 4:1 scheduling the seventh non-contributor
					// may wait 35 turns for its first byte.
					peers = 8
				}
				results := make(chan error, peers)
				for i := range peers {
					go func() { results <- pull(i == 0 && scenario == "mixed") }()
					synctest.Wait()
				}
				heartbeat := time.NewTicker(40 * time.Second)
				defer heartbeat.Stop()
				for completed := 0; completed < peers; {
					select {
					case err := <-results:
						if err != nil {
							t.Error(err)
						}
						completed++
					case <-heartbeat.C:
						if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 2, Head: 2}); err != nil {
							t.Fatal(err)
						}
					}
				}
				if elapsed := time.Since(start); elapsed != time.Duration(peers)*32*time.Second {
					t.Fatal(elapsed)
				}
				return
			}
			err := pull(false)
			elapsed := time.Since(start)
			if scenario == "revoke" {
				if err == nil || elapsed < 5*time.Second || elapsed > 6*time.Second {
					t.Fatalf("revoked after %v: %v", elapsed, err)
				}
			} else if err != nil || elapsed != 32*time.Second {
				t.Fatalf("slow block after %v: %v", elapsed, err)
			}
		})
	}
}

func TestExpiredSeederNeedsNewCut(t *testing.T) {
	t.Run("cursor reset", func(t *testing.T) { testExpiredLease(t, false, true) })
	t.Run("local deadline", func(t *testing.T) { testExpiredLease(t, false, false) })
	t.Run("server expiry", func(t *testing.T) { testExpiredLease(t, true, false) })
}

func testExpiredLease(t *testing.T, serverExpired, reset bool) {
	b := mustS4Seed(t, []byte("seed"))
	syncer := NewS4RevocationSynchronizer(S4RevocationConfig{})
	defer syncer.Close()
	if err := syncer.RegisterContentSnapshot(t.Context(), S4RevocationSnapshot{ContentID: b.id}); err != nil {
		t.Fatal(err)
	}
	if err := syncer.ApplyBatch(S4RevocationBatch{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	s := &S4Seeding{Sync: syncer, SeederID: "old", Endpoints: &v1.S4SeederEndpoints{OverlayAddress: "10.0.0.2:443"}, Self: v1.S4FilePermitClaims{VisitorDeviceRef: "self"}}
	expiry := time.Now().Add(-time.Second)
	if serverExpired {
		expiry = time.Now().Add(300 * time.Millisecond)
	}
	if reset {
		expiry = time.Now().Add(time.Hour)
		if err := syncer.RegisterContentSnapshot(ctx, S4RevocationSnapshot{ContentID: b.id, SnapshotCursor: 42, HeadCursor: 42}); err != nil {
			t.Fatal(err)
		}
		if err := syncer.ApplyBatch(S4RevocationBatch{Head: 42, ScannedThrough: 42}); err != nil {
			t.Fatal(err)
		}
		if err := syncer.commit(ctx, S4RevocationBatch{Head: 5, ScannedThrough: 5}, time.Now().Add(time.Minute), true); err != nil {
			t.Fatal(err)
		}
	}
	var rejected atomic.Bool
	s.Client = s4HTTP(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/s4/seeders/old:renew" {
			rejected.Store(true)
			http.Error(w, `{"reason":"REASON_NOT_FOUND"}`, 404)
			return
		}
		if ready, _, _ := syncer.seedingState(b.id, s.Self); ready && (!serverExpired || rejected.Load()) {
			t.Error("expired lease still serving")
		}
		switch r.URL.Path {
		case "/v1/s4/seederChallenges":
			testWriteProto(t, w, &v1.CreateSeederChallengeResponse{ContentId: b.id, ChallengeId: "fresh", Nonce: "nonce"})
		case "/v1/s4/seeders":
			testWriteProto(t, w, &v1.RegisterSeederResponse{Seeder: &v1.S4Seeder{SeederId: "new", LeaseExp: time.Now().Unix() + 100}, Snapshot: &v1.S4ContentRevocationSnapshot{ContentId: b.id, SnapshotCursor: "5", HeadCursor: "6", ActiveRevokedPermitIds: []string{"missed"}}})
		default:
			t.Error(r.URL.Path)
		}
	})
	done := make(chan error, 1)
	go func() { done <- s.renew(ctx, b, nil, expiry) }()
	for {
		_, _, changed := syncer.seedingState(b.id, s.Self)
		if syncer.fileAccessRevoked(S4SourceRef{}, b.id, privateAccess{PermitID: "missed"}) {
			if current, _, _ := syncer.seedingState(b.id, s.Self); current {
				t.Fatal("reopened before catch-up")
			}
			break
		}
		select {
		case err := <-done:
			t.Fatal("renew failed before re-registration", err)
		case <-changed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 6, Head: 6}); err != nil {
		t.Fatal(err)
	}
	if ready, _, _ := syncer.seedingState(b.id, s.Self); !ready {
		t.Fatal("still closed after fresh cut")
	}
	cancel()
	<-done
	if rejected.Load() != serverExpired {
		t.Fatal("unexpected renewal attempt")
	}
	if s.SeederID != "new" {
		t.Fatal("lost new registration")
	}
}
