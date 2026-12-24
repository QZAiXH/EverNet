package verifys4

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	core "github.com/QZAiXH/EverNet/core/go"
)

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

func (f *fixture) checkCache(t *testing.T, id string, put, get int) {
	t.Helper()
	for method, want := range map[string]int{"PUT": put, "GET": get} {
		status, _ := f.cacheResponses.Load(method + id)
		if status == nil && want == 0 {
			continue
		}
		if status != want {
			t.Fatalf("cache %s got %v want %d", method, status, want)
		}
	}
}

func (d *chatDevice) rebuild(t *testing.T, a attachment) {
	data, err := os.ReadFile(filepath.Join(d.cache, a.Content+".age"))
	require(t, "read offline ciphertext", err)
	obj, err := core.BuildS4CanonicalObject(data)
	require(t, "rebuild v2 info", err)
	seed, err := core.NewS4Seed(data)
	require(t, "rebuild seed", err)
	proof, ok := seed.ReadBlock(a.Content, 0)
	if obj.ContentID != a.Content || int64(seed.Size(a.Content)) != a.Size || !ok || !core.VerifyS4MerkleProof(obj.PiecesRoot, proof) {
		t.Fatal("rebuilt seed differs from Matrix object")
	}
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

func (f *fixture) chatSources(t *testing.T) {
	ctx := t.Context()
	owner, guest := f.chatDevice(t), f.chatDevice(t)
	room, _ := f.chatRoom(t, "temporary", owner, guest)
	data := f.markedWave(40000)
	event := owner.send(t, room, "file", ".wav", data)
	file := chatFile{data, guest.card(t, room, event), guest.attachment(t, room, event)}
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
	for _, source := range []attachment{a, twin} {
		var got bytes.Buffer
		require(t, "read shared object", guest.client.GetOfflineCache(ctx, a.Content, guest.permit(t, source), a.Size, &got))
		if !bytes.Equal(got.Bytes(), ciphertext) {
			t.Fatal("cache ciphertext differs")
		}
	}
	guest.download(t, file.card.S4SourceRef, file.data)
	guest.download(t, other.S4SourceRef, file.data)
	preview, err := guest.files.OpenPreview(ctx, other.S4SourceRef)
	require(t, "pin second source", err)
	defer preview.Close()
	deniedChat(t, guest.client.RevokeChatAttachmentSource(ctx, a.Source), 403, "REASON_FORBIDDEN")
	old := guest.permit(t, a)
	require(t, "withdraw attachment", owner.files.RevokeChatAttachment(ctx, file.card.S4SourceRef, room, file.card.EventID))
	_, err = guest.client.IssueChatAttachmentPermit(ctx, a.Source, a.Secret)
	deniedChat(t, err, 410, "REASON_SOURCE_REVOKED")
	deniedChat(t, guest.client.GetOfflineCache(ctx, a.Content, old, a.Size, io.Discard), 403, "")
	guest.clearCache(t, 0, 1)
	guest.checkDisk(t, a.Content, true)
	require(t, "release shared ciphertext", preview.Close())
	guest.clearCache(t, 1, 0)
	guest.checkDisk(t, a.Content, false)
	owner.stop()
	f.cacheResponses.Delete("GET" + a.Content)
	guest.download(t, other.S4SourceRef, file.data)
	f.checkCache(t, a.Content, 204, 206)
}

func (f *fixture) chatDeparture(t *testing.T, exit string) {
	ctx := t.Context()
	owner, guest, witness := f.chatDevice(t), f.chatDevice(t), f.chatDevice(t)
	guest.verify(t, witness)
	witness.verify(t, guest)
	kind := "temporary"
	if exit == "space_exit" {
		kind = "space"
	}
	room, space := f.chatRoom(t, kind, owner, witness, guest)
	file := owner.sendFile(t, room, guest)
	a := file.meta
	card := witness.card(t, room, file.card.EventID)
	witness.download(t, card.S4SourceRef, file.data)
	require(t, "clear local ciphertext", os.Remove(filepath.Join(witness.cache, a.Content+".age")))
	guest.permit(t, a)
	switch exit {
	case "leave":
		chatValue(t, "leave", guest.chat.LeaveRoom(ctx, guest.session, room, guest.join))
	case "kick":
		chatValue(t, "remove", owner.chat.RemoveRoomMember(ctx, owner.session, room, guest.MXID, guest.join))
	case "space_exit":
		members := chatValue(t, "space members", owner.chat.ListSpaceMembers(ctx, owner.session, space))
		var membership string
		for _, member := range members {
			if member.MXID == guest.MXID {
				membership = member.MembershipID
			}
		}
		chatValue(t, "leave space", guest.chat.LeaveSpace(ctx, guest.session, space, membership))
	}
	_, err := guest.client.IssueChatAttachmentPermit(ctx, a.Source, a.Secret)
	deniedChat(t, err, 403, "REASON_FORBIDDEN")
	if space != "" {
		awaitChat(t, "space compensation", func() bool {
			rooms := chatValue(t, "witness space rooms", witness.chat.ListSpaceRooms(ctx, witness.session, space))
			for _, bound := range rooms {
				if bound.MatrixRoomID == room {
					if bound.Frozen {
						t.Log("space room frozen during compensation")
					}
					return !bound.Frozen
				}
			}
			return false
		})
		_, err = guest.client.IssueChatAttachmentPermit(ctx, a.Source, a.Secret)
		deniedChat(t, err, 403, "REASON_FORBIDDEN")
	}
	f.cacheResponses.Delete("GET" + a.Content)
	witness.download(t, card.S4SourceRef, file.data)
	f.checkCache(t, a.Content, 204, 206)
}

func (f *fixture) chatFallback(t *testing.T, mode string) {
	owner := f.chatDevice(t)
	var tier *core.EasyTier
	if mode == "disabled" {
		network := overlayNetwork(t, t.Context())
		owner.overlay = &network
		tier = network.visitor
	}
	guest := f.deviceOnTier(t, tier, *verifyS4Helper)
	room, _ := f.chatRoom(t, "direct", owner, guest)
	var missed chatFile
	var put int
	if mode == "lru" {
		put = 204
		first := owner.sendFile(t, room, guest)
		missed = owner.sendFile(t, room, guest)
		guest.download(t, first.card.S4SourceRef, first.data)
		f.checkCache(t, first.meta.Content, 204, 206)
		require(t, "remove touched copy", os.Remove(filepath.Join(guest.cache, first.meta.Content+".age")))
		third := owner.sendFile(t, room, guest)
		for _, hit := range []chatFile{first, third} {
			f.cacheResponses.Delete("GET" + hit.meta.Content)
			guest.download(t, hit.card.S4SourceRef, hit.data)
			f.checkCache(t, hit.meta.Content, 204, 206)
		}
		if owner.served.Load() != 0 {
			t.Fatal("expected only cache hits")
		}
	} else {
		missed = owner.sendFile(t, room, guest)
	}
	guest.download(t, missed.card.S4SourceRef, missed.data)
	f.checkCache(t, missed.meta.Content, put, 404)
	if owner.served.Load() == 0 {
		t.Fatal("cache miss did not fetch peer blocks")
	}
}
