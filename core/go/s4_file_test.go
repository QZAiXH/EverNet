package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestS4MerkleProofsSupportSmallAndMultiBlockFiles(t *testing.T) {
	for _, data := range [][]byte{bytes.Repeat([]byte("a"), 1), bytes.Repeat([]byte("b"), 16*1024), bytes.Repeat([]byte("c"), 16*1024+1), bytes.Repeat([]byte("d"), 3*16*1024+7)} {
		tree, err := BuildS4MerkleTree(data)
		if err != nil {
			t.Fatal(err)
		}
		if len(tree.Leaves()) == 0 {
			t.Fatal("missing leaves")
		}
		for i := range tree.Leaves() {
			proof, err := tree.Proof(i)
			if err != nil {
				t.Fatal(err)
			}
			if !VerifyS4MerkleProof(tree.Root(), proof) {
				t.Fatalf("proof %d did not verify for %d bytes", i, len(data))
			}
			proof.Leaf[0] ^= 1
			if VerifyS4MerkleProof(tree.Root(), proof) {
				t.Fatal("tampered proof verified")
			}
		}
	}
}

func TestS4CanonicalObjectMatchesProtocolVector(t *testing.T) {
	data, err := os.ReadFile("../../protocol/testdata/s4-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Canonical json.RawMessage `json:"canonical_info"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Ciphertext string `json:"ciphertext"`
		Info       string `json:"info_b64"`
		Infohash   string `json:"infohash_20_hex"`
	}
	if err := json.Unmarshal(raw.Canonical, &vector); err != nil {
		t.Fatal(err)
	}
	var content v1.S4FileContent
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw.Canonical, &content); err != nil {
		t.Fatal(err)
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(vector.Ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	object, err := BuildS4CanonicalObject(ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	wantInfo, err := base64.RawURLEncoding.DecodeString(vector.Info)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(object.CanonicalInfo, wantInfo) || object.ContentID != content.GetContentId() {
		t.Fatal("canonical object differs from protocol vector")
	}
	wantHash, err := hex.DecodeString(content.GetContentId())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(object.Infohash20[:], wantHash[:20]) || hex.EncodeToString(object.Infohash20[:]) != vector.Infohash {
		t.Fatal("infohash is not raw content_id[:20]")
	}
}

func TestS4AgeBlobRoundTripUsesControlledOutput(t *testing.T) {
	dir := t.TempDir()
	plaintext := []byte("secret attachment")
	path, err := EncryptS4Blob(dir, bytes.NewReader(plaintext))
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecryptS4Blob(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("got %q", got)
	}
}

func TestS4FileGateRejectsWrongHandshakeAndExpiredPermit(t *testing.T) {
	controlPub, controlKey, _ := ed25519.GenerateKey(rand.Reader)
	visitorPub, visitorKey, _ := ed25519.GenerateKey(rand.Reader)
	content := "df2322765ba6bda7380fcb5e83690f5d48b3af6e1ee9804e95af2ada549e0a26"
	now := time.Now()
	token := signS4PermitForDevice(controlKey, content, visitorPub, now.Add(time.Minute), now.Add(time.Hour))
	syncer := readyS4TestSynchronizer(t, content)
	gate := NewS4FileGate(S4FileGateConfig{PermitPublicKey: controlPub, PermitIssuer: "issuer", SeederRef: "seeder", ContentIDs: map[string]struct{}{content: {}}, Now: time.Now, Synchronizer: syncer})
	nonce := bytes.Repeat([]byte{1}, 32)
	pop := ed25519.Sign(visitorKey, v1.S4FilePoPSigningText("seeder", content, "priv:x", array32(nonce), token))
	handshake := mustDecodeHex(content)
	if _, replay, err := gate.AdmitFile(context.Background(), &recordConn{}, token, pop, nonce, handshake, "grant", "visitor"); err != nil || !bytes.Equal(replay, handshake) {
		t.Fatalf("valid admission failed or changed handshake: %v", err)
	}
	if _, _, err := gate.AdmitFile(context.Background(), &recordConn{}, token, nil, nonce, handshake, "grant", "visitor"); err == nil {
		t.Fatal("empty file_pop accepted")
	}
	for _, pair := range [][2]string{{"forged", "visitor"}, {"grant", "forged"}} {
		if _, _, err := gate.AdmitFile(t.Context(), &recordConn{}, token, pop, nonce, handshake, pair[0], pair[1]); err == nil {
			t.Fatal("identity override")
		}
	}
	wrong := append([]byte(nil), handshake...)
	wrong[28] ^= 1
	if _, _, err := gate.AdmitFile(context.Background(), &recordConn{}, token, pop, nonce, wrong, "grant", "visitor"); err == nil {
		t.Fatal("wrong handshake accepted")
	}
	if _, _, err := gate.AdmitFile(context.Background(), &recordConn{}, token, pop, nonce, handshake[:31], "grant", "visitor"); err == nil {
		t.Fatal("short handshake accepted")
	}
	badIssuer := signS4PermitForDeviceWithAudience(controlKey, content, visitorPub, now.Add(time.Minute), now.Add(time.Hour), "other-issuer", "file:priv:x")
	if _, _, err := gate.AdmitFile(context.Background(), &recordConn{}, badIssuer, pop, nonce, handshake, "grant", "visitor"); err == nil {
		t.Fatal("permit from another issuer accepted")
	}
	badAudience := signS4PermitForDeviceWithAudience(controlKey, content, visitorPub, now.Add(time.Minute), now.Add(time.Hour), "issuer", "file:other")
	if _, _, err := gate.AdmitFile(context.Background(), &recordConn{}, badAudience, pop, nonce, handshake, "grant", "visitor"); err == nil {
		t.Fatal("permit with another audience accepted")
	}
}

func TestS4FileGateHardExpirySurvivesCallerCancellation(t *testing.T) {
	controlPub, controlKey, _ := ed25519.GenerateKey(rand.Reader)
	visitorPub, visitorKey, _ := ed25519.GenerateKey(rand.Reader)
	content := "df2322765ba6bda7380fcb5e83690f5d48b3af6e1ee9804e95af2ada549e0a26"
	now := time.Unix(time.Now().Unix(), 0)
	token := signS4PermitForDevice(controlKey, content, visitorPub, now.Add(time.Second), now.Add(2*time.Second))
	syncer := readyS4TestSynchronizer(t, content)
	gate := NewS4FileGate(S4FileGateConfig{PermitPublicKey: controlPub, PermitIssuer: "issuer", SeederRef: "seeder", ContentIDs: map[string]struct{}{content: {}}, Now: time.Now, Synchronizer: syncer})
	nonce := bytes.Repeat([]byte{2}, 32)
	pop := ed25519.Sign(visitorKey, v1.S4FilePoPSigningText("seeder", content, "priv:x", array32(nonce), token))
	handshake := mustDecodeHex(content)
	conn := &expiryConn{recordConn: recordConn{}, done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	if _, _, err := gate.AdmitFile(ctx, conn, token, pop, nonce, handshake, "grant", "visitor"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-conn.done:
	case <-time.After(3 * time.Second):
		t.Fatal("hard_exp did not close connection after caller cancellation")
	}
}

func TestS4RevocationsFailClosedAfterStaleWindow(t *testing.T) {
	syncer := NewS4RevocationSynchronizer(S4RevocationConfig{StaleAfter: 20 * time.Millisecond})
	id := s2Digest(nil)
	if err := syncer.RegisterContentSnapshot(t.Context(), S4RevocationSnapshot{ContentID: id}); err != nil {
		t.Fatal(err)
	}
	if err := syncer.ApplyBatch(S4RevocationBatch{}); err != nil {
		t.Fatal(err)
	}
	conn := new(s4SyncTestCloser)
	release, err := syncer.Admit(t.Context(), &S4FileConnection{ContentID: id, HardExp: time.Now().Add(time.Minute), conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 1, Head: 1, Events: []S4RevocationEvent{{Cursor: 1, Domain: "network", SourceID: "B", SourceKind: "direct_share", Reason: v1.Reason_REASON_SOURCE_REVOKED}}}); err != nil {
		t.Fatal(err)
	}
	if conn.isClosed() {
		t.Fatal("unrelated event interrupted flow")
	}
	time.Sleep(30 * time.Millisecond)
	syncer.Enforce(time.Now())
	if !conn.isClosed() {
		t.Fatal("expired proof left flow open")
	}
}

type recordConn struct {
	net.Conn
	closed bool
}

func (c *recordConn) Close() error { c.closed = true; return nil }

type expiryConn struct {
	recordConn
	done chan struct{}
}

func readyS4TestSynchronizer(t *testing.T, content string) *S4RevocationSynchronizer {
	t.Helper()
	syncer := NewS4RevocationSynchronizer(S4RevocationConfig{})
	if err := syncer.RegisterContentSnapshot(t.Context(), S4RevocationSnapshot{ContentID: content}); err != nil {
		t.Fatal(err)
	}
	if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
		t.Fatal(err)
	}
	return syncer
}

func (c *expiryConn) Close() error {
	_ = c.recordConn.Close()
	close(c.done)
	return nil
}

func signS4Permit(key ed25519.PrivateKey, permit S4Permit) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"typ":"evernet-file-permit-v1","alg":"Ed25519","kid":"test"}`))
	claims := []byte(`{"permit_id":"p","mxid":"@u:x","device_id":"D","device_pub":"x","resource_ref":"priv:x","content_id":"` + permit.ContentID + `","source_id":"s","issuer":"https://control.example.test","aud":"file:priv:x","exp":1800000000,"hard_exp":1800003600,"state_version":"1"}`)
	// The test only needs a valid compact JWS. The gate compares the raw content ID bytes.
	if permit.HardExp.Before(time.Now()) {
		claims = []byte(strings.Replace(string(claims), `"exp":1800000000,"hard_exp":1800003600`, `"exp":1,"hard_exp":1`, 1))
	}
	body := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	return body + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(body)))
}

func mustDecodeHex(value string) []byte {
	decoded, err := hex.DecodeString(value)
	if err != nil {
		panic(err)
	}
	return decoded
}

func TestS4FileGateValidatesFrozenPoPAndFullContentID(t *testing.T) {
	controlPub, controlKey, _ := ed25519.GenerateKey(rand.Reader)
	visitorPub, visitorKey, _ := ed25519.GenerateKey(rand.Reader)
	content := "df2322765ba6bda7380fcb5e83690f5d48b3af6e1ee9804e95af2ada549e0a26"
	now := time.Unix(1800000000, 0)
	token := signS4PermitForDevice(controlKey, content, visitorPub, now.Add(time.Minute), now.Add(time.Hour))
	syncer := readyS4TestSynchronizer(t, content)
	gate := NewS4FileGate(S4FileGateConfig{PermitPublicKey: controlPub, PermitIssuer: "issuer", SeederRef: "seeder-1", ContentIDs: map[string]struct{}{content: {}}, Now: func() time.Time { return now }, Synchronizer: syncer})
	nonce := bytes.Repeat([]byte{7}, 32)
	pop := ed25519.Sign(visitorKey, v1.S4FilePoPSigningText("seeder-1", content, "priv:x", array32(nonce), token))
	handshake := mustDecodeHex(content)
	if _, replay, err := gate.AdmitFile(context.Background(), &recordConn{}, token, pop, nonce, handshake, "grant", "visitor"); err != nil || !bytes.Equal(replay, handshake) {
		t.Fatal(err)
	}
	if err := ValidateS4ContentID(handshake, content); err != nil {
		t.Fatal(err)
	}
	handshake[28] ^= 1
	if err := ValidateS4ContentID(handshake, content); err == nil {
		t.Fatal("accepted a different content id")
	}
}

func signS4PermitForDevice(key ed25519.PrivateKey, content string, device ed25519.PublicKey, exp, hard time.Time) string {
	return signS4PermitForDeviceWithAudience(key, content, device, exp, hard, "issuer", "file:priv:x")
}

func signS4PermitForDeviceWithAudience(key ed25519.PrivateKey, content string, device ed25519.PublicKey, exp, hard time.Time, issuer, aud string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"typ":"evernet-file-permit-v1","alg":"Ed25519","kid":"test"}`))
	claims := map[string]any{"visitor_device_ref": "visitor", "grant_id": "grant", "permit_id": "p", "mxid": "@u:x", "device_id": "D", "device_pub": base64.RawURLEncoding.EncodeToString(device), "resource_ref": "priv:x", "content_id": content, "source_id": "s", "issuer": issuer, "aud": aud, "exp": exp.Unix(), "hard_exp": hard.Unix(), "state_version": "1"}
	payload, _ := json.Marshal(claims)
	body := header + "." + base64.RawURLEncoding.EncodeToString(payload)
	return body + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(body)))
}

