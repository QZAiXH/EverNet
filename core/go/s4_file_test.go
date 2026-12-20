package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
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
	pub, private, _ := ed25519.GenerateKey(rand.Reader)
	permit := S4Permit{ContentID: "df2322765ba6bda7380fcb5e83690f5d48b3af6e1ee9804e95af2ada549e0a26", HardExp: time.Now().Add(time.Hour)}
	permitToken := signS4Permit(private, permit)
	gate := NewS4FileGate(S4FileGateConfig{PermitPublicKey: pub})
	conn := &recordConn{}
	if err := gate.Admit(context.Background(), conn, permitToken, bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{1}, 20)); err == nil {
		t.Fatal("wrong infohash accepted")
	}
	if err := gate.Admit(context.Background(), conn, permitToken, bytes.Repeat([]byte{1}, 32), mustDecodeHex(permit.ContentID)[:20]); err != nil {
		t.Fatal(err)
	}
	expired := signS4Permit(private, S4Permit{ContentID: permit.ContentID, HardExp: time.Now().Add(-time.Second)})
	if err := gate.Admit(context.Background(), conn, expired, bytes.Repeat([]byte{1}, 32), mustDecodeHex(permit.ContentID)[:20]); err == nil {
		t.Fatal("expired permit accepted")
	}
}

func TestS4RevocationsFailClosedAfterStaleWindow(t *testing.T) {
	syncer := NewS4RevocationSynchronizer(S4RevocationConfig{StaleAfter: 20 * time.Millisecond})
	conn := &recordConn{}
	syncer.Track("content-a", conn)
	if err := syncer.Apply(S4RevocationEvent{ContentID: "content-b", Cursor: 1}); err != nil {
		t.Fatal(err)
	}
	if conn.closed {
		t.Fatal("connection closed for unrelated state update")
	}
	time.Sleep(30 * time.Millisecond)
	syncer.Enforce(time.Now())
	if !conn.closed {
		t.Fatal("stale synchronizer left connection open")
	}
}

type recordConn struct {
	net.Conn
	closed bool
}

func (c *recordConn) Close() error { c.closed = true; return nil }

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

func TestS4FileGateValidatesFrozenPoPAndFullBTHandshake(t *testing.T) {
	controlPub, controlKey, _ := ed25519.GenerateKey(rand.Reader)
	visitorPub, visitorKey, _ := ed25519.GenerateKey(rand.Reader)
	content := "df2322765ba6bda7380fcb5e83690f5d48b3af6e1ee9804e95af2ada549e0a26"
	now := time.Unix(1800000000, 0)
	token := signS4PermitForDevice(controlKey, content, visitorPub, now.Add(time.Minute), now.Add(time.Hour))
	gate := NewS4FileGate(S4FileGateConfig{PermitPublicKey: controlPub, SeederRef: "seeder-1", ContentIDs: map[string]struct{}{content: {}}, Now: func() time.Time { return now }})
	nonce := bytes.Repeat([]byte{7}, 32)
	pop := ed25519.Sign(visitorKey, v1.S4FilePoPSigningText("seeder-1", content, "priv:x", array32(nonce), token))
	handshake := make([]byte, 68)
	handshake[0] = 19
	copy(handshake[1:20], "BitTorrent protocol")
	copy(handshake[28:48], mustDecodeHex(content)[:20])
	if _, err := gate.AdmitFile(context.Background(), &recordConn{}, token, pop, nonce, handshake[28:48], "grant-1", "device-1"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateS4BTHandshake(handshake, content); err != nil {
		t.Fatal(err)
	}
	handshake[28] ^= 1
	if err := ValidateS4BTHandshake(handshake, content); err == nil {
		t.Fatal("accepted a different content id")
	}
}

func signS4PermitForDevice(key ed25519.PrivateKey, content string, device ed25519.PublicKey, exp, hard time.Time) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"typ":"evernet-file-permit-v1","alg":"Ed25519","kid":"test"}`))
	claims := map[string]any{"permit_id": "p", "mxid": "@u:x", "device_id": "D", "device_pub": base64.RawURLEncoding.EncodeToString(device), "resource_ref": "priv:x", "content_id": content, "source_id": "s", "issuer": "issuer", "aud": "file:priv:x", "exp": exp.Unix(), "hard_exp": hard.Unix(), "state_version": "1"}
	payload, _ := json.Marshal(claims)
	body := header + "." + base64.RawURLEncoding.EncodeToString(payload)
	return body + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(body)))
}
