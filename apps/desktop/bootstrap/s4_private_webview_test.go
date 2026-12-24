//go:build linux && s4webview

package bootstrap

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Run separately from TestS4WebView (MyGo is process-global). Bundle
// web/s4-private-webview.jsx alongside the test executable as <binary>.js.
func TestS4PrivateWebView(t *testing.T) {
	script, storage := fileViewSetup(t)
	_, control, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	plane := &privatePlane{control: control, devices: map[string]*v1.S4FileEncryptionKeyBinding{}}
	owner, _, photo := fileTestSession(t, plane.device(t, "publisher", "@owner:matrix.example"))
	const visitor = "@fixture:matrix.example"
	sibling, other, _ := fileTestSession(t, plane.device(t, "B", visitor))
	a, dest, _ := fileTestSession(t, plane.device(t, "A", visitor))

	runFileView(t, a, script, photo, storage, &Publisher{owner}, &Sibling{sibling}, &SessionFixture{a})
	if data, err := os.ReadFile(dest); err != nil || !bytes.Equal(data, photo) {
		t.Error("device A export", err)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Error("device B exported content")
	}
}

// Test-only names let the same WebView drive three independent desktop sessions.
type Publisher struct{ *BootstrapBridge }
type Sibling struct{ *BootstrapBridge }

// Restart the host sessions with the same profile and simulated helper storage.
type SessionFixture struct{ bridge *BootstrapBridge }

func (f *SessionFixture) Restart() uint64 {
	b := f.bridge
	b.stopS2()
	b.mu.Lock()
	b.startS3Locked()
	b.mu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if generation := b.GetSnapshot().SessionGeneration; generation != 0 {
			return generation
		}
		time.Sleep(time.Millisecond)
	}
	return 0
}

type privatePlane struct {
	mu       sync.Mutex
	control  ed25519.PrivateKey
	devices  map[string]*v1.S4FileEncryptionKeyBinding
	manifest *v1.S4PrivateFileManifest
	content  *v1.S4FileContent
	source   *v1.S4FileSource
	seed     *v1.S4Seeder
	issuer   string
	grant    *v1.S4FileGrant
	permit   string
}

var fileEncoding = base64.RawURLEncoding

func (p *privatePlane) device(t *testing.T, ref, mxid string) *feedFixture {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ageKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encode := fileEncoding.EncodeToString
	device := &v1.S4FileEncryptionKeyBinding{
		DeviceRef: ref, DeviceId: "matrix-" + ref, Mxid: mxid,
		DevicePub: encode(pub), DeviceAgePub: encode(ageKey.PublicKey().Bytes()), BoundAt: time.Now().Unix(),
	}
	p.devices[ref] = device
	feed := &feedFixture{binding: device, permitPub: encode(p.control.Public().(ed25519.PublicKey))}
	feed.handle = func(w http.ResponseWriter, r *http.Request) bool { return p.serve(t, ref, w, r) }
	feed.helper = func(method string, in, out map[string]any) error {
		switch method {
		case "business.sign":
			var text []byte
			switch in["purpose"] {
			case "file_manifest":
				raw, err := json.Marshal(in)
				if err != nil {
					return err
				}
				var m v1.S4PrivateFileManifest
				if err := json.Unmarshal(raw, &m); err != nil {
					return err
				}
				text = v1.S4FileManifestSigningText(&m)
			case "file_pop":
				nonce, err := fileEncoding.DecodeString(in["challenge_nonce"].(string))
				if err != nil || len(nonce) != 32 {
					return core.ErrHelperProtocol
				}
				p.mu.Lock()
				text = v1.S4FilePoPSigningText("publisher", p.content.ContentId, p.manifest.ResourceRef, [32]byte(nonce), p.permit)
				p.mu.Unlock()
			default:
				return nil
			}
			out["business_signature"] = encode(ed25519.Sign(key, text))
		case "file.verify_peer_device_binding":
			out["verified"] = true
			out["master_key_fingerprint"] = encode(make([]byte, 32))
		case "file.unwrap_key_envelope":
			sealed, err := fileEncoding.DecodeString(in["key_envelope"].(string))
			if err != nil {
				return err
			}
			data, err := core.DecryptS4Content(sealed, ageKey.Bytes())
			if err != nil {
				return err
			}
			var payload v1.S4KeyEnvelopePayload
			if err := json.Unmarshal(data, &payload); err != nil {
				return err
			}
			if payload.VisitorDeviceRef != ref || payload.VisitorDeviceAgePub != device.DeviceAgePub {
				return core.ErrHelperProtocol
			}
			out["file_key"] = payload.FileKey
		}
		return nil
	}
	return feed
}

