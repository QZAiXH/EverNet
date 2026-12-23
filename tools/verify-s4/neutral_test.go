package verifys4

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type poolProbes struct {
	core.S4RevocationFeed
	pool                          *core.S4SeedPool
	battery, metered, unavailable atomic.Bool
	hold                          atomic.Bool
	recovery                      func()
}

func (p *poolProbes) network() (bool, error) {
	if p.unavailable.Load() {
		return false, errors.New("metering unavailable")
	}
	return p.metered.Load(), nil
}

// Hold delivery across all three transports. Registration and persistence
// of the atomic snapshot continue through their normal paths.
func (p *poolProbes) wait(ctx context.Context) error {
	for p.hold.Load() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return ctx.Err()
}

func (p *poolProbes) List(ctx context.Context, cursor uint64) (core.S4RevocationBatch, error) {
	b, err := p.S4RevocationFeed.List(ctx, cursor)
	if err == nil {
		err = p.wait(ctx)
	}
	return b, err
}

func (p *poolProbes) delivery(ctx context.Context, apply func(core.S4RevocationBatch) error) func(core.S4RevocationBatch) error {
	return func(b core.S4RevocationBatch) error {
		if err := p.wait(ctx); err != nil {
			return err
		}
		return apply(b)
	}
}

func (p *poolProbes) WatchSSE(ctx context.Context, cursor uint64, apply func(core.S4RevocationBatch) error) error {
	return p.S4RevocationFeed.WatchSSE(ctx, cursor, p.delivery(ctx, apply))
}

func (p *poolProbes) WatchWS(ctx context.Context, cursor uint64, apply func(core.S4RevocationBatch) error) error {
	return p.S4RevocationFeed.WatchWS(ctx, cursor, p.delivery(ctx, apply))
}

func (f *fixture) poolDevice(t *testing.T) *chatDevice {
	d := f.newDevice(t, nil, *verifyS4Helper, &poolProbes{})
	d.setPolicy(t, core.S4TransferPolicy{CacheQuotaBytes: 64 << 20})
	return d
}

func (d *chatDevice) setPolicy(t *testing.T, p core.S4TransferPolicy) {
	t.Helper()
	require(t, "set policy", d.files.SetS4TransferPolicy(t.Context(), p))
}

func (d *chatDevice) discover(t *testing.T, id, token string) *v1.DiscoverFileSeedersResponse {
	t.Helper()
	page, err := d.client.DiscoverFileSeeders(t.Context(), &v1.DiscoverFileSeedersRequest{ContentId: id, FilePermit: token})
	require(t, "discover seeders", err)
	return page
}

func seeder(page *v1.DiscoverFileSeedersResponse, ref string) *v1.S4Seeder {
	for _, s := range page.Seeders {
		if s.SeederDeviceRef == ref {
			return s
		}
	}
	return nil
}

func (d *chatDevice) checkCatchup(t *testing.T, reader *chatDevice, grant core.S4FileGrant, token, id string) {
	ref := d.deviceRef(t)
	var remote *v1.S4Seeder
	store := core.NewHelperS4RevocationStore(d.helper)
	awaitChat(t, "registered and persisted content snapshot", func() bool {
		remote = seeder(reader.discover(t, id, token), ref)
		row, found, err := store.Load(t.Context(), core.S4FileState{"stream": "content:" + id})
		require(t, "read content snapshot", err)
		return remote != nil && !remote.Partial && found && row["snapshot_cursor"] == row["head_cursor"]
	})
	if d.probes.pool.Has(id) {
		t.Fatal("served before feed catch-up")
	}
	reject(t, reader.privateSource(t, remote, token, id, grant), enfContentMismatch)
	d.probes.hold.Store(false)
	awaitChat(t, "open caught-up seed", func() bool { return d.probes.pool.Has(id) })
}

func (d *chatDevice) awaitTombstone(t *testing.T, card core.S4PrivateFileCard) {
	awaitChat(t, "local grant revocation", func() bool {
		for _, task := range d.files.GetS4TransferSnapshot().Tasks {
			if task.Source == card.S4SourceRef && task.Status == "revoked" {
				return true
			}
		}
		return false
	})
	d.checkTombstone(t, card)
}

