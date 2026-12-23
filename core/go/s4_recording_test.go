package core

import (
	"context"
	"encoding/base64"
	"net/http"
	"testing"
)

func TestS4RecordingLimits(t *testing.T) {
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) { noS3Departures(t, w, r) }, func(ctx context.Context, method string, input, out any) error {
		if method == "file.get_policy" {
			return s3TestReply(out, map[string]any{"cache_quota_bytes": 2 << 30})
		}
		if method == "file.list_transfers" || method == "file.list_cache" {
			return s3TestReply(out, map[string]any{"items": []any{}})
		}
		return &HelperRPCError{Code: -32001}
	})
	core := new(S3Core)
	gen := startS3TestSession(t, core, client, identity)
	ctx := t.Context()
	chat, err := core.OpenS4Chat(ctx, gen, S4ChatConfig{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer chat.Close()
	begin := func() string {
		id, err := chat.BeginAudioRecording(ctx, "!chat:test", "audio/wav")
		if err != nil || id == "" {
			t.Fatal(err)
		}
		return id
	}
	chunk := func(n int) string { return base64.StdEncoding.EncodeToString(make([]byte, n)) }
	for _, bad := range []struct {
		seq  int
		data string
	}{{0, chunk(32)}, {2, chunk(32)}, {1, "??"}, {1, ""}, {1, chunk(3)}, {1, chunk(65537)}} {
		id := begin()
		if err := chat.AppendAudioRecordingChunk(ctx, id, 0, chunk(65536)); err != nil {
			t.Fatal(err)
		}
		if chat.AppendAudioRecordingChunk(ctx, id, bad.seq, bad.data) == nil {
			t.Error("invalid chunk accepted")
		}
		if chat.AppendAudioRecordingChunk(ctx, id, 1, chunk(32)) == nil {
			t.Error("failed recording still active")
		}
	}
	id := begin()
	for i := range 60 {
		if err := chat.AppendAudioRecordingChunk(ctx, id, i, chunk(32000)); err != nil {
			t.Fatal(err)
		}
	}
	if chat.AppendAudioRecordingChunk(ctx, id, 60, chunk(2)) == nil {
		t.Error("over a minute")
	}
	for _, duration := range []int{0, 2, 60001} {
		id := begin()
		if err := chat.AppendAudioRecordingChunk(ctx, id, 0, chunk(32)); err != nil {
			t.Fatal(err)
		}
		if _, err := chat.FinishAudioRecordingAndSend(ctx, id, "send", duration); err == nil {
			t.Error("false duration accepted")
		}
	}
	id = begin()
	if err := chat.CancelAudioRecording(ctx, id); err != nil {
		t.Fatal(err)
	}
	if chat.AppendAudioRecordingChunk(ctx, id, 0, chunk(32)) == nil {
		t.Error("cancelled recording still active")
	}
	id = begin()
	chat.Close()
	if chat.AppendAudioRecordingChunk(ctx, id, 0, chunk(32)) == nil {
		t.Error("closed recording still active")
	}
}
