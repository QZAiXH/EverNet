package bootstrap

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

// Exercise the desktop session and real S4Chat with local substitutes for
// the external control plane, Matrix helper and user dialog choices.
type feedFixture struct {
	start         func(*BootstrapBridge)
	binding       *v1.S4FileEncryptionKeyBinding
	permitPub     string
	handle        func(http.ResponseWriter, *http.Request) bool
	helper        func(string, map[string]any, map[string]any) error
	fail          chan struct{}
	failed        atomic.Bool
	withdrawn     atomic.Bool
	registrations atomic.Int32
}

func fileTestSession(t *testing.T, feed *feedFixture) (*BootstrapBridge, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("EVERNET_DATA_DIR", dir)
	var photo bytes.Buffer
	if err := png.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 12, 10))); err != nil {
		t.Fatal(err)
	}
	wave := append([]byte("RIFF\x64\x1f\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x40\x1f\x00\x00\x01\x00\x08\x00data\x40\x1f\x00\x00"), bytes.Repeat([]byte{128}, 8000)...)
	choices := make(chan string, 4)
	for i, data := range [][]byte{photo.Bytes(), []byte("file contents"), wave, photo.Bytes()} {
		path := filepath.Join(dir, []string{"picture.png", "sample.txt", "sound.wav", "unused.png"}[i])
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		choices <- path
	}
	close(choices)
	encode := base64.RawURLEncoding.EncodeToString
	binding, permitPub := feed.binding, feed.permitPub
	if binding == nil {
		permitPub = encode(make([]byte, 32))
		binding = &v1.S4FileEncryptionKeyBinding{DeviceId: "fixture", DeviceRef: "fixture", Mxid: "@fixture:matrix.example", DevicePub: permitPub, DeviceAgePub: permitPub}
	}
	device, ref, mxid := binding.DeviceId, binding.DeviceRef, binding.Mxid
	pub := binding.DevicePub
	signature := encode(make([]byte, 64))

	digest := sha256.Sum256([]byte("evernet.s2.register-device.v1\n" + encode([]byte(mxid)) + "\n" + encode([]byte(device)) + "\n" + pub + "\n"))
	var sources atomic.Uint32
	var published, bound atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/protojson")
		if feed.handle != nil && feed.handle(w, r) {
			return
		}
		switch r.URL.Path {
		case "/v1/s2/registrationChallenges":
			fmt.Fprintf(w, `{"challenge":{"aud":"https://%s","challengeId":"id","mxid":"%s","deviceId":"%s","devicePub":"%s","operationDigest":"%s","nonce":"%s","expiresAt":"%d"}}`, r.Host, mxid, device, pub, encode(digest[:]), pub, time.Now().Unix()+60)
		case "/v1/s2/devices":
			fmt.Fprintf(w, `{"device":{"deviceRef":"%s","mxid":"%s","deviceId":"%s","devicePub":"%s"}}`, ref, mxid, device, pub)
		case "/v1/s4/deviceFileEncryptionKeys/" + ref:
			http.Error(w, `{"reason":"REASON_NOT_FOUND"}`, 404)
		case "/v1/s4/deviceFileEncryptionKeys":
			var request struct{ Binding json.RawMessage }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Binding) == 0 {
				t.Error("missing binding")
				w.WriteHeader(400)
				return
			}
			bound.Store(true)
			fmt.Fprintf(w, `{"binding":%s}`, request.Binding)
		case "/v1/s2/permitSigningKeys":
			if !bound.Load() {
				t.Error("file session opened before binding")
			}
			fmt.Fprintf(w, `{"issuer":"https://%s","keys":[{"alg":"Ed25519","kid":"key","publicKey":"%s"}]}`, r.Host, permitPub)
		case "/v1/s4/fileContents":
			if _, err := io.Copy(w, r.Body); err != nil {
				t.Error(err)
			}
		case "/v1/s4/chatAttachmentSources":
			fmt.Fprintf(w, `{"sourceId":"src%d","sourceSecret":"%s","uploadTicket":"ticket"}`, sources.Add(1), pub)
		case "/v1/s5/revocations/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			if feed.failed.Load() {
				<-r.Context().Done()
				return
			}
			select {
			case <-feed.fail:
			case <-r.Context().Done():
			}
		case "/v1/s5/revocations":
			select {
			case <-feed.fail:
				if !feed.failed.Load() {
					fmt.Fprint(w, `{"batch":{"events":[],"scannedThroughCursor":"1","headCursor":"1"}}`)
					return
				}
			default:
			}
			fmt.Fprint(w, `{"batch":{"events":[],"scannedThroughCursor":"0","headCursor":"0"}}`)
		case "/v1/s4/seeders/seed":
			feed.withdrawn.Store(true)
			fmt.Fprint(w, "{}")
		case "/v1/s4/seederChallenges":
			var challenge struct{ ContentID string }
			if err := json.NewDecoder(r.Body).Decode(&challenge); err != nil {
				t.Error(err)
			}
			fmt.Fprintf(w, `{"challengeId":"id","contentId":"%s","nonce":"%s","blockIndex":"0"}`, challenge.ContentID, pub)
		case "/v1/s4/seeders":
			var req struct {
				Content   string `json:"contentId"`
				Endpoints struct {
					DirectAddress string `json:"directAddress"`
				}
				Proof struct{ Block string }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			feed.registrations.Add(1)
			published.Store(req.Endpoints.DirectAddress != "" && req.Proof.Block != "")
			fmt.Fprintf(w, `{"seeder":{"seederId":"seed","leaseExp":"%d"},"snapshot":{"contentId":"%s","snapshotCursor":"0","headCursor":"0"}}`, time.Now().Unix()+300, req.Content)
		default:
			if strings.HasPrefix(r.URL.Path, "/v1/s4/offlineCache/") {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				if !bytes.HasPrefix(data, []byte("age-encryption.org/v1")) {
					t.Error("unencrypted upload")
					w.WriteHeader(400)
					return
				}
				w.WriteHeader(204)
				return
			}
			fmt.Fprint(w, "{}")
		}
	}))
	t.Cleanup(server.Close)
	cert := filepath.Join(dir, "test.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	b := newBootstrapBridge(t.Context(), true)
	b.s2Config = S2Config{origin: server.URL, DirectListenIP: "127.0.0.1"}
	if feed.start != nil {
		feed.start(b)
	}
	b.homeserver.DefaultURL = "https://matrix.example"
	b.s3Capable = true
	b.s4Open = func() (string, error) { return <-choices, nil }
	dest := filepath.Join(dir, "saved")
	b.s4Save = func() (string, error) { return dest, nil }
	keys := map[string]any{}
	policy := map[string]any{"cache_quota_bytes": 2 << 30}
	cache := map[string]map[string]any{}
	transfers := map[string]map[string]any{}
	items := []any{}
	var mu sync.Mutex
	var revision int
	b.matrix = fileTestHelper{s3MatrixFixture(func(ctx context.Context, method string, params, out any) error {
		mu.Lock()
		defer mu.Unlock()
		revision++
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		var p map[string]any
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		reply := map[string]any{"session_generation": 1, "revision": revision}
		switch method {
		case "matrix.capabilities":
			reply["api_version"] = 1
			reply["room_admission"] = true
			reply["transaction_request_binding"] = true
		case "business.getPublicKey":
			reply["mxid"] = mxid
			reply["device_id"] = device
			reply["device_pub"] = pub
		case "business.signRegistrationChallenge", "business.sign":
			reply["business_signature"] = signature
			reply["matrix_signature"] = signature
		case "file.sign_encryption_key_binding":
			if p["aud"] != server.URL || p["device_ref"] != ref {
				t.Error("wrong device binding scope")
			}
			reply = map[string]any{"mxid": mxid, "device_id": device, "device_ref": ref, "device_pub": pub, "device_age_pub": binding.DeviceAgePub, "bound_at": p["bound_at"], "matrix_signature": signature, "business_signature": signature}
		case "file.get_revocation_state":
			return json.Unmarshal([]byte("null"), out)
		case "file.get_policy":
			reply = policy
		case "file.put_policy":
			policy = p
		case "file.list_transfers", "file.list_cache":
			rows := cache
			if method == "file.list_transfers" {
				rows = transfers
			}
			page := []map[string]any{}
			for _, row := range rows {
				page = append(page, row)
			}
			if method == "file.list_cache" {
				slices.SortFunc(page, func(a, b map[string]any) int {
					return cmp.Or(cmp.Compare(a["accessed_at"].(float64), b["accessed_at"].(float64)),
						strings.Compare(a["content_id"].(string), b["content_id"].(string)))
				})
			}
			reply["items"] = page
		case "rooms.list":
			reply["items"] = []any{map[string]any{"room_id": "!room:test", "membership": "joined"}}
		case "file.put_key":
			keys[p["source_id"].(string)] = p
		case "file.get_key":
			reply, _ = keys[p["source_id"].(string)].(map[string]any)
		case "file.revoke_key":
			keys[p["source_id"].(string)] = map[string]any{"revoked": true, "content_id": p["content_id"]}
		case "file.put_cache":
			cache[p["content_id"].(string)] = p
		case "file.delete_cache":
			delete(cache, p["content_id"].(string))
		case "file.put_transfer":
			transfers[p["transfer_id"].(string)] = p
		case "file.delete_transfer":
			delete(transfers, p["transfer_id"].(string))
		case "file.put_revocation_state":
			if feed.fail != nil && strings.HasSuffix(p["stream"].(string), ":global") && p["cursor"] == "1" {
				feed.failed.Store(true)
				return core.ErrHelperProtocol
			}
		case "room.timeline":
			reply["items"] = items
		case "message.enqueue":
			action := p["action"].(map[string]any)
			event := fmt.Sprintf("$event%d", revision)
			if action["kind"] == "attachment" {
				if !published.Load() {
					t.Error("missing seed publication")
				}
				items = append(items, map[string]any{"kind": "attachment", "event_id": event, "attachment": action})
			}
			for _, field := range []string{"room_id", "operation_id", "action"} {
				reply[field] = p[field]
			}
			reply["txn_id"] = p["operation_id"]
			reply["state"] = "sent"
			reply["event_id"] = event
		case "auth.logout":
			reply["loggedOut"] = true
		default:
			if feed.helper == nil {
				return &core.HelperRPCError{Code: -32001}
			}
		}
		if feed.helper != nil {
			if err := feed.helper(method, p, reply); err != nil {
				return err
			}
		}
		data, err := json.Marshal(reply)
		if err != nil {
			return err
		}
		return json.Unmarshal(data, out)
	})}
	t.Cleanup(b.stopS2)
	b.mu.Lock()
	b.restoring = false
	b.setAccountLocked(&matrixAccount{Account: Account{MXID: mxid, DeviceID: device, VerificationState: "verified", HomeserverURL: b.homeserver.DefaultURL}, Generation: 1})
	b.mu.Unlock()
	awaitS3TestGeneration(t, b)
	return b, dest, photo.Bytes()
}