func TestS4ZeroSubtrees(t *testing.T) {
	tree, err := BuildS4MerkleTree(make([]byte, 5*s4MerkleBlockSize))
	if err != nil {
		t.Fatal(err)
	}
	p, err := tree.Proof(4)
	if err != nil || p.Siblings[0] != ([32]byte{}) || p.Siblings[1] != sha256.Sum256(make([]byte, 64)) || !VerifyS4MerkleProof(tree.Root(), p) {
		t.Fatal("missing Z0 or Z1")
	}
	p.Siblings[1] = [32]byte{}
	if VerifyS4MerkleProof(tree.Root(), p) {
		t.Fatal("accepted Z0 for Z1")
	}
}

func TestS4AgeVector(t *testing.T) {
	data, err := os.ReadFile("../../protocol/testdata/s4-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Info     struct{ Ciphertext string } `json:"canonical_info"`
		Envelope struct {
			Plaintext struct {
				Key string `json:"file_key"`
			}
		} `json:"key_envelope"`
	}
	if err = json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	decode := base64.RawURLEncoding.DecodeString
	key, err := decode(v.Envelope.Plaintext.Key)
	if err != nil || len(key) != 32 {
		t.Fatal("key", len(key), err)
	}
	ct, err := decode(v.Info.Ciphertext)
	if err != nil || len(ct) == 0 {
		t.Fatal("ciphertext", len(ct), err)
	}
	plain, err := DecryptS4Content(ct, key)
	if err != nil || string(plain) != "EverNet S4 demo\n" {
		t.Fatal(err)
	}
}
