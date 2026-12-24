package verifys5

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func (f *fixture) restart(t *testing.T, crash bool) {
	ctx := t.Context()
	owner, guest := f.device(t), f.device(t)
	room, space := f.spaceRoom(t, owner, guest)
	marker := randomHex(30)
	f.samples = append(f.samples, []byte(marker))
	owner.confirm(t, chatValue(t, "send audit text", owner.chat.SendChatOperation(ctx, owner.session, room, randomHex(16), core.S3ChatAction{Kind: "text", Text: &marker})))
	attachment := owner.sendFile(t, room, guest)
	twin, _, _ := publishTwin(t, owner, guest, room, attachment)
	if guest.waitKey(t, twin.S4SourceRef, "live")["permit_id"] != "" {
		t.Fatal("timeline-only source already has a permit")
	}
	// Withdraw directly, leaving the Matrix event intact for timeline replay.
	require(t, "withdraw timeline-only twin", owner.client.RevokeChatAttachmentSource(ctx, twin.SourceID))
	guest.waitKey(t, twin.S4SourceRef, "revoked")
	guest.download(t, attachment.card.S4SourceRef, attachment.data)
	revoked := share(t, owner, guest, space)
	var key struct {
		Age string `json:"age_key"`
	}
	require(t, "sample private file key", guest.helper.Call(ctx, "file.get_key", revoked.grant.S4SourceRef, &key))
	raw, err := base64.RawURLEncoding.DecodeString(key.Age)
	require(t, "decode private key sample", err)
	if len(raw) != 32 {
		t.Fatal("missing private file key")
	}
	f.samples = append(f.samples, raw, []byte(key.Age))
	require(t, "revoke active file grant", owner.files.RevokeFileGrant(ctx, revoked.grant.GrantID))
	revoked.cut(t, time.Now().Add(10*time.Second))
	snapshot, err := core.NewS4RevocationFeed(guest.client, guest.ref).Snapshot(ctx, "")
	require(t, "pre-restart cut", err)
	var revokedAt, withdrawnAt uint64
	for _, event := range snapshot.Events {
		if event.SourceID == twin.SourceID && event.Domain == "file" && event.PermitID == "" {
			withdrawnAt = event.Cursor
		}
		if event.GrantID == revoked.grant.GrantID {
			revokedAt = event.Cursor
		}
	}
	if revokedAt == 0 || withdrawnAt == 0 {
		t.Fatal("missing revocation at checkpoint")
	}
	profile := filepath.Base(filepath.Dir(guest.cache))
	f.inventory(t, profile, attachment.meta.Content)
	f.scanLiveHelper(t, guest.helper, "before restart")
	if crash {
		proc, err := os.FindProcess(guest.helper.PID())
		require(t, "find guest Helper", err)
		require(t, "crash guest Helper", proc.Kill())
		guest.crashed = true
	}
	guest.stop()
	if !guest.helper.Reaped() {
		t.Fatal("old Helper still running")
	}
	require(t, "whole profile tree after exit", scanPlaintext(f.root, f.samples))
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s5."+profile)
	next := &chatDevice{fixture: f, helper: startHelper(t, profile), cache: guest.cache}
	require(t, "restore encrypted profile", next.helper.Call(ctx, "auth.restore_session", nil, &next.identity))
	if next.MXID != guest.MXID || next.Device != guest.Device {
		t.Fatal("wrong restored session")
	}
	// Check durable state before connecting to the control plane.
	next.waitKey(t, revoked.grant.S4SourceRef, "revoked")
	next.waitKey(t, twin.S4SourceRef, "revoked")
	next.waitKey(t, attachment.card.S4SourceRef, "live")
	stream := "s5:" + digest([]byte(f.origin+"\x00"+guest.MXID+"\x00"+guest.ref)) + ":global"
	row, err := next.helper.GetS4RevocationState(ctx, core.S4FileState{"stream": stream})
	require(t, "read restored checkpoint", err)
	cursor, _ := row["cursor"].(string)
	seq, err := strconv.ParseUint(cursor, 10, 64)
	require(t, "parse restored cursor", err)
	if seq < max(revokedAt, withdrawnAt) {
		t.Fatal("restored cursor predates observed grant revocation")
	}
	f.outage.arm(t, next, nil)
	f.openDevice(t, next)
	if next.ref != guest.ref {
		t.Fatal("device changed on restart")
	}
	ref := attachment.card.S4SourceRef
	if _, err := next.files.StartFileDownload(ctx, ref); err == nil || err.Error() != "S4 revocations unavailable" {
		t.Fatalf("expected initial fail-closed before signed refresh, got %v", err)
	}
	f.outage.resume()
	eventually(t, ctx, 10*time.Second, "resume valid attachment after signed refresh", func() error {
		if !next.syncer.ActiveFor(next.ref) {
			return errors.New("stopped subscription")
		}
		_, err := next.files.StartFileDownload(ctx, ref)
		return err
	})
	next.waitKey(t, revoked.grant.S4SourceRef, "revoked")
	preview, err := next.files.OpenPreview(ctx, revoked.grant.S4SourceRef)
	if preview != nil {
		preview.Close()
		t.Fatal("revoked file reopened")
	}
	if !core.IsS4PermitRevoked(err) {
		t.Fatalf("expected revoked permit after restart, got %v", err)
	}
	next.download(t, attachment.card.S4SourceRef, attachment.data)
	next.card(t, room, attachment.card.EventID)
	next.waitKey(t, twin.S4SourceRef, "revoked")
	next.stop()
	owner.stop()
	require(t, "scan after checkpoint", scanPlaintext(f.root, f.samples))
}

func (f *fixture) inventory(t *testing.T, profile, content string) {
	required := map[string]bool{"database": false, "wal": false, "shm": false, "cache": false}
	if runtime.GOOS == "linux" {
		required["vault"] = false
	}
	err := filepath.WalkDir(f.root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(f.root, path)
		if err != nil {
			return err
		}
		switch {
		case rel == filepath.Join(".vault", profile+".vault"):
			required["vault"] = true
		case rel == filepath.Join(profile, "files", content+".age"):
			required["cache"] = true
		case strings.HasPrefix(rel, profile+"/"):
			switch {
			case strings.HasSuffix(rel, ".sqlite3"), strings.HasSuffix(rel, ".db"):
				required["database"] = true
			case strings.HasSuffix(rel, "-wal"):
				required["wal"] = true
			case strings.HasSuffix(rel, "-shm"):
				required["shm"] = true
			}
		}
		return nil
	})
	require(t, "inventory", err)
	for kind, found := range required {
		if !found {
			t.Fatalf("missing audit target %s", kind)
		}
	}
}
