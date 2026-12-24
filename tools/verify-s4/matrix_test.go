package verifys4

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

type matrixServer struct {
	base     string
	password string
	http     *http.Client
}

type device struct {
	MXID     string `json:"user_id"`
	ID       string `json:"device_id"`
	Token    string `json:"access_token"`
	matrix   ed25519.PrivateKey
	business ed25519.PrivateKey
	curve    *ecdh.PrivateKey
}

func newMatrixServer(base string) *matrixServer {
	return &matrixServer{base: base, password: randomHex(24), http: &http.Client{
		Transport: &http.Transport{}, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (m *matrixServer) post(t *testing.T, ctx context.Context, path, token string, body any) (int, []byte) {
	t.Helper()
	data, err := json.Marshal(body)
	require(t, "encode Matrix request "+path, err)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, m.base+"/_matrix/client/v3"+path, bytes.NewReader(data))
	require(t, "create Matrix request "+path, err)
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := m.http.Do(request)
	require(t, "send Matrix request "+path, err)
	defer response.Body.Close()
	data, err = io.ReadAll(io.LimitReader(response.Body, 1<<20))
	require(t, "read Matrix response "+path, err)
	return response.StatusCode, data
}

func matrixSession(t *testing.T, data []byte) string {
	t.Helper()
	var result struct{ Session string }
	require(t, "decode Matrix UIAA", json.Unmarshal(data, &result))
	if result.Session == "" {
		t.Fatal("missing Matrix UIAA session")
	}
	return result.Session
}

func (m *matrixServer) register(t *testing.T, ctx context.Context, username, id string) *device {
	t.Helper()
	body := map[string]any{"username": username, "password": m.password, "device_id": id}
	status, data := m.post(t, ctx, "/register", "", body)
	if status == http.StatusUnauthorized {
		body["auth"] = map[string]string{"type": "m.login.dummy", "session": matrixSession(t, data)}
		status, data = m.post(t, ctx, "/register", "", body)
	}
	return matrixDevice(t, id, status, data)
}

func (m *matrixServer) login(t *testing.T, ctx context.Context, mxid, id string) *device {
	t.Helper()
	status, data := m.post(t, ctx, "/login", "", m.passwordAuth(mxid, map[string]string{"device_id": id}))
	result := matrixDevice(t, id, status, data)
	if result.MXID != mxid {
		t.Fatal("Matrix login did not belong to the expected account")
	}
	return result
}

func (m *matrixServer) passwordAuth(mxid string, extras map[string]string) map[string]any {
	auth := map[string]any{
		"type": "m.login.password", "password": m.password,
		"identifier": map[string]string{"type": "m.id.user", "user": mxid},
	}
	for key, value := range extras {
		auth[key] = value
	}
	return auth
}

func matrixDevice(t *testing.T, id string, status int, data []byte) *device {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("Matrix register/login returned HTTP %d", status)
	}
	result := new(device)
	require(t, "decode Matrix device credentials", json.Unmarshal(data, result))
	if result.MXID == "" || result.ID != id || result.Token == "" {
		t.Fatal("incomplete Matrix device credentials")
	}
	result.matrix, result.business = newSigningKey(t), newSigningKey(t)
	curve, err := ecdh.X25519().GenerateKey(rand.Reader)
	require(t, "generate Matrix device curve key", err)
	result.curve = curve
	return result
}

func newSigningKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require(t, "generate Ed25519 key", err)
	return key
}

func matrixPublic(key ed25519.PrivateKey) string {
	return base64.RawStdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
}

func matrixSign(t *testing.T, object map[string]any, mxid, name string, key ed25519.PrivateKey) map[string]any {
	t.Helper()
	raw, err := json.Marshal(object)
	require(t, "encode Matrix signed object", err)
	signed := make(map[string]any, len(object)+1)
	for field, value := range object {
		signed[field] = value
	}
	signed["signatures"] = map[string]map[string]string{
		mxid: {name: base64.RawStdEncoding.EncodeToString(ed25519.Sign(key, raw))},
	}
	return signed
}

