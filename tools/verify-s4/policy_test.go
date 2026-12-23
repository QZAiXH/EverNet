package verifys4

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

type recoveryRPC struct {
	*core.Helper
	check func()
}

func (r *recoveryRPC) Call(ctx context.Context, method string, params, result any) error {
	if method == "file.list_cache" {
		r.check()
	}
	return r.Helper.Call(ctx, method, params, result)
}

// Fail only the selected lease's DELETE. The disk and serving state are
// sampled before the control plane can acknowledge the request.
type unregisterProbe struct {
	mu    sync.Mutex
	path  string
	check func() bool
}

func (p *unregisterProbe) intercept(path string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.path == path && p.check != nil && p.check()
}

func (d *chatDevice) clearCache(t *testing.T, cleared, skipped int) {
	t.Helper()
	before := d.files.GetS4TransferSnapshot().Policy.CacheQuotaBytes
	got, err := d.files.ClearTransferCache(t.Context())
	require(t, "clear cache", err)
	if got.Cleared != cleared || got.Skipped != skipped || d.files.GetS4TransferSnapshot().Policy.CacheQuotaBytes != before {
		t.Fatalf("cache result %+v, want cleared=%d skipped=%d and unchanged quota", got, cleared, skipped)
	}
}

func (d *chatDevice) checkLease(t *testing.T, id, token string, want bool) string {
	t.Helper()
	ref := d.deviceRef(t)
	var lease string
	awaitChat(t, "gate and discovery agree", func() bool {
		remote := seeder(d.discover(t, id, token), ref)
		if remote != nil {
			lease = remote.SeederId
		}
		return d.probes.pool.Has(id) == want && (remote != nil) == want && !remote.GetPartial()
	})
	return lease
}

func (d *chatDevice) checkPause(t *testing.T, id, token string, p core.S4TransferPolicy) {
	probe := d.probes
	probe.battery.Store(true)
	d.checkLease(t, id, token, false)
	probe.battery.Store(false)
	d.checkLease(t, id, token, true)
	probe.metered.Store(true)
	d.checkLease(t, id, token, false)
	probe.unavailable.Store(true)
	d.checkLease(t, id, token, true)
	p.ManualMeteredNetwork = true
	d.setPolicy(t, p)
	d.checkLease(t, id, token, false)
	p.ManualMeteredNetwork = false
	d.setPolicy(t, p)
	d.checkLease(t, id, token, true)
}

func (d *chatDevice) checkRetry(t *testing.T, id, token string) {
	lease := d.checkLease(t, id, token, true)
	probe := d.fixture.unregister
	probe.mu.Lock()
	probe.path = "/v1/s4/seeders/" + lease
	hit := false
	probe.check = func() bool {
		_, err := os.Stat(d.ciphertext(id))
		hit = err == nil && !d.probes.pool.Has(id)
		return true
	}
	probe.mu.Unlock()
	got, err := d.files.ClearTransferCache(t.Context())
	probe.mu.Lock()
	probe.check = nil
	ordered := hit
	probe.mu.Unlock()
	if err == nil || !ordered || got != (core.S4CacheResult{Skipped: 1}) {
		t.Fatalf("failed unregister: ordered=%t result=%+v err=%v", ordered, got, err)
	}
	d.checkDisk(t, id, true)
	d.clearCache(t, 1, 0)
	d.checkDisk(t, id, false)
	d.checkLease(t, id, token, false)
}

func (d *chatDevice) checkDownloadRate(t *testing.T, card core.S4PrivateFileCard, data []byte, p core.S4TransferPolicy) {
	ctx := t.Context()
	rate := int64(128 << 10)
	p.RateLimitBytesPerSecond = &rate
	d.setPolicy(t, p)
	start := time.Now()
	id, err := d.files.StartFileDownload(ctx, card.S4SourceRef)
	require(t, "paced download", err)
	awaitChat(t, "partial download", func() bool {
		for _, task := range d.files.GetS4TransferSnapshot().Tasks {
			if task.ID == id && task.Completed >= rate {
				elapsed := time.Since(start)
				if task.Status != "active" || task.Completed >= task.Total || elapsed < time.Second*time.Duration(task.Completed)/time.Duration(rate) {
					t.Fatalf("paced download status=%s progress=%d/%d elapsed=%v", task.Status, task.Completed, task.Total, elapsed)
				}
				return true
			}
		}
		return false
	})
	d.clearCache(t, 0, 1)
	require(t, "pause download", d.files.SetFileTaskAction(ctx, id, "pause"))
	d.clearCache(t, 0, 1)
	if _, err := os.Stat(filepath.Join(d.cache, id+".partial")); err != nil {
		t.Fatal("lost checkpoint")
	}
	require(t, "resume download", d.files.SetFileTaskAction(ctx, id, "resume"))
	p.RateLimitBytesPerSecond = nil
	d.setPolicy(t, p)
	start = time.Now()
	d.download(t, card.S4SourceRef, data)
	if time.Since(start) > 10*time.Second {
		t.Fatal("lifting download limit did not wake transfer")
	}
}

