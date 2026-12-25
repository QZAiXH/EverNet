package verifys4

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type seedInput struct {
	Profile, Origin, Ref, Matrix, Password string
	Ciphertext, PublicKey                  []byte
}
type seedReady struct {
	Session      identity
	Address, Pin string
}

func (f *fixture) recovery(t *testing.T) {
	x := f.file(t)
	pair := f.account(t, 2)
	good, bad := x.permit(t, pair[0]), x.permit(t, pair[1])
	input := seedInput{"restart" + randomHex(5), f.origin, x.owner.ref, f.matrix.base, randomHex(24), x.Ciphertext, f.key[32:]}
	f.samples = append(f.samples, []byte(input.Password))
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s4."+randomHex(12))
	feed := core.NewS4RevocationFeed(x.owner.S2Client, x.owner.ref)
	var before seedReady
	var rows []core.S4FileState
	var cursor uint64
	if !t.Run("persist", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestS4SeedProcess$", "-verify-s4-helper", *verifyS4Helper)
		cmd.Env = append(os.Environ(), "EVERNET_S4_SEED_PROCESS=1")
		in, err := cmd.StdinPipe()
		require(t, "seed input", err)
		out, err := cmd.StdoutPipe()
		require(t, "seed output", err)
		require(t, "launch seeder", cmd.Start())
		defer func() { in.Close(); require(t, "reap seeder", cmd.Wait()) }()
		send, recv := json.NewEncoder(in), json.NewDecoder(out)
		require(t, "initialize seeder", send.Encode(input))
		require(t, "read seeder endpoint", recv.Decode(&before))
		e := &endpoint{participant: x.owner, addr: before.Address, S4SeederEndpoints: &v1.S4SeederEndpoints{DirectAddress: before.Address, DirectSpkiSha256: before.Pin}}
		_, err = x.owner.RegisterSeeder(ctx, &v1.RegisterSeederRequest{ContentId: x.ContentID, Proof: x.proof(t, x.owner, nil), Endpoints: e.S4SeederEndpoints})
		require(t, "register restart seeder", err)
		snap, err := feed.Snapshot(ctx, x.ContentID)
		require(t, "initial snapshot", err)
		batch, err := feed.List(ctx, 0)
		require(t, "initial feed", err)
		require(t, "install snapshot", send.Encode(snap))
		require(t, "catch up", send.Encode(batch))
		p := x.active(t, e.source(bad, x.ContentID), false)
		require(t, "revoke visitor", pair[0].RevokeDevice(ctx, bad.ID))
		delta, err := feed.List(ctx, batch.ScannedThrough)
		require(t, "revocation delta", err)
		cursor = delta.ScannedThrough
		if cursor <= batch.ScannedThrough || cursor != delta.Head {
			t.Fatal("missing revocation advance")
		}
		require(t, "apply revocation", send.Encode(delta))
		disconnected(t, p, time.Now().Add(10*time.Second))
		require(t, "scan before seeder shutdown", scanPlaintext(f.root, f.samples))
		require(t, "confirm disconnect before seeder exits", send.Encode(true))
		require(t, "persisted states", recv.Decode(&rows))
	}) {
		return
	}

	require(t, "scan after seeder shutdown", scanPlaintext(f.root, f.samples))
	t.Cleanup(func() { require(t, "scan after restored Helper exit", scanPlaintext(f.root, f.samples)) })
	h := startHelper(t, input.Profile)
	var restored identity
	require(t, "restore Synapse session", h.Call(t.Context(), "auth.restore_session", nil, &restored))
	if restored != before.Session || restored.MXID == "" || restored.Device == "" {
		t.Fatal("session changed on restart")
	}
	require(t, "restored session scan", scanPlaintext(f.root, f.samples))
	store := core.NewHelperS4RevocationStore(h)
	after := readRows(t, store, x.ContentID)
	if !reflect.DeepEqual(rows, after) {
		t.Fatal("revocation rows changed across restart")
	}
	for _, row := range after[:1] {
		if row["cursor"] != strconv.FormatUint(cursor, 10) || row["head_cursor"] != row["cursor"] {
			t.Fatal("incorrect recovered cursor")
		}
	}
	snap := after[0]["snapshot"].(map[string]any)
	var events []core.S4RevocationEvent
	require(t, "read scoped events", transcode(snap["events"], &events))
	found := false
	for _, e := range events {
		if e.Domain == "file" && e.ContentID == x.ContentID && e.VisitorDeviceRef == bad.ref {
			found = true
		}
	}
	if !found {
		t.Fatal("revoked visitor missing from global row")
	}
	s := core.NewS4RevocationSynchronizer(core.S4RevocationConfig{Store: store, Feed: feed})
	require(t, "restore unified cursor and content cut", s.Restore(t.Context(), []string{x.ContentID}))
	e := x.serve(t, x.owner, x.seed, s)
	valid := e.source(good, x.ContentID)
	reject(t, valid, enfUnavailable)
	runFeed(t, s)
	require(t, "close recovery peer", connect(t, valid).Close())
	reject(t, e.source(bad, x.ContentID), enfUnavailable)
}