func (d *device) matrixKeys() map[string]any {
	return map[string]any{
		"user_id": d.MXID, "device_id": d.ID, "algorithms": []string{"m.olm.v1.curve25519-aes-sha2", "m.megolm.v1.aes-sha2"},
		"keys": map[string]string{
			"ed25519:" + d.ID:    matrixPublic(d.matrix),
			"curve25519:" + d.ID: base64.RawStdEncoding.EncodeToString(d.curve.PublicKey().Bytes()),
		},
	}
}

func (m *matrixServer) uploadDevice(t *testing.T, ctx context.Context, d *device) {
	t.Helper()
	keys := matrixSign(t, d.matrixKeys(), d.MXID, "ed25519:"+d.ID, d.matrix)
	status, _ := m.post(t, ctx, "/keys/upload", d.Token, map[string]any{"device_keys": keys})
	if status != http.StatusOK {
		t.Fatalf("upload Matrix device keys: HTTP %d", status)
	}
}

func (m *matrixServer) crossSign(t *testing.T, ctx context.Context, owner *device, devices ...*device) string {
	t.Helper()
	master, self := newSigningKey(t), newSigningKey(t)
	crossKey := func(key ed25519.PrivateKey, usage string) map[string]any {
		pub := matrixPublic(key)
		return map[string]any{"user_id": owner.MXID, "usage": []string{usage}, "keys": map[string]string{"ed25519:" + pub: pub}}
	}
	body := map[string]any{
		"master_key":       matrixSign(t, crossKey(master, "master"), owner.MXID, "ed25519:"+owner.ID, owner.matrix),
		"self_signing_key": matrixSign(t, crossKey(self, "self_signing"), owner.MXID, "ed25519:"+matrixPublic(master), master),
	}
	status, data := m.post(t, ctx, "/keys/device_signing/upload", owner.Token, body)
	if status == http.StatusUnauthorized {
		body["auth"] = m.passwordAuth(owner.MXID, map[string]string{"session": matrixSession(t, data)})
		status, _ = m.post(t, ctx, "/keys/device_signing/upload", owner.Token, body)
	}
	if status != http.StatusOK {
		t.Fatalf("upload Matrix cross-signing keys: HTTP %d", status)
	}
	signed := make(map[string]any)
	for _, d := range append([]*device{owner}, devices...) {
		signed[d.ID] = matrixSign(t, d.matrixKeys(), d.MXID, "ed25519:"+matrixPublic(self), self)
	}
	status, data = m.post(t, ctx, "/keys/signatures/upload", owner.Token, map[string]any{owner.MXID: signed})
	var result struct{ Failures map[string]any }
	if status != http.StatusOK || json.Unmarshal(data, &result) != nil || result.Failures == nil || len(result.Failures) != 0 {
		t.Fatalf("upload Matrix device cross-signatures: HTTP %d or rejected signatures", status)
	}
	return digest(master.Public().(ed25519.PublicKey))
}

type deviceSigner struct {
	device
}

func encode(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

func text(value string) string { return encode([]byte(value)) }

func (d *deviceSigner) Call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	devicePub := encode(d.business.Public().(ed25519.PublicKey))
	reply := map[string]string{}
	switch method {
	case "business.getPublicKey":
		reply = map[string]string{"mxid": d.MXID, "device_id": d.ID, "device_pub": devicePub}
	case "business.signRegistrationChallenge":
		var challenge struct {
			Audience string `json:"aud"`
			ID       string `json:"challenge_id"`
			Nonce    string `json:"nonce"`
			Expires  uint64 `json:"expires_at"`
			Digest   string `json:"operation_digest"`
		}
		if err := transcode(params, &challenge); err != nil {
			return err
		}
		payload := []byte(strings.Join([]string{"evernet.s2.registration.v1", text(challenge.Audience), text(challenge.ID),
			challenge.Nonce, strconv.FormatUint(challenge.Expires, 10), challenge.Digest, text(d.MXID), text(d.ID), devicePub, ""}, "\n"))
		reply["matrix_signature"] = encode(ed25519.Sign(d.matrix, payload))
		reply["business_signature"] = encode(ed25519.Sign(d.business, payload))
	case "business.sign":
		signature, err := d.sign(params)
		if err != nil {
			return err
		}
		reply["business_signature"] = signature
	default:
		return errors.New("unexpected device signing RPC")
	}
	return transcode(reply, result)
}

