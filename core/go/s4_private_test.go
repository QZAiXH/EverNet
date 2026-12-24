package core

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

const privateTestResource = "priv:12345678-1234-4234-8234-123456789abc"

func TestS4PrivateVerifiedListing(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"verified", ""}, {"replaced business key", "REASON_FILE_BINDING_PROOF_INVALID"},
		{"forged proof", "REASON_FILE_BINDING_PROOF_INVALID"}, {"changed filename", "REASON_FILE_MANIFEST_INVALID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signer := makeTestBusinessRPC("ORIGIN", 7)
			fingerprint := s2Digest([]byte("matrix master"))
			b := &v1.S4FileEncryptionKeyBinding{
				DeviceRef: "origin", DeviceId: "ORIGIN", Mxid: signer.identity().MXID,
				DevicePub: signer.identity().DevicePub, DeviceAgePub: s2Digest([]byte("recipient")), BoundAt: 1,
				MatrixSignature: s2Base64(make([]byte, 64)), BusinessSignature: s2Base64(make([]byte, 64)),
			}
			m := &v1.S4PrivateFileManifest{
				ResourceRef: privateTestResource,
				ContentId:   strings.Repeat("ab", 32), PlaintextSha256: s2Digest([]byte("hello")), PlaintextSize: 5,
				CiphertextSize: 205, Filename: "hello.txt", MimeType: "text/plain", OriginMxid: b.Mxid,
				OriginDeviceRef: b.DeviceRef, OriginDevicePub: b.DevicePub, OriginMasterKeyFingerprint: fingerprint,
				PublishedAt: time.Now().Unix(),
			}
			if tc.name == "replaced business key" {
				signer = makeTestBusinessRPC("ORIGIN", 8)
				m.OriginDevicePub = signer.identity().DevicePub
			}
			m.Signature = s2Base64(ed25519.Sign(signer.key, v1.S4FileManifestSigningText(m)))
			if tc.name == "changed filename" {
				m.Filename = "fake"
			}
			src := &v1.S4FileSource{SourceId: "src", ResourceRef: m.ResourceRef, Target: &v1.S4FileSource_SpaceId{SpaceId: "space"}}
			client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/s4/spaces/space/files":
					testWriteProto(t, w, &v1.ListSpaceFilesResponse{Files: []*v1.S4FileListing{{Manifest: m, Source: src}}})
				case "/v1/s4/deviceFileEncryptionKeys/origin":
					testWriteProto(t, w, &v1.GetDeviceFileEncryptionKeyResponse{Binding: b})
				default:
					noS3Departures(t, w, r)
				}
			}, func(ctx context.Context, method string, input, out any) error {
				switch method {
				case "file.get_policy", "file.list_cache", "file.list_transfers":
					return emptyTransferReply(method, out)
				case "file.verify_peer_device_binding":
					return s3TestReply(out, S4FileState{"verified": tc.name != "forged proof", "master_key_fingerprint": fingerprint})
				}
				return &HelperRPCError{Code: -32001}
			})
			core := new(S3Core)
			chat, err := core.OpenS4Chat(t.Context(), startS3TestSession(t, core, client, identity), S4ChatConfig{CacheDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			defer chat.Close()
			page, err := chat.ListSpaceFiles(t.Context(), "space", S3PageRequest{})
			if tc.reason != "" {
				if len(page.Items) != 0 || s3Reason(err) != tc.reason {
					t.Fatal(err, len(page.Items))
				}
			} else if err != nil || len(page.Items) != 1 || page.Items[0].Filename != "hello.txt" || page.Items[0].OriginDeviceRef != "origin" {
				t.Fatal(err, page)
			}
		})
	}
}

type privateVisitorCase struct {
	name                  string
	failBinding           bool
	expireDuringBinding   bool
	expireAfterCache      bool
	replacementFault      string
	expireDuringDiscovery bool
	failIndex             bool
	loseKeyReply          bool
	restartAfterLoss      bool
	extendSecondPermit    bool
}

func TestS4PrivateGrantRestartAndRevocation(t *testing.T) {
	for _, tc := range []privateVisitorCase{
		{name: "binding reconnect", failBinding: true},
		{name: "binding expiry", failBinding: true, expireDuringBinding: true},
		{name: "cached expiry", expireAfterCache: true},
		{name: "cached rejected", expireAfterCache: true, replacementFault: "reject"},
		{name: "cached double", expireAfterCache: true, replacementFault: "double"},
		{name: "cached lost", expireAfterCache: true, replacementFault: "lost"},
		{name: "index failure", failIndex: true},
		{name: "lost reply", loseKeyReply: true},
		{name: "restart after lost reply", loseKeyReply: true, restartAfterLoss: true},
		{name: "pause reconnect and revoke", extendSecondPermit: true},
		{name: "hard expiry during discovery", expireDuringDiscovery: true},
	} {
		t.Run(tc.name, func(t *testing.T) { privateVisitor(t, tc) })
	}
}

