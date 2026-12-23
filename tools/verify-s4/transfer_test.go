package verifys4

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fixture struct {
	offline      func(bool)
	matrix       *matrixServer
	root, origin string
	key          ed25519.PrivateKey
	samples      [][]byte
}
type fileCase struct {
	*fixture
	core.S4CanonicalObject
	plain, keyBytes []byte
	seed            *core.S4Blocks
	owner           *participant
}

func (f *fixture) file(t *testing.T) *fileCase {
	a := f.account(t, 1)[0]
	marker := []byte(randomHex(24))
	f.samples = append(f.samples, marker)
	plain := bytes.Repeat(marker, 800)
	data, k, err := core.EncryptS4Content(plain)
	require(t, "encrypt", err)
	f.samples = append(f.samples, k, []byte(encode(k)))
	obj, err := core.BuildS4CanonicalObject(data)
	require(t, "canonical", err)
	seed, err := core.NewS4Seed(data)
	require(t, "seed", err)
	size := uint64(len(data))
	if (size+16383)/16384 != 3 {
		t.Fatal("expected three ciphertext blocks")
	}
	_, err = a.RegisterFileContent(t.Context(), &v1.S4FileContent{ContentId: obj.ContentID, CiphertextSize: size, PieceLength: v1.S4PieceLength(size), PiecesRoot: encode(obj.PiecesRoot[:]), CiphertextSha256: digest(data)})
	require(t, "register content", err)
	return &fileCase{f, obj, plain, k, seed, a}
}
func (f *fileCase) cache(t *testing.T) *core.S4Blocks {
	b, err := core.OpenS4Blocks(filepath.Join(f.root, "cache", randomHex(8)), uint64(len(f.Ciphertext)), f.PiecesRoot)
	require(t, "cache", err)
	return b
}

type access struct {
	*participant
	claims v1.S4FilePermitClaims
	token  string
}

func (f *fileCase) permit(t *testing.T, d *participant) *access {
	c := v1.S4FilePermitClaims{VisitorDeviceRef: d.ref, GrantID: randomHex(16), PermitID: randomHex(16), MXID: d.MXID, DeviceID: d.ID, DevicePub: encode(d.business.Public().(ed25519.PublicKey)), ResourceRef: "priv:s4", ContentID: f.ContentID, SourceID: randomHex(16), Issuer: f.origin, Aud: "file:priv:s4", Exp: time.Now().Add(5 * time.Minute).Unix(), HardExp: time.Now().Add(time.Hour).Unix(), StateVersion: "0"}
	return &access{d, c, signScenarioPermit(t, f.key, c)}
}
func (a *access) sign(ref string) core.S4FilePopSigner {
	return func(n [32]byte) ([]byte, error) {
		return ed25519.Sign(a.business, v1.S4FilePoPSigningText(ref, a.claims.ContentID, a.claims.ResourceRef, n, a.token)), nil
	}
}
func (a *access) discover(ctx context.Context) (*v1.DiscoverFileSeedersResponse, error) {
	return a.DiscoverFileSeeders(ctx, &v1.DiscoverFileSeedersRequest{ContentId: a.claims.ContentID, FilePermit: a.token})
}

type endpoint struct {
	*participant
	*v1.S4SeederEndpoints
	gate   *core.S4FileGate
	syncer *core.S4RevocationSynchronizer
	addr   string
}

func (f *fileCase) serve(t *testing.T, d *participant, b core.S4BlockStore, s *core.S4RevocationSynchronizer) *endpoint {
	g := core.NewS4FileGate(core.S4FileGateConfig{PermitPublicKey: f.key.Public().(ed25519.PublicKey), PermitIssuer: f.origin, PermitAudience: "file:priv:s4", SeederRef: d.ref, Synchronizer: s, ContentIDs: map[string]struct{}{f.ContentID: {}}, BlockStore: b})
	addr, pin := serveDirect(t, g)
	return &endpoint{d, &v1.S4SeederEndpoints{DirectAddress: "https://" + addr, DirectSpkiSha256: pin}, g, s, addr}
}
func serveDirect(t *testing.T, g *core.S4FileGate) (addr, pin string) {
	t.Helper()
	l := mustListen(t)
	cert, err := core.NewGateCertificate()
	require(t, "certificate", err)
	pin, err = core.GateTLSFingerprint(cert)
	require(t, "pin", err)
	done := make(chan error, 1)
	go func() { done <- g.ServeDirect(t.Context(), l, cert) }()
	t.Cleanup(func() { require(t, "stop gate", <-done) })
	return l.Addr().String(), pin
}

