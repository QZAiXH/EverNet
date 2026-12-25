package verifys5

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func (f *fixture) markedWave(size int) []byte {
	data := chatWave(size)
	copy(data[64:], randomHex(24))
	f.samples = append(f.samples, data[64:112])
	return data
}

func privateSpace(t *testing.T, owner, a *chatDevice) string {
	ctx := t.Context()
	created, err := owner.client.CreateSpace(ctx, &v1.CreateSpaceRequest{Name: "Private"})
	require(t, "create space", err)
	space := created.Space.SpaceId
	invite := chatValue(t, "invite", owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, nil))
	_, err = a.client.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: invite.Code})
	require(t, "join", err)
	return space
}

func publishPrivate(t *testing.T, d *chatDevice, target core.S4PrivateFileTarget, data []byte) core.S4PrivateFileCard {
	name := randomHex(16) + ".wav"
	d.fixture.samples = append(d.fixture.samples, []byte(name))
	path := filepath.Join(t.TempDir(), name)
	require(t, "write input", os.WriteFile(path, data, 0600))
	card, err := d.files.PublishPrivateFileFromPath(t.Context(), path, target)
	require(t, "remove input", os.Remove(path))
	require(t, "publish", err)
	return card
}

type fileCase struct {
	core.S4CanonicalObject
	seed *core.S4Blocks
}

type transfer struct {
	guest   *chatDevice
	grant   core.S4FileGrant
	data    []byte
	id      string
	src     core.S4Source
	peer    *core.S4Peer
	preview *core.S4Preview
	file    *fileCase
}

func share(t *testing.T, owner, guest *chatDevice, space string) *transfer {
	target := core.S4PrivateFileTarget{Kind: "space_file", SpaceID: space}
	if space == "" {
		target = core.S4PrivateFileTarget{Kind: "direct_file", VisitorDeviceRef: guest.ref}
	}
	data := owner.fixture.markedWave(256 << 10)
	card := publishPrivate(t, owner, target, data)
	return approve(t, owner, guest, card, data)
}

func approve(t *testing.T, owner, guest *chatDevice, card core.S4PrivateFileCard, data []byte) *transfer {
	ctx := t.Context()
	var err error
	if card.Target.Kind == "direct_file" {
		_, err = guest.files.ListDirectFiles(ctx, core.S3PageRequest{})
	} else {
		_, err = guest.files.ListSpaceFiles(ctx, card.Target.SpaceID, core.S3PageRequest{})
	}
	require(t, "file listing", err)
	g, err := guest.files.RequestFileGrant(ctx, card.S4SourceRef)
	require(t, "request file grant", err)
	_, err = owner.files.ListFileGrants(ctx, card.ResourceRef, core.S3PageRequest{})
	require(t, "pending grant", err)
	_, err = owner.files.ApproveFileGrant(ctx, g.GrantID, guest.ref, time.Now().Add(5*time.Minute).Unix())
	require(t, "approve file grant", err)
	grants, err := guest.files.ListFileGrants(ctx, card.ResourceRef, core.S3PageRequest{})
	require(t, "receive file grant", err)
	for _, item := range grants.Items {
		if item.GrantID == g.GrantID {
			g = item
		}
	}
	if g.Status != "approved" || g.HardExp == nil {
		t.Fatal("missing approval")
	}
	guest.download(t, g.S4SourceRef, data)
	preview, err := guest.files.OpenPreview(ctx, g.S4SourceRef)
	require(t, "open preview", err)
	t.Cleanup(func() { preview.Close() })
	token, id := guest.checkPermit(t, g, 200, "")
	ciphertext, err := os.ReadFile(filepath.Join(owner.cache, id+".age"))
	require(t, "read seed", err)
	seed, err := core.NewS4Seed(ciphertext)
	require(t, "validate seed", err)
	page, err := guest.client.DiscoverFileSeeders(ctx, &v1.DiscoverFileSeedersRequest{ContentId: id, FilePermit: token})
	require(t, "discover publisher", err)
	for _, remote := range page.Seeders {
		if remote.SeederDeviceRef == owner.ref {
			file := privateFileCase(t, page, id, seed)
			src := guest.privateSource(t, remote, token, id, g)
			return &transfer{guest: guest, grant: g, data: data, id: id, src: src,
				peer: file.active(t, src), preview: preview, file: file}
		}
	}
	t.Fatal("publisher unavailable")
	return nil
}

func (x *transfer) alive(t *testing.T) {
	x.file.checkBlock(t, x.peer, 1)
	x.checkAccess(t)
}

