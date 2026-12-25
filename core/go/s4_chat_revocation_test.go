package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func TestS4ChatRestartAndRevocation(t *testing.T) {
	ctx := t.Context()
	// MPEG-1 Layer III at 128 kbit/s, 44.1 kHz without ID3.
	audio := append([]byte{0xff, 0xfb, 0x90, 0x00}, make([]byte, 413)...)
	if a, err := describeAttachment("audio", "clip.mp3", audio); err != nil || a.Duration != 26 {
		t.Fatal(a.Duration, err)
	}
	var revision uint64
	var items []any
	var mu sync.Mutex
	keys := map[string]S4FileState{}
	failures := 0
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) { noS3Departures(t, w, r) }, func(ctx context.Context, method string, input, out any) error {
		mu.Lock()
		defer mu.Unlock()
		revision++
		switch method {
		case "rooms.list":
			return chatRoomReply(out, revision, "joined")
		case "room.timeline":
			return s3SessionTestReply(out, revision, map[string]any{"items": items})
		case "file.get_policy", "file.list_cache", "file.list_transfers":
			return emptyTransferReply(method, out)
		case "file.put_key":
			row := input.(S4FileState)
			keys[row["source_id"].(string)] = row
		case "file.get_key":
			return s3TestReply(out, keys[input.(S4SourceRef).SourceID])
		case "file.revoke_key":
			source := input.(S4FileState)["source_id"].(string)
			if source == "one" && failures == 0 {
				failures++
				return errors.New("temporary storage failure")
			}
			delete(keys, source)
		default:
			return &HelperRPCError{Code: -32001}
		}
		return s3TestReply(out, map[string]bool{"ok": true})
	})
	cfg := S4ChatConfig{CacheDir: t.TempDir()}
	var contents []string
	for _, source := range []string{"one", "two", "three"} {
		data, key, obj := encryptedChatObject(t, audio)
		contents = append(contents, obj.ContentID)
		a := chatAttachment{Kind: "audio", Filename: "clip.mp3", MIME: "audio/mpeg", Duration: 26, Size: int64(len(audio)), Digest: s2Digest(audio), Key: s2Base64(key), Source: source, Secret: s2Base64(make([]byte, 32)), Content: obj.ContentID, CipherSize: int64(len(data))}
		items = append(items, map[string]any{"kind": "attachment", "event_id": "$" + source, "attachment": a})
	}
	open := func() *S4Chat {
		core := new(S3Core)
		gen := startS3TestSession(t, core, client, identity)
		chat, err := core.OpenS4Chat(ctx, gen, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return chat
	}
	chat := open()
	if _, err := chat.ListAttachmentCards(ctx, "!chat:test", S3PageRequest{}); err != nil {
		t.Fatal(err)
	}
	chat.Close()
	cfg.Sync = NewS4RevocationSynchronizer(S4RevocationConfig{})
	defer cfg.Sync.Close()
	chat = open()
	defer chat.Close()
	if err := chat.ApplyChatRedaction(ctx, "!chat:test", "$three"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	_, remaining := keys["three"]
	mu.Unlock()
	if remaining {
		t.Fatal("lost unstarted attachment after restart")
	}
	for i, source := range []string{"one", "two"} {
		if err := cfg.Sync.RegisterContentSnapshot(ctx, S4RevocationSnapshot{ContentID: contents[i], ActiveRevokedSourceIDs: []string{source}}); err != nil {
			t.Fatal(err)
		}
		err := chat.SaveFileToPath(ctx, chatRef(source), filepath.Join(t.TempDir(), "out"))
		if !IsS4PermitRevoked(err) || !IsS4PermitRevoked(fmt.Errorf("save: %w", err)) {
			t.Fatal("save did not check content revocation", err)
		}
	}
	if IsS4PermitRevoked(nil) || IsS4PermitRevoked(errors.New("S4 permit revoked")) {
		t.Fatal("unrelated result classified as revocation")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		done := len(keys) == 0 && failures == 1
		mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending tombstone or independent revocation lost")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestS4ChatMP3Preview(t *testing.T) {
	t.Run("room and attachment events", func(t *testing.T) { testChatMP3(t, false) })
	t.Run("queued then sent before restart and redacted before timeline", func(t *testing.T) { testChatMP3(t, true) })
}

func testChatMP3(t *testing.T, async bool) {
	audio := append([]byte{0xff, 0xfb, 0x90, 0x00}, make([]byte, 413)...)
	path := filepath.Join(t.TempDir(), "sample.mp3")
	if err := os.WriteFile(path, audio, 0600); err != nil {
		t.Fatal(err)
	}
	var revision uint64
	var key any
	var confirmed, revoked bool
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case s4FileContentsPath:
			if _, err := io.Copy(w, r.Body); err != nil {
				t.Error(err)
			}
		case chatSourcesPath:
			if _, err := io.WriteString(w, `{"sourceId":"clip","sourceSecret":"`+s2Base64(make([]byte, 32))+`"}`); err != nil {
				t.Error(err)
			}
		default:
			noS3Departures(t, w, r)
		}
	}, func(ctx context.Context, method string, input, out any) error {
		revision++
		switch method {
		case "rooms.list":
			return chatRoomReply(out, revision, "joined")
		case "file.get_policy", "file.list_cache", "file.list_transfers":
			return emptyTransferReply(method, out)
		case "file.put_key":
			key = input
		case "file.get_key":
			return s3TestReply(out, key)
		case "file.put_cache", "file.put_transfer":
		case "file.revoke_key":
			revoked = true
		case "message.enqueue":
			if async {
				return s3SessionTestReply(out, revision, map[string]any{"operation_id": "audio", "txn_id": "audio", "room_id": "!chat:test", "state": "sending", "action": map[string]string{"kind": "attachment"}})
			}
			fallthrough
		case "message.status":
			if method == "message.status" && (!confirmed || input.(map[string]any)["operation_id"] != "audio") {
				return ErrHelperProtocol
			}
			return s3SessionTestReply(out, revision, map[string]any{"operation_id": "audio", "txn_id": "audio", "room_id": "!chat:test", "state": "sent", "event_id": "$audio", "action": map[string]string{"kind": "attachment", "source_id": "clip"}})
		default:
			return &HelperRPCError{Code: -32001}
		}
		return s3TestReply(out, map[string]bool{"ok": true})
	})
	core := new(S3Core)
	ctx := t.Context()
	gen := startS3TestSession(t, core, client, identity)
	cfg := S4ChatConfig{CacheDir: t.TempDir(), Sync: NewS4RevocationSynchronizer(S4RevocationConfig{})}
	cfg.Publish = func(context.Context, *S4Blocks) error { return nil }
	cfg.Sync.deviceRef = "s3-device"
	core.BindRevocations(gen, cfg.Sync)
	before, _, _ := core.Watch(gen)
	if err := cfg.Sync.ApplyBatch(S4RevocationBatch{ScannedThrough: 1, Head: 1, Events: []S4RevocationEvent{{Cursor: 1, Domain: "chat", SourceKind: "room", SourceID: "room-binding-a", SpaceID: "a", VisitorDeviceRef: "s3-device", Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED}}}); err != nil {
		t.Fatal(err)
	}
	if after, _, _ := core.Watch(gen); after.Revision <= before.Revision {
		t.Fatal("room revocation missed before attachment service opened")
	}
	defer cfg.Sync.Close()
	chat, err := core.OpenS4Chat(ctx, gen, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer chat.Close()
	if _, err := chat.SendChatAttachmentFromPath(ctx, "!chat:test", "audio", "audio", path); err != nil {
		t.Fatal(err)
	}
	if async {
		confirmed = true
		chat.Close()
		core.EndSession(gen)
		core = new(S3Core)
		gen = startS3TestSession(t, core, client, identity)
		chat, err = core.OpenS4Chat(ctx, gen, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer chat.Close()
	}
	ref := chatRef("clip")
	preview, err := chat.OpenPreview(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	defer preview.Close()
	if preview.MIMEType != "audio/mpeg" {
		t.Fatal(preview.MIMEType)
	}
	if async {
		if err := chat.ApplyChatRedaction(ctx, "!chat:test", "$audio"); err != nil || !revoked {
			t.Fatal("queued attachment redaction lost after restart", err)
		}
	} else {
		cfg.Sync.Enforce(time.Now().Add(time.Minute))
		select {
		case <-preview.Revoked():
		default:
			t.Fatal("stale preview still open")
		}
		if _, err := chat.OpenPreview(ctx, ref); !errors.Is(err, errS4RevocationsUnavailable) {
			t.Fatal("stale cached preview", err)
		}
		if _, err := chat.StartFileDownload(ctx, ref); !errors.Is(err, errS4RevocationsUnavailable) {
			t.Fatal("stale download", err)
		}
		if revoked {
			t.Fatal("temporary expiry revoked key")
		}
		if err := cfg.Sync.ApplyBatch(S4RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
			t.Fatal(err)
		}
		preview, err = chat.OpenPreview(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		defer preview.Close()
		if err := cfg.Sync.ApplyBatch(S4RevocationBatch{ScannedThrough: 2, Head: 2, Events: []S4RevocationEvent{
			{Cursor: 2, Domain: "chat", SourceKind: "attachment", SourceID: "clip", VisitorDeviceRef: "s3-device", Reason: v1.Reason_REASON_SOURCE_REVOKED},
		}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-preview.Revoked():
		default:
			t.Fatal("batch returned before preview closed")
		}
		if !revoked {
			t.Fatal("batch returned before SQLCipher tombstone")
		}
	}
	if _, err := preview.ReadAt(make([]byte, 1), 0); err == nil {
		t.Fatal("preview read after snapshot")
	}
	select {
	case <-preview.Revoked():
	case <-time.After(time.Second):
		t.Fatal("no preview revocation")
	}
}

func TestAttachmentBindingRecovery(t *testing.T) {
	ctx := t.Context()
	_, key, obj := encryptedChatObject(t, []byte("test"))
	ref := chatRef("crash")
	index := chatIndex{Room: "!chat:test", Event: "$one", Attachment: chatAttachment{Source: ref.SourceID, Content: obj.ContentID, Key: s2Base64(key)}}
	var mu sync.Mutex
	var stored S4FileState
	var revision uint64
	fault := "lost"
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) { noS3Departures(t, w, r) }, func(ctx context.Context, method string, input, out any) error {
		mu.Lock()
		defer mu.Unlock()
		revision++
		switch method {
		case "rooms.list":
			return chatRoomReply(out, revision, "joined")
		case "file.get_policy", "file.list_cache", "file.list_transfers":
			return emptyTransferReply(method, out)
		case "file.get_key":
			return s3TestReply(out, stored)
		case "file.revoke_key":
			stored = nil
			return nil
		case "file.put_key":
			if fault == "reject" {
				return io.ErrUnexpectedEOF
			}
			stored = input.(S4FileState)
			if fault == "lost" {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		return &HelperRPCError{Code: -32001}
	})
	syncer := NewS4RevocationSynchronizer(S4RevocationConfig{})
	defer syncer.Close()
	cfg := S4ChatConfig{CacheDir: t.TempDir(), Sync: syncer}
	open := func() *S4Chat {
		core := new(S3Core)
		chat, err := core.OpenS4Chat(ctx, startS3TestSession(t, core, client, identity), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(chat.Close)
		return chat
	}
	if err := syncer.ApplyBatch(S4RevocationBatch{Head: 42, ScannedThrough: 42}); err != nil {
		t.Fatal(err)
	}
	chat := open()
	if err := chat.rememberAttachment(ctx, index); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	chat.Close()
	if err := syncer.ApplyBatch(S4RevocationBatch{Head: 43, ScannedThrough: 43}); err != nil {
		t.Fatal(err)
	}
	fault = ""
	chat = open()
	if err := chat.rememberAttachment(ctx, index); err != nil {
		t.Fatal(err)
	}
	got, k, err := chat.load(ctx, ref)
	clear(k)
	if err != nil || got.Access.RecordedSeq != 42 {
		t.Errorf("replayed at %d: %v", got.Access.RecordedSeq, err)
	}
	got.Access.PermitID = "new"
	for _, mode := range []string{"reject", "lost"} {
		mu.Lock()
		fault = mode
		mu.Unlock()
		if err := chat.updateIndex(ctx, got, key); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
		want := ""
		if mode == "lost" {
			want = "new"
		}
		chat.mu.Lock()
		tracked := chat.access[ref].PermitID
		chat.mu.Unlock()
		chat.Close()
		chat = open()
		loaded, k, err := chat.load(ctx, ref)
		clear(k)
		if err != nil || loaded.Access.PermitID != want || tracked != want {
			t.Errorf("%s: tracked=%q restarted=%q want %q: %v", mode, tracked, loaded.Access.PermitID, want, err)
		}
	}

	if err := syncer.commit(ctx, S4RevocationBatch{Head: 40, ScannedThrough: 40}, time.Now().Add(time.Minute), true); err != nil {
		t.Fatal(err)
	}
	// Model the helper's atomic reset while the encrypted metadata still says 42.
	mu.Lock()
	got.Access.RecordedSeq = 40
	stored = got.boundKey(key)
	mu.Unlock()
	loaded, k, err := chat.load(ctx, ref)
	clear(k)
	if err != nil || loaded.Access.RecordedSeq != 40 {
		t.Errorf("loaded reset sequence %d: %v", loaded.Access.RecordedSeq, err)
	}
	leave := S4RevocationEvent{Domain: "chat", SourceKind: "room", SourceID: "binding", SpaceID: "space", VisitorDeviceRef: "s3-device", ResourceRef: index.Room, Cursor: 41, Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED}
	if err := syncer.ApplyBatch(S4RevocationBatch{Head: 41, ScannedThrough: 41, Events: []S4RevocationEvent{leave}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(chat.path(ref.metadataName())); !os.IsNotExist(err) {
		t.Fatal("departure missed tracked attachment", err)
	}
}

func TestAttachmentDepartureDuringMembershipObservation(t *testing.T) {
	ctx := t.Context()
	syncer := NewS4RevocationSynchronizer(S4RevocationConfig{Feed: &lowerHeadFeed{}})
	defer syncer.Close()
	_, key, obj := encryptedChatObject(t, []byte("timeline"))
	index := chatIndex{Room: "!chat:test", Event: "$one", Attachment: chatAttachment{Source: "one", Content: obj.ContentID, Key: s2Base64(key)}}
	var mu sync.Mutex
	var revision uint64
	var writes int
	var tombstone string
	type delayedObservation struct{}
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) { noS3Departures(t, w, r) }, func(ctx context.Context, method string, input, out any) error {
		mu.Lock()
		defer mu.Unlock()
		revision++
		switch method {
		case "rooms.list":
			if err := chatRoomReply(out, revision, "joined"); err != nil {
				return err
			}
			if ctx.Value(delayedObservation{}) != nil {
				// Deliver the departure after observing joined, before returning that observation.
				leave := S4RevocationEvent{Cursor: 1, Domain: "chat", SourceKind: "room", SourceID: "leave", SpaceID: "space", ResourceRef: index.Room, VisitorDeviceRef: "s3-device", Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED}
				return syncer.ApplyBatch(S4RevocationBatch{Head: 1, ScannedThrough: 1, Events: []S4RevocationEvent{leave}})
			}
			return nil
		case "file.get_policy", "file.list_cache", "file.list_transfers":
			return emptyTransferReply(method, out)
		case "room.timeline":
			withdrawn := index.Attachment
			withdrawn.Source = "gone"
			return s3SessionTestReply(out, revision, map[string]any{"items": []any{
				map[string]any{"kind": "attachment", "event_id": "$gone", "attachment": withdrawn},
				map[string]any{"kind": "attachment", "event_id": "$one", "attachment": index.Attachment},
			}})
		case "file.revoke_key":
			tombstone = input.(S4FileState)["source_id"].(string)
			return nil
		case "file.get_key":
			return s3TestReply(out, nil)
		case "file.put_key":
			writes++
			return nil
		}
		return &HelperRPCError{Code: -32001}
	})
	core := new(S3Core)
	chat, err := core.OpenS4Chat(ctx, startS3TestSession(t, core, client, identity), S4ChatConfig{CacheDir: t.TempDir(), Sync: syncer})
	if err != nil {
		t.Fatal(err)
	}
	defer chat.Close()
	err = chat.rememberAttachment(context.WithValue(ctx, delayedObservation{}, true), index)
	if !errors.Is(err, errS4PermitRevoked) || writes != 0 {
		t.Fatalf("stale joined observation published %d keys: %v", writes, err)
	}
	// Advance past the invisible withdrawal at 39 while absent. On rejoin
	// the snapshot includes it, even though the incremental page was empty.
	if err := syncer.ApplyBatch(S4RevocationBatch{Head: 40, ScannedThrough: 40}); err != nil {
		t.Fatal(err)
	}
	cards, err := chat.ListAttachmentCards(ctx, index.Room, S3PageRequest{})
	if err != nil || len(cards.Items) != 2 || cards.Items[0].Access != "revoked" || cards.Items[1].Access != "available" || tombstone != "gone" || writes != 1 {
		t.Fatalf("rejoin wrote %d keys, tombstone=%q err=%v", writes, tombstone, err)
	}
}