func (d *deviceSigner) sign(params any) (string, error) {
	var request struct {
		Purpose   string `json:"purpose"`
		Audience  string `json:"aud"`
		Resource  string `json:"resource_ref"`
		Method    string `json:"method"`
		Path      string `json:"path_and_query"`
		Body      string `json:"body_sha256"`
		Timestamp int64  `json:"timestamp"`
		HTTPNonce string `json:"nonce"`
	}
	if err := transcode(params, &request); err != nil {
		return "", err
	}
	switch request.Purpose {
	case "control_request":
		payload := []byte(strings.Join([]string{"evernet.s2.control-request.v1", text(request.Audience), text(d.MXID),
			text(d.ID), request.Method, text(request.Path), request.Body, strconv.FormatInt(request.Timestamp, 10), request.HTTPNonce, ""}, "\n"))
		return encode(ed25519.Sign(d.business, payload)), nil
	default:
		return "", errors.New("unexpected device signature purpose")
	}
}

func transcode(input, result any) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, result)
}
func newClient(t *testing.T, origin string, signer *deviceSigner) *core.S2Client {
	t.Helper()
	client, err := core.NewS2Client(origin, signer, 10*time.Second)
	require(t, "create production S2 client", err)
	t.Cleanup(client.Close)
	return client
}
func register(t *testing.T, ctx context.Context, client *core.S2Client) *v1.RegisterDeviceResponse {
	t.Helper()
	result, err := client.RegisterDevice(ctx)
	require(t, "register S2 device with real Matrix and business signatures", err)
	return result
}
func require(t *testing.T, op string, err error) {
	t.Helper()
	if err != nil {
		if failure, ok := err.(*core.HTTPError); ok {
			t.Fatalf("%s: HTTP %d reason=%s", op, failure.StatusCode, failure.Reason)
		}
		t.Fatalf("%s: %v", op, err)
	}
}

type participant struct {
	*device
	*core.S2Client
	ref string
}

func (f *fixture) account(t *testing.T, n int) []*participant {
	ctx := t.Context()
	m := f.matrix
	ds := []*device{m.register(t, ctx, "s4"+randomHex(8), "A")}
	for len(ds) < n {
		ds = append(ds, m.login(t, ctx, ds[0].MXID, "B"))
	}
	for _, d := range ds {
		m.uploadDevice(t, ctx, d)
		f.samples = append(f.samples, []byte(d.Token))
	}
	m.crossSign(t, ctx, ds[0], ds[1:]...)
	var out []*participant
	for _, d := range ds {
		c := newClient(t, f.origin, &deviceSigner{device: *d})
		ref := register(t, ctx, c).GetDevice().GetDeviceRef()
		age, err := ecdh.X25519().GenerateKey(rand.Reader)
		require(t, "age key", err)
		b := &v1.S4FileEncryptionKeyBinding{Mxid: d.MXID, DeviceId: d.ID, DeviceRef: ref, DevicePub: encode(d.business.Public().(ed25519.PublicKey)), DeviceAgePub: encode(age.PublicKey().Bytes()), BoundAt: time.Now().Unix()}
		msg := v1.S4FileEncryptionKeySigningText(f.origin, b)
		b.MatrixSignature = encode(ed25519.Sign(d.matrix, msg))
		b.BusinessSignature = encode(ed25519.Sign(d.business, msg))
		_, err = c.BindFileEncryptionKey(ctx, b)
		require(t, "bind file key", err)
		out = append(out, &participant{d, c, ref})
	}
	return out
}