func privateVisitor(t *testing.T, tc privateVisitorCase) {
	ctx := t.Context()
	data, key, obj := encryptedChatObject(t, []byte("hello"))
	signer := makeTestBusinessRPC("ORIGIN", 7)
	fingerprint := s2Digest([]byte("master"))
	b := &v1.S4FileEncryptionKeyBinding{
		DeviceRef: "origin", DeviceId: "ORIGIN", Mxid: signer.identity().MXID,
		DevicePub: signer.identity().DevicePub, DeviceAgePub: s2Digest([]byte("recipient")), BoundAt: 1,
	}
	m := &v1.S4PrivateFileManifest{
		ResourceRef: privateTestResource,
		ContentId:   obj.ContentID, PlaintextSha256: s2Digest([]byte("hello")), PlaintextSize: 5,
		CiphertextSize: uint64(len(data)), Filename: "hello.txt", MimeType: "text/plain", OriginMxid: b.Mxid,
		OriginDeviceRef: b.DeviceRef, OriginDevicePub: b.DevicePub, OriginMasterKeyFingerprint: fingerprint,
		PublishedAt: time.Now().Unix(),
	}
	m.Signature = s2Base64(ed25519.Sign(signer.key, v1.S4FileManifestSigningText(m)))
	src := &v1.S4FileSource{SourceId: "src", ResourceRef: m.ResourceRef, Target: &v1.S4FileSource_VisitorDeviceRef{VisitorDeviceRef: "s3-device"}}
	grant := &v1.S4FileGrant{
		GrantId: "grant", SourceId: "src", ResourceRef: m.ResourceRef, ContentId: obj.ContentID,
		VisitorDeviceRef: "s3-device", VisitorDeviceAgePub: s2Digest([]byte("visitor")),
		Status: v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_APPROVED, HardExp: time.Now().Unix() + 300,
		KeyEnvelope: "sealed",
	}
	var mu sync.Mutex
	if tc.expireDuringBinding || tc.expireAfterCache || tc.expireDuringDiscovery {
		grant.HardExp = time.Now().Unix() + 2
	}
	var stored S4FileState
	revoked := make(chan struct{})
	var unwraps int
	fault := ""
	gate := startGate(t, mustS4Seed(t, data), obj.ContentID, false, nil)
	var requests, bindingFailures atomic.Int32
	var savedTask any
	blocked := make(chan struct{})
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/s4/deviceFileEncryptionKeys/s3-device":
			if attempt := requests.Load(); tc.failBinding && attempt > 0 && (tc.expireDuringBinding || attempt == 1) {
				bindingFailures.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			testWriteProto(t, w, &v1.GetDeviceFileEncryptionKeyResponse{Binding: &v1.S4FileEncryptionKeyBinding{DeviceRef: "s3-device", BoundAt: 1}})
		case "/v1/s4/deviceFileEncryptionKeys":
			testWriteProto(t, w, &v1.BindFileEncryptionKeyResponse{Binding: readFileBinding(t, r)})
		case "/v1/s4/filePermits":
			id := makeTestBusinessRPC("DEV-S3", 3).identity()
			hard := grant.HardExp
			attempt := requests.Add(1)
			exp := min(time.Now().Unix()+30, hard)
			if attempt == 3 {
				exp = time.Now().Unix() + 1
			}
			if attempt == 2 && tc.extendSecondPermit {
				hard++
			}
			claims, err := json.Marshal(v1.S4FilePermitClaims{
				PermitID: "p", Issuer: "issuer", Aud: "file:" + m.ResourceRef, StateVersion: "1", SourceID: "src",
				GrantID: grant.GrantId, ContentID: m.ContentId, ResourceRef: m.ResourceRef, VisitorDeviceRef: "s3-device",
				MXID: id.MXID, DeviceID: id.DeviceID, DevicePub: id.DevicePub, Exp: exp, HardExp: hard,
			})
			if err != nil {
				t.Error(err)
				return
			}
			body := s2Base64([]byte(`{"typ":"evernet-file-permit-v1","alg":"Ed25519"}`)) + "." + s2Base64(claims)
			testWriteProto(t, w, &v1.IssueFilePermitResponse{FilePermit: body + "." + s2Base64(ed25519.Sign(gate.control, []byte(body)))})
		case "/v1/s4/seeders:discover":
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
				return
			}
			if requests.Load() == 3 {
				<-r.Context().Done()
				return
			}
			if requests.Load() == 4 {
				w.WriteHeader(503)
				return
			}
			if requests.Load() == 1 && !tc.expireAfterCache {
				close(blocked)
				<-r.Context().Done()
				return
			}
			size := uint64(len(data))
			content := &v1.S4FileContent{
				ContentId: obj.ContentID, CiphertextSize: size, CiphertextSha256: s2Digest(data),
				PiecesRoot: s2Base64(obj.PiecesRoot[:]), PieceLength: v1.S4PieceLength(size),
			}
			testWriteProto(t, w, &v1.DiscoverFileSeedersResponse{Content: content, Seeders: []*v1.S4Seeder{{SeederDeviceRef: "seed", Endpoints: &v1.S4SeederEndpoints{DirectAddress: gate.addr, DirectSpkiSha256: gate.pin}}}})
		case "/v1/s4/directFiles":
			testWriteProto(t, w, &v1.ListDirectFilesResponse{Files: []*v1.S4FileListing{{Manifest: m, Source: src}}})
		case "/v1/s4/deviceFileEncryptionKeys/origin":
			testWriteProto(t, w, &v1.GetDeviceFileEncryptionKeyResponse{Binding: b})
		case "/v1/s4/fileGrants":
			mu.Lock()
			defer mu.Unlock()
			testWriteProto(t, w, &v1.RequestFileGrantResponse{Grant: grant})
		case "/v1/s4/privateFiles/" + m.ResourceRef + "/grants":
			testWriteProto(t, w, &v1.ListFileGrantsResponse{Grants: []*v1.S4FileGrant{grant}})
		default:
			noS3Departures(t, w, r)
		}
	}, func(ctx context.Context, method string, input, out any) error {
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "file.get_policy", "file.list_cache":
			return emptyTransferReply(method, out)
		case "file.list_transfers":
			if savedTask != nil {
				return s3TestReply(out, S4FileState{"items": []any{savedTask}})
			}
			return s3TestReply(out, S4FileState{})
		case "file.put_transfer":
			savedTask = input
		case "file.put_cache":
		case "file.verify_peer_device_binding":
			return s3TestReply(out, S4FileState{"verified": true, "master_key_fingerprint": fingerprint})
		case "file.sign_encryption_key_binding":
			return testFileBinding(t, makeTestBusinessRPC("DEV-S3", 3).identity(), input, out)
		case "file.unwrap_key_envelope":
			unwraps++
			var payload struct {
				Context  v1.S4KeyEnvelopePayload
				Envelope string `json:"key_envelope"`
			}
			if err := s3TestReply(&payload, input); err != nil || payload.Context != (v1.S4KeyEnvelopePayload{Version: 1, GrantID: grant.GrantId, SourceID: "src", ResourceRef: m.ResourceRef, ContentID: m.ContentId, VisitorDeviceRef: "s3-device", VisitorDeviceAgePub: grant.VisitorDeviceAgePub}) || payload.Envelope != grant.KeyEnvelope {
				return ErrHelperProtocol
			}
			return s3TestReply(out, S4FileState{"file_key": s2Base64(key)})
		case "file.get_key":
			if fault == "unreadable" {
				return io.ErrUnexpectedEOF
			}
			return s3TestReply(out, stored)
		case "file.put_key":
			if fault == "reject" {
				return io.ErrUnexpectedEOF
			}
			stored = input.(S4FileState)
			if fault == "double" {
				fault = "unreadable"
				return io.ErrUnexpectedEOF
			}
			if fault == "lost" || tc.loseKeyReply {
				return io.ErrUnexpectedEOF
			}
		case "file.revoke_key":
			stored = S4FileState{"revoked": true, "content_id": m.ContentId}
			select {
			case <-revoked:
			default:
				close(revoked)
			}
		default:
			return &HelperRPCError{Code: -32001}
		}
		return nil
	})

	baseRPC := client.rpc
	client.rpc = s3TestRPC(func(ctx context.Context, method string, input, out any) error {
		if proof, ok := input.(map[string]string); ok && proof["purpose"] == "file_pop" {
			nonce, ok := decodeS2Bytes(proof["challenge_nonce"], 32)
			if !ok {
				return ErrHelperProtocol
			}
			message := "evernet.s4.file-pop.v1\n" + s2Base64([]byte("seed")) + "\n" + s2Base64([]byte(m.ContentId)) + "\n" + s2Base64([]byte(m.ResourceRef)) + "\n" + s2Base64(nonce) + "\n" + proof["permit_sha256"] + "\n"
			return s3TestReply(out, S4FileState{"business_signature": s2Base64(ed25519.Sign(makeTestBusinessRPC("DEV-S3", 3).key, []byte(message)))})
		}
		return baseRPC.Call(ctx, method, input, out)
	})
	syncer := NewS4RevocationSynchronizer(S4RevocationConfig{})
	defer syncer.Close()
	if err := syncer.ApplyBatch(S4RevocationBatch{}); err != nil {
		t.Fatal(err)
	}
	cfg := S4ChatConfig{CacheDir: t.TempDir(), Sync: syncer, PermitKey: gate.control.Public().(ed25519.PublicKey)}
	open := func() *S4Chat {
		core := new(S3Core)
		c, err := core.OpenS4Chat(ctx, startS3TestSession(t, core, client, identity), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		if _, err = c.ListDirectFiles(ctx, S3PageRequest{}); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := open()
	ref := S4SourceRef{privateTestResource, "src"}
	revoke := func() {
		t.Helper()
		if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 1, Head: 1, Events: []S4RevocationEvent{{Cursor: 1, Domain: "file", SourceKind: "private_file", SourceID: "src", VisitorDeviceRef: "s3-device", Reason: v1.Reason_REASON_GRANT_REVOKED, ContentID: m.ContentId, GrantID: "grant", PermitID: "stale", SpaceID: "space"}}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-revoked:
		case <-time.After(2 * time.Second):
			t.Fatal("missing persistent tombstone")
		}

	}
	if tc.failIndex {
		if err := os.Mkdir(filepath.Join(cfg.CacheDir, ref.metadataName()), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := c.RequestFileGrant(ctx, ref); err == nil {
			t.Fatal("expected index failure")
		}
		mu.Lock()
		defer mu.Unlock()
		if stored != nil {
			t.Fatal("key stored without recoverable index")
		}
		return
	}
	if tc.loseKeyReply {
		if _, err := c.RequestFileGrant(ctx, ref); err == nil {
			t.Fatal("expected lost reply")
		}
		if tc.restartAfterLoss {
			c.Close()
			c = open()
		}
		revoke()
		return
	}
	if g, err := c.RequestFileGrant(ctx, ref); err != nil || g.Status != "approved" {
		t.Fatal(g, err)
	}
	if tc.expireDuringDiscovery {
		mu.Lock()
		grant.GrantId = "premature"
		mu.Unlock()
		if _, err := c.RequestFileGrant(ctx, ref); !IsS4PermitRevoked(err) {
			t.Fatal("replaced unexpired approval", err)
		}
		mu.Lock()
		grant.GrantId = "grant"
		mu.Unlock()
	}
	c.Close()
	c = open()
	client.resetFileBindingForLogin()
	id, err := c.StartFileDownload(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if tc.failBinding {
		until, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		err := c.DownloadForRead(until, ref)
		if !tc.expireDuringBinding {
			if err != nil || bindingFailures.Load() != 1 || requests.Load() != 2 {
				t.Fatal("binding reconnect", err, requests.Load())
			}
		} else if err == nil || bindingFailures.Load() == 0 || until.Err() != nil || time.Now().Unix() < grant.HardExp {
			t.Fatal("binding missed hard expiry", err)
		}
		return
	}
	if tc.expireAfterCache {
		if err := c.DownloadForRead(ctx, ref); err != nil {
			t.Fatal(err)
		}
		<-time.After(time.Until(time.Unix(grant.HardExp, 0)))
		mu.Lock()
		grant.GrantId = "replacement"
		grant.KeyEnvelope = "fresh"
		fault = tc.replacementFault
		grant.HardExp = time.Now().Unix() + 300
		mu.Unlock()
		late := S4RevocationEvent{Cursor: 1, Domain: "file", SourceKind: "private_file", SourceID: "src", ResourceRef: ref.ResourceRef, VisitorDeviceRef: "s3-device", ContentID: m.ContentId, GrantID: "grant", PermitID: "stale", SpaceID: "space", Reason: v1.Reason_REASON_GRANT_REVOKED}
		if tc.replacementFault != "" {
			if _, err := c.ListFileGrants(ctx, ref.ResourceRef, S3PageRequest{}); err == nil {
				t.Fatal("expected interrupted replacement")
			}
			mu.Lock()
			fault = ""
			mu.Unlock()
			if tc.replacementFault == "double" {
				if err := syncer.ApplyBatch(S4RevocationBatch{Head: 1, ScannedThrough: 1, Events: []S4RevocationEvent{late}}); err != nil {
					t.Fatal(err)
				}
				if err := c.SaveFileToPath(ctx, ref, filepath.Join(t.TempDir(), "replacement")); err != nil {
					t.Fatal("ambiguous write let old grant revoke replacement", err)
				}
				return
			}
			c.Close()
			c = open()
			got, k, err := c.load(ctx, ref)
			clear(k)
			want := "replacement"
			if tc.replacementFault == "reject" {
				want = "grant"
			}
			if err != nil || got.Access.GrantID != want || got.expired() != (want == "grant") {
				t.Fatalf("restarted grant=%q expired=%t want %q: %v", got.Access.GrantID, got.expired(), want, err)
			}
		}
		if _, err := c.ListFileGrants(ctx, ref.ResourceRef, S3PageRequest{}); err != nil {
			t.Fatal(err)
		}
		c.Close()
		c = open()
		if err := syncer.ApplyBatch(S4RevocationBatch{Head: 1, ScannedThrough: 1, Events: []S4RevocationEvent{late}}); err != nil {
			t.Fatal(err)
		}
		if err := c.SaveFileToPath(ctx, ref, filepath.Join(t.TempDir(), "before-list")); err != nil {
			t.Fatal("late stream event erased replacement", err)
		}
		mu.Lock()
		grant.GrantId = "grant"
		grant.Status = revokedGrant
		grant.KeyEnvelope = ""
		mu.Unlock()
		if _, err := c.ListFileGrants(ctx, ref.ResourceRef, S3PageRequest{}); err != nil {
			t.Fatal(err)
		}
		if err := c.SaveFileToPath(ctx, ref, filepath.Join(t.TempDir(), "cached")); err != nil {
			t.Fatal("lost verified download on reapproval", err)
		}
		return
	}
	select {
	case <-blocked:
	case <-time.After(3 * time.Second):
		t.Fatal("discovery missing", c.GetS4TransferSnapshot())
	}
	if tc.expireDuringDiscovery {
		until, cancel := context.WithDeadline(ctx, time.Unix(grant.HardExp, 0).Add(time.Second))
		defer cancel()
		if err := c.DownloadForRead(until, ref); err == nil || until.Err() != nil || time.Now().Unix() < grant.HardExp {
			t.Fatal("missed hard expiry", err)
		}
		if err := c.SetFileTaskAction(ctx, id, "retry"); !IsS4PermitRevoked(err) || requests.Load() != 1 {
			t.Fatal("expired grant refreshed", err)
		}
		c.Close()
		c = open()
		mu.Lock()
		grant.HardExp = time.Now().Unix() + 300
		mu.Unlock()
		if _, err := c.RequestFileGrant(ctx, ref); !IsS4PermitRevoked(err) {
			t.Fatal("accepted extended deadline on old grant", err)
		}
		mu.Lock()
		grant.GrantId = "replacement"
		grant.KeyEnvelope = "fresh"
		mu.Unlock()
		if g, err := c.RequestFileGrant(ctx, ref); err != nil || g.Status != "approved" || g.GrantID != "replacement" {
			t.Fatal("fresh approval after expiry", g, err)
		}
		c.Close()
		c = open()
		if err := c.SetFileTaskAction(ctx, id, "retry"); err != nil {
			t.Fatal(err)
		}
		if err := c.DownloadForRead(ctx, ref); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(t.TempDir(), "renewed")
		if err := c.SaveFileToPath(ctx, ref, dst); err != nil {
			t.Fatal(err)
		}
		if saved, err := os.ReadFile(dst); err != nil || string(saved) != "hello" || unwraps != 2 {
			t.Fatal("fresh approval was not persisted", err)
		}
		return
	}
	if err := c.SetFileTaskAction(ctx, id, "pause"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetFileTaskAction(ctx, id, "resume"); err != nil {
		t.Fatal(err)
	}
	if err := c.DownloadForRead(ctx, ref); err == nil || requests.Load() != 2 {
		t.Fatal("accepted hard_exp extension", err)
	}
	if err := c.SetFileTaskAction(ctx, id, "retry"); err != nil {
		t.Fatal(err)
	}
	if err := c.DownloadForRead(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 5 {
		t.Fatal("short expiry or reconnect lost", requests.Load())
	}
	dst := filepath.Join(t.TempDir(), "saved")
	if err := c.SaveFileToPath(ctx, ref, dst); err != nil {
		t.Fatal(err)
	}
	if saved, err := os.ReadFile(dst); err != nil || string(saved) != "hello" {
		t.Fatal("incorrect saved file", err)
	}
	revoke()
	c.Close()
	cfg.Sync = nil
	c = open()
	if snap := c.GetS4TransferSnapshot(); len(snap.Tasks) != 1 || snap.Tasks[0].Status != "revoked" {
		t.Fatal(snap)
	}
	page, err := c.ListFileGrants(ctx, privateTestResource, S3PageRequest{})
	if err != nil || len(page.Items) != 1 || page.Items[0].Status != "revoked" {
		t.Fatal(page, err)
	}
	mu.Lock()
	grant.GrantId = "after-tombstone"
	grant.KeyEnvelope = "fresh"
	mu.Unlock()
	if g, err := c.RequestFileGrant(ctx, ref); err != nil || g.Status != "revoked" {
		t.Fatal(g, err)
	}
	if _, err := c.OpenPreview(ctx, ref); !IsS4PermitRevoked(err) {
		t.Fatal(err)
	}
	if err := c.SaveFileToPath(ctx, ref, filepath.Join(t.TempDir(), "out")); !IsS4PermitRevoked(err) {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if unwraps != 1 || stored["age_key"] != nil {
		t.Fatal("revoked key revived")
	}
}

func TestS4PrivatePublicationAndApproval(t *testing.T) {
	ctx := t.Context()
	rpc := makeTestBusinessRPC("DEV-S3", 3)
	identity := rpc.identity()
	fingerprint := s2Digest([]byte("master"))
	visitorKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	visitorPub := s2Base64(visitorKey.PublicKey().Bytes())
	own := &v1.S4FileEncryptionKeyBinding{
		DeviceRef: "s3-device", DeviceId: identity.DeviceID, Mxid: identity.MXID,
		DevicePub: identity.DevicePub, DeviceAgePub: s2Digest([]byte("age")), BoundAt: 1,
	}
	var mu sync.Mutex
	keys := map[string]S4FileState{}
	var forged atomic.Bool
	var approvals, sources atomic.Int32
	var manifest *v1.S4PrivateFileManifest
	var envelope string
	deadline := time.Now().Unix() + 3600
	client := newTestS2Client(t, s3TestRPC(func(ctx context.Context, method string, input, out any) error {
		switch method {
		case businessSign:
			if req, ok := input.(S4FileState); ok && req["purpose"] == "file_manifest" {
				var m v1.S4PrivateFileManifest
				if err := s3TestReply(&m, req); err != nil {
					return err
				}
				return s3TestReply(out, S4FileState{"business_signature": s2Base64(ed25519.Sign(rpc.key, v1.S4FileManifestSigningText(&m)))})
			}
		case "file.get_policy", "file.list_cache", "file.list_transfers":
			return emptyTransferReply(method, out)
		case "file.sign_encryption_key_binding":
			return testFileBinding(t, identity, input, out)
		case "file.verify_peer_device_binding":
			b := input.(S4EncryptionKeyBinding)
			if b.Aud != s2TestOrigin || b.DeviceRef == "visitor" && b.DeviceAgePub != visitorPub {
				return &HelperRPCError{Code: -32017}
			}
			return s3TestReply(out, S4FileState{"verified": true, "master_key_fingerprint": fingerprint})
		case "file.put_key":
			mu.Lock()
			defer mu.Unlock()
			row := input.(S4FileState)
			keys[row["source_id"].(string)] = row
			return nil
		case "file.get_key":
			mu.Lock()
			defer mu.Unlock()
			return s3TestReply(out, keys[input.(S4SourceRef).SourceID])
		case "file.revoke_key":
			mu.Lock()
			defer mu.Unlock()
			row := input.(S4FileState)
			keys[row["source_id"].(string)] = S4FileState{"revoked": true, "content_id": row["content_id"]}
			return nil
		case "file.put_cache":
			return nil
		case "rooms.list":
			return &HelperRPCError{Code: -32001}
		}
		return rpc.Call(ctx, method, input, out)
	}), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/s2/spaceDepartures" {
			noS3Departures(t, w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/s4/deviceFileEncryptionKeys/s3-device":
			testWriteProto(t, w, &v1.GetDeviceFileEncryptionKeyResponse{Binding: own})
		case "/v1/s4/deviceFileEncryptionKeys":
			testWriteProto(t, w, &v1.BindFileEncryptionKeyResponse{Binding: readFileBinding(t, r)})
		case "/v1/s4/deviceFileEncryptionKeys/sibling":
			testWriteProto(t, w, &v1.GetDeviceFileEncryptionKeyResponse{Binding: &v1.S4FileEncryptionKeyBinding{DeviceRef: "sibling", DeviceAgePub: visitorPub, BoundAt: 1}})
		case "/v1/s4/deviceFileEncryptionKeys/visitor":
			pub := visitorPub
			if forged.Load() {
				pub = s2Digest([]byte("attacker"))
			}
			testWriteProto(t, w, &v1.GetDeviceFileEncryptionKeyResponse{Binding: &v1.S4FileEncryptionKeyBinding{DeviceRef: "visitor", DeviceAgePub: pub, BoundAt: 1}})
		case s4FileContentsPath:
			if _, err := io.Copy(w, r.Body); err != nil {
				t.Error(err)
				return
			}
		case "/v1/s4/privateFiles":
			var req v1.PublishPrivateFileRequest
			body, err := io.ReadAll(r.Body)
			if err != nil || protojson.Unmarshal(body, &req) != nil || req.Manifest == nil {
				t.Error("invalid manifest")
				return
			}
			manifest = req.Manifest
			testWriteProto(t, w, &v1.PublishPrivateFileResponse{Manifest: manifest})
		case "/v1/s4/fileSources":
			var req v1.CreateFileSourceRequest
			body, err := io.ReadAll(r.Body)
			if err != nil || protojson.Unmarshal(body, &req) != nil {
				t.Error("source body")
				return
			}
			source := "direct"
			if sources.Add(1) > 1 {
				source = "other"
			}
			testWriteProto(t, w, &v1.CreateFileSourceResponse{Source: &v1.S4FileSource{SourceId: source, ResourceRef: manifest.ResourceRef, Target: &v1.S4FileSource_VisitorDeviceRef{VisitorDeviceRef: req.GetVisitorDeviceRef()}}})
		case "/v1/s4/fileSources/direct", "/v1/s4/fileGrants/g":
			if r.Method != "DELETE" {
				t.Error("expected delete")
			}
			if _, err := io.WriteString(w, "{}"); err != nil {
				t.Error(err)
				return
			}
		default:
			g := &v1.S4FileGrant{
				GrantId: "g", VisitorDeviceRef: "visitor", VisitorDeviceAgePub: visitorPub, SourceId: "direct",
				ResourceRef: manifest.ResourceRef, ContentId: manifest.ContentId,
				Status: v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_PENDING,
			}
			switch r.URL.Path {
			case "/v1/s4/privateFiles/" + manifest.ResourceRef:
				if r.Method != "DELETE" {
					t.Error("expected close")
				}
				if _, err := io.WriteString(w, "{}"); err != nil {
					t.Error(err)
					return
				}
			case "/v1/s4/privateFiles/" + manifest.ResourceRef + "/grants":
				other := &v1.S4FileGrant{
					GrantId: "sibling-grant", VisitorDeviceRef: "sibling", SourceId: g.SourceId,
					ResourceRef: g.ResourceRef, ContentId: g.ContentId, Status: g.Status,
				}
				testWriteProto(t, w, &v1.ListFileGrantsResponse{Grants: []*v1.S4FileGrant{g, other}})
			case "/v1/s4/fileGrants/g:approve":
				approvals.Add(1)
				var a v1.S4FileGrantApproval
				body, err := io.ReadAll(r.Body)
				if err != nil || protojson.Unmarshal(body, &a) != nil || a.VisitorDeviceAgePub != visitorPub || a.HardExp != deadline {
					t.Error("approval body")
					return
				}
				envelope = a.KeyEnvelope
				g.Status = v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_APPROVED
				g.HardExp = deadline
				g.VisitorDeviceAgePub = visitorPub
				testWriteProto(t, w, &v1.ApproveFileGrantResponse{Grant: g})
			default:
				t.Error(r.URL.Path)
			}
		}
	})
	registerS3TestDevice(client, identity)
	core := new(S3Core)
	cfg := S4ChatConfig{CacheDir: t.TempDir()}
	var seeded string
	cfg.Publish = func(ctx context.Context, seed *S4Blocks) error { seeded = seed.ContentID(); return nil }
	c, err := core.OpenS4Chat(ctx, startS3TestSession(t, core, client, identity), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	path := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(path, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	card, err := c.PublishPrivateFileFromPath(ctx, path, S4PrivateFileTarget{Kind: "direct_file", VisitorDeviceRef: "visitor"})
	if err != nil || seeded == "" || !strings.HasPrefix(card.ResourceRef, "priv:") {
		t.Fatal(err, card)
	}
	if _, err := c.CreateFileSource(ctx, card.ResourceRef, S4PrivateFileTarget{Kind: "space_file", SpaceID: "space"}); err == nil {
		t.Fatal("cross-scope publication")
	}
	if _, err := c.ListFileGrants(ctx, card.ResourceRef, S3PageRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ApproveFileGrant(ctx, "sibling-grant", "sibling", deadline); err == nil || approvals.Load() != 0 {
		t.Fatal("approved another visitor for direct source")
	}
	forged.Store(true)
	if _, err := c.ApproveFileGrant(ctx, "g", "visitor", deadline); s3Reason(err) != "REASON_FILE_BINDING_PROOF_INVALID" || approvals.Load() != 0 {
		t.Fatal("replacement key accepted", err)
	}
	forged.Store(false)
	if _, err := c.ApproveFileGrant(ctx, "g", "visitor", deadline); err != nil {
		t.Fatal(err)
	}
	if err := c.RevokeFileGrant(ctx, "g"); err != nil {
		t.Fatal(err)
	}
	rejectRetarget := func() {
		t.Helper()
		before := sources.Load()
		_, err := c.CreateFileSource(ctx, card.ResourceRef, S4PrivateFileTarget{Kind: "direct_file", VisitorDeviceRef: "second"})
		if err != errInvalidS3Input || sources.Load() != before {
			t.Error("retargeted direct version", err)
		}
	}
	rejectRetarget()
	if err := c.RevokeFileSource(ctx, card.S4SourceRef); err != nil {
		t.Fatal(err)
	}
	c.Close()
	core = new(S3Core)
	c, err = core.OpenS4Chat(ctx, startS3TestSession(t, core, client, identity), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rejectRetarget()
	second, err := c.CreateFileSource(ctx, card.ResourceRef, S4PrivateFileTarget{Kind: "direct_file", VisitorDeviceRef: "visitor"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SaveFileToPath(ctx, card.S4SourceRef, filepath.Join(t.TempDir(), "revoked")); !IsS4PermitRevoked(err) {
		t.Fatal(err)
	}
	if err := c.SaveFileToPath(ctx, second.S4SourceRef, filepath.Join(t.TempDir(), "other")); err != nil {
		t.Fatal("unrelated source revoked", err)
	}
	if err := c.ClosePrivateFile(ctx, card.ResourceRef); err != nil {
		t.Fatal(err)
	}
	if err := c.SaveFileToPath(ctx, second.S4SourceRef, filepath.Join(t.TempDir(), "closed")); !IsS4PermitRevoked(err) {
		t.Fatal("closed version readable", err)
	}
	mu.Lock()
	sealed, err := base64.RawURLEncoding.DecodeString(envelope)
	mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	id, err := s4Identity(visitorKey.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := age.Decrypt(bytes.NewReader(sealed), sibling); err == nil {
		t.Fatal("sibling decrypted envelope")
	}
	reader, err := age.Decrypt(bytes.NewReader(sealed), id)
	if err != nil {
		t.Fatal(err)
	}
	var payload v1.S4KeyEnvelopePayload
	if err := json.NewDecoder(reader).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload != (v1.S4KeyEnvelopePayload{Version: 1, GrantID: "g", SourceID: "direct", ResourceRef: card.ResourceRef, ContentID: seeded, VisitorDeviceRef: "visitor", VisitorDeviceAgePub: visitorPub, FileKey: payload.FileKey}) {
		t.Fatal("envelope context")
	}
	key, ok := decodeS2Bytes(payload.FileKey, 32)
	data, err := os.ReadFile(filepath.Join(cfg.CacheDir, seeded+".age"))
	if !ok || err != nil {
		t.Fatal("missing ciphertext or key")
	}
	plain, err := DecryptS4Content(data, key)
	if err != nil || string(plain) != "private" {
		t.Fatal("wrong file key")
	}
}