// The control plane only sees public keys, the signed manifest and the sealed
// envelope. The download runs over the publisher's real pinned TLS file gate.
func (p *privatePlane) serve(t *testing.T, ref string, w http.ResponseWriter, r *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	const base = "/v1/s4/"
	path := strings.TrimPrefix(r.URL.Path, base)
	read := func(msg proto.Message) error {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return err
		}
		return protojson.Unmarshal(data, msg)
	}
	reject := func(err error) bool {
		t.Errorf("invalid %s request: %v", path, err)
		w.WriteHeader(http.StatusBadRequest)
		return true
	}
	var reply proto.Message
	switch path {
	case "deviceFileEncryptionKeys/B", "deviceFileEncryptionKeys/publisher", "deviceFileEncryptionKeys/A":
		reply = &v1.GetDeviceFileEncryptionKeyResponse{Binding: p.devices[strings.TrimPrefix(path, "deviceFileEncryptionKeys/")]}
	case "fileContents":
		var req v1.RegisterFileContentRequest
		if err := read(&req); err != nil {
			return reject(err)
		}
		if req.Content.GetContentId() == "" {
			return reject(errors.New("missing content"))
		}
		p.content = req.Content
		reply = &v1.RegisterFileContentResponse{Content: p.content}
	case "privateFiles":
		var req v1.PublishPrivateFileRequest
		if err := read(&req); err != nil {
			return reject(err)
		}
		if ref != "publisher" || req.Manifest.GetResourceRef() == "" || req.Manifest.GetContentId() != p.content.GetContentId() {
			return reject(errors.New("invalid publication"))
		}
		p.manifest = req.Manifest
		reply = &v1.PublishPrivateFileResponse{Manifest: p.manifest}
	case "seeders":
		if ref != "publisher" {
			// The visitor can contribute too. Discovery here targets the publisher.
			return false
		}
		var req v1.RegisterSeederRequest
		if err := read(&req); err != nil {
			return reject(err)
		}
		if req.Endpoints.GetDirectAddress() == "" || req.ContentId != p.content.GetContentId() {
			return reject(errors.New("invalid seeder"))
		}
		p.issuer = "https://" + r.Host
		p.seed = &v1.S4Seeder{SeederId: "seed", SeederDeviceRef: ref, Endpoints: req.Endpoints, LeaseExp: time.Now().Unix() + 300}
		if _, err := fmt.Fprintf(w, `{"seeder":{"seederId":"seed","leaseExp":"%d"},"snapshot":{"contentId":"%s","snapshotCursor":"0","headCursor":"0"}}`, p.seed.LeaseExp, req.ContentId); err != nil {
			t.Error(err)
		}
		return true
	case "fileSources":
		var req v1.CreateFileSourceRequest
		if err := read(&req); err != nil {
			return reject(err)
		}
		if ref != "publisher" || req.GetVisitorDeviceRef() != "A" || req.ResourceRef != p.manifest.GetResourceRef() {
			return reject(errors.New("wrong source target"))
		}
		id := "direct"
		if p.source != nil {
			id = "second"
		}
		p.source = &v1.S4FileSource{
			SourceId: id, ResourceRef: req.ResourceRef,
			Target: &v1.S4FileSource_VisitorDeviceRef{VisitorDeviceRef: req.GetVisitorDeviceRef()},
		}
		reply = &v1.CreateFileSourceResponse{Source: p.source}
	case "directFiles":
		list := &v1.ListDirectFilesResponse{}
		if ref == "publisher" || ref == p.source.GetVisitorDeviceRef() {
			list.Files = []*v1.S4FileListing{{Source: p.source, Manifest: p.manifest}}
		}
		reply = list
	case "spaces/space/files":
		reply = &v1.ListSpaceFilesResponse{}
	case "fileGrants":
		var req v1.RequestFileGrantRequest
		if err := read(&req); err != nil {
			return reject(err)
		}
		if ref != p.source.GetVisitorDeviceRef() || req.SourceId != p.source.SourceId {
			http.Error(w, `{"reason":"REASON_FORBIDDEN"}`, 403)
			return true
		}
		p.grant = &v1.S4FileGrant{
			GrantId: "grant-" + req.SourceId, SourceId: req.SourceId, ResourceRef: p.source.ResourceRef,
			ContentId: p.content.ContentId, VisitorDeviceRef: ref, VisitorDeviceAgePub: p.devices[ref].DeviceAgePub,
			Status: v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_PENDING,
		}
		reply = &v1.RequestFileGrantResponse{Grant: p.grant}
	case "privateFiles/" + p.manifest.GetResourceRef() + "/grants":
		list := &v1.ListFileGrantsResponse{}
		if p.grant != nil && (ref == "publisher" || ref == p.grant.VisitorDeviceRef) {
			list.Grants = []*v1.S4FileGrant{p.grant}
		}
		reply = list
	case "fileGrants/" + p.grant.GetGrantId() + ":approve":
		var approval v1.S4FileGrantApproval
		if err := read(&approval); err != nil {
			return reject(err)
		}
		if ref != "publisher" || p.grant.GetStatus() != v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_PENDING || approval.VisitorDeviceAgePub != p.grant.VisitorDeviceAgePub || approval.KeyEnvelope == "" {
			return reject(errors.New("invalid approval"))
		}
		p.grant.Status = v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_APPROVED
		p.grant.HardExp = approval.HardExp
		p.grant.KeyEnvelope = approval.KeyEnvelope
		reply = &v1.ApproveFileGrantResponse{Grant: p.grant}
	case "filePermits":
		var req v1.IssueFilePermitRequest
		if err := read(&req); err != nil {
			return reject(err)
		}
		if ref != "A" || req.GrantId != p.grant.GetGrantId() || p.grant.GetStatus() != v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_APPROVED {
			t.Error("unauthorized permit")
			w.WriteHeader(403)
			return true
		}
		d := p.devices[ref]
		claims, err := json.Marshal(v1.S4FilePermitClaims{
			PermitID: "permit-" + p.source.SourceId, Issuer: p.issuer, Aud: "file:" + p.manifest.ResourceRef,
			StateVersion: "0", SourceID: p.source.SourceId, GrantID: p.grant.GrantId, ContentID: p.content.ContentId,
			ResourceRef: p.manifest.ResourceRef, VisitorDeviceRef: ref, MXID: d.Mxid, DeviceID: d.DeviceId, DevicePub: d.DevicePub,
			Exp: time.Now().Unix() + 30, HardExp: p.grant.HardExp,
		})
		if err != nil {
			return reject(err)
		}
		encode := fileEncoding.EncodeToString
		body := encode([]byte(`{"typ":"evernet-file-permit-v1","alg":"Ed25519"}`)) + "." + encode(claims)
		p.permit = body + "." + encode(ed25519.Sign(p.control, []byte(body)))
		reply = &v1.IssueFilePermitResponse{FilePermit: p.permit}
	case "seeders:discover":
		reply = &v1.DiscoverFileSeedersResponse{Content: p.content, Seeders: []*v1.S4Seeder{p.seed}}
	case "fileGrants/" + p.grant.GetGrantId():
		if r.Method != "DELETE" || ref != "publisher" {
			return reject(errors.New("unauthorized revoke"))
		}
		p.grant.Status = v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_REVOKED
		p.grant.KeyEnvelope = ""
		reply = &v1.RevokeFileGrantResponse{}
	case "fileSources/direct", "privateFiles/" + p.manifest.GetResourceRef():
		if r.Method != "DELETE" || ref != "publisher" {
			return reject(errors.New("unauthorized delete"))
		}
		if path == "fileSources/direct" {
			reply = &v1.RevokeFileSourceResponse{}
		} else {
			reply = &v1.ClosePrivateFileResponse{}
		}
	default:
		return false
	}
	data, err := protojson.Marshal(reply)
	if err != nil {
		return reject(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Error(err)
	}
	return true
}
