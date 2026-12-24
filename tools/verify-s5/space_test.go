package verifys5

import (
	"strconv"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func (f *fixture) departure(t *testing.T, remove bool) {
	ctx := t.Context()
	owner, guest := f.device(t), f.device(t)
	room, space := f.spaceRoom(t, owner, guest)
	other := privateSpace(t, owner, guest)
	service := publishService(t, owner, false)
	in := service.connect(t, guest, space)
	out := publishService(t, guest, false).connect(t, owner, space)
	unrelated := service.connect(t, guest, other)
	direct := service.connect(t, guest, "")
	received := share(t, owner, guest, space)
	sent := share(t, guest, owner, space)
	otherFile := share(t, owner, guest, other)
	directFile := share(t, owner, guest, "")
	downloaded := owner.sendFile(t, room, guest)
	guest.download(t, downloaded.card.S4SourceRef, downloaded.data)
	old := guest.waitKey(t, downloaded.card.S4SourceRef, "live")["permit_id"]
	if old == "" {
		t.Fatal("download missing permit binding")
	}
	untouched := owner.sendFile(t, room, guest)
	withdrawn := owner.sendFile(t, room, guest)
	guest.download(t, withdrawn.card.S4SourceRef, withdrawn.data)
	require(t, "withdraw before departure", owner.files.RevokeChatAttachment(ctx, withdrawn.card.S4SourceRef, room, withdrawn.card.EventID))
	guest.waitKey(t, withdrawn.card.S4SourceRef, "revoked")
	if guest.waitKey(t, untouched.card.S4SourceRef, "live")["permit_id"] != "" {
		t.Fatal("unopened attachment already has a permit")
	}
	members := chatValue(t, "space members", owner.chat.ListSpaceMembers(ctx, owner.session, space))
	var membership string
	for _, m := range members {
		if m.MXID == guest.MXID {
			membership = m.MembershipID
		}
	}
	if membership == "" {
		t.Fatal("missing guest")
	}
	if remove {
		chatValue(t, "remove member", owner.chat.RemoveSpaceMember(ctx, owner.session, space, guest.MXID, membership))
	} else {
		chatValue(t, "leave space", guest.chat.LeaveSpace(ctx, guest.session, space, membership))
	}
	deadline := time.Now().Add(10 * time.Second)
	roomSeq := guest.assertCut(t, room, space, old, map[string]string{
		received.grant.SourceID: "file", sent.grant.SourceID: "file", in.source: "network", out.source: "network",
	})
	in.cut(t, deadline)
	out.cut(t, deadline)
	received.cut(t, deadline)
	sent.cut(t, deadline)
	for _, x := range []*transfer{received, sent} {
		x.guest.checkPermit(t, x.grant, 410, "REASON_GRANT_REVOKED")
	}
	for _, file := range []chatFile{downloaded, untouched} {
		guest.waitKey(t, file.card.S4SourceRef, "missing")
		_, err := guest.client.IssueChatAttachmentPermit(ctx, file.meta.Source, file.meta.Secret)
		deniedChat(t, err, 403, "REASON_FORBIDDEN")
	}
	unrelated.alive(t)
	direct.alive(t)
	otherFile.alive(t)
	directFile.alive(t)
	awaitChat(t, "space room unfrozen", func() bool {
		rooms := chatValue(t, "list space rooms", owner.chat.ListSpaceRooms(ctx, owner.session, space))
		for _, r := range rooms {
			if r.MatrixRoomID == room {
				return !r.Frozen
			}
		}
		return false
	})
	// Reading history while left must never recreate the purged bindings.
	page, err := guest.files.ListAttachmentCards(ctx, room, core.S3PageRequest{})
	if err == nil {
		for _, item := range page.Items {
			if item.Access == "available" {
				t.Fatal("attachment available while left")
			}
		}
	}
	for _, file := range []chatFile{downloaded, untouched} {
		guest.waitKey(t, file.card.S4SourceRef, "missing")
	}
	invite := chatValue(t, "reinvite", owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, nil))
	_, err = guest.client.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: invite.Code})
	require(t, "rejoin space", err)
	joinRoom(t, owner, guest, room)
	for _, file := range []chatFile{downloaded, untouched} {
		card := guest.card(t, room, file.card.EventID)
		if card.SourceID != file.meta.Source {
			t.Fatal("restored different attachment")
		}
		guest.download(t, card.S4SourceRef, file.data)
		binding := guest.waitKey(t, card.S4SourceRef, "live")
		seq, err := strconv.ParseUint(binding["recorded_seq"], 10, 64)
		require(t, "parse rejoined room cursor", err)
		if seq < roomSeq || binding["room_id"] != room || binding["permit_id"] == "" || binding["permit_id"] == old {
			t.Fatal("old attachment did not acquire a fresh room binding and permit")
		}
	}
	guest.waitKey(t, withdrawn.card.S4SourceRef, "revoked")
	_, err = guest.client.IssueChatAttachmentPermit(ctx, withdrawn.meta.Source, withdrawn.meta.Secret)
	deniedChat(t, err, 410, "REASON_SOURCE_REVOKED")
}

// Check the first post-departure cut, before polling any client for convergence.
func (d *chatDevice) assertCut(t *testing.T, room, space, permit string, want map[string]string) uint64 {
	snap, err := core.NewS4RevocationFeed(d.client, d.ref).Snapshot(t.Context(), "")
	require(t, "atomic departure snapshot", err)
	var roomSeq uint64
	foundPermit := false
	for _, e := range snap.Events {
		if e.SourceKind == "room" && e.ResourceRef == room && e.SpaceID == space && e.VisitorDeviceRef == d.ref {
			roomSeq = e.Cursor
		}
		if e.SourceKind == "attachment" && e.PermitID == permit && e.VisitorDeviceRef == d.ref {
			foundPermit = true
		}
		if e.Domain == want[e.SourceID] {
			delete(want, e.SourceID)
		}
	}
	if roomSeq == 0 || !foundPermit || len(want) != 0 {
		t.Fatalf("incomplete departure cut room=%t permit=%t missing sources=%d", roomSeq != 0, foundPermit, len(want))
	}
	return roomSeq
}
