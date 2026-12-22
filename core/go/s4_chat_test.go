package core

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestS4ChatSourceAndCache(t *testing.T) {
	id := strings.Repeat("a", 64)
	const data = "streamed ciphertext"
	client := s4HTTP(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/s4/chatAttachmentSources":
			if !strings.Contains(string(body), id) || !strings.Contains(string(body), "requestOfflineCache") {
				t.Error("missing upload request")
			}
			if _, err := io.WriteString(w, `{"sourceId":"src","sourceSecret":"secret","uploadTicket":"ticket"}`); err != nil {
				t.Error(err)
			}
		case "PUT /v1/s4/offlineCache/" + id:
			if r.Header.Get("EverNet-Upload-Ticket") != "ticket" || string(body) != data {
				t.Error("bad upload")
			}
			w.WriteHeader(204)
		case "POST /v1/s4/chatAttachmentPermits":
			if !strings.Contains(string(body), "secret") {
				t.Error("missing source secret")
			}
			if _, err := io.WriteString(w, `{"filePermit":"permit"}`); err != nil {
				t.Error(err)
			}
		case "GET /v1/s4/offlineCache/" + id:
			if r.Header.Get("EverNet-File-Permit") != "permit" {
				t.Error("missing permit")
			}
			if _, err := io.WriteString(w, data); err != nil {
				t.Error(err)
			}
		case "DELETE /v1/s4/chatAttachmentSources/src":
			if _, err := io.WriteString(w, "{}"); err != nil {
				t.Error(err)
			}
		default:
			t.Error(r.URL.Path)
		}
	})
	ctx := t.Context()
	source, err := client.CreateChatAttachmentSource(ctx, "!chat:test", id, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.PutOfflineCache(ctx, id, source.UploadTicket, []byte(data)); err != nil {
		t.Fatal(err)
	}
	permit, err := client.IssueChatAttachmentPermit(ctx, source.SourceId, source.SourceSecret)
	if err != nil {
		t.Fatal(err)
	}
	var dst strings.Builder
	if err := client.GetOfflineCache(ctx, id, permit.FilePermit, int64(len(data)), &dst); err != nil || dst.String() != data {
		t.Fatal("cache read", err)
	}
	if err := client.RevokeChatAttachmentSource(ctx, source.SourceId); err != nil {
		t.Fatal(err)
	}
}
