package verifys5

import (
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func (f *fixture) sources(t *testing.T) {
	ctx := t.Context()
	owner, guest := f.device(t), f.device(t)
	room, space := f.spaceRoom(t, owner, guest)
	service := publishService(t, owner, true)
	first := service.connect(t, guest, space)
	other := service.connect(t, guest, "")
	file := share(t, owner, guest, "")
	twin, err := owner.files.CreateFileSource(ctx, file.grant.ResourceRef, core.S4PrivateFileTarget{Kind: "direct_file", VisitorDeviceRef: guest.ref})
	require(t, "share same file directly", err)
	direct := approve(t, owner, guest, twin, file.data)
	if direct.id != file.id || file.grant.SourceID == direct.grant.SourceID {
		t.Fatal("expected distinct sources for one ciphertext")
	}
	f.withdrawTwin(t, owner, guest, room)
	file.alive(t)
	first.alive(t)
	require(t, "revoke file source", owner.files.RevokeFileSource(ctx, file.grant.S4SourceRef))
	file.cut(t, time.Now().Add(10*time.Second))
	direct.alive(t)
	first.alive(t)
	require(t, "revoke service source", owner.client.RevokeSource(ctx, first.source))
	first.cut(t, time.Now().Add(10*time.Second))
	other.alive(t)
	direct.alive(t)
}
