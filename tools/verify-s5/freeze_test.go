package verifys5

import (
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func (f *fixture) freeze(t *testing.T) {
	ctx := t.Context()
	owner, guest := f.device(t), f.device(t)
	room, space := f.spaceRoom(t, owner, guest)
	attachment := f.sendWave(t, owner, guest, room)
	preview := guest.previewAttachment(t, attachment)
	guest.permit(t, attachment.meta)
	file := share(t, owner, guest, space)
	tcp := publishService(t, owner, false).connect(t, guest, space)
	checkPreview(t, preview, attachment.data)
	// Wait for the active-holder refresh without prompting a control-plane
	// revalidation from the rotated account.
	require(t, "rotate Matrix master key", guest.helper.Call(ctx, "recovery.reset_identity", map[string]string{"password": guest.password}, &struct{}{}))
	deadline := time.Now().Add(15 * time.Second)
	expectClose(t, file.peer, deadline)
	expectClose(t, tcp.conn, deadline)
	expectPreviewClosed(t, preview, deadline)
	cut, err := core.NewS4RevocationFeed(owner.client, owner.ref).Snapshot(ctx, "")
	require(t, "publisher freeze snapshot", err)
	want := map[string]bool{tcp.source: true, file.grant.SourceID: true, attachment.meta.Source: true}
	for _, e := range cut.Events {
		if e.Reason == v1.Reason_REASON_ACCOUNT_KEY_FROZEN {
			delete(want, e.SourceID)
		}
	}
	if len(want) != 0 {
		t.Fatalf("freeze missing %d active sources", len(want))
	}
	frozen := v1.ErrorReasonAccountKeyFrozen("")
	guest.checkPermit(t, file.grant, int(frozen.Code), frozen.Reason)
	guest.privateRequest(t, "/v1/s4/chatAttachmentPermits", &v1.IssueChatAttachmentPermitRequest{SourceId: attachment.meta.Source, SourceSecret: attachment.meta.Secret}, nil, int(frozen.Code), frozen.Reason)
	tcp.denied(t)
	reject(t, file.src, enfUnavailable)
	reg, err := guest.client.RegisterDevice(ctx)
	require(t, "read frozen registration", err)
	pins := reg.GetFrozen()
	if pins.GetPreviousFingerprint() == "" || pins.GetCurrentFingerprint() == "" || pins.PreviousFingerprint == pins.CurrentFingerprint {
		t.Fatal("missing distinct frozen fingerprints")
	}
	f.stack.admin(t, "s2-confirm-account-key", "-mxid", guest.MXID, "-previous", pins.PreviousFingerprint, "-current", pins.CurrentFingerprint)
	reg, err = guest.client.RegisterDevice(ctx)
	require(t, "register after fingerprint confirmation", err)
	if reg.GetDevice().GetDeviceRef() == "" {
		t.Fatal("account still frozen")
	}
	tcp.denied(t)
}
