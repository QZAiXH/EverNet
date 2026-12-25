package verifys5

import (
	"strconv"
	"strings"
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
	otherRoom := bindRoom(t, owner, guest, other)
	otherAttachment := f.sendWave(t, owner, guest, otherRoom)
	preview := guest.previewAttachment(t, otherAttachment)
	checkOtherAttachment := func() {
		t.Helper()
		binding := guest.waitKey(t, otherAttachment.card.S4SourceRef, "live")
		if binding["room_id"] != otherRoom || binding["permit_id"] == "" {
			t.Fatal("unaffected attachment missing room or permit binding")
		}
		checkPreview(t, preview, otherAttachment.data)
		guest.permit(t, otherAttachment.meta)
	}
	checkOtherAttachment()
	service := publishService(t, owner, false)
	in := service.connect(t, guest, space)
	out := publishService(t, guest, false).connect(t, owner, space)
	unrelated := service.connect(t, guest, other)
	direct := service.connect(t, guest, "")
	mesh := openMesh(t, guest, service)
	affected, survivor := mesh.connect(t, in), mesh.connect(t, unrelated)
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
	absent := owner.sendFile(t, room, guest)
	if guest.waitKey(t, absent.card.S4SourceRef, "live")["permit_id"] != "" {
		t.Fatal("expected a timeline-only attachment")
	}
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
	mesh.cut(t, affected)
	survivor.alive(t)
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
	checkOtherAttachment()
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
	_, err := guest.files.ListAttachmentCards(ctx, room, core.S3PageRequest{})
	if !admissionRequired(err) {
		t.Fatalf("expected room admission denial after departure, got %v", err)
	}
	for _, file := range []chatFile{downloaded, untouched} {
		guest.waitKey(t, file.card.S4SourceRef, "missing")
	}
	guest.waitKey(t, absent.card.S4SourceRef, "missing")
	require(t, "withdraw while absent", owner.client.RevokeChatAttachmentSource(ctx, absent.meta.Source))
	hidden, err := core.NewS4RevocationFeed(guest.client, guest.ref).Snapshot(ctx, "")
	require(t, "absent recipient snapshot", err)
	for _, e := range hidden.Events {
		if e.SourceID == absent.meta.Source {
			t.Fatal("withdrawal visible outside the room")
		}
	}
	stream := "s5:" + digest([]byte(f.origin+"\x00"+guest.MXID+"\x00"+guest.ref)) + ":global"
	awaitChat(t, "advance past hidden withdrawal", func() bool {
		row, err := guest.helper.GetS4RevocationState(ctx, core.S4FileState{"stream": stream})
		require(t, "read absent checkpoint", err)
		cursor, _ := row["cursor"].(string)
		seq, err := strconv.ParseUint(cursor, 10, 64)
		require(t, "parse absent checkpoint", err)
		return seq >= hidden.HeadCursor
	})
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
	guest.waitKey(t, absent.card.S4SourceRef, "revoked")
	guest.waitKey(t, withdrawn.card.S4SourceRef, "revoked")
	_, err = guest.client.IssueChatAttachmentPermit(ctx, withdrawn.meta.Source, withdrawn.meta.Secret)
	deniedChat(t, err, 410, "REASON_SOURCE_REVOKED")
}

// Check the first post-departure cut, before polling any client for convergence.
func (d *chatDevice) assertCut(t *testing.T, room, space, permit string, want map[string]string) uint64 {
	snap, err := core.NewS4RevocationFeed(d.client, d.ref).Snapshot(t.Context(), "")
	require(t, "atomic departure snapshot", err)
	var roomSeq uint64
	permitDomains := map[string]bool{}
	found := map[string]bool{}
	var seqs []string
	for _, e := range snap.Events {
		switch {
		case e.Domain == "chat" && e.SourceKind == "room" && e.ResourceRef == room && e.SpaceID == space && e.VisitorDeviceRef == d.ref:
			roomSeq = e.Cursor
		case e.SourceKind == "attachment" && e.PermitID == permit && e.SpaceID == space && e.VisitorDeviceRef == d.ref:
			permitDomains[e.Domain] = true
		case e.Domain != "" && e.Domain == want[e.SourceID]:
			found[e.SourceID] = true
		default:
			continue
		}
		seqs = append(seqs, strconv.FormatUint(e.Cursor, 10))
	}
	if roomSeq == 0 || !permitDomains["chat"] || !permitDomains["file"] || len(found) != len(want) {
		t.Fatalf("incomplete departure cut room=%t permit domains=%v missing sources=%d", roomSeq != 0, permitDomains, len(want)-len(found))
	}
	// The feed exposes revocation_events.id as seq. Check the inserting
	// transaction of exactly those rows, including both directions of each grant.
	query := `BEGIN READ ONLY;
 SELECT count(*), count(DISTINCT xmin::text), count(DISTINCT domain)
 FROM revocation_events WHERE id IN (` + strings.Join(seqs, ",") + `);
 COMMIT;`
	out, err := d.fixture.stack.compose(t.Context(), "exec", "-T", "postgres", "psql", "-X", "-U", "postgres", "-d", "evernet", "-v", "ON_ERROR_STOP=1", "-Atq", "-c", query)
	require(t, "read departure transactions", err)
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(len(seqs))+"|1|3" {
		t.Fatalf("expected %d rows in one transaction across three domains, got rows|transactions|domains=%s", len(seqs), got)
	}
	t.Logf("verified shared xmin for %d chat/file/network revocations", len(seqs))
	return roomSeq
}
