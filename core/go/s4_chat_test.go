package core

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func encryptedChatObject(t *testing.T, plain []byte) ([]byte, []byte, S4CanonicalObject) {
	t.Helper()
	data, key, err := EncryptS4Content(plain)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := BuildS4CanonicalObject(data)
	if err != nil {
		t.Fatal(err)
	}
	return data, key, obj
}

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
			if len(r.Header.Values("Range")) != 1 || r.Header.Get("Range") != "bytes=0-18" || len(body) != 0 {
				t.Errorf("expected single full ciphertext range, got %q", r.Header.Values("Range"))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(data))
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

func TestS4OfflineCacheRejectsUnexpectedUploadStatus(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusCreated} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			client := s4HTTP(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			})
			err := client.PutOfflineCache(t.Context(), strings.Repeat("a", 64), "ticket", []byte("abc"))
			var response *HTTPError
			if !errors.As(err, &response) || response.StatusCode != status {
				t.Fatalf("expected HTTP error for %d, got %v", status, err)
			}
		})
	}
}

func TestS4OfflineCacheRejectsInvalidDownload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		ranges []string
		body   string
	}{
		{"ignored range", 200, nil, "abc"},
		{"unsatisfiable", 416, []string{"bytes */3"}, ""},
		{"missing range", 206, nil, "abc"},
		{"duplicate range", 206, []string{"bytes 0-2/3", "bytes 0-2/3"}, "abc"},
		{"shifted range", 206, []string{"bytes 1-3/4"}, "abc"},
		{"wrong end", 206, []string{"bytes 0-1/3"}, "abc"},
		{"wrong total", 206, []string{"bytes 0-2/4"}, "abc"},
		{"short length", 206, []string{"bytes 0-2/3"}, "ab"},
		{"long length", 206, []string{"bytes 0-2/3"}, "abcd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := s4HTTP(t, func(w http.ResponseWriter, r *http.Request) {
				for _, value := range tc.ranges {
					w.Header().Add("Content-Range", value)
				}
				w.WriteHeader(tc.status)
				if _, err := io.WriteString(w, tc.body); err != nil {
					t.Error(err)
				}
			})
			var dst strings.Builder
			err := client.GetOfflineCache(t.Context(), strings.Repeat("a", 64), "permit", 3, &dst)
			if err == nil || dst.Len() != 0 {
				t.Fatalf("invalid download wrote %d bytes, error %v", dst.Len(), err)
			}
			if tc.status != http.StatusPartialContent {
				var response *HTTPError
				if !errors.As(err, &response) || response.StatusCode != tc.status {
					t.Fatalf("expected HTTP error for %d, got %v", tc.status, err)
				}
			}
		})
	}
}
