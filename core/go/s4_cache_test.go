package core

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func emptyTransferReply(method string, out any) error {
	switch method {
	case "file.get_policy":
		return s3TestReply(out, S4FileState{"cache_quota_bytes": 2 << 30})
	case "file.list_cache", "file.list_transfers":
		return s3TestReply(out, S4FileState{"items": []any{}})
	default:
		return &HelperRPCError{Code: -32001}
	}
}

// Reopen a device with encrypted source metadata, independently paged task
// rows, and two different sources referencing the same sent ciphertext.
func TestS4CacheRecovery(t *testing.T) {
	for _, index := range []string{"accurate", "missing", "undersized", "oversized"} {
		t.Run(index, func(t *testing.T) { checkCacheRecovery(t, index) })
	}
}

func checkCacheRecovery(t *testing.T, indexState string) {
	ctx := t.Context()
	dir := t.TempDir()
	var metered atomic.Bool
	metered.Store(true)
	cfg := S4ChatConfig{CacheDir: dir, NetworkMeteredProvider: func() (bool, error) { return metered.Load(), nil }}
	keys := map[S4SourceRef]S4FileState{}
	var rows []chatRow
	var entries []cacheEntry
	var mu sync.Mutex
	var failDelete atomic.Bool
	var retried atomic.Bool
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) { noS3Departures(t, w, r) }, func(ctx context.Context, method string, input, out any) error {
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "file.get_policy":
			return s3TestReply(out, S4FileState{"cache_quota_bytes": 2 << 30})
		case "file.list_cache":
			indexed := append([]cacheEntry(nil), entries...)
			last := len(indexed) - 1
			switch indexState {
			case "missing":
				indexed = indexed[:last]
			case "undersized":
				indexed[last].Size = 1
			case "oversized":
				indexed[last].Size *= 2
			}
			return s3TestReply(out, S4FileState{"items": indexed})
		case "file.list_transfers":
			if input.(S4FileState)["after"] == nil {
				return s3TestReply(out, S4FileState{"items": rows[:1], "next": rows[0].ID})
			}
			return s3TestReply(out, S4FileState{"items": rows[1:]})
		case "file.get_key":
			return s3TestReply(out, keys[input.(S4SourceRef)])
		case "file.delete_cache":
			if failDelete.Swap(false) {
				return errors.New("index unavailable")
			}
			retried.Store(true)
		case "file.put_cache", "file.put_transfer", "file.delete_transfer", "file.put_policy":
		default:
			return &HelperRPCError{Code: -32001}
		}
		return s3TestReply(out, S4FileState{"ok": true})
	})
	core := new(S3Core)
	gen := startS3TestSession(t, core, client, identity)
	fixture := &S4Chat{cfg: cfg}
	plain := append([]byte{0xff, 0xfb, 0x90, 0}, make([]byte, 413)...)
	for i, source := range []string{"recent", "old", "alias", "incomplete", "missing", "unknown"} {
		data, key, obj := encryptedChatObject(t, plain)
		id := obj.ContentID
		size := int64(len(data))
		if source != "missing" {
			if err := os.WriteFile(filepath.Join(dir, id+".age"), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		entries = append(entries, cacheEntry{id, size, int64(i + 1)})
		if source == "unknown" {
			continue
		}
		ref := chatRef(source)
		a := chatAttachment{Kind: "audio", MIME: "audio/mpeg", Source: source, Content: id, Size: int64(len(plain)), CipherSize: size, Digest: s2Digest(plain)}
		index := chatIndex{Attachment: a, Room: "!room:test", Event: "$" + source, CipherDigest: s2Digest(data)}
		if source == "incomplete" {
			index.Attachment.CipherSize = 12 << 20
			size = 12 << 20
		}
		if err := fixture.storeIndex(index, key); err != nil {
			t.Fatal(err)
		}
		keys[ref] = S4FileState{"content_id": id, "age_key": s2Base64(key)}
		row := chatRow{S4SourceRef: ref, ID: ref.id(), Content: id, Completed: size, Total: size, Status: "completed"}
		if source == "incomplete" {
			row.Status = "queued"
			row.Completed = 0
		}
		rows = append(rows, row)
		if source == "alias" {
			index.Attachment.Source = "sent"
			index.OperationID = "sent-locally"
			index.Event = "$sent"
			keys[index.ref()] = keys[ref]
			if err := fixture.storeIndex(index, key); err != nil {
				t.Fatal(err)
			}
		}
	}
	chat, err := core.OpenS4Chat(ctx, gen, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer chat.Close()
	snap := chat.GetS4TransferSnapshot()
	if len(snap.Tasks) != 4 || snap.Capsule.Paused != 1 {
		t.Fatal(snap)
	}
	for _, task := range snap.Tasks {
		if task.Source.SourceID == "incomplete" && task.PauseReason != "metered_network" {
			t.Fatal(task)
		}
	}
	if err := chat.SetFileTaskAction(ctx, chatRef("incomplete").id(), "cancel"); err != nil {
		t.Fatal(err)
	}
	preview, err := chat.OpenPreview(ctx, chatRef("recent"))
	if err != nil {
		t.Fatal(err)
	}
	policy := snap.Policy
	policy.CacheQuotaBytes = entries[0].Size * 4
	if indexState == "undersized" {
		// The stale one-byte index would make all five files appear to fit.
		policy.CacheQuotaBytes++
	}
	retried.Store(false)
	failDelete.Store(true)
	if err := chat.SetS4TransferPolicy(ctx, policy); err == nil {
		t.Fatal("lost LRU index failure")
	}
	check := func(i int, exists bool) {
		t.Helper()
		_, err := os.Stat(filepath.Join(dir, entries[i].ID+".age"))
		if exists && err != nil || !exists && !os.IsNotExist(err) {
			t.Fatal(i, exists, err)
		}
	}
	check(1, false)
	if err := preview.Close(); err != nil {
		t.Fatal(err)
	}
	// The old file is gone. Retrying its index must leave the now idle
	// preview in place because the remaining four files fit exactly.
	if err := chat.SetS4TransferPolicy(ctx, policy); err != nil || !retried.Load() {
		t.Fatal("index retry", err)
	}
	check(0, true)
	preview, err = chat.OpenPreview(ctx, chatRef("recent"))
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 5 {
		group.Go(func() {
			if got, err := chat.ClearTransferCache(ctx); err != nil || got.Cleared != 0 || got.Skipped != 4 {
				t.Error(got, err)
			}
			if snap := chat.GetS4TransferSnapshot(); len(snap.Tasks) != 2 {
				t.Error(snap)
			}
		})
	}
	group.Wait()
	if got, err := chat.ClearTransferCache(ctx); err != nil || got.Cleared != 0 || got.Skipped != 4 {
		t.Fatal(got, err)
	}
	if err := preview.Close(); err != nil {
		t.Fatal(err)
	}
	retried.Store(false)
	failDelete.Store(true)
	if got, err := chat.ClearTransferCache(ctx); err == nil || got.Cleared != 1 {
		t.Fatal(got, err)
	}
	check(0, false)
	check(2, true)
	check(5, true)
	if _, err := chat.ClearTransferCache(ctx); err != nil || !retried.Load() {
		t.Fatal(err)
	}
	if chat.GetS4TransferSnapshot().Policy.CacheQuotaBytes != policy.CacheQuotaBytes {
		t.Fatal("quota changed")
	}
	chat.Close()
	if _, err := chat.ClearTransferCache(ctx); err == nil {
		t.Fatal("stale session")
	}
}

func TestS4MaintenanceJoinedFailure(t *testing.T) {
	var output bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&output)
	reportTransferError(errors.Join(context.Canceled, errS3StaleSession))
	if output.Len() != 0 {
		t.Fatal(output.String())
	}
	reportTransferError(errors.Join(errS3NotFound, context.Canceled, errS3StaleSession))
	if !bytes.Contains(output.Bytes(), []byte("REASON_NOT_FOUND")) {
		t.Fatalf("lost maintenance failure: %q", output.String())
	}
}

// OpenS4Chat only returns after restoration. Exercise the public clear
// operation between pages, while a completed download already looks idle.
func TestS4ClearDuringCacheRecovery(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	data, _, obj := encryptedChatObject(t, []byte("recover this ciphertext"))
	entry := cacheEntry{ID: obj.ContentID, Size: int64(len(data)), Accessed: 1}
	path := filepath.Join(dir, entry.ID+".age")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	ref := chatRef("recovering")
	row := chatRow{S4SourceRef: ref, ID: ref.id(), Content: entry.ID, Status: "completed", Completed: entry.Size, Total: entry.Size}
	chat := &S4Chat{ctx: ctx, cfg: S4ChatConfig{CacheDir: dir}, pool: newTransferCache(), changed: make(chan struct{}),
		contents: map[S4SourceRef]string{ref: entry.ID}, tasks: map[string]*chatTask{row.ID: {row: row}}}
	checked := false
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) { noS3Departures(t, w, r) }, func(ctx context.Context, method string, in, out any) error {
		switch method {
		case "file.list_cache":
			if in.(S4FileState)["after"] == nil {
				return s3TestReply(out, S4FileState{"items": []cacheEntry{entry}, "next": entry})
			}
			checked = true
			if got, err := chat.ClearTransferCache(ctx); err != nil || got != (S4CacheResult{Skipped: 1}) {
				t.Fatalf("between pages: %+v %v", got, err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
			return emptyTransferReply(method, out)
		case "file.delete_transfer", "file.delete_cache":
			return s3TestReply(out, S4FileState{"ok": true})
		default:
			return &HelperRPCError{Code: -32001}
		}
	})
	core := new(S3Core)
	startS3TestSession(t, core, client, identity)
	core.mu.Lock()
	chat.session = core.session
	core.mu.Unlock()
	if err := chat.restoreCache(ctx); err != nil || !checked {
		t.Fatalf("paged recovery: checked=%v err=%v", checked, err)
	}
	if got, err := chat.ClearTransferCache(ctx); err != nil || got != (S4CacheResult{Cleared: 1}) {
		t.Fatalf("after recovery: %+v %v", got, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected deletion after recovery, stat: %v", err)
	}
}