// The Go root pool is cached process-wide. Isolate the test CA.
func TestS4SessionTransfer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux test certificate pool")
	}
	if os.Getenv("EVERNET_TEST_FILE_SESSION") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestS4SessionTransfer$")
		cmd.Env = append(os.Environ(), "EVERNET_TEST_FILE_SESSION=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	feed := &feedFixture{fail: make(chan struct{})}
	b, dest, photo := fileTestSession(t, feed)
	snapshot := b.GetS4TransferSnapshot([]byte(`{"session_generation":1}`))
	wire, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.OK || !bytes.Contains(wire, []byte(`"tasks":[]`)) || !bytes.Contains(wire, []byte(`"cache_quota_bytes":2147483648`)) {
		t.Fatal(string(wire))
	}
	scope := []byte(`{"session_generation":1}`)
	for _, field := range []string{"path", "content_id", "mxid", "device_id"} {
		raw := fmt.Appendf(nil, `{"session_generation":1,"%s":"other"}`, field)
		if reply := b.ClearS4TransferCache(raw); reply.Reason != "REASON_INVALID_REQUEST" || reply.Value != nil {
			t.Errorf("accepted cache selector %s: %+v", field, reply)
		}
	}
	for _, raw := range []string{
		`{"SESSION_GENERATION":1}`,
		`{"session_generation":2,"session_generation":1}`,
	} {
		if reply := b.ClearS4TransferCache([]byte(raw)); reply.Reason != "REASON_INVALID_REQUEST" || reply.Value != nil {
			t.Errorf("accepted ambiguous cache scope %s", raw)
		}
	}
	for _, call := range []func(json.RawMessage) S2Result[any]{
		b.ClearS4TransferCache, b.SetS4TransferPolicy, b.GetS4TransferSnapshot, b.SetFileTaskAction,
	} {
		if reply := call([]byte(`{"session_generation":2}`)); reply.Reason != "stale_session" || reply.Value != nil {
			t.Errorf("stale transfer request: %+v", reply)
		}
	}
	b.mu.Lock()
	device := b.account.DeviceID
	b.account.DeviceID = "other"
	b.mu.Unlock()
	if reply := b.ClearS4TransferCache(scope); reply.Reason != "stale_session" || reply.Value != nil {
		t.Errorf("clear on another device: %+v", reply)
	}
	b.mu.Lock()
	b.account.DeviceID = device
	b.mu.Unlock()
	if reply := b.SetS4TransferPolicy([]byte(`{"session_generation":1,"policy":{}}`)); reply.Reason != "REASON_INVALID_REQUEST" {
		t.Errorf("incomplete policy: %+v", reply)
	}
	counts := core.S4CacheResult{Cleared: 1, Skipped: 1}
	partial := func(context.Context, *desktopFiles, clearCacheInput) (any, error) {
		return counts, io.ErrUnexpectedEOF
	}
	if reply := fileCall(b, scope, partial); reply.OK || reply.Reason != "REASON_UNAVAILABLE" || reply.Value == nil || *reply.Value != counts {
		t.Fatal("partial cache failure lost counts", reply)
	}
	changed := fileCall(b, scope, func(context.Context, *desktopFiles, clearCacheInput) (any, error) {
		b.mu.Lock()
		b.account.DeviceID = "other"
		b.mu.Unlock()
		return counts, io.ErrUnexpectedEOF
	})
	b.mu.Lock()
	b.account.DeviceID = device
	b.mu.Unlock()
	if changed.Reason != "stale_session" || changed.Value != nil {
		t.Fatal("partial counts crossed devices", changed)
	}
	unlimited := []byte(`{"session_generation":1,"policy":{"contribute":false,"rate_limit_bytes_per_second":null,"cache_quota_bytes":1073741824,"allow_on_battery":false,"allow_metered_network":true}}`)
	if reply := b.SetS4TransferPolicy(unlimited); !reply.OK {
		t.Fatal("shared policy without desktop extension", reply.Reason)
	}
	current := b.GetS4TransferSnapshot(scope)
	if !current.OK || (*current.Value).(core.S4TransferSnapshot).Policy != (core.S4TransferPolicy{CacheQuotaBytes: 1 << 30, AllowMeteredNetwork: true}) {
		t.Fatal("unlimited policy snapshot", current)
	}
	choose := b.ChooseS4File([]byte(`{"session_generation":1,"media_kind":"image"}`))
	if !choose.OK {
		t.Fatal(choose.Reason)
	}
	token := (*choose.Value).(map[string]any)["selection_token"]
	send := fmt.Appendf(nil, `{"session_generation":1,"media_kind":"image","selection_token":"%s","room_id":"!room:test","operation_id":"image"}`, token)
	result := b.SendChatAttachment(send)
	if !result.OK {
		t.Fatal("send", result.Reason)
	}
	if b.SendChatAttachment(send).OK {
		t.Fatal("selection replay")
	}
	source := []byte(`{"session_generation":1,"resource_ref":"chat:src1","source_id":"src1"}`)
	handler := WithFilePreviews(b, http.NotFoundHandler())
	open := func() string {
		result := b.OpenFilePreview(source)
		if !result.OK {
			t.Fatal("open", result.Reason)
		}
		wire, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var reply struct{ Value struct{ URL string } }
		if err := json.Unmarshal(wire, &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Value.URL
	}
	read := func(url, span string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", url, nil)
		r.Header.Set("Range", span)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if reply := b.ClearS4TransferCache(scope); !reply.OK || *reply.Value != (core.S4CacheResult{Skipped: 1}) {
		t.Fatal("sender cache", reply)
	}
	url := open()
	for _, start := range []int{0, 5} {
		w := read(url, fmt.Sprintf("bytes=%d-%d", start, start+3))
		if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), photo[start:start+4]) || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatal("range", w.Code)
		}
	}
	if read(strings.Replace(url, "localhost", "other", 1), "").Code != 404 {
		t.Fatal("wrong origin")
	}
	if read(url, "bytes=99999-").Code != 416 {
		t.Fatal("invalid range")
	}
	token = strings.TrimPrefix(url, "mygo://localhost/__evernet_preview/")
	if !b.CloseFilePreview(fmt.Appendf(nil, `{"session_generation":1,"token":"%s"}`, token)).OK || read(url, "").Code != 404 {
		t.Fatal("closed token")
	}
	if result := b.SaveS4File(source); !result.OK {
		t.Fatal("save", result.Reason)
	}
	if data, err := os.ReadFile(dest); err != nil || !bytes.Equal(data, photo) {
		t.Fatal("export", err)
	}
	if b.SaveS4File([]byte(`{"session_generation":2,"resource_ref":"chat:src1","source_id":"src1"}`)).Reason != "stale_session" {
		t.Fatal("stale save")
	}
	url = open()
	close(feed.fail)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && (!feed.withdrawn.Load() || read(url, "").Code != 404) {
		time.Sleep(time.Millisecond)
	}
	if !feed.failed.Load() || !feed.withdrawn.Load() || read(url, "").Code != 404 {
		t.Fatal("failed feed left the endpoint or preview active", feed.failed.Load(), feed.withdrawn.Load())
	}
	// Start recovery and wait for re-registration to confirm fresh revocation proof.
	if snapshot := b.GetS4TransferSnapshot(scope); !snapshot.OK {
		t.Fatal("restart file service", snapshot.Reason)
	}
	deadline = time.Now().Add(3 * time.Second)
	for feed.registrations.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if feed.registrations.Load() < 2 {
		t.Fatal("recovered service did not re-register the sender's seed")
	}
	url = open()
	if read(url, "bytes=0-2").Code != 206 {
		t.Fatal("recovered service did not open the image")
	}
	event := (*result.Value).(core.S3Operation).EventID
	revoke := fmt.Appendf(nil, `{"session_generation":1,"resource_ref":"chat:src1","source_id":"src1","room_id":"!room:test","event_id":"%s"}`, event)
	if result := b.RevokeChatAttachment(revoke); !result.OK || read(url, "bytes=3-5").Code != 404 {
		t.Fatal("revocation", result.Reason)
	}
	for method, reply := range map[string]S2Result[any]{
		"preview": b.OpenFilePreview(source), "save": b.SaveS4File(source), "download": b.StartFileDownload(source),
	} {
		if reply.OK || reply.Reason != "REASON_FILE_CLOSED" {
			t.Errorf("%s after revoke: %s", method, reply.Reason)
		}
	}
	b.s4Save = func() (string, error) { return "", nil }
	private := []byte(`{"session_generation":1,"resource_ref":"priv:749fc200-11e5-4f8a-8057-f52a2ff492f4","source_id":"direct"}`)
	if result := b.SaveS4File(private); !result.OK {
		t.Error("private save cancellation", result.Reason)
	}
	canceled, err := json.Marshal(b.SaveS4File(source))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(canceled, []byte(`"status":"canceled"`)) {
		t.Fatal("save cancellation")
	}
	b.s4Save = func() (string, error) { return dest + ".late", b.SignOut() }
	if reply := b.SaveS4File(source); reply.Reason != "stale_session" {
		t.Fatal("session expired during dialog", reply.Reason)
	}
	if _, err := os.Stat(dest + ".late"); !os.IsNotExist(err) {
		t.Fatal("stale export")
	}
}

type fileTestHelper struct{ s3MatrixFixture }

func (h fileTestHelper) GetRevocationState(ctx context.Context, in core.S4FileState) (core.S4FileState, error) {
	var out core.S4FileState
	err := h.Call(ctx, "file.get_revocation_state", in, &out)
	return out, err
}
func (h fileTestHelper) PutRevocationState(ctx context.Context, in core.S4FileState) error {
	return h.Call(ctx, "file.put_revocation_state", in, &core.S4FileState{})
}
