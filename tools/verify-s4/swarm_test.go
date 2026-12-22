package verifys4

import (
	"bytes"
	"context"
	"errors"
	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"io"
	"net"
	"sync"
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
func waitUntil(t *testing.T, ctx context.Context, what string, ready func() bool) {
	t.Helper()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatalf("timeout: %s", what)
		case <-time.After(30 * time.Millisecond):
		}
	}
}
func (x *fileCase) partial(t *testing.T, visitor *access) (*endpoint, *endpoint, func()) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	seed := pausedSeed{x.seed, make(chan struct{})}
	release := sync.OnceFunc(func() { close(seed.resume) })
	a := x.listen(t, x.owner, seed, nil)
	b := x.permit(t, x.account(t, 1)[0])
	src := a.source(b, x.ContentID)
	connect(t, src).Close()
	blocks := x.cache(t)
	h, _ := x.registerHelper(t, "swarm"+randomHex(5))
	s := core.NewS4RevocationSynchronizer(core.S4RevocationConfig{Feed: core.NewS4RevocationFeed(b.S2Client, b.ref), Store: core.NewHelperS4RevocationStore(h)})
	runFeed(t, s)
	relay := x.serve(t, b.participant, blocks, s)
	opt := core.S4DownloadOptions{SharingEnabled: true, Seeding: &core.S4Seeding{Client: b.S2Client, Endpoints: relay.S4SeederEndpoints, Sync: s, Self: b.claims}}
	done := make(chan error, 1)
	go func() { done <- x.download(ctx, blocks, src, opt); close(done) }()
	t.Cleanup(func() { release(); cancel(); <-done })
	waitUntil(t, ctx, "first block registered", func() bool {
		select {
		case err := <-done:
			t.Fatalf("premature B completion: %v", err)
		default:
		}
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
	return a, relay, func() {
		release()
		require(t, "B download", <-done)
		if id == "" || check(false) != id {
			t.Fatal("lease replaced on upgrade")
		}
	}
}
func (f *fixture) swarm(t *testing.T) {
	x := f.file(t)
	c := x.permit(t, f.account(t, 1)[0])
	_, b, finish := x.partial(t, c)
	src := b.source(c, x.ContentID)
	src.Partial = true
	blocks := x.cache(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- x.download(ctx, blocks, src, core.S4DownloadOptions{}); close(done) }()
	t.Cleanup(func() { <-done })
	waitUntil(t, ctx, "C first block via B", func() bool {
		select {
		case err := <-done:
			t.Fatalf("premature C completion: %v", err)
		default:
		}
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
}
func active(t *testing.T, src core.S4Source) *core.S4Peer {
	p := connect(t, src)
	_, err := p.Subscribe()
	require(t, "subscribe", err)
	require(t, "clear deadline", p.SetDeadline(time.Time{}))
	return p
}
func disconnected(t *testing.T, p *core.S4Peer, deadline time.Time) {
	t.Helper()
	require(t, "observe close", p.SetReadDeadline(deadline))
	var buf [1]byte
	_, err := p.Read(buf[:])
	var ne net.Error
	if err == nil || errors.As(err, &ne) && ne.Timeout() || (!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.As(err, &ne)) {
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
			a, b, _ := x.partial(t, c)
			sa, sb := a.source(c, x.ContentID), b.source(c, x.ContentID)
			pa, pb := active(t, sa), active(t, sb)
			if rotation {
				f.matrix.crossSign(t, t.Context(), pair[0].device, pair[1].device)
			} else {
				require(t, "revoke", pair[0].RevokeDevice(t.Context(), c.ID))
			}
			deadline := time.Now().Add(15 * time.Second)
			disconnected(t, pa, deadline)
			disconnected(t, pb, deadline)
			reject(t, sa, "3")
			reject(t, sb, "3")
			batch, err := core.NewS4RevocationFeed(a.S2Client, a.ref).List(t.Context(), 0)
			require(t, "device events", err)
			found := false
			for _, ev := range batch.Events {
				if ev.VisitorDeviceRef == c.ref && ev.ContentID == "" {
					found = true
				}
			}
			if !found {
				t.Fatal("missing global revocation")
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
		})
	}
}
func (f *fixture) failClosed(t *testing.T) {
	x := f.file(t)
	a := x.listen(t, x.owner, x.seed, nil)
	src := a.source(x.permit(t, f.account(t, 1)[0]), x.ContentID)
	p := active(t, src)
	start := time.Now()
	f.offline(true)
	defer f.offline(false)
	disconnected(t, p, start.Add(35*time.Second))
	t.Logf("offline disconnect after %s", time.Since(start))
	reject(t, src, "3")
}
