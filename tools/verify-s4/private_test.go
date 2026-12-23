package verifys4

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func (f *fixture) markedWave(size int) []byte {
	data := chatWave(size)
	copy(data[64:], randomHex(24))
	f.samples = append(f.samples, data[64:112])
	return data
}

func (f *fixture) privateFiles(t *testing.T) {
	owner, a := f.chatDevice(t), f.chatDevice(t)
	owner.verify(t, a)
	a.verify(t, owner)
	b := f.sibling(t, a)
	data := f.markedWave(256 * 1024)
	direct := publishPrivate(t, owner, core.S4PrivateFileTarget{Kind: "direct_file", VisitorDeviceRef: a.deviceRef(t)}, data)
	published, err := owner.files.ListDirectFiles(t.Context(), core.S3PageRequest{})
	require(t, "publisher direct listing", err)
	if !slices.Contains(published.Items, direct) || direct.OriginDeviceRef != owner.deviceRef(t) {
		t.Fatal("publisher lost its direct source after refresh")
	}
	page, err := b.files.ListDirectFiles(t.Context(), core.S3PageRequest{})
	require(t, "sibling direct listing", err)
	if len(page.Items) != 0 {
		t.Fatal("sibling saw targeted source")
	}
	_, err = b.client.GetDeviceFileEncryptionKey(t.Context(), owner.deviceRef(t))
	deniedChat(t, err, 403, "REASON_FORBIDDEN")
	directGrant := approvePrivate(t, owner, a, direct, time.Now().Add(5*time.Minute).Unix())
	b.checkIsolation(t, a, directGrant)
	space := privateSpace(t, owner, a)
	card := publishPrivate(t, owner, core.S4PrivateFileTarget{Kind: "space_file", SpaceID: space}, data)
	f.invalidBinding(t, owner, false, func() error {
		_, err := a.files.ListSpaceFiles(t.Context(), space, core.S3PageRequest{})
		return err
	})
	grant := approvePrivate(t, owner, a, card, time.Now().Add(time.Minute).Unix())
	b.checkPermit(t, grant, 403, "REASON_FORBIDDEN")
	a.download(t, grant.S4SourceRef, data)
	f.scanLiveHelper(t, a.helper, "private download")
	peer, _ := a.activePrivate(t, owner, grant)
	preview, err := a.files.OpenPreview(t.Context(), grant.S4SourceRef)
	require(t, "open before revocation", err)
	defer preview.Close()
	require(t, "revoke A grant", owner.files.RevokeFileGrant(t.Context(), grant.GrantID))
	disconnected(t, peer, time.Now().Add(10*time.Second))
	select {
	case <-preview.Revoked():
	case <-time.After(10 * time.Second):
		t.Fatal("active preview survived revocation")
	}
	a.checkPermit(t, grant, 410, "REASON_GRANT_REVOKED")
	a.checkTombstone(t, card)
	a = a.restartPrivate(t)
	a.checkTombstone(t, card)
	a.download(t, directGrant.S4SourceRef, data)
	privateExpiry(t, owner, a, space)
	privateDepartures(t, owner, a, directGrant, data)
	f.scanLiveHelper(t, a.helper, "private expiry and departures")
}

func privateSpace(t *testing.T, owner, a *chatDevice) string {
	ctx := t.Context()
	created, err := owner.client.CreateSpace(ctx, &v1.CreateSpaceRequest{Name: "Private"})
	require(t, "create space", err)
	space := created.Space.SpaceId
	invite := chatValue(t, "invite", owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, nil))
	_, err = a.client.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: invite.Code})
	require(t, "join", err)
	return space
}

func publishPrivate(t *testing.T, d *chatDevice, target core.S4PrivateFileTarget, data []byte) core.S4PrivateFileCard {
	path := filepath.Join(t.TempDir(), "sample.wav")
	require(t, "write input", os.WriteFile(path, data, 0600))
	card, err := d.files.PublishPrivateFileFromPath(t.Context(), path, target)
	require(t, "remove input", os.Remove(path))
	require(t, "publish", err)
	return card
}