func (x *transfer) checkAccess(t *testing.T) {
	checkPreview(t, x.preview, x.data)
	x.guest.checkPermit(t, x.grant, 200, "")
	x.file.active(t, x.src)
}

func expectPreviewClosed(t *testing.T, preview *core.S4Preview, deadline time.Time) {
	t.Helper()
	select {
	case <-preview.Revoked():
		if time.Now().After(deadline) {
			t.Fatal("preview disconnect observed after deadline")
		}
	case <-time.After(time.Until(deadline)):
		t.Fatal("preview survived")
	}
}

func (x *transfer) cut(t *testing.T, deadline time.Time) {
	expectClose(t, x.peer, deadline)
	expectPreviewClosed(t, x.preview, deadline)
	x.guest.waitKey(t, x.grant.S4SourceRef, "revoked")
	reject(t, x.src, enfUnavailable)
}

// The public chat API intentionally hides both the envelope and the permit.
// Use the fixture device's Helper for these two control-plane assertions.
func (d *chatDevice) privateRequest(t *testing.T, path string, input, output proto.Message, want int, reason string) {
	t.Helper()
	method := "GET"
	var body []byte
	if input != nil {
		method = "POST"
		var err error
		body, err = protojson.Marshal(input)
		require(t, "encode request", err)
	}
	req := d.signedRequest(t, method, path, body)
	req.Header.Set("Accept", "application/protojson")
	if input != nil {
		req.Header.Set("Content-Type", "application/protojson")
	}
	client := http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	require(t, "send private request", err)
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close private response: %v", err)
		}
	}()
	raw, err := io.ReadAll(resp.Body)
	require(t, "read private response", err)
	if resp.StatusCode != want {
		t.Fatalf("private request HTTP %d, want %d", resp.StatusCode, want)
	}
	if reason != "" {
		var failure struct{ Reason string }
		require(t, "decode denial", json.Unmarshal(raw, &failure))
		if failure.Reason != reason {
			t.Fatalf("denial %s, want %s", failure.Reason, reason)
		}
		return
	}
	require(t, "decode private response", protojson.Unmarshal(raw, output))
}

func (d *chatDevice) checkPermit(t *testing.T, g core.S4FileGrant, status int, reason string) (string, string) {
	t.Helper()
	var reply v1.IssueFilePermitResponse
	d.privateRequest(t, "/v1/s4/filePermits", &v1.IssueFilePermitRequest{GrantId: g.GrantID}, &reply, status, reason)
	if status != 200 {
		return "", ""
	}
	claims, err := core.VerifyS4Permit(d.fixture.key.Public().(ed25519.PublicKey), reply.FilePermit)
	require(t, "verify private permit", err)
	if claims.ResourceRef != g.ResourceRef || claims.GrantID != g.GrantID || claims.HardExp != *g.HardExp || claims.VisitorDeviceRef != g.VisitorDeviceRef || claims.SourceID != g.SourceID {
		t.Fatal("permit changed grant scope or deadline")
	}
	return reply.FilePermit, claims.ContentID
}

func privateFileCase(t *testing.T, page *v1.DiscoverFileSeedersResponse, id string, seed *core.S4Blocks) *fileCase {
	root, err := base64.RawURLEncoding.DecodeString(page.Content.PiecesRoot)
	require(t, "decode root", err)
	if len(root) != 32 {
		t.Fatal("invalid pieces root length")
	}
	return &fileCase{seed: seed, S4CanonicalObject: core.S4CanonicalObject{ContentID: id, PiecesRoot: [32]byte(root)}}
}

func (d *chatDevice) privateSource(t *testing.T, remote *v1.S4Seeder, token, id string, g core.S4FileGrant) core.S4Source {
	raw, err := decodeContentID(id)
	require(t, "decode content id", err)
	return core.S4Source{Dial: func(ctx context.Context, sharing bool) (*core.S4Peer, error) {
		sign := func(nonce [32]byte) ([]byte, error) {
			proof := map[string]string{
				"purpose": "file_pop", "seeder_device_ref": remote.SeederDeviceRef, "content_id": id,
				"resource_ref": g.ResourceRef, "challenge_nonce": encode(nonce[:]), "permit_sha256": digest([]byte(token)),
			}
			var result struct {
				Signature string `json:"business_signature"`
			}
			if err := d.helper.Call(ctx, "business.sign", proof, &result); err != nil {
				return nil, err
			}
			return base64.RawURLEncoding.DecodeString(result.Signature)
		}
		ep := remote.Endpoints
		return core.DialS4FileGateDirect(ctx, ep.DirectAddress, ep.DirectSpkiSha256, token, sign, raw, sharing)
	}}
}

