package verifys5

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func (f *fixture) spaceRoom(t *testing.T, owner, guest *chatDevice) (string, string) {
	owner.verify(t, guest)
	guest.verify(t, owner)
	space := privateSpace(t, owner, guest)
	return bindRoom(t, owner, guest, space), space
}

func bindRoom(t *testing.T, owner, guest *chatDevice, space string) string {
	ctx := t.Context()
	bound := chatValue(t, "bind room", owner.chat.CreateSpaceRoom(ctx, owner.session, space, "S5 associated"))
	if bound.BindingID == "" || bound.SpaceID != space {
		t.Fatal("missing binding")
	}
	room := bound.RoomID

	joinRoom(t, owner, guest, room)
	return room
}

func joinRoom(t *testing.T, owner, guest *chatDevice, room string) {
	ctx := t.Context()
	invite := chatValue(t, "invite member", owner.chat.InviteToRoom(ctx, owner.session, room, guest.MXID))
	guest.accept(t, room, invite.InviteEventID)
	awaitChat(t, "reciprocal admission", func() bool {
		ready := true
		for _, d := range []*chatDevice{owner, guest} {
			result := d.chat.ConfirmRoomMembers(ctx, d.session, room)
			if !result.OK || result.Value == nil || len(*result.Value) != 0 {
				ready = false
			}
		}
		return ready
	})
}

func chatWave(size int) []byte {
	data := make([]byte, size)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(size-8))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 16000)
	binary.LittleEndian.PutUint32(data[28:], 32000)
	binary.LittleEndian.PutUint16(data[32:], 2)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], uint32(size-44))
	copy(data[44:], randomHex(32))
	return data
}

func checkPreview(t *testing.T, p *core.S4Preview, data []byte) {
	t.Helper()
	got, err := io.ReadAll(io.NewSectionReader(p, 0, p.PlaintextSize))

	require(t, "read preview", err)
	if !bytes.Equal(got, data) {
		t.Fatal("preview bytes differ")
	}
}

func (owner *chatDevice) send(t *testing.T, room, kind, ext string, data []byte) string {
	ctx := t.Context()
	name := randomHex(16) + ext
	if len(data) < 92 {
		t.Fatal("missing payload scan marker")
	}
	owner.fixture.samples = append(owner.fixture.samples, bytes.Clone(data[44:92]), []byte(name))
	path := filepath.Join(t.TempDir(), name)
	require(t, "write fixture", os.WriteFile(path, data, 0600))
	op, err := owner.files.SendChatAttachmentFromPath(ctx, room, randomHex(16), kind, path)
	require(t, "send "+kind, err)
	return owner.confirm(t, op)
}

func (owner *chatDevice) confirm(t *testing.T, op core.S3Operation) string {
	ctx := t.Context()
	awaitChat(t, "confirmed send", func() bool {
		status := chatValue(t, "attachment status", owner.chat.ChatOperationStatus(ctx, owner.session, op.OperationID))

		op = status
		if op.State == "failed" {
			t.Fatalf("send failed: %s", op.Reason)
		}
		return op.State == "sent" && op.EventID != ""
	})
	return op.EventID
}

// Keep private fields inside the Helper fixture. The public card omits them.
type attachment struct {
	Kind      string `json:"media_kind"`
	Name      string `json:"filename"`
	MIME      string `json:"mime_type"`
	PlainSize int64  `json:"plaintext_size"`
	Digest    string `json:"plaintext_sha256"`
	Size      int64  `json:"ciphertext_size"`
	Content   string `json:"content_id"`
	Source    string `json:"source_id"`
	Secret    string `json:"source_secret"`
	Key       string `json:"age_key"`
}

func (d *chatDevice) attachment(t *testing.T, room, event string) attachment {
	var page struct {
		Items []struct {
			Event      string     `json:"event_id"`
			Attachment attachment `json:"attachment"`
		}
	}
	params := map[string]any{"session_generation": d.Generation, "room_id": room, "include_attachments": true}
	awaitChat(t, "attachment metadata admission", func() bool {
		return timelineReady(t, d.helper.Call(t.Context(), "room.timeline", params, &page))
	})
	for _, item := range page.Items {
		if item.Event != event {
			continue
		}
		a := item.Attachment
		raw, err := base64.RawURLEncoding.DecodeString(a.Key)
		require(t, "decode fixture key", err)
		if len(raw) != 32 || a.Secret == "" || len(a.Content) != 64 {
			t.Fatal("missing attachment metadata")
		}
		d.fixture.samples = append(d.fixture.samples, raw, []byte(a.Key), []byte(a.Secret))
		return a
	}
	t.Fatal("missing attachment")
	return attachment{}
}

func (d *chatDevice) permit(t *testing.T, a attachment) string {
	issued, err := d.client.IssueChatAttachmentPermit(t.Context(), a.Source, a.Secret)
	require(t, "issue chat permit", err)
	return issued.FilePermit
}

func deniedChat(t *testing.T, err error, status int, reason string) {
	t.Helper()
	var failure *core.HTTPError
	if !errors.As(err, &failure) || failure.StatusCode != status || reason != "" && failure.Reason != reason {
		t.Fatalf("expected HTTP %d %s, got %v", status, reason, err)
	}
}

type chatFile struct {
	data []byte
	card core.S4AttachmentCard
	meta attachment
}