func (f *fixture) neutralSeeding(t *testing.T) {
	ctx := t.Context()
	owner, a, b, reader := f.chatDevice(t), f.poolDevice(t), f.poolDevice(t), f.chatDevice(t)
	for _, d := range []*chatDevice{a, b, reader} {
		owner.verify(t, d)
		d.verify(t, owner)
	}
	space := privateSpace(t, owner, a)
	for _, d := range []*chatDevice{b, reader} {
		invite := chatValue(t, "invite visitor", owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, nil))
		_, err := d.client.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: invite.Code})
		require(t, "join shared space", err)
	}
	data := f.markedWave(256 << 10)
	card := publishPrivate(t, owner, core.S4PrivateFileTarget{Kind: "space_file", SpaceID: space}, data)
	deadline := time.Now().Add(5 * time.Minute).Unix()
	ga := approvePrivate(t, owner, a, card, deadline)
	gb := approveVisitor(t, owner, b, card, deadline, 2)
	gr := approveVisitor(t, owner, reader, card, deadline, 3)
	token, id := reader.checkPermit(t, gr, 200, "")
	reader.download(t, card.S4SourceRef, data)
	for _, d := range []*chatDevice{a, b} {
		d.download(t, card.S4SourceRef, data)
		d.probes.hold.Store(true)
		d.setPolicy(t, core.S4TransferPolicy{CacheQuotaBytes: 64 << 20, Contribute: true})
		d.checkCatchup(t, reader, gr, token, id)
	}
	page := reader.discover(t, id, token)
	stored, ok := owner.seeds.Load(id)
	if !ok || len(page.Seeders) != 3 {
		t.Fatal("expected publisher and two neutral seeders")
	}
	file := privateFileCase(t, page, id, stored.(*core.S4Blocks))
	var peers []*core.S4Peer
	for _, remote := range page.Seeders {
		peers = append(peers, file.active(t, reader.privateSource(t, remote, token, id, gr), false))
	}
	t.Run("concurrent_blocks", func(t *testing.T) {
		for _, peer := range peers {
			t.Run("peer", func(t *testing.T) {
				t.Parallel()
				file.checkBlock(t, peer, 1)
			})
		}
	})
	require(t, "revoke reader", owner.files.RevokeFileGrant(ctx, gr.GrantID))
	until := time.Now().Add(10 * time.Second)
	for _, peer := range peers {
		disconnected(t, peer, until)
	}
	reader.checkPermit(t, gr, 410, "REASON_GRANT_REVOKED")
	reader.awaitTombstone(t, card)

	// A loses read access too. Its persisted contribution preference and
	// ciphertext survive restart, and B can still read the same object.
	require(t, "revoke contributor", owner.files.RevokeFileGrant(ctx, ga.GrantID))
	a.checkPermit(t, ga, 410, "REASON_GRANT_REVOKED")
	a.awaitTombstone(t, card)
	cold := &poolProbes{}
	cold.hold.Store(true)
	a = a.restartWithProbes(t, cold)
	valid, _ := b.checkPermit(t, gb, 200, "")
	a.checkCatchup(t, b, gb, valid, id)
	rows := readRows(t, core.NewHelperS4RevocationStore(a.helper), id)
	snapshot := rows[1]["snapshot"].(map[string]any)
	for _, grant := range []string{ga.GrantID, gr.GrantID} {
		if !containsRef(snapshot["active_revoked_grant_ids"], grant) {
			t.Fatal("missing revocation in cold snapshot")
		}
	}
	remote := seeder(b.discover(t, id, valid), a.deviceRef(t))
	if remote == nil {
		t.Fatal("restarted contributor missing")
	}
	reject(t, reader.privateSource(t, remote, token, id, gr), enfUnavailable)
	peer := file.active(t, b.privateSource(t, remote, valid, id, gb), false)
	require(t, "close neutral peer", peer.Close())
	a.checkTombstone(t, card)
	f.scanLiveHelper(t, a.helper, "revoked neutral seeder")
}

func (d *chatDevice) ciphertext(id string) string { return filepath.Join(d.cache, id+".age") }

func (d *chatDevice) checkDisk(t *testing.T, id string, present bool) {
	t.Helper()
	info, err := os.Stat(d.ciphertext(id))
	if present {
		require(t, "cache file", err)
		if !info.Mode().IsRegular() || info.Size() == 0 {
			t.Fatal("invalid cache object")
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("expected deleted ciphertext, stat error %v", err)
	}
}
