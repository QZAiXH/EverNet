package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Set EVERNET_S4_RUST_TEST_BIN to the evernet-matrix-core test executable
// from cargo test --no-run. Its stdio fixture owns a real SQLCipher session.
func TestS4ChatLiveStorageMarkers(t *testing.T) {
	binary := os.Getenv("EVERNET_S4_RUST_TEST_BIN")
	if binary == "" {
		t.Skip("requires the Rust file stdio fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--exact", "identity::tests::file_stdio_session_roundtrips_max_snapshot_and_bounds_expanded_replies", "--format", "terse", "--nocapture")
	cmd.Env = append(os.Environ(), "EVERNET_TEST_FILE_STDIO=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := in.Close(); err != nil {
			t.Error(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	reader := bufio.NewReader(out)
	var mu sync.Mutex
	var seq int
	rpc := func(method string, params, result any) error {
		mu.Lock()
		defer mu.Unlock()
		seq++
		if err := json.NewEncoder(in).Encode(map[string]any{"jsonrpc": "2.0", "id": seq, "method": method, "params": params}); err != nil {
			return err
		}
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return err
			}
			if !bytes.HasPrefix(line, []byte("{")) {
				continue
			}
			var reply struct {
				ID     int
				Result json.RawMessage
				Error  *struct{ Code int }
			}
			if err := json.Unmarshal(line, &reply); err != nil {
				return err
			}
			if reply.ID != seq || reply.Error != nil {
				return fmt.Errorf("Rust RPC %s failed (%v)", method, reply.Error)
			}
			return json.Unmarshal(reply.Result, result)
		}
	}
	secret := s2Base64(bytes.Repeat([]byte{37}, 32))
	var ageKey string
	var revision uint64
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case s4FileContentsPath:
			if _, err := io.Copy(w, r.Body); err != nil {
				t.Error(err)
			}
		case chatSourcesPath:
			if err := json.NewEncoder(w).Encode(map[string]string{"sourceId": "audit", "sourceSecret": secret}); err != nil {
				t.Error(err)
			}
		default:
			noS3Departures(t, w, r)
		}
	}, func(ctx context.Context, method string, input, result any) error {
		if strings.HasPrefix(method, "file.") {
			return rpc(method, input, result)
		}
		if method == "rooms.list" {
			revision++
			return s3SessionTestReply(result, revision, map[string]any{"items": []any{map[string]any{"room_id": "!room:test", "membership": "joined"}}})
		}
		if method == "message.enqueue" {
			var reply map[string]any
			if err := rpc(method, input, &reply); err != nil {
				return err
			}
			revision++
			reply["revision"] = revision
			return s3TestReply(result, reply)
		}
		if method != "message.status" {
			return &HelperRPCError{Code: -32001}
		}
		var queued map[string]any
		if err := rpc(method, input, &queued); err != nil {
			return err
		}
		// The offline fixture persists the outgoing message. Supply the event ID
		// that would arrive on Matrix confirmation so restart can test redaction.
		if queued["operation_id"] != "audit" {
			return ErrHelperProtocol
		}
		revision++
		queued["revision"] = revision
		queued["state"] = "sent"
		queued["event_id"] = "$audit"
		return s3TestReply(result, queued)
	})
	core := new(S3Core)
	gen := startS3TestSession(t, core, client, identity)
	dir := t.TempDir()
	chat, err := core.OpenS4Chat(ctx, gen, S4ChatConfig{
		CacheDir: dir,
		Publish:  func(context.Context, *S4Blocks) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer chat.Close()
	name := "s4-private-name-marker.bin"
	path := filepath.Join(t.TempDir(), name)
	plain := []byte("S4-attachment-plaintext-storage-marker-07")
	if err := os.WriteFile(path, plain, 0600); err != nil {
		t.Fatal(err)
	}
	if op, err := chat.SendChatAttachmentFromPath(ctx, "!room:test", "audit", "file", path); err != nil || op.EventID != "" {
		t.Fatal(err)
	}
	var row map[string]any
	if err := rpc("file.get_key", chatRef("audit"), &row); err != nil {
		t.Fatal(err)
	}
	ageKey, _ = row["age_key"].(string)
	if ageKey == "" {
		t.Fatal("file key missing")
	}
	scan := func(path string) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			return errors.New("empty audit file")
		}
		for _, marker := range [][]byte{plain, []byte(name), []byte(secret), []byte(ageKey), []byte("SQLite format 3")} {
			if bytes.Contains(data, marker) {
				return errors.New("plaintext marker found")
			}
		}
		return nil
	}
	// Restrict inspection to the disposable local database opened by this child.
	descriptors := fmt.Sprintf("/proc/%d/fd", cmd.Process.Pid)
	entries, err := os.ReadDir(descriptors)
	if err != nil {
		t.Fatal(err)
	}
	var database string
	for _, entry := range entries {
		path, err := os.Readlink(filepath.Join(descriptors, entry.Name()))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Base(path) == "evernet-local.sqlite3" {
			database = path
			break
		}
	}
	if database == "" {
		t.Fatal("missing live SQLCipher database")
	}
	for _, path := range []string{database, database + "-wal", chat.path(chatRef("audit").metadataName()), chat.path(row["content_id"].(string) + ".age")} {
		if err := scan(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := rpc("file.get_key", chatRef("audit"), &row); err != nil {
		t.Fatal(err)
	}
	chat.Close()
	core.EndSession(gen)
	core = new(S3Core)
	gen = startS3TestSession(t, core, client, identity)
	restarted, err := core.OpenS4Chat(ctx, gen, S4ChatConfig{CacheDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if err := restarted.ApplyChatRedaction(ctx, "!room:test", "$audit"); err != nil {
		t.Fatal(err)
	}
	var after struct {
		Revoked bool
		Key     *string `json:"age_key"`
	}
	if err := rpc("file.get_key", chatRef("audit"), &after); err != nil || !after.Revoked || after.Key != nil {
		t.Fatal("missing permanent tombstone after restart", err)
	}
}