func containsRef(value any, ref string) bool {
	refs, _ := value.([]any)
	for _, v := range refs {
		if v == ref {
			return true
		}
	}
	return false
}

func readRows(t *testing.T, store *core.HelperS4RevocationStore, id string) []core.S4FileState {
	var rows []core.S4FileState
	for _, stream := range []string{"global", "content:" + id} {
		row, ok, err := store.Load(t.Context(), core.S4FileState{"stream": stream})
		require(t, "load revocation row", err)
		if !ok {
			t.Fatal("missing revocation row")
		}
		rows = append(rows, row)
	}
	// Compare the JSON representations on both sides of the process boundary.
	var result []core.S4FileState
	require(t, "normalize states", transcode(rows, &result))
	return result
}

// The first seeder and its Helper must both exit before the parent reopens the profile.
// Only the parent owns the control-plane credentials and fetches the signed-in feed.
func TestS4SeedProcess(t *testing.T) {
	if os.Getenv("EVERNET_S4_SEED_PROCESS") != "1" {
		t.Skip("restart subprocess only")
	}
	recv, send := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	var input seedInput
	require(t, "read setup", recv.Decode(&input))
	h := startHelper(t, input.Profile)
	session := registerSession(t, h, input.Matrix, input.Password)
	obj, err := core.BuildS4CanonicalObject(input.Ciphertext)
	require(t, "seed object", err)
	blocks, err := core.NewS4Seed(input.Ciphertext)
	require(t, "seed blocks", err)
	store := core.NewHelperS4RevocationStore(h)
	s := core.NewS4RevocationSynchronizer(core.S4RevocationConfig{Store: store})
	t.Cleanup(func() { require(t, "stop synchronizer", s.Close()) })
	gate := core.NewS4FileGate(core.S4FileGateConfig{PermitPublicKey: ed25519.PublicKey(input.PublicKey), PermitIssuer: input.Origin, PermitAudience: "file:priv:s4", SeederRef: input.Ref, Synchronizer: s, ContentIDs: map[string]struct{}{obj.ContentID: {}}, BlockStore: blocks})
	addr, pin := serveDirect(t, gate)
	require(t, "publish gate", send.Encode(seedReady{session, addr, pin}))
	var snap core.S4RevocationSnapshot
	require(t, "receive snapshot", recv.Decode(&snap))
	require(t, "install snapshot", s.RegisterContentSnapshot(t.Context(), snap))
	for range 2 {
		var batch core.S4RevocationBatch
		require(t, "receive feed", recv.Decode(&batch))
		require(t, "apply feed", s.ApplyBatch(batch))
	}
	var disconnected bool
	require(t, "wait for disconnect observation", recv.Decode(&disconnected))
	require(t, "send checkpoint", send.Encode(readRows(t, store, obj.ContentID)))
}
