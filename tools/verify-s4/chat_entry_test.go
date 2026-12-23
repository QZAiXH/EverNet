package verifys4

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

// Only the fixture sender can compose this event. Use the normal SDK signing,
// Megolm encryption and delivery path and the supplied unmodified receiver.
func editSender(t *testing.T) string {
	dir := t.TempDir()
	root := "../../core/rust"
	for _, name := range []string{"Cargo.toml", "Cargo.lock"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		require(t, "read workspace", err)
		require(t, "copy workspace", os.WriteFile(filepath.Join(dir, name), data, 0600))
	}
	require(t, "copy SDK fixture", os.CopyFS(filepath.Join(dir, "crates"), os.DirFS(filepath.Join(root, "crates"))))
	replace := func(name, old, next string) {
		path := filepath.Join(dir, "crates", name)
		data, err := os.ReadFile(path)
		require(t, "read fixture source", err)
		if strings.Count(string(data), old) != 1 {
			t.Fatal("SDK fixture anchor changed: " + name)
		}
		require(t, "write fixture source", os.WriteFile(path, []byte(strings.Replace(string(data), old, next, 1)), 0600))
	}
	replace("evernet-matrix-helper/Cargo.toml", `[[bin]]
name = "evernet-matrix-helper"`, `[[bin]]
name = "verify-s4-edit-sender"`)
	replace("evernet-matrix-core/src/identity/messaging/sending.rs", `Self::Text { body } => json!({"msgtype": "m.text", "body": body}),`, `
            Self::Text { body } if body.starts_with("verify-s4-edit:") => {
                return Self::Edit {
                    target: body["verify-s4-edit:".len()..].to_owned(),
                    body: "fixture replacement".to_owned(),
                }.content();
            }
            Self::Text { body } => json!({"msgtype": "m.text", "body": body}),`)
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(dir, "target")
	}
	target, err := filepath.Abs(target)
	require(t, "resolve cargo target", err)
	args := []string{"build", "--locked", "--target-dir", target, "-p", "evernet-matrix-helper", "--bin", "verify-s4-edit-sender"}
	if runtime.GOOS == "linux" {
		args = append(args, "--features", "verify-linux-vault")
	}
	cmd := exec.CommandContext(t.Context(), "cargo", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build edit fixture: %v %s", err, out)
	}
	return filepath.Join(target, "debug", "verify-s4-edit-sender")
}

const attachmentHeader = "EverNet-Attachment-Source-Id"

// Submit a headed variant of a fresh encrypted event before its normal send.
// Only the expected Matrix transaction is observed. Keep credentials in flight.
type entryProbe struct {
	mu                  sync.Mutex
	txn, source, target string
	status              int
}