func runFeed(t *testing.T, s *core.S4RevocationSynchronizer) func() {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		require(t, "stop sync", s.Close())
	})
	t.Cleanup(stop)
	return stop
}
func (f *fileCase) listen(t *testing.T, d *participant, b core.S4BlockStore, index *uint64) *endpoint {
	feed := core.NewS4RevocationFeed(d.S2Client, d.ref)
	s := core.NewS4RevocationSynchronizer(core.S4RevocationConfig{Feed: feed})
	e := f.serve(t, d, b, s)
	p := f.proof(t, d, index)
	reg, err := d.RegisterSeeder(t.Context(), &v1.RegisterSeederRequest{ContentId: f.ContentID, Proof: p, Endpoints: e.S4SeederEndpoints})
	require(t, "register seeder", err)
	t.Logf("RegisterSeeder matched=%t snapshot_cursor=%q head_cursor=%q", reg.GetSnapshot().GetContentId() == f.ContentID, reg.GetSnapshot().GetSnapshotCursor(), reg.GetSnapshot().GetHeadCursor())
	snap, err := feed.Snapshot(t.Context(), f.ContentID)
	require(t, "snapshot", err)
	require(t, "install snapshot", s.RegisterContentSnapshot(t.Context(), snap))
	runFeed(t, s)
	return e
}
func (f *fileCase) proof(t *testing.T, d *participant, index *uint64) *v1.S4SeederProof {
	ch, err := d.CreateSeederChallenge(t.Context(), f.ContentID, index)
	require(t, "challenge", err)
	p, ok := f.seed.ReadBlock(f.ContentID, uint32(ch.BlockIndex))
	if !ok {
		t.Fatal("challenge out of bounds")
	}
	pr := &v1.S4SeederProof{ChallengeId: ch.ChallengeId, Nonce: ch.Nonce, Block: encode(p.Leaf)}
	for _, h := range p.Siblings {
		pr.SiblingHashes = append(pr.SiblingHashes, encode(h[:]))
	}
	return pr
}
func decodeContentID(id string) ([]byte, error) {
	raw, err := hex.DecodeString(id)
	if err != nil || len(raw) != sha256.Size {
		return nil, errors.New("expected a 32-byte hexadecimal content ID")
	}
	return raw, nil
}
func (e *endpoint) source(a *access, id string) core.S4Source {
	raw, err := decodeContentID(id)
	return core.S4Source{Dial: func(ctx context.Context, sharing bool) (*core.S4Peer, error) {
		if err != nil {
			return nil, err
		}
		return core.DialS4FileGateDirect(ctx, e.addr, e.DirectSpkiSha256, a.token, a.sign(e.ref), raw, sharing)
	}}
}
func connect(t *testing.T, src core.S4Source) *core.S4Peer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	for {
		p, err := src.Dial(ctx, false)
		if err == nil {
			t.Cleanup(func() { p.Close() })
			return p
		}
		if ctx.Err() != nil || err.Error() != "ENF1 status "+enfUnavailable {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

const (
	enfContentMismatch = "2"
	enfUnavailable     = "3"
)

func reject(t *testing.T, src core.S4Source, status string) {
	t.Helper()
	p, err := src.Dial(t.Context(), false)
	if p != nil {
		p.Close()
	}
	if err == nil || err.Error() != "ENF1 status "+status {
		t.Fatalf("expected ENF1 status %s, got %v", status, err)
	}
}
func (f *fileCase) startDownload(ctx context.Context, blocks *core.S4Blocks, src core.S4Source, opt core.S4DownloadOptions) <-chan error {
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- f.download(ctx, blocks, src, opt)
	}()
	return done
}

func (f *fileCase) download(ctx context.Context, b *core.S4Blocks, src core.S4Source, opt core.S4DownloadOptions) error {
	data, err := (core.S4FileDownloader{Blocks: b, SHA256: sha256.Sum256(f.Ciphertext)}).Download(ctx, []core.S4Source{src}, opt)
	if err != nil {
		return err
	}
	for i := range 3 {
		p, ok := b.ReadBlock(f.ContentID, uint32(i))
		if !ok || !core.VerifyS4MerkleProof(f.PiecesRoot, p) {
			return errors.New("invalid cached proof")
		}
	}
	plain, err := core.DecryptS4Content(data, f.keyBytes)
	if err != nil {
		return err
	}
	if !bytes.Equal(plain, f.plain) {
		return errors.New("plaintext mismatch")
	}
	return nil
}

// Exercise the two public boundaries used by chat fallback independently.
// The existing transfer fixture retains its listener address across discovery.
func (f *fixture) chatSeederEndpoints(t *testing.T) {
	t.Run("desktop_registration", func(t *testing.T) {
		x := f.file(t)
		e := x.serve(t, x.owner, x.seed, core.NewS4RevocationSynchronizer(core.S4RevocationConfig{
			Feed: core.NewS4RevocationFeed(x.owner.S2Client, x.owner.ref),
		}))
		t.Cleanup(func() { require(t, "close synchronizer", e.syncer.Close()) })
		// bootstrap.fileGate publishes the bound listener's host:port.
		_, err := x.owner.RegisterSeeder(t.Context(), &v1.RegisterSeederRequest{
			ContentId: x.ContentID, Proof: x.proof(t, x.owner, nil),
			Endpoints: &v1.S4SeederEndpoints{DirectAddress: e.addr, DirectSpkiSha256: e.DirectSpkiSha256},
		})
		require(t, "register desktop endpoint", err)
	})
	t.Run("discovered_address", func(t *testing.T) {
		x := f.file(t)
		e := x.listen(t, x.owner, x.seed, nil)
		a := x.permit(t, f.account(t, 1)[0])
		result, err := a.discover(t.Context())
		require(t, "discover", err)
		if len(result.Seeders) != 1 || result.Seeders[0].SeederDeviceRef != e.ref {
			t.Fatal("expected the registered file gate")
		}
		ep := result.Seeders[0].GetEndpoints()
		raw, err := decodeContentID(x.ContentID)
		require(t, "decode content", err)
		// Control for gate readiness, TLS pin and permit before testing discovery.
		connect(t, e.source(a, x.ContentID)).Close()
		peer, err := core.DialS4FileGateDirect(t.Context(), ep.GetDirectAddress(), ep.GetDirectSpkiSha256(), a.token, a.sign(e.ref), raw, false)
		require(t, "dial discovered endpoint", err)
		peer.Close()
	})
}

func (f *fixture) invalid(t *testing.T) {
	x := f.file(t)
	e := x.listen(t, x.owner, x.seed, nil)
	a := x.permit(t, f.account(t, 1)[0])
	connect(t, e.source(a, x.ContentID)).Close()
	other := f.file(t)
	reject(t, e.source(a, other.ContentID), enfContentMismatch)
	for _, index := range []*uint64{nil, new(uint64)} {
		for _, missing := range []bool{true, false} {
			p := x.proof(t, a.participant, index)
			if missing {
				p.Block = ""
			} else {
				p.SiblingHashes[0] = digest([]byte("wrong"))
			}
			_, err := a.RegisterSeeder(t.Context(), &v1.RegisterSeederRequest{ContentId: x.ContentID, Endpoints: e.S4SeederEndpoints, Proof: p})
			var failure *core.HTTPError
			if !errors.As(err, &failure) || failure.Reason != v1.Reason_REASON_FILE_CONTENT_INVALID.String() {
				t.Fatalf("invalid proof accepted or unexpected failure: %v", err)
			}
		}
	}
	r, err := a.discover(t.Context())
	require(t, "discover", err)
	if len(r.Seeders) != 1 || r.Seeders[0].SeederDeviceRef != e.ref {
		t.Fatal("unexpected seeders after rejected proofs")
	}
}

func TestTransferContentID(t *testing.T) {
	id := hex.EncodeToString(make([]byte, sha256.Size))
	for _, bad := range []string{id[:62], id + "00", id + "zz"} {
		if _, err := decodeContentID(bad); err == nil {
			t.Error("accepted malformed content ID")
		}
	}
	if raw, err := decodeContentID(id); err != nil || len(raw) != sha256.Size {
		t.Error("rejected valid content ID")
	}
}