func approvePrivate(t *testing.T, owner, a *chatDevice, card core.S4PrivateFileCard, deadline int64) core.S4FileGrant {
	return approveVisitor(t, owner, a, card, deadline, 1)
}

func approveVisitor(t *testing.T, owner, a *chatDevice, card core.S4PrivateFileCard, deadline int64, expectedGrants int) core.S4FileGrant {
	ctx := t.Context()
	var page core.S3Page[core.S4PrivateFileCard]
	var err error
	if card.Target.Kind == "direct_file" {
		page, err = a.files.ListDirectFiles(ctx, core.S3PageRequest{})
	} else {
		page, err = a.files.ListSpaceFiles(ctx, card.Target.SpaceID, core.S3PageRequest{})
	}
	require(t, "verified listing", err)
	if !slices.Contains(page.Items, card) {
		t.Fatal("unexpected listing")
	}
	g, err := a.files.RequestFileGrant(ctx, card.S4SourceRef)
	require(t, "request", err)
	pending, err := owner.files.ListFileGrants(ctx, card.ResourceRef, core.S3PageRequest{})
	require(t, "pending", err)
	if g.Status != "pending" || g.VisitorDeviceRef != a.deviceRef(t) || len(pending.Items) != expectedGrants || !slices.Contains(pending.Items, g) {
		t.Fatal("publisher did not receive the pending device grant")
	}
	owner.fixture.invalidBinding(t, a, true, func() error {
		_, err := owner.files.ApproveFileGrant(ctx, g.GrantID, g.VisitorDeviceRef, deadline)
		return err
	})
	_, err = owner.files.ApproveFileGrant(ctx, g.GrantID, g.VisitorDeviceRef, deadline)
	require(t, "approve", err)
	grants, err := a.files.ListFileGrants(ctx, card.ResourceRef, core.S3PageRequest{})
	require(t, "receive", err)
	if len(grants.Items) != 1 || grants.Items[0].Status != "approved" || grants.Items[0].HardExp == nil || *grants.Items[0].HardExp != deadline {
		t.Fatal("wrong approval")
	}
	return grants.Items[0]
}

func (d *chatDevice) checkTombstone(t *testing.T, card core.S4PrivateFileCard) {
	t.Helper()
	ctx := t.Context()
	ref := card.S4SourceRef
	check := func() {
		var row struct {
			Revoked bool
			Key     string `json:"age_key"`
		}
		require(t, "read tombstone", d.helper.Call(ctx, "file.get_key", ref, &row))
		if !row.Revoked || row.Key != "" {
			t.Fatal("expected tombstone without key")
		}
	}
	check()
	page, err := d.files.ListSpaceFiles(ctx, card.Target.SpaceID, core.S3PageRequest{})
	require(t, "refresh after grant revocation", err)
	if !slices.Contains(page.Items, card) {
		t.Fatal("grant revocation hid the shared source")
	}
	grants, err := d.files.ListFileGrants(ctx, card.ResourceRef, core.S3PageRequest{})
	require(t, "refresh revoked grant", err)
	if len(grants.Items) != 1 || grants.Items[0].Status != "revoked" {
		t.Fatal("revoked grant revived")
	}
	check()
	if p, err := d.files.OpenPreview(ctx, ref); err == nil {
		p.Close()
		t.Fatal("revoked preview reopened")
	}
	path := filepath.Join(t.TempDir(), "revoked")
	if err := d.files.SaveFileToPath(ctx, ref, path); err == nil {
		t.Fatal("revoked save succeeded")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("revoked save left output")
	}
}

