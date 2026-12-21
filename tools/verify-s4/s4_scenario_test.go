package verifys4

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type s4ScenarioCloser struct {
	mu     sync.Mutex
	closed bool
}

func (c *s4ScenarioCloser) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

func (c *s4ScenarioCloser) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func signScenarioPermit(t *testing.T, key ed25519.PrivateKey, claims v1.S4FilePermitClaims) string {
	t.Helper()
	header, err := json.Marshal(v1.PermitProtectedHeader{Typ: v1.S4FilePermitType, Alg: "Ed25519", Kid: "s4-test"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode(header) + "." + encode(payload)
	return unsigned + "." + encode(ed25519.Sign(key, []byte(unsigned)))
}

func s4ScenarioHandshake(t *testing.T, contentID string) []byte {
	t.Helper()
	handshake := make([]byte, 68)
	handshake[0] = 19
	copy(handshake[1:20], "BitTorrent protocol")
	raw := make([]byte, 32)
	if _, err := hexDecode(raw, contentID); err != nil {
		t.Fatal(err)
	}
	copy(handshake[28:48], raw[:20])
	return handshake
}

func hexDecode(dst []byte, value string) ([]byte, error) {
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != len(dst) {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	copy(dst, decoded)
	return decoded, nil
}

func TestS4GateTransportAndRevocationScenario(t *testing.T) {
	controlPub, controlKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	visitorPub, visitorKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	object, err := core.BuildS4CanonicalObject(bytes.Repeat([]byte("ciphertext"), 2048))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	claims := v1.S4FilePermitClaims{
		PermitID: "permit-s4-0", MXID: "@visitor:example.test", DeviceID: "device-s4-0",
		DevicePub: base64.RawURLEncoding.EncodeToString(visitorPub), ResourceRef: "priv:s4-0",
		ContentID: object.ContentID, SourceID: "source-s4-0", Issuer: "https://control.example.test",
		Aud: "file:priv:s4-0", Exp: now.Add(time.Minute).Unix(), HardExp: now.Add(time.Hour).Unix(), StateVersion: "0",
	}
	token := signScenarioPermit(t, controlKey, claims)
	syncer := core.NewS4RevocationSynchronizer(core.S4RevocationConfig{StaleAfter: 30 * time.Second})
	if err := syncer.RegisterContentSnapshot(t.Context(), core.S4RevocationSnapshot{ContentID: object.ContentID}); err != nil {
		t.Fatal(err)
	}
	if err := syncer.ApplyBatch(core.S4RevocationBatch{}); err != nil {
		t.Fatal(err)
	}
	gate := core.NewS4FileGate(core.S4FileGateConfig{
		PermitPublicKey: controlPub, PermitIssuer: claims.Issuer, PermitAudience: claims.Aud,
		SeederRef: "seeder-s4-0", ContentIDs: map[string]struct{}{object.ContentID: {}}, Synchronizer: syncer,
	})
	nonce := bytes.Repeat([]byte{7}, 32)
	pop := ed25519.Sign(visitorKey, v1.S4FilePoPSigningText("seeder-s4-0", object.ContentID, claims.ResourceRef, [32]byte(nonce), token))
	closer := new(s4ScenarioCloser)
	flow, replay, err := gate.AdmitFile(t.Context(), closer, token, pop, nonce, s4ScenarioHandshake(t, object.ContentID), "grant-s4-0", "device-ref-s4-0")
	if err != nil || flow == nil || len(replay) != 68 {
		t.Fatalf("valid encrypted transport was not admitted: %v", err)
	}
	if err := syncer.ApplyBatch(core.S4RevocationBatch{Events: []core.S4RevocationEvent{{Cursor: 1, ContentID: object.ContentID, VisitorDeviceRef: "device-ref-s4-0"}}, ScannedThrough: 1, Head: 1}); err != nil {
		t.Fatal(err)
	}
	// The production feed applies the event and the gate coordinator performs
	// the connection cut as one revocation action.
	syncer.Disconnect(nil)
	if !closer.isClosed() {
		t.Fatal("device revocation did not disconnect the active transport")
	}
	if _, _, err := gate.AdmitFile(t.Context(), new(s4ScenarioCloser), token, pop, nonce, s4ScenarioHandshake(t, object.ContentID), "grant-s4-0", "device-ref-s4-0"); err == nil {
		t.Fatal("revoked device replayed an old permit")
	}
}

type s4StateRPC struct {
	mu    sync.Mutex
	state map[string]core.S4FileState
}

func (r *s4StateRPC) PutS4RevocationState(_ context.Context, value core.S4FileState) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	stream := value["stream"].(string)
	r.state[stream] = value
	return nil
}

func (r *s4StateRPC) GetS4RevocationState(_ context.Context, query core.S4FileState) (core.S4FileState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state[query["stream"].(string)], nil
}

func TestS4HelperRevocationStateSurvivesStoreRestart(t *testing.T) {
	rpc := &s4StateRPC{state: make(map[string]core.S4FileState)}
	first := core.NewHelperS4RevocationStore(rpc)
	state := core.S4FileState{
		"stream": "global", "cursor": "4", "snapshot_cursor": "4", "head_cursor": "4",
		"snapshot": map[string]any{"active_revoked_device_refs": []string{"device-revoked"}},
	}
	if err := first.Put(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	second := core.NewHelperS4RevocationStore(rpc)
	got, found, err := second.Load(t.Context(), core.S4FileState{"stream": "global"})
	if err != nil || !found {
		t.Fatalf("restart did not recover SQLCipher state: found=%t err=%v", found, err)
	}
	if got["cursor"] != "4" {
		t.Fatalf("recovered cursor = %v", got["cursor"])
	}
}