func decodeContentID(id string) ([]byte, error) {
	raw, err := hex.DecodeString(id)
	if err != nil || len(raw) != sha256.Size {
		return nil, errors.New("expected a 32-byte hexadecimal content ID")
	}
	return raw, nil
}

func connect(t *testing.T, src core.S4Source) *core.S4Peer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	for {
		p, err := src.Dial(ctx, false)
		if err == nil {
			t.Cleanup(func() {
				if err := p.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
					t.Error(err)
				}
			})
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
		require(t, "close unexpected peer", p.Close())
	}
	if err == nil || err.Error() != "ENF1 status "+status {
		t.Fatalf("expected ENF1 status %s, got %v", status, err)
	}
}

func (x *fileCase) active(t *testing.T, src core.S4Source) *core.S4Peer {
	p := connect(t, src)
	bits, err := p.Subscribe()
	require(t, "subscribe", err)
	if p.Partial || len(bits) == 0 || bits[0]&0x80 == 0 {
		t.Fatal("unexpected seeder role or missing first block")
	}
	x.checkBlock(t, p, 0)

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
	require(t, "clear deadline", p.SetDeadline(time.Time{}))
}

func remoteDisconnect(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)
}

func (d *chatDevice) signedRequest(t *testing.T, method, path string, body []byte) *http.Request {
	t.Helper()
	ctx := t.Context()
	req, err := http.NewRequestWithContext(ctx, method, d.fixture.origin+path, bytes.NewReader(body))
	require(t, "private request", err)
	nonce := make([]byte, 32)
	rand.Read(nonce)
	now := time.Now().Unix()
	proof := map[string]any{
		"purpose": "control_request", "aud": d.fixture.origin, "mxid": d.MXID, "device_id": d.Device,
		"method": method, "path_and_query": req.URL.RequestURI(), "body_sha256": digest(body),
		"timestamp": now, "nonce": encode(nonce),
	}
	var signed struct {
		Signature string `json:"business_signature"`
	}
	require(t, "sign fixture request", d.helper.Call(ctx, "business.sign", proof, &signed))
	req.Header.Set("Authorization", fmt.Sprintf("EverNet-S2 %s.%s.%d.%s.%s", text(d.MXID), text(d.Device), now, encode(nonce), signed.Signature))
	return req
}

// A third device has a separate live grant for the same ciphertext. Its
// discovery and ENF1 reads remain meaningful after the contributor is lost.
func (f *fixture) contributingDevice(t *testing.T, owner, lost *chatDevice, file *transfer, card core.S4PrivateFileCard) func() {
	ctx := t.Context()
	reader := f.device(t)
	reader.verify(t, owner)
	owner.verify(t, reader)
	invite := chatValue(t, "invite independent reader", owner.chat.CreateS3SpaceInvite(ctx, owner.session, card.Target.SpaceID, nil))
	_, err := reader.client.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: invite.Code})
	require(t, "join independent reader", err)
	independent := approve(t, owner, reader, card, file.data)
	if independent.id != file.id {
		t.Fatal("reader received different ciphertext")
	}
	require(t, "enable lost device contribution", lost.files.SetS4TransferPolicy(ctx, core.S4TransferPolicy{CacheQuotaBytes: 64 << 20, Contribute: true}))
	token, id := reader.checkPermit(t, independent.grant, 200, "")
	discover := func() *v1.S4Seeder {
		page, err := reader.client.DiscoverFileSeeders(ctx, &v1.DiscoverFileSeedersRequest{ContentId: id, FilePermit: token})
		require(t, "independent seeder discovery", err)
		var contributor *v1.S4Seeder
		publisher := false
		for _, remote := range page.Seeders {
			switch remote.SeederDeviceRef {
			case lost.ref:
				contributor = remote
			case owner.ref:
				publisher = true
			}
		}
		if !publisher || page.NextCursor != "" {
			t.Fatal("incomplete seeder discovery")
		}
		return contributor
	}
	var remote *v1.S4Seeder
	awaitChat(t, "lost device advertises its seed", func() bool { remote = discover(); return remote != nil })
	peer := independent.file.active(t, reader.privateSource(t, remote, token, id, independent.grant))
	return func() {
		if discover() != nil {
			t.Fatal("revoked device still advertised as seeder during Matrix outage")
		}
		expectClose(t, peer, time.Now().Add(3*time.Second))
		independent.alive(t)
	}
}