func (owner *chatDevice) sendFile(t *testing.T, room string, guest *chatDevice) chatFile {
	t.Helper()
	data := []byte(randomHex(20000))
	event := owner.send(t, room, "file", ".bin", data)
	card := guest.card(t, room, event)
	meta := guest.attachment(t, room, event)
	if card.SourceID != meta.Source || card.MediaKind != "file" {
		t.Fatal("file card and event disagree")
	}
	return chatFile{data, card, meta}
}

func (f *fixture) sendWave(t *testing.T, owner, guest *chatDevice, room string) chatFile {
	data := f.markedWave(40000)
	event := owner.send(t, room, "file", ".wav", data)
	return chatFile{data, guest.card(t, room, event), guest.attachment(t, room, event)}
}

func (d *chatDevice) previewAttachment(t *testing.T, file chatFile) *core.S4Preview {
	d.download(t, file.card.S4SourceRef, file.data)
	preview, err := d.files.OpenPreview(t.Context(), file.card.S4SourceRef)
	require(t, "open chat preview", err)
	t.Cleanup(func() { _ = preview.Close() })
	return preview
}

func (f *fixture) withdrawTwin(t *testing.T, owner, guest *chatDevice, room string) {
	ctx := t.Context()
	file := f.sendWave(t, owner, guest, room)
	other, twin, ciphertext := publishTwin(t, owner, guest, room, file)
	a := file.meta
	for _, source := range []attachment{a, twin} {
		var got bytes.Buffer
		require(t, "read shared object", guest.client.GetOfflineCache(ctx, a.Content, guest.permit(t, source), a.Size, &got))
		if !bytes.Equal(got.Bytes(), ciphertext) {
			t.Fatal("cache ciphertext differs")
		}
	}
	guest.download(t, file.card.S4SourceRef, file.data)
	guest.download(t, other.S4SourceRef, file.data)
	original, err := guest.files.OpenPreview(ctx, file.card.S4SourceRef)
	require(t, "open first preview", err)
	defer original.Close()
	preview, err := guest.files.OpenPreview(ctx, other.S4SourceRef)
	require(t, "pin second source", err)
	defer preview.Close()
	deniedChat(t, guest.client.RevokeChatAttachmentSource(ctx, a.Source), 403, "REASON_FORBIDDEN")
	old := guest.permit(t, a)
	require(t, "withdraw attachment", owner.files.RevokeChatAttachment(ctx, file.card.S4SourceRef, room, file.card.EventID))
	_, err = guest.client.IssueChatAttachmentPermit(ctx, a.Source, a.Secret)
	deniedChat(t, err, 410, "REASON_SOURCE_REVOKED")
	deniedChat(t, guest.client.GetOfflineCache(ctx, a.Content, old, a.Size, io.Discard), 403, "")

	guest.waitKey(t, file.card.S4SourceRef, "revoked")
	select {
	case <-original.Revoked():
	case <-time.After(10 * time.Second):
		t.Fatal("original preview still active")
	}
	checkPreview(t, preview, file.data)
	guest.permit(t, twin)
}

func (d *chatDevice) waitKey(t *testing.T, ref core.S4SourceRef, want string) map[string]string {
	t.Helper()
	var access map[string]string
	eventually(t, t.Context(), 10*time.Second, "file key "+want, func() error {
		var row *struct {
			Revoked bool
			Access  map[string]string
			Key     string `json:"age_key"`
		}
		require(t, "get SQLCipher key", d.helper.Call(t.Context(), "file.get_key", ref, &row))
		switch want {
		case "missing":
			if row == nil {
				return nil
			}
		case "revoked":
			if row != nil && row.Revoked && row.Key == "" {
				return nil
			}
		case "live":
			if row != nil && !row.Revoked && row.Key != "" {
				access = row.Access
				return nil
			}
		}
		return errors.New("unexpected key state")
	})
	return access
}

func publishTwin(t *testing.T, owner, guest *chatDevice, room string, file chatFile) (core.S4AttachmentCard, attachment, []byte) {
	t.Helper()
	ctx := t.Context()
	a := file.meta
	ciphertext, err := os.ReadFile(filepath.Join(owner.cache, a.Content+".age"))
	require(t, "read published ciphertext", err)
	source, err := owner.client.CreateChatAttachmentSource(ctx, room, a.Content, true)
	require(t, "second source", err)
	require(t, "link second source", owner.client.PutOfflineCache(ctx, a.Content, source.UploadTicket, ciphertext))
	twin := a
	twin.Source, twin.Secret = source.SourceId, source.SourceSecret
	op := randomHex(16)
	action := struct {
		Kind string `json:"kind"`
		attachment
	}{"attachment", twin}
	params := map[string]any{"session_generation": owner.Generation, "room_id": room, "operation_id": op, "action": action}
	var result core.S3Operation
	require(t, "enqueue second source", owner.helper.Call(ctx, "message.enqueue", params, &result))
	second := owner.confirm(t, result)
	other := guest.card(t, room, second)
	if second == file.card.EventID || other.SourceID == file.card.SourceID || other.SourceID != twin.Source || guest.attachment(t, room, second).Content != a.Content {
		t.Fatal("expected distinct sources bound to shared ciphertext")
	}
	return other, twin, ciphertext
}