func (p *entryProbe) proxy(t *testing.T, base string) string {
	upstream, err := url.Parse(base)
	require(t, "entry URL", err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" && strings.Contains(r.URL.Path, "/send/m.room.encrypted/") {
			p.probe(t, proxy, r)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL
}
func (p *entryProbe) probe(t *testing.T, proxy http.Handler, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.txn == "" || !strings.HasSuffix(r.URL.Path, "/"+p.txn) || p.status != 0 {
		return
	}
	raw, err := io.ReadAll(r.Body)
	err = errors.Join(err, r.Body.Close())
	if err != nil {
		t.Error(err)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var event struct {
		Cipher   string `json:"ciphertext"`
		Relation struct {
			Kind  string `json:"rel_type"`
			Event string `json:"event_id"`
		} `json:"m.relates_to"`
	}
	if json.Unmarshal(raw, &event) != nil || event.Cipher == "" || r.Header.Get(attachmentHeader) != "" || event.Relation.Event != p.target || p.target != "" && event.Relation.Kind != "m.replace" {
		t.Error("unexpected encrypted event relation")
		return
	}
	headed := r.Clone(r.Context())
	headed.Body = io.NopCloser(bytes.NewReader(raw))
	headed.Header.Set(attachmentHeader, p.source)
	reply := httptest.NewRecorder()
	proxy.ServeHTTP(reply, headed)
	p.status = reply.Code
}

func (p *entryProbe) send(t *testing.T, d *chatDevice, room, source, target string) {
	txn, body := randomHex(16), randomHex(32)
	if target != "" {
		body = "verify-s4-edit:" + target
	}
	p.mu.Lock()
	p.txn, p.source, p.target, p.status = txn, source, target, 0
	p.mu.Unlock()
	op := chatValue(t, "send encrypted event", d.chat.SendChatOperation(t.Context(), d.session, room, txn, core.S3ChatAction{Kind: "text", Text: &body}))
	d.confirm(t, op)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.status != 403 {
		t.Fatalf("headed transaction HTTP %d, expected 403", p.status)
	}
}

func (f *fixture) chatEntry(t *testing.T, stack *liveStack) {
	ctx := t.Context()
	sender := editSender(t)
	var probe entryProbe
	scoped := *f
	scoped.matrix = newMatrixServer(probe.proxy(t, f.matrix.base))
	owner, guest := scoped.deviceOnTier(t, nil, sender), scoped.chatDevice(t)
	room, _ := scoped.chatRoom(t, "temporary", owner, guest)
	data := []byte(randomHex(20000))
	event := owner.send(t, room, "file", ".bin", data)
	original := guest.card(t, room, event)
	a := guest.attachment(t, room, event)
	source, err := owner.client.CreateChatAttachmentSource(ctx, room, a.Content, true)
	require(t, "eligible unbound source", err)
	probe.send(t, guest, room, source.SourceId, "")
	probe.send(t, owner, room, source.SourceId, event)
	// A regular text target must render the replacement from the same sender.
	controlBody := randomHex(16)
	control := chatValue(t, "text control", owner.chat.SendChatOperation(ctx, owner.session, room, randomHex(16), core.S3ChatAction{Kind: "text", Text: &controlBody}))
	target := owner.confirm(t, control)
	probe.send(t, owner, room, source.SourceId, target)
	awaitChat(t, "decrypted edit control", func() bool {
		page := guest.chat.ListTimeline(ctx, guest.session, room, core.S3PageRequest{})
		if page.OK && page.Value != nil {
			for _, item := range page.Value.Items {
				if item.EventID == target && item.Edited != nil && *item.Edited && item.Text != nil && *item.Text == "fixture replacement" {
					return true
				}
			}
		}
		return false
	})
	if guest.card(t, room, event) != original || guest.attachment(t, room, event) != a {
		t.Fatal("edit changed attachment or binding")
	}
	guest.download(t, original.S4SourceRef, data)
	second := owner.send(t, room, "file", ".bin", []byte(randomHex(20000)))
	guest.card(t, room, second)
	pending := guest.attachment(t, room, second)
	guest.permit(t, pending)
	// A separate test login sends Matrix requests outside S4Chat.
	raw := newMatrixServer(f.matrix.base)
	raw.password = owner.password
	device := raw.login(t, ctx, owner.MXID, randomHex(8))
	f.samples = append(scoped.samples, []byte(device.Token), []byte(controlBody), []byte("fixture replacement"))
	for _, path := range []string{"/_matrix/media/v3/download/evernet.localhost/test", "/_matrix/client/v1/media/download/evernet.localhost/test"} {
		raw.entryRequest(t, device.Token, path, "", 403)
	}
	admission := raw.entryRequest(t, device.Token, "/_evernet/matrix/v1/rooms/"+url.PathEscape(room)+"/admission", "", 200)
	generation, _ := admission["generation"].(string)
	if generation == "" {
		t.Fatal("missing room generation")
	}
	redact := func(event string, want int) {
		path := "/_matrix/client/v3/rooms/" + url.PathEscape(room) + "/redact/" + url.PathEscape(event) + "/" + randomHex(16)
		raw.entryRequest(t, device.Token, path, generation, want)
	}
	redact(event, 200)
	_, err = guest.client.IssueChatAttachmentPermit(ctx, a.Source, a.Secret)
	deniedChat(t, err, 410, "REASON_SOURCE_REVOKED")
	owner.stop()
	guest.files.Close()
	guest.chat.EndSession(guest.session)
	guest.permit(t, pending)
	stack.interruptRedaction(t, room, second, func() { redact(second, 503) })
	eventually(t, ctx, 30*time.Second, "startup revocation", func() error {
		_, err := guest.client.IssueChatAttachmentPermit(ctx, pending.Source, pending.Secret)
		if err == nil {
			t.Fatal("issued permit during redaction recovery")
		}
		var failure *core.HTTPError
		if errors.As(err, &failure) && failure.StatusCode == 410 && failure.Reason == "REASON_SOURCE_REVOKED" {
			return nil
		}
		return err
	})
}

func (m *matrixServer) entryRequest(t *testing.T, token, path, generation string, want int) map[string]any {
	t.Helper()
	method := "GET"
	var body io.Reader
	if generation != "" {
		method = "PUT"
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequestWithContext(t.Context(), method, m.base+path, body)
	require(t, "create entry request", err)
	req.Header.Set("Authorization", "Bearer "+token)
	if generation != "" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("EverNet-Room-Generation", generation)
	}
	reply, err := m.http.Do(req)
	require(t, "entry request", err)
	defer func() { require(t, "close entry response", reply.Body.Close()) }()
	if reply.StatusCode != want {
		t.Fatalf("entry %s HTTP %d want %d", method, reply.StatusCode, want)
	}
	var result map[string]any
	if want == 200 {
		require(t, "decode entry response", json.NewDecoder(reply.Body).Decode(&result))
	}
	return result
}

func (s *liveStack) interruptRedaction(t *testing.T, room, event string, send func()) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	_, err := s.compose(ctx, "stop", "control-plane")
	require(t, "stop control callback", err)
	send()
	// Establish that Synapse committed and the callback was durable before SIGKILL.
	const check = `
import glob, json, sys
for name in glob.glob('/data/evernet-matrix-entry/*.json'):
    with open(name) as f:
        room = json.load(f)
    if room.get('ID') == sys.argv[1]:
        op = room['Pending']
        assert op['Kind'] == 'redact' and op['Complete']
        assert op['Request']['State'] == 'sent'
        assert op['Callback']['event_id'] == sys.argv[2]
        sys.exit(0)
sys.exit(1)`
	_, err = s.compose(ctx, "exec", "-T", "synapse", "python", "-c", check, room, event)
	require(t, "verify durable pending redaction", err)
	_, err = s.compose(ctx, "kill", "-s", "SIGKILL", "synapse")
	require(t, "crash entry", err)
	require(t, "restore control and entry", s.up(ctx, "--no-deps", "control-plane", "synapse"))
	require(t, "control after recovery", s.assertControlPlane(ctx))
}
