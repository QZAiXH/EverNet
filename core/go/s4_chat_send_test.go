package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestS4SendRequiresDelivery(t *testing.T) {
	publishFailed := errors.New("seeder unavailable")
	for _, tc := range []struct {
		name         string
		size         int
		ticket       string
		uploadStatus int
		publish      bool
		publishErr   error
		wantSend     bool
	}{
		{name: "no ticket", size: 1},
		{name: "above cache limit", size: chatCacheLimit + 1, ticket: "ticket"},
		{name: "upload failed", size: 1, ticket: "ticket", uploadStatus: http.StatusServiceUnavailable},
		{name: "cache only", size: 1, ticket: "ticket", uploadStatus: http.StatusNoContent, wantSend: true},
		{name: "seed with failed upload", size: 1, ticket: "ticket", uploadStatus: http.StatusServiceUnavailable, publish: true, wantSend: true},
		{name: "cache with failed publish", size: 1, ticket: "ticket", uploadStatus: http.StatusNoContent, publish: true, publishErr: publishFailed, wantSend: true},
		{name: "both failed", size: 1, ticket: "ticket", uploadStatus: http.StatusServiceUnavailable, publish: true, publishErr: publishFailed},
		{name: "failed publish without ticket", size: 1, publish: true, publishErr: publishFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sample.bin")
			if err := os.WriteFile(path, make([]byte, tc.size), 0600); err != nil {
				t.Fatal(err)
			}
			var uploaded, publishAttempted, enqueued atomic.Bool
			var key any
			client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == s4FileContentsPath:
					if _, err := io.Copy(w, r.Body); err != nil {
						t.Error(err)
					}
				case r.URL.Path == chatSourcesPath:
					source := map[string]string{"sourceId": "src", "sourceSecret": s2Base64(make([]byte, 32)), "uploadTicket": tc.ticket}
					if err := json.NewEncoder(w).Encode(source); err != nil {
						t.Error(err)
					}
				case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/s4/offlineCache/"):
					uploaded.Store(true)
					if tc.uploadStatus == 0 {
						t.Error("unexpected upload")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.WriteHeader(tc.uploadStatus)
				default:
					noS3Departures(t, w, r)
				}
			}, func(ctx context.Context, method string, input, out any) error {
				switch method {
				case "file.list_transfers":
					return s3TestReply(out, map[string]any{"items": []any{}})
				case "file.put_key":
					key = input
				case "file.get_key":
					return s3TestReply(out, key)
				case "file.put_cache":
				case "message.enqueue":
					enqueued.Store(true)
					return s3SessionTestReply(out, 1, map[string]any{
						"operation_id": "send", "txn_id": "send", "room_id": "!chat:test",
						"state": "sending", "action": map[string]string{"kind": "attachment"},
					})
				default:
					return &HelperRPCError{Code: -32001}
				}
				return s3TestReply(out, map[string]bool{"ok": true})
			})
			cfg := S4ChatConfig{CacheDir: t.TempDir()}
			if tc.publish {
				cfg.Publish = func(ctx context.Context, seed *S4Blocks) error {
					publishAttempted.Store(seed.Has(seed.ContentID()))
					return tc.publishErr
				}
			}
			core := new(S3Core)
			gen := startS3TestSession(t, core, client, identity)
			chat, err := core.OpenS4Chat(t.Context(), gen, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer chat.Close()
			_, err = chat.SendChatAttachmentFromPath(t.Context(), "!chat:test", "send", "file", path)
			if uploaded.Load() != (tc.uploadStatus != 0) || publishAttempted.Load() != tc.publish {
				t.Fatalf("uploaded=%t publishAttempted=%t err=%v", uploaded.Load(), publishAttempted.Load(), err)
			}
			if (err == nil) != tc.wantSend || enqueued.Load() != tc.wantSend {
				t.Fatalf("enqueued=%t err=%v", enqueued.Load(), err)
			}
			if !tc.wantSend && tc.publishErr != nil && !errors.Is(err, tc.publishErr) {
				t.Fatalf("missing publish error: %v", err)
			}
			if !tc.wantSend && tc.uploadStatus != 0 {
				var response *HTTPError
				if !errors.As(err, &response) || response.StatusCode != tc.uploadStatus {
					t.Fatalf("missing upload status %d: %v", tc.uploadStatus, err)
				}
			}
		})
	}
}

