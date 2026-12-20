package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net"
	"testing"
	"time"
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
	permit := S4Permit{ContentID: "content-a", HardExp: time.Now().Add(time.Hour)}
	permitToken := signS4Permit(private, permit)
	gate := NewS4FileGate(S4FileGateConfig{PermitPublicKey: pub})
	conn := &recordConn{}
	if err := gate.Admit(context.Background(), conn, permitToken, bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{1}, 20)); err == nil {
		t.Fatal("wrong infohash accepted")
	}
	if err := gate.Admit(context.Background(), conn, permitToken, bytes.Repeat([]byte{1}, 32), infohash20("content-a")); err != nil {
		t.Fatal(err)
	}
	expired := signS4Permit(private, S4Permit{ContentID: "content-a", HardExp: time.Now().Add(-time.Second)})
	if err := gate.Admit(context.Background(), conn, expired, bytes.Repeat([]byte{1}, 32), infohash20("content-a")); err == nil {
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

func infohash20(content string) []byte { h := sha256.Sum256([]byte(content)); return h[:20] }

func signS4Permit(key ed25519.PrivateKey, permit S4Permit) string {
	payload := []byte(permit.ContentID + "\n" + permit.HardExp.UTC().Format(time.RFC3339Nano))
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, payload))
}