func (f *fixture) transferPolicyAndCache(t *testing.T) {
	ctx := t.Context()
	owner, d := f.poolDevice(t), f.poolDevice(t)
	d.clearCache(t, 0, 0)
	d.clearCache(t, 0, 0)
	room, _ := f.chatRoom(t, "direct", owner, d)
	// A sharing connection checkpoints after up to 64 blocks (1 MiB).
	data := f.markedWave(2 << 20)
	card := publishPrivate(t, owner, core.S4PrivateFileTarget{Kind: "direct_file", VisitorDeviceRef: d.deviceRef(t)}, data)
	grant := approvePrivate(t, owner, d, card, time.Now().Add(5*time.Minute).Unix())
	token, id := d.checkPermit(t, grant, 200, "")
	p := core.S4TransferPolicy{CacheQuotaBytes: 64 << 20, Contribute: true}
	d.checkDownloadRate(t, card, data, p)
	d.checkLease(t, id, token, true)
	d.checkPause(t, id, token, p)

	// Measure the upload cap independently on a live ENF1 connection.
	page := d.discover(t, id, token)
	remote := seeder(page, owner.deviceRef(t))
	if remote == nil {
		t.Fatal("publisher missing")
	}
	ciphertext, err := os.ReadFile(owner.ciphertext(id))
	require(t, "read publisher ciphertext", err)
	seed, err := core.NewS4Seed(ciphertext)
	require(t, "verify publisher tree", err)
	file := privateFileCase(t, page, id, seed)
	peer := file.active(t, d.privateSource(t, remote, token, id, grant), false)
	rate := int64(16 << 10)
	owner.setPolicy(t, core.S4TransferPolicy{CacheQuotaBytes: 64 << 20, RateLimitBytesPerSecond: &rate})
	start := time.Now()
	file.checkBlock(t, peer, 1)
	if time.Since(start) < time.Second {
		t.Fatal("upload exceeded configured rate")
	}
	owner.setPolicy(t, core.S4TransferPolicy{CacheQuotaBytes: 64 << 20})
	require(t, "close paced peer", peer.Close())

	preview, err := d.files.OpenPreview(ctx, card.S4SourceRef)
	require(t, "pin preview", err)
	d.clearCache(t, 0, 1)
	require(t, "release preview", preview.Close())
	second := owner.sendFile(t, room, d)
	d.download(t, second.card.S4SourceRef, second.data)
	alias, err := owner.files.CreateFileSource(ctx, card.ResourceRef, card.Target)
	require(t, "second publication of same ciphertext", err)
	if alias.SourceID == card.SourceID {
		t.Fatal("expected distinct publication sources")
	}
	require(t, "withdraw one publication", owner.files.RevokeFileSource(ctx, alias.S4SourceRef))
	owner.clearCache(t, 0, 2)
	retained := file.active(t, d.privateSource(t, remote, token, id, grant), false)
	require(t, "close retained source peer", retained.Close())
	owner.checkDisk(t, id, true)
	owner.checkDisk(t, second.meta.Content, true)
	secondToken := d.permit(t, second.meta)
	d.checkLease(t, second.meta.Content, secondToken, true)
	// The larger file arrived first. Touching it after the smaller file
	// forces LRU to make a different choice from FIFO or largest-first.
	preview, err = d.files.OpenPreview(ctx, card.S4SourceRef)
	require(t, "touch older large file", err)
	require(t, "release recently used object", preview.Close())
	p.CacheQuotaBytes = int64(len(ciphertext))
	if second.meta.Size >= p.CacheQuotaBytes {
		t.Fatal("expected smaller second object")
	}
	d.setPolicy(t, p)
	d.checkLease(t, second.meta.Content, secondToken, false)
	d.checkDisk(t, second.meta.Content, false)
	d.checkDisk(t, id, true)
	d.checkRetry(t, id, token)
	d.clearCache(t, 0, 0)
	f.scanLiveHelper(t, d.helper, "after cache eviction")

	// Simulate a crash between writing ciphertext and committing its index.
	old := d.files
	d.stop()
	require(t, "restore unindexed object", os.WriteFile(d.ciphertext(id), ciphertext, 0600))
	checked := false
	next := d.restartWithProbes(t, &poolProbes{recovery: func() {
		checked = true
		if result, err := old.ClearTransferCache(ctx); err == nil || result != (core.S4CacheResult{}) {
			t.Fatal("stale session cleared during recovery")
		}
		d.checkDisk(t, id, true)
	}})
	if !checked {
		t.Fatal("cache recovery not observed")
	}
	next.clearCache(t, 0, 1)
	next.checkDisk(t, id, true)
	next.checkDisk(t, second.meta.Content, false)
	snap := next.files.GetS4TransferSnapshot()
	if len(snap.Tasks) != 0 || snap.Policy != p || next.probes.pool.Has(id) {
		t.Fatal("stale tasks, changed policy or unverified seed after restart")
	}
	var index struct{ Items []core.S4FileState }
	require(t, "read restored index", next.helper.Call(ctx, "file.list_cache", core.S4FileState{}, &index))
	if len(index.Items) != 0 {
		t.Fatal("cleared index resurrected after restart")
	}
}
