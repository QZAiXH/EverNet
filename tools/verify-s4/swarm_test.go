package verifys4

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"io"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"
)

type pausedSeed struct {
	*core.S4Blocks
	resume chan struct{}
}

func (b pausedSeed) ReadBlock(id string, i uint32) (core.S4MerkleProof, bool) {
	if i > 0 {
		<-b.resume
	}
	return b.S4Blocks.ReadBlock(id, i)
}
func waitFirstBlock(t *testing.T, ctx context.Context, what string, done <-chan error, ready func() bool) {
	t.Helper()
	for !ready() {
		select {
		case err := <-done:
			t.Fatalf("download ended before %s: %v", what, err)
		case <-ctx.Done():
			t.Fatalf("timeout: %s", what)
		case <-time.After(30 * time.Millisecond):
		}
	}
}
func (x *fileCase) pausedSource(t *testing.T) (*endpoint, func()) {
	seed := pausedSeed{x.seed, make(chan struct{})}
	release := sync.OnceFunc(func() { close(seed.resume) })
	return x.listen(t, x.owner, seed, nil), release
}

func (x *fileCase) partial(t *testing.T, visitor *access, a *endpoint, release func()) (*endpoint, func(), func()) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	b := x.permit(t, x.account(t, 1)[0])
	src := a.source(b, x.ContentID)
	connect(t, src).Close()
	blocks := x.cache(t)
	h := x.registerHelper(t, "swarm"+randomHex(5))
	s := core.NewS4RevocationSynchronizer(core.S4RevocationConfig{Feed: core.NewS4RevocationFeed(b.S2Client, b.ref), Store: core.NewHelperS4RevocationStore(h)})
	stopFeed := runFeed(t, s)
	relay := x.serve(t, b.participant, blocks, s)
	opt := core.S4DownloadOptions{SharingEnabled: true, Seeding: &core.S4Seeding{Client: b.S2Client, Endpoints: relay.S4SeederEndpoints, Sync: s, Self: b.claims}}
	done := x.startDownload(ctx, blocks, src, opt)
	stopDownload := func() { release(); cancel(); <-done }
	t.Cleanup(stopDownload)
	scanBeforeExit := func() {
		// Quiesce both writers while the Helper still owns its WAL.
		stopDownload()
		stopFeed()
		x.scanLiveHelper(t, h, "before swarm Helper exit")
	}
	waitFirstBlock(t, ctx, "first block registered", done, func() bool {
		return blocks.Has(x.ContentID)
	})
	check := func(partial bool) string {
		r, err := visitor.discover(ctx)
		require(t, "discover swarm", err)
		var found *v1.S4Seeder
		for _, d := range r.Seeders {
			if d.SeederDeviceRef == visitor.ref {
				t.Fatal("non-sharing downloader registered")
			}
			if d.SeederDeviceRef == b.ref {
				found = d
			}
		}
		if found == nil || found.Partial != partial || found.Endpoints.DirectAddress != relay.DirectAddress || found.Endpoints.DirectSpkiSha256 != relay.DirectSpkiSha256 {
			t.Fatal("unexpected B advertisement")
		}
		return found.SeederId
	}
	id := check(true)
	p := connect(t, relay.source(visitor, x.ContentID))
	bits, err := p.Subscribe()
	require(t, "partial bitfield", err)
	if !p.Partial || !bytes.Equal(bits, []byte{128}) {
		t.Fatal("expected only block zero")
	}
	p.Close()
	return relay, func() {
		release()
		require(t, "B download", <-done)
		if id == "" || check(false) != id {
			t.Fatal("lease replaced on upgrade")
		}
	}, scanBeforeExit
}
func (f *fixture) swarm(t *testing.T) {
	x := f.file(t)
	c := x.permit(t, f.account(t, 1)[0])
	a, release := x.pausedSource(t)
	b, finish, scanBeforeExit := x.partial(t, c, a, release)
	src := b.source(c, x.ContentID)
	src.Partial = true
	blocks := x.cache(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	done := x.startDownload(ctx, blocks, src, core.S4DownloadOptions{})
	t.Cleanup(func() { <-done })
	waitFirstBlock(t, ctx, "C first block via B", done, func() bool {
		return bytes.Equal(blocks.Bitfield(x.ContentID), []byte{128})
	})
	r, err := c.discover(ctx)
	require(t, "check sharing default", err)
	for _, d := range r.Seeders {
		if d.SeederDeviceRef == c.ref {
			t.Fatal("unexpected partial registration")
		}
	}
	finish()
	require(t, "C download from B", <-done)
	scanBeforeExit()
}
func (x *fileCase) active(t *testing.T, src core.S4Source, partial bool) *core.S4Peer {
	p := connect(t, src)
	bits, err := p.Subscribe()
	require(t, "subscribe", err)
	if p.Partial != partial || len(bits) == 0 || bits[0]&0x80 == 0 {
		t.Fatal("unexpected seeder role or missing first block")
	}
	x.checkBlock(t, p, 0)
	require(t, "clear deadline", p.SetDeadline(time.Time{}))
	return p
}

// Compare the entire ENF1 BlockData frame against the known seed proof.
func (x *fileCase) checkBlock(t *testing.T, p *core.S4Peer, index uint32) {
	t.Helper()
	proof, ok := x.seed.ReadBlock(x.ContentID, index)
	if !ok || !core.VerifyS4MerkleProof(x.PiecesRoot, proof) || uint64(len(proof.Leaf)) >= p.Size {
		t.Fatal("expected a verified block of a larger file")
	}
	const getBlocks, blockData = 0x01, 0x10
	require(t, "set block deadline", p.SetDeadline(time.Now().Add(10*time.Second)))
	request := binary.BigEndian.AppendUint32([]byte{getBlocks}, index)
	_, err := p.Write(binary.BigEndian.AppendUint32(request, 1))
	require(t, "request block", err)
	want := binary.BigEndian.AppendUint32([]byte{blockData}, index)
	want = binary.BigEndian.AppendUint32(want, uint32(len(proof.Leaf)))
	want = append(want, proof.Leaf...)
	want = append(want, byte(len(proof.Siblings)))
	for _, sibling := range proof.Siblings {
		want = append(want, sibling[:]...)
	}
	got := make([]byte, len(want))
	_, err = io.ReadFull(p, got)
	require(t, "read block", err)
	if !bytes.Equal(got, want) {
		t.Fatal("ciphertext block or Merkle proof mismatch")
	}
	t.Logf("ENF1 partial=%t verified block %d", p.Partial, index)
}

func disconnected(t *testing.T, p *core.S4Peer, deadline time.Time) {
	t.Helper()
	require(t, "observe close", p.SetReadDeadline(deadline))
	var buf [1]byte
	n, err := p.Read(buf[:])
	if n != 0 || !remoteDisconnect(err) {
		t.Fatalf("expected peer disconnect: %v", err)
	}
}
func (f *fixture) revoke(t *testing.T) {
	for _, rotation := range []bool{false, true} {
		name := "device"
		if rotation {
			name = "silent_root"
		}
		t.Run(name, func(t *testing.T) {
			x := f.file(t)
			pair := f.account(t, 2)
			c := x.permit(t, pair[1])
			// B pauses inside A's ReadBlock while holding A's upload turn.
			// Verify A's first block before starting that competing download.
			a, release := x.pausedSource(t)
			sa := a.source(c, x.ContentID)
			pa := x.active(t, sa, false)
			b, _, scanBeforeExit := x.partial(t, c, a, release)
			sb := b.source(c, x.ContentID)
			pb := x.active(t, sb, true)
			if rotation {
				f.matrix.crossSign(t, t.Context(), pair[0].device, pair[1].device)
			} else {
				require(t, "revoke", pair[0].RevokeDevice(t.Context(), c.ID))
			}
			deadline := time.Now().Add(15 * time.Second)
			disconnected(t, pa, deadline)
			disconnected(t, pb, deadline)
			reject(t, sa, enfUnavailable)
			reject(t, sb, enfUnavailable)
			batch, err := core.NewS4RevocationFeed(a.S2Client, a.ref).Snapshot(t.Context(), x.ContentID)
			require(t, "device events", err)
			found := false
			for _, ev := range batch.Events {
				if ev.Domain == "file" && ev.VisitorDeviceRef == c.ref && ev.ContentID == x.ContentID {
					found = true
				}
			}
			if !found {
				t.Fatal("missing scoped file revocation")
			}
			_, err = c.discover(t.Context())
			var failure *core.HTTPError
			want := v1.ErrorReasonDeviceRevoked("")
			if rotation {
				want = v1.ErrorReasonAccountKeyFrozen("")
			}
			if !errors.As(err, &failure) || failure.StatusCode != int(want.Code) || failure.Reason != want.Reason {
				t.Fatalf("expected revoked discovery rejection: %v", err)
			}
			scanBeforeExit()
		})
	}
}
func (f *fixture) failClosed(t *testing.T) {
	x := f.file(t)
	a := x.listen(t, x.owner, x.seed, nil)
	src := a.source(x.permit(t, f.account(t, 1)[0]), x.ContentID)
	p := x.active(t, src, false)
	start := time.Now()
	f.offline(true)
	defer f.offline(false)
	disconnected(t, p, start.Add(35*time.Second))
	t.Logf("offline disconnect after %s", time.Since(start))
	reject(t, src, enfUnavailable)
}

func TestRemoteDisconnect(t *testing.T) {
	for _, err := range []error{net.ErrClosed, context.Canceled, context.DeadlineExceeded, &net.OpError{Op: "read", Net: "tcp", Err: net.ErrClosed}, nil} {
		if remoteDisconnect(err) {
			t.Errorf("accepted local or incomplete read: %v", err)
		}
	}
	for _, err := range []error{io.EOF, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}} {
		if !remoteDisconnect(err) {
			t.Errorf("rejected remote disconnect: %v", err)
		}
	}
}

func remoteDisconnect(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)
}
