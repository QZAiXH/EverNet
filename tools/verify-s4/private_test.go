package verifys4

import (
	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func (f *fixture) privateFiles(t *testing.T) {
	owner, a := f.chatDevice(t), f.chatDevice(t)
	owner.verify(t, a)
	a.verify(t, owner)
	space := privateSpace(t, owner, a)
	data := chatWave(256 * 1024)
	copy(data[64:], randomHex(24))
	f.samples = append(f.samples, data[64:112])
	card := publishPrivate(t, owner, space, data)
	grant := approvePrivate(t, owner, a, card, time.Now().Add(time.Minute).Unix())
	a.download(t, grant.S4SourceRef, data)
	f.scanLiveHelper(t, a.helper, "private download")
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

func publishPrivate(t *testing.T, d *chatDevice, space string, data []byte) core.S4PrivateFileCard {
	path := filepath.Join(t.TempDir(), "sample.wav")
	require(t, "write input", os.WriteFile(path, data, 0600))
	card, err := d.files.PublishPrivateFileFromPath(t.Context(), path, core.S4PrivateFileTarget{Kind: "space_file", SpaceID: space})
	require(t, "remove input", os.Remove(path))
	require(t, "publish", err)
	return card
}

func approvePrivate(t *testing.T, owner, a *chatDevice, card core.S4PrivateFileCard, deadline int64) core.S4FileGrant {
	ctx := t.Context()
	page, err := a.files.ListSpaceFiles(ctx, card.Target.SpaceID, core.S3PageRequest{})
	require(t, "verified listing", err)
	if len(page.Items) != 1 || page.Items[0] != card {
		t.Fatal("unexpected listing")
	}
	g, err := a.files.RequestFileGrant(ctx, card.S4SourceRef)
	require(t, "request", err)
	_, err = owner.files.ListFileGrants(ctx, card.ResourceRef, core.S3PageRequest{})
	require(t, "pending", err)
	_, err = owner.files.ApproveFileGrant(ctx, g.GrantID, g.VisitorDeviceRef, deadline)
	require(t, "approve", err)
	grants, err := a.files.ListFileGrants(ctx, card.ResourceRef, core.S3PageRequest{})
	require(t, "receive", err)
	if len(grants.Items) != 1 || grants.Items[0].Status != "approved" || *grants.Items[0].HardExp != deadline {
		t.Fatal("wrong approval")
	}
	return grants.Items[0]
}
