package verifys4

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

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

func (b *chatDevice) checkIsolation(t *testing.T, a *chatDevice, g core.S4FileGrant) {
	a.checkPermit(t, g, 200, "")
	b.checkPermit(t, g, 403, "REASON_FORBIDDEN")
	var page v1.ListFileGrantsResponse
	a.privateRequest(t, "/v1/s4/privateFiles/"+g.ResourceRef+"/grants?limit=50", nil, &page, 200, "")
	if len(page.Grants) != 1 || page.Grants[0].GrantId != g.GrantID || page.Grants[0].KeyEnvelope == "" {
		t.Fatal("missing approved envelope")
	}
	grant := page.Grants[0]
	binding := core.S4FileState{
		"v": 1, "grant_id": g.GrantID, "source_id": g.SourceID,
		"resource_ref": g.ResourceRef, "content_id": grant.ContentId,
		"visitor_device_ref": g.VisitorDeviceRef, "visitor_device_age_pub": grant.VisitorDeviceAgePub,
	}
	input := core.S4FileState{"context": binding, "key_envelope": grant.KeyEnvelope}
	unwrap := func(d *chatDevice) error {
		return d.helper.Call(t.Context(), "file.unwrap_key_envelope", input, &struct{}{})
	}
	require(t, "A opens approved envelope", unwrap(a))
	var rpc *core.HelperRPCError
	if !errors.As(unwrap(b), &rpc) || rpc.Code != -32602 {
		t.Fatal("B must reject A's recipient context")
	}
	own, err := b.client.GetDeviceFileEncryptionKey(t.Context(), b.deviceRef(t))
	require(t, "B binding", err)
	binding["visitor_device_age_pub"] = own.Binding.DeviceAgePub
	binding["visitor_device_ref"] = b.deviceRef(t)
	if !errors.As(unwrap(b), &rpc) || rpc.Code != -32006 {
		t.Fatal("B must reject A's envelope with B's own context")
	}
}

func (d *chatDevice) activePrivate(t *testing.T, owner *chatDevice, g core.S4FileGrant) (*core.S4Peer, *fileCase) {
	t.Helper()
	token, id := d.checkPermit(t, g, 200, "")
	stored, ok := owner.seeds.Load(id)
	if !ok {
		t.Fatal("missing publisher blocks for permit")
	}
	seed := stored.(*core.S4Blocks)
	page, err := d.client.DiscoverFileSeeders(t.Context(), &v1.DiscoverFileSeedersRequest{ContentId: id, FilePermit: token})
	require(t, "discover private seeder", err)
	if len(page.Seeders) != 1 || page.Seeders[0].SeederDeviceRef != owner.deviceRef(t) {
		t.Fatal("expected publisher seeder")
	}
	file := privateFileCase(t, page, id, seed)
	return file.active(t, d.privateSource(t, page.Seeders[0], token, id, g), false), file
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