func TestS4SendPreviewSaveAndRevoke(t *testing.T) {
	var plain bytes.Buffer
	if err := png.Encode(&plain, image.NewRGBA(image.Rect(0, 0, 20, 20))); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "private-image.png")
	if err := os.WriteFile(src, plain.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	var uploaded, revoked atomic.Bool
	var revision atomic.Uint64
	var key map[string]any
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case s4FileContentsPath:
			if _, err := io.Copy(w, r.Body); err != nil {
				t.Error(err)
			}
		case chatSourcesPath:
			if _, err := io.WriteString(w, `{"sourceId":"src","sourceSecret":"`+s2Base64(make([]byte, 32))+`","uploadTicket":"ticket"}`); err != nil {
				t.Error(err)
			}
		case chatSourcesPath + "/src":
			revoked.Store(true)
			if _, err := io.WriteString(w, "{}"); err != nil {
				t.Error(err)
			}
		default:
			if r.Method == "PUT" {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				uploaded.Store(bytes.HasPrefix(data, []byte("age-encryption.org/v1")) && !bytes.Contains(data, plain.Bytes()))
				w.WriteHeader(204)
			} else {
				noS3Departures(t, w, r)
			}
		}
	}, func(ctx context.Context, method string, params, result any) error {
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		var p map[string]any
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		switch method {
		case "file.list_transfers":
			return s3TestReply(result, map[string]any{"items": []any{}})
		case "file.put_key":
			key = p
		case "file.get_key":
			return s3TestReply(result, key)
		case "file.revoke_key":
			key = nil
		case "file.put_cache", "file.put_transfer":
		case "message.enqueue":
			action := p["action"].(map[string]any)
			if action["kind"] == "attachment" {
				if !uploaded.Load() || action["age_key"] == nil || action["thumbnail"] == nil || len(action["thumbnail"].(string)) > 32768 {
					t.Error("incomplete attachment")
				}
			} else if action["kind"] != "redact" || !revoked.Load() {
				t.Error("redaction before source revocation")
			}
			p["txn_id"] = p["operation_id"]
			p["state"] = "sent"
			p["event_id"] = "$sent"
			return s3SessionTestReply(result, revision.Add(1), p)
		default:
			return &HelperRPCError{Code: -32001}
		}
		return s3TestReply(result, map[string]any{"ok": true})
	})
	core := new(S3Core)
	gen := startS3TestSession(t, core, client, identity)
	dir := t.TempDir()
	chat, err := core.OpenS4Chat(t.Context(), gen, S4ChatConfig{CacheDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer chat.Close()
	op, err := chat.SendChatAttachmentFromPath(t.Context(), "!chat:test", "photo", "image", src)
	if err != nil || op.EventID != "$sent" {
		t.Fatal(op, err)
	}
	text := "cannot edit"
	if result := core.SendChatOperation(t.Context(), gen, "!chat:test", "edit", S3ChatAction{Kind: "edit", TargetEventID: "$sent", Text: &text}); result.OK || result.Reason != "REASON_INVALID_REQUEST" {
		t.Fatal("attachment edit accepted", result)
	}
	ref := S4SourceRef{"chat:src", "src"}
	preview, err := chat.OpenPreview(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer preview.Close()
	part := make([]byte, 10)
	if _, err = preview.ReadAt(part, 3); err != nil || !bytes.Equal(part, plain.Bytes()[3:13]) || preview.MIMEType != "image/png" || preview.PlaintextSize != int64(plain.Len()) {
		t.Fatal("invalid preview", err)
	}
	dst := filepath.Join(t.TempDir(), "chosen.png")
	if err := chat.SaveFileToPath(t.Context(), ref, dst); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, plain.Bytes()) {
		t.Fatal("save", err)
	}
	if err := chat.RevokeChatAttachment(t.Context(), ref, "!chat:test", "$sent"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-preview.Revoked():
	default:
		t.Fatal("still open")
	}
	if _, err := preview.ReadAt(part, 0); err == nil {
		t.Fatal("revoked read")
	}
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, plain.Bytes()) || bytes.Contains(data, []byte("private-image.png")) {
			t.Error("plaintext cached")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
func TestS4ChatAudioDuration(t *testing.T) {
	data := append([]byte("RIFF\x64\x1f\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x40\x1f\x00\x00\x01\x00\x08\x00data\x40\x1f\x00\x00"), make([]byte, 8000)...)
	a, err := describeAttachment("audio", "a.wav", data)
	if err != nil || a.Duration != 1000 || a.MIME != "audio/wave" {
		t.Fatal(a.Duration, a.MIME, err)
	}
	if _, err := describeAttachment("audio", "a.wav", data[:45]); err == nil {
		t.Fatal("truncated audio accepted")
	}
}