func privateExpiry(t *testing.T, owner, a *chatDevice, space string) {
	ctx := t.Context()
	data := owner.fixture.markedWave(2 << 20)
	// Pace this seeder so even a local download spans the hard deadline.
	owner.seedDelay = 100 * time.Millisecond
	card := publishPrivate(t, owner, core.S4PrivateFileTarget{Kind: "space_file", SpaceID: space}, data)
	owner.seedDelay = 0
	deadline := time.Now().Add(7 * time.Second).Truncate(time.Second)
	grant := approvePrivate(t, owner, a, card, deadline.Unix())
	first, _ := a.activePrivate(t, owner, grant)
	require(t, "disconnect first peer", first.Close())
	peer, _ := a.activePrivate(t, owner, grant)
	id, err := a.files.StartFileDownload(ctx, grant.S4SourceRef)
	require(t, "start expiring download", err)
	task := func() core.S4TransferTask {
		for _, task := range a.files.GetS4TransferSnapshot().Tasks {
			if task.ID == id {
				return task
			}
		}
		t.Fatal("missing private transfer")
		return core.S4TransferTask{}
	}
	if time.Until(deadline) < time.Second {
		t.Fatal("insufficient time to observe active transfer")
	}
	time.Sleep(time.Until(deadline.Add(-500 * time.Millisecond)))
	before := task()
	if before.Status != "active" || before.Completed == 0 || before.Completed >= before.Total {
		t.Fatalf("expected partial active download, got %s %d/%d", before.Status, before.Completed, before.Total)
	}
	disconnected(t, peer, deadline.Add(2*time.Second))
	if time.Now().Before(deadline) {
		t.Fatal("peer closed before deadline")
	}
	for task().Status == "active" && time.Now().Before(deadline.Add(2*time.Second)) {
		time.Sleep(20 * time.Millisecond)
	}
	if task().Status != "failed" {
		t.Fatal("transfer did not stop at hard_exp")
	}
	a.checkPermit(t, grant, 410, "REASON_GRANT_EXPIRED")
	if err := a.files.SetFileTaskAction(ctx, id, "retry"); err == nil {
		t.Fatal("retry extended expired grant")
	}
	grants, err := a.files.ListFileGrants(ctx, card.ResourceRef, core.S3PageRequest{})
	require(t, "refresh expired grant", err)
	if len(grants.Items) != 1 || grants.Items[0].Status != "expired" || grants.Items[0].HardExp == nil || *grants.Items[0].HardExp != deadline.Unix() {
		t.Fatal("refresh changed expired deadline")
	}
}

func privateDepartures(t *testing.T, owner, a *chatDevice, direct core.S4FileGrant, data []byte) {
	ctx := t.Context()
	share := func(publisher, visitor *chatDevice, space string) core.S4FileGrant {
		card := publishPrivate(t, publisher, core.S4PrivateFileTarget{Kind: "space_file", SpaceID: space}, data)
		return approvePrivate(t, publisher, visitor, card, time.Now().Add(5*time.Minute).Unix())
	}
	other := share(owner, a, privateSpace(t, owner, a))
	for _, exit := range []string{"leave", "remove"} {
		space := privateSpace(t, owner, a)
		inbound := share(owner, a, space)
		outbound := share(a, owner, space)
		members := chatValue(t, "space members", owner.chat.ListSpaceMembers(ctx, owner.session, space))
		var membership string
		for _, m := range members {
			if m.MXID == a.MXID {
				membership = m.MembershipID
			}
		}
		if membership == "" {
			t.Fatal("missing visitor membership")
		}
		in, _ := a.activePrivate(t, owner, inbound)
		out, _ := owner.activePrivate(t, a, outbound)
		otherPeer, otherFile := a.activePrivate(t, owner, other)
		directPeer, directFile := a.activePrivate(t, owner, direct)
		if exit == "leave" {
			chatValue(t, "leave space", a.chat.LeaveSpace(ctx, a.session, space, membership))
		} else {
			chatValue(t, "remove member", owner.chat.RemoveSpaceMember(ctx, owner.session, space, a.MXID, membership))
		}
		deadline := time.Now().Add(10 * time.Second)
		a.checkPermit(t, inbound, 410, "REASON_GRANT_REVOKED")
		owner.checkPermit(t, outbound, 410, "REASON_GRANT_REVOKED")
		disconnected(t, in, deadline)
		disconnected(t, out, deadline)
		otherFile.checkBlock(t, otherPeer, 1)
		directFile.checkBlock(t, directPeer, 1)
		require(t, "close unrelated space peer", otherPeer.Close())
		require(t, "close direct peer", directPeer.Close())
		for _, g := range []core.S4FileGrant{other, direct} {
			peer, _ := a.activePrivate(t, owner, g)
			require(t, "close reconnected peer", peer.Close())
			a.download(t, g.S4SourceRef, data)
		}
	}
}
