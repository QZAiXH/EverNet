package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func TestS4ChatDownload(t *testing.T) {
	runChatDownload(t, "")
}

func TestS4ChatPermitRenewal(t *testing.T) {
	for _, scenario := range []string{"resume", "evicted"} {
		t.Run(scenario, func(t *testing.T) { runChatDownload(t, scenario) })
	}
}

func runChatDownload(t *testing.T, scenario string) {
	ctx := t.Context()
	plain := bytes.Repeat([]byte("never-cache-this"), 24000)
	data, key, obj := encryptedChatObject(t, plain)
	size := uint64(len(data))
	content := &v1.S4FileContent{ContentId: obj.ContentID, CiphertextSize: size, CiphertextSha256: s2Digest(data), PiecesRoot: s2Base64(obj.PiecesRoot[:]), PieceLength: v1.S4PieceLength(size)}
	a := chatAttachment{Kind: "file", Filename: "classified.txt", Size: int64(len(plain)), MIME: "text/plain", Digest: s2Digest(plain), Key: s2Base64(key), Source: "src", Secret: s2Base64(make([]byte, 32)), Content: obj.ContentID, CipherSize: int64(size)}
	gate := startGate(t, mustS4Seed(t, data), obj.ContentID, false, nil)
	priv := gate.control
	pub := priv.Public().(ed25519.PublicKey)
	var p2p, bound, battery, metered, failStop atomic.Bool
	saved := make(chan struct{}, 1)
	if scenario == "evicted" {
		saved = make(chan struct{}, 2)
	}
	waitSaved := func(timeout time.Duration, message string) {
		t.Helper()
		select {
		case <-saved:
		case <-time.After(timeout):
			t.Fatal(message)
		}
	}
	syncer := NewS4RevocationSynchronizer(S4RevocationConfig{Feed: &lowerHeadFeed{}, Store: s4SnapshotSink{saved: saved}})
	defer syncer.Close()
	// Drive one device coordinator manually for chat, transfer, loopback and mesh.
	syncer.deviceRef = "s3-device"
	visit := http.HandlerFunc(http.NotFound)
	if scenario == "" {
		target := startTestEcho(t)
		port := uint32(target.Addr().(*net.TCPAddr).Port)
		_, issuer, endpoints := directGate(t, &v1.ServiceAccess{Protocol: "TCP", Ports: []uint32{port}})
		issuer.visitor = syncer.deviceRef
		until := time.Now().Unix() + 120
		compact := issuer.issue(t, makeTestBusinessRPC("DEV-S3", 3).identity(), "permit", "source", "provider", "service", "0", until, until)
		visit = visitorHandler(t, issuer, func() string { return compact }, endpoints)
	}
	if err := syncer.ApplyBatch(S4RevocationBatch{}); err != nil {
		t.Fatal(err)
	}
	seeds := &S4SeedPool{Endpoints: &v1.S4SeederEndpoints{OverlayAddress: "10.0.0.2:443"}}
	var requests, permits, stopFailures, stopped atomic.Int32
	var partial atomic.Bool
	var redacted, second, left, rejoined atomic.Bool
	var mu sync.Mutex
	var savedKey, task, policy, cached any
	var revision atomic.Uint64
	started := make(chan struct{})
	interrupted := make(chan struct{})
	client, identity := newS3SessionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/s2/services/service:discover", "/v1/s2/permitSigningKeys", "/v1/s2/permits":
			visit(w, r)
		case "/v1/s4/chatAttachmentPermits":
			expiry := time.Now().Unix() + 120
			if permits.Add(1) == 1 && scenario != "" {
				expiry = time.Now().Unix() + 2
			}
			var req struct {
				SourceID string `json:"sourceId"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			id := makeTestBusinessRPC("DEV-S3", 3).identity()
			permit := "p"
			if rejoined.Load() {
				permit = "fresh"
			}
			claims, err := json.Marshal(v1.S4FilePermitClaims{PermitID: permit, Issuer: "issuer", Aud: "file:chat:" + req.SourceID, StateVersion: "1", SourceID: req.SourceID, ContentID: a.Content, ResourceRef: "chat:" + req.SourceID, VisitorDeviceRef: "s3-device", MXID: id.MXID, DeviceID: id.DeviceID, DevicePub: id.DevicePub, Exp: expiry, HardExp: time.Now().Unix() + 3600})
			if err != nil {
				t.Error(err)
				return
			}
			body := s2Base64([]byte(`{"typ":"evernet-file-permit-v1","alg":"Ed25519"}`)) + "." + s2Base64(claims)
			testWriteProto(t, w, &v1.IssueChatAttachmentPermitResponse{FilePermit: body + "." + s2Base64(ed25519.Sign(priv, []byte(body)))})
		case "/v1/s4/offlineCache/" + a.Content:
			if scenario != "" {
				const prefix = 16384
				attempt := requests.Add(1)
				if attempt == 1 && scenario == "evicted" {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", size-1, size))
					w.Header().Set("Content-Length", fmt.Sprint(size))
					w.WriteHeader(http.StatusPartialContent)
					if _, err := w.Write(data[:prefix]); err != nil {
						t.Error(err)
					}
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				if attempt == 2 {
					got := r.Header.Get("Range")
					var start, end uint64
					if n, err := fmt.Sscanf(got, "bytes=%d-%d", &start, &end); err != nil || n != 2 || start == 0 || end != size-1 || start > end || scenario == "evicted" && start != prefix {
						t.Errorf("renewal sent %q", got)
					}
				}
				if scenario == "resume" {
					http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
					return
				}
			}
			if p2p.Load() {
				w.WriteHeader(404)
				return
			}
			switch requests.Add(1) {
			case 1:
				close(started)
				<-r.Context().Done()
				close(interrupted)
			case 2:
				w.WriteHeader(404)
			case 3:
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(make([]byte, len(data))))
			default:
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
			}
		case "/v1/s4/deviceFileEncryptionKeys/s3-device":
			http.Error(w, `{"reason":"REASON_NOT_FOUND"}`, 404)
		case "/v1/s4/deviceFileEncryptionKeys":
			binding := readFileBinding(t, r)
			bound.Store(true)
			testWriteProto(t, w, &v1.BindFileEncryptionKeyResponse{Binding: binding})
		case "/v1/s4/seederChallenges":
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			partial.Store(req["claimedBlockIndex"] != nil)
			testWriteProto(t, w, &v1.CreateSeederChallengeResponse{ContentId: a.Content, Nonce: "nonce", ChallengeId: "challenge"})
		case "/v1/s4/seeders":
			var req struct{ Proof struct{ Block string } }
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Proof.Block != s2Base64(data[:16384]) {
				t.Error("wrong possession proof")
			}
			testWriteProto(t, w, &v1.RegisterSeederResponse{Seeder: &v1.S4Seeder{SeederId: "lease", Partial: partial.Load(), LeaseExp: time.Now().Unix() + 600}, Snapshot: &v1.S4ContentRevocationSnapshot{ContentId: a.Content, SnapshotCursor: "1", HeadCursor: "2"}})
		case "/v1/s4/seeders/lease":
			if seeds.Has(a.Content) {
				t.Error("unregister while serving")
			}
			if failStop.Load() {
				stopFailures.Add(1)
				w.WriteHeader(503)
				return
			}
			stopped.Add(1)
			testWriteProto(t, w, &v1.UnregisterSeederResponse{})
		case "/v1/s4/seeders:discover":
			if !bound.Load() {
				t.Error("discovery before binding")
				w.WriteHeader(403)
				return
			}
			page := &v1.DiscoverFileSeedersResponse{Content: content}
			if p2p.Load() {
				page.Seeders = []*v1.S4Seeder{{SeederDeviceRef: "seed", Endpoints: &v1.S4SeederEndpoints{DirectAddress: gate.addr, DirectSpkiSha256: gate.pin}}}
			}
			testWriteProto(t, w, page)
		default:
			noS3Departures(t, w, r)
		}
	}, func(ctx context.Context, method string, params, result any) error {
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "file.sign_encryption_key_binding":
			return testFileBinding(t, makeTestBusinessRPC("DEV-S3", 3).identity(), params, result)
		case "rooms.list":
			membership := "joined"
			if left.Load() {
				membership = "left"
			}
			return chatRoomReply(result, revision.Add(1), membership)
		case "room.timeline":
			item := map[string]any{"kind": "attachment", "event_id": "$msg", "attachment": a}
			if redacted.Load() {
				item = map[string]any{"kind": "redacted", "event_id": "$msg"}
			}
			if second.Load() {
				other := a
				other.Source = "second"
				item = map[string]any{"kind": "attachment", "event_id": "$second", "attachment": other}
			}
			return s3SessionTestReply(result, revision.Add(1), map[string]any{"items": []any{item}})
		case "file.get_policy":
			if policy == nil {
				return s3TestReply(result, map[string]any{"cache_quota_bytes": 2 << 30})
			}
			return s3TestReply(result, policy)
		case "file.put_policy":
			policy = params
		case "file.list_transfers":
			rows := []any{}
			if task != nil {
				rows = append(rows, task)
			}
			return s3TestReply(result, map[string]any{"items": rows})
		case "file.put_key":
			savedKey = params
		case "file.get_key":
			return s3TestReply(result, savedKey)
		case "file.revoke_key":
			savedKey = nil
		case "file.put_transfer":
			task = params
		case "file.delete_transfer":
			task = nil
		case "file.list_cache":
			rows := []any{}
			if cached != nil {
				rows = append(rows, cached)
			}
			return s3TestReply(result, map[string]any{"items": rows})
		case "file.put_cache":
			cached = params
		case "file.delete_cache":
			cached = nil
		default:
			return &HelperRPCError{Code: -32001}
		}
		return s3TestReply(result, map[string]any{"ok": true})
	})
	client.subscription = syncer
	baseRPC := client.rpc
	client.rpc = s3TestRPC(func(ctx context.Context, method string, params, result any) error {
		if proof, ok := params.(map[string]string); ok && proof["purpose"] == "file_pop" {
			message := "evernet.s4.file-pop.v1\n" + s2Base64([]byte(proof["seeder_device_ref"])) + "\n" + s2Base64([]byte(proof["content_id"])) + "\n" + s2Base64([]byte(proof["resource_ref"])) + "\n" + proof["challenge_nonce"] + "\n" + proof["permit_sha256"] + "\n"
			signature := ed25519.Sign(makeTestBusinessRPC("DEV-S3", 3).key, []byte(message))
			return s3TestReply(result, map[string]string{"business_signature": s2Base64(signature)})
		}
		return baseRPC.Call(ctx, method, params, result)
	})
	core := new(S3Core)
	gen := startS3TestSession(t, core, client, identity)
	cfg := S4ChatConfig{CacheDir: t.TempDir(), PermitKey: pub, Sync: syncer, Seeds: seeds,
		PowerStateProvider:     func() (bool, error) { return battery.Load(), nil },
		NetworkMeteredProvider: func() (bool, error) { return metered.Load(), nil }}
	if scenario == "resume" {
		// Simulate a crash after the disk write but before put_cache.
		if err := os.WriteFile(filepath.Join(cfg.CacheDir, a.Content+".age"), make([]byte, len(data)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	chat, err := core.OpenS4Chat(ctx, gen, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if chat != nil {
			chat.Close()
		}
	}()
	settings := chat.GetS4TransferSnapshot().Policy
	if settings.Contribute || settings.CacheQuotaBytes != 2<<30 || settings.RateLimitBytesPerSecond != nil {
		t.Fatal(settings)
	}
	if scenario != "" {
		if scenario == "resume" {
			if got, err := chat.ClearTransferCache(ctx); err != nil || got.Skipped != 1 || got.Cleared != 0 {
				t.Fatal(got, err)
			}
		}
		p2p.Store(scenario == "evicted")
		settings.Contribute = p2p.Load()
		failStop.Store(settings.Contribute)
		// A full response at this rate outlasts the first two-second permit.
		rate := int64(128 << 10)
		settings.RateLimitBytesPerSecond = &rate
		if err := chat.SetS4TransferPolicy(ctx, settings); err != nil {
			t.Fatal(err)
		}
		cards, err := chat.ListAttachmentCards(ctx, "!chat:test", S3PageRequest{})
		if err != nil || len(cards.Items) != 1 {
			t.Fatal(cards, err)
		}
		ref := cards.Items[0].S4SourceRef
		timeout, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := chat.DownloadForRead(timeout, ref); err != nil {
			t.Fatal(err)
		}
		if permits.Load() != 2 || requests.Load() != 2 {
			t.Fatal(permits.Load(), requests.Load())
		}
		if settings.Contribute {
			if stopFailures.Load() == 0 {
				t.Fatal("no partial unregister failure")
			}
			// Each registration closes the gate until its own snapshot catches up.
			for range 2 {
				waitSaved(2*time.Second, "missing partial or full snapshot")
			}
			if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 2, Head: 2}); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for !seeds.Has(a.Content) || seeds.IsPartial(a.Content) {
				if time.Now().After(deadline) {
					t.Fatal("stopped partial prevented full registration")
				}
				time.Sleep(time.Millisecond)
			}
			settings.Contribute = false
			if err := chat.SetS4TransferPolicy(ctx, settings); err == nil || seeds.Has(a.Content) {
				t.Fatal("expected failed unregister after gate closed", err)
			}
			failStop.Store(false)
			deadline = time.Now().Add(3 * time.Second)
			for stopped.Load() == 0 {
				if time.Now().After(deadline) {
					t.Fatal("no background unregister retry")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		dst := filepath.Join(t.TempDir(), "result")
		if err := chat.SaveFileToPath(ctx, ref, dst); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, plain) {
			t.Fatal("bad renewal", err)
		}
		if scenario == "resume" {
			chat.Close()
			mu.Lock()
			cached = nil
			mu.Unlock()
			chat, err = core.OpenS4Chat(ctx, gen, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := chat.ClearTransferCache(ctx); err != nil || got.Skipped != 1 {
				t.Fatal(got, err)
			}
			// A read must not turn a missing index into trusted provenance
			// on the next restart before a verified download.
			if err := chat.SaveFileToPath(ctx, ref, dst+"-reopened"); err != nil {
				t.Fatal(err)
			}
			chat.Close()
			chat, err = core.OpenS4Chat(ctx, gen, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := chat.DownloadForRead(timeout, ref); err != nil {
				t.Fatal(err)
			}
			if requests.Load() != 3 {
				t.Fatal("unindexed completed task bypassed revalidation")
			}
		}
		if got, err := chat.ClearTransferCache(ctx); err != nil || got.Cleared != 1 {
			t.Fatal("verified cache not reclaimed", got, err)
		}
		return
	}
	settings.ManualMeteredNetwork = true
	if err := chat.SetS4TransferPolicy(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if bound.Load() {
		t.Fatal("offline open attempted binding")
	}
	cards, err := chat.ListAttachmentCards(ctx, "!chat:test", S3PageRequest{})
	if err != nil || len(cards.Items) != 1 {
		t.Fatal(cards, err)
	}
	raw, err := json.Marshal(cards)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(a.Key)) || bytes.Contains(raw, []byte(a.Secret)) {
		t.Fatal("secret in card")
	}
	ref := cards.Items[0].S4SourceRef
	id, err := chat.StartFileDownload(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal(chat.GetS4TransferSnapshot())
	}
	// Exercise opt-in failures with the chat session and encrypted transfer live.
	checkMeshFailureIsolation(t, client, chat.cfg.Sync)
	if snap := chat.GetS4TransferSnapshot(); len(snap.Tasks) != 1 || snap.Tasks[0].Status != "active" {
		t.Fatal(snap)
	}
	if cards, err := chat.ListAttachmentCards(ctx, "!chat:test", S3PageRequest{}); err != nil || len(cards.Items) != 1 {
		t.Fatal(cards, err)
	}
	select {
	case <-interrupted:
		t.Fatal("mesh failure interrupted encrypted download")
	default:
	}
	syncer.Enforce(time.Now().Add(time.Minute))
	select {
	case <-interrupted:
	case <-time.After(3 * time.Second):
		t.Fatal("active download survived freshness expiry")
	}
	if err := chat.SetFileTaskAction(ctx, id, "pause"); err != nil {
		t.Fatal(err)
	}
	if err := chat.SetFileTaskAction(ctx, id, "resume"); !errors.Is(err, errS4RevocationsUnavailable) {
		t.Fatal("resumed before catch-up", err)
	}
	if err := syncer.ApplyBatch(S4RevocationBatch{}); err != nil {
		t.Fatal(err)
	}
	// Simulate a pause spanning the original hard deadline.
	setDeadline := func(deadline int64) {
		t.Helper()
		index, key, err := chat.load(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		index.HardExp = deadline
		if err := chat.storeIndex(index, key); err != nil {
			t.Fatal(err)
		}
	}
	setDeadline(time.Now().Unix() - 1)
	chat.Close()
	chat, err = core.OpenS4Chat(ctx, gen, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !chat.GetS4TransferSnapshot().Policy.ManualMeteredNetwork {
		t.Fatal("lost policy on restart")
	}
	if chat.GetS4TransferSnapshot().Tasks[0].Status != "paused" {
		t.Fatal("lost pause")
	}
	shortDeadline := time.Now().Unix() + 300
	for _, step := range []struct {
		action, status string
		stage          transferStage
	}{{"resume", "failed", "authorization"}, {"retry", "failed", "transport"}, {"start", "failed", "verification"}, {"retry", "completed", ""}} {
		if step.status == "completed" {
			setDeadline(shortDeadline)
		}
		if step.action == "start" {
			setDeadline(time.Now().Unix() - 1)
			if _, err := chat.StartFileDownload(ctx, ref); err != nil {
				t.Fatal(err)
			}
		} else if err := chat.SetFileTaskAction(ctx, id, step.action); err != nil {
			t.Fatal(err)
		}
		for {
			snap, changed := chat.WatchTransfers()
			if snap.Tasks[0].Status == step.status {
				if step.stage != "" && (snap.Tasks[0].Error == nil || snap.Tasks[0].Error.Stage != step.stage) {
					t.Fatal(snap.Tasks[0].Error)
				}
				if step.action == "resume" && permits.Load() != 1 {
					t.Fatal("resume renewed an expired transfer")
				}
				if step.status == "failed" {
					chat.Close()
					chat, err = core.OpenS4Chat(ctx, gen, cfg)
					if err != nil {
						t.Fatal(err)
					}
					restored := chat.GetS4TransferSnapshot().Tasks[0].Error
					if restored == nil || *restored != *snap.Tasks[0].Error {
						t.Fatalf("lost transfer failure on restart: %v", restored)
					}
				}
				break
			}
			select {
			case <-changed:
			case <-time.After(3 * time.Second):
				t.Fatal(step, snap)
			}
		}
	}
	index, _, err := chat.load(ctx, ref)
	if err != nil || index.HardExp != shortDeadline {
		t.Fatal("retry extended active deadline", err)
	}
	dst := filepath.Join(t.TempDir(), "save")
	if err := chat.SaveFileToPath(ctx, ref, dst); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, plain) {
		t.Fatal(err)
	}
	chat.Close()
	chat, err = core.OpenS4Chat(ctx, gen, cfg)
	if err != nil {
		t.Fatal(err)
	}
	syncer.FailClosed()
	if err := chat.SaveFileToPath(ctx, ref, dst+"-stale"); !errors.Is(err, errS4RevocationsUnavailable) {
		t.Fatal("saved cached bytes before catch-up", err)
	}
	if err := syncer.ApplyBatch(S4RevocationBatch{}); err != nil {
		t.Fatal(err)
	}
	if err := chat.SetFileTaskAction(ctx, id, "verify"); err != nil {
		t.Fatal(err)
	}
	settings.Contribute = true
	apply := func() {
		t.Helper()
		if err := chat.SetS4TransferPolicy(ctx, settings); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	if seeds.Has(a.Content) {
		t.Fatal("manual metered ignored")
	}
	settings.ManualMeteredNetwork = false
	apply()
	waitSaved(time.Second, "snapshot missing")
	if seeds.Has(a.Content) {
		t.Fatal("served before catch-up")
	}
	ready := func() {
		t.Helper()
		if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 2, Head: 2}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(time.Second)
		for !seeds.Has(a.Content) {
			if time.Now().After(deadline) {
				t.Fatal("seed unavailable")
			}
			time.Sleep(time.Millisecond)
		}
	}
	ready()
	// ApplyBatch also persists the advanced cursor. Consume its notification
	// before waiting for the next registration snapshot.
	select {
	case <-saved:
	default:
		t.Fatal("missing cursor persistence")
	}
	battery.Store(true)
	apply()
	if seeds.Has(a.Content) {
		t.Fatal("battery ignored")
	}
	battery.Store(false)
	metered.Store(true)
	apply()
	if seeds.Has(a.Content) {
		t.Fatal("metered ignored")
	}
	metered.Store(false)
	apply()
	waitSaved(time.Second, "no resume")
	ready()
	failStop.Store(true)
	if result, err := chat.ClearTransferCache(ctx); err == nil || result.Skipped != 1 || seeds.Has(a.Content) {
		t.Fatal("unsafe unregister", result, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.CacheDir, a.Content+".age")); err != nil {
		t.Fatal(err)
	}
	failStop.Store(false)
	result, err := chat.ClearTransferCache(ctx)
	if err != nil || result.Cleared != 1 || result.Skipped != 0 || len(chat.GetS4TransferSnapshot().Tasks) != 0 {
		t.Fatal(result, err)
	}
	settings.Contribute = false
	settings.ManualMeteredNetwork = true
	rate := int64(1)
	settings.RateLimitBytesPerSecond = &rate
	apply()
	if err := chat.SaveFileToPath(ctx, ref, dst+"-gone"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	chat.Close()
	chat, err = core.OpenS4Chat(ctx, gen, cfg)
	if err != nil || len(chat.GetS4TransferSnapshot().Tasks) != 0 || !chat.GetS4TransferSnapshot().Policy.ManualMeteredNetwork {
		t.Fatal(err)
	}

	p2p.Store(true)
	if _, err := chat.StartFileDownload(ctx, ref); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if snap := chat.GetS4TransferSnapshot(); len(snap.Tasks) != 1 || snap.Tasks[0].Status != "active" {
		t.Fatal("download ignored cap", snap)
	}
	settings.RateLimitBytesPerSecond = nil
	apply()
	for {
		snap, changed := chat.WatchTransfers()
		if snap.Tasks[0].Status == "completed" {
			break
		}
		select {
		case <-changed:
		case <-time.After(3 * time.Second):
			t.Fatal("P2P", snap.Tasks[0])
		}
	}
	if err := chat.SaveFileToPath(ctx, ref, dst+"-p2p"); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(cfg.CacheDir, a.Content+".age")
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cache, cache); err == nil {
		if _, err := chat.StartFileDownload(ctx, ref); err == nil {
			t.Fatal("ignored cache stat failure")
		}
		if err := os.Remove(cache); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(cache, data, 0600); err != nil {
		t.Fatal(err)
	}
	redacted.Store(true)
	if _, err = chat.ListAttachmentCards(ctx, "!chat:test", S3PageRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := chat.SaveFileToPath(ctx, ref, dst+"2"); err == nil {
		t.Fatal("redaction ignored")
	}
	// A revoked source cannot read, but the holder can seed verified
	// ciphertext independently of that source.
	settings.ManualMeteredNetwork = false
	settings.Contribute = true
	apply()
	waitSaved(time.Second, "neutral registration missing")
	ready()
	if err := chat.SaveFileToPath(ctx, ref, dst+"-revoked"); err == nil {
		t.Fatal("neutral seed revived access")
	}
	settings.Contribute = false
	apply()
	second.Store(true)
	p2p.Store(false)
	cards, err = chat.ListAttachmentCards(ctx, "!chat:test", S3PageRequest{})
	if err != nil || len(cards.Items) != 1 {
		t.Fatal(cards, err)
	}
	other := cards.Items[0].S4SourceRef
	if err := chat.SaveFileToPath(ctx, other, dst+"-second"); !os.IsNotExist(err) {
		t.Fatalf("second source must request its own download: %v", err)
	}
	if err := chat.WithDownloadedFile(ctx, other, func() error {
		if got, err := chat.ClearTransferCache(ctx); err != nil || got.Cleared != 0 || got.Skipped == 0 {
			t.Fatal("lost cache before save", got, err)
		}
		return chat.SaveFileToPath(ctx, other, dst+"-second")
	}); err != nil {
		t.Fatal(err)
	}
	event := S4RevocationEvent{Cursor: 3, Domain: "chat", SourceKind: "attachment", SourceID: other.SourceID, VisitorDeviceRef: "s3-device", PermitID: "different", Reason: v1.Reason_REASON_PERMIT_REVOKED}
	if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 3, Head: 3, Events: []S4RevocationEvent{event}}); err != nil {
		t.Fatal(err)
	}
	if err := chat.SaveFileToPath(ctx, other, dst+"-unrelated"); err != nil {
		t.Fatal(err)
	}
	event.Cursor, event.PermitID, event.SpaceID = 4, "p", "space"
	if err := syncer.ApplyBatch(S4RevocationBatch{ScannedThrough: 4, Head: 4, Events: []S4RevocationEvent{event}}); err != nil {
		t.Fatal(err)
	}
	if err := chat.SaveFileToPath(ctx, other, dst+"-departed"); !IsS4PermitRevoked(err) {
		t.Fatal("departed attachment still readable", err)
	}
	if got, err := chat.ClearTransferCache(ctx); err != nil || got.Cleared != 1 {
		t.Fatal("cache still pinned after save", got, err)
	}
	if got, err := os.ReadFile(dst + "-second"); err != nil || !bytes.Equal(got, plain) {
		t.Fatal("second source", err)
	}
	left.Store(true)
	if _, err := chat.ListAttachmentCards(ctx, "!chat:test", S3PageRequest{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	missing := savedKey == nil
	mu.Unlock()
	if !missing {
		t.Fatal("left timeline restored a key")
	}
	left.Store(false)
	if cards, err := chat.ListAttachmentCards(ctx, "!chat:test", S3PageRequest{}); err != nil || len(cards.Items) != 1 || cards.Items[0].Access != "available" {
		t.Fatal("rejoin did not restore timeline", cards, err)
	}
	leave := S4RevocationEvent{Cursor: 5, Domain: "chat", SourceKind: "room", ResourceRef: "!chat:test", SourceID: "binding", VisitorDeviceRef: "s3-device", SpaceID: "space", Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED}
	if err := syncer.ApplyBatch(S4RevocationBatch{Head: 5, ScannedThrough: 5, Events: []S4RevocationEvent{leave}}); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.StartFileDownload(ctx, other); !IsS4PermitRevoked(err) {
		t.Fatal("unopened key survived leave", err)
	}
	rejoined.Store(true)
	if _, err := chat.ListAttachmentCards(ctx, "!chat:test", S3PageRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := chat.DownloadForRead(ctx, other); err != nil {
		t.Fatal("fresh permit", err)
	}
	if err := syncer.commit(ctx, S4RevocationBatch{Head: 5, ScannedThrough: 5, Events: []S4RevocationEvent{event, leave}}, time.Now().Add(time.Minute), true); err != nil {
		t.Fatal(err)
	}
	if err := chat.SaveFileToPath(ctx, other, dst+"-rejoined"); err != nil {
		t.Fatal("historical snapshot", err)
	}
	withdrawal := S4RevocationEvent{Cursor: 6, Domain: "file", SourceKind: "attachment", SourceID: other.SourceID, ResourceRef: other.ResourceRef, ContentID: a.Content, Reason: v1.Reason_REASON_SOURCE_REVOKED}
	event.Cursor, event.PermitID = 7, "fresh"
	if err := syncer.ApplyBatch(S4RevocationBatch{Head: 7, ScannedThrough: 7, Events: []S4RevocationEvent{withdrawal, event}}); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.ListAttachmentCards(ctx, "!chat:test", S3PageRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.StartFileDownload(ctx, other); !IsS4PermitRevoked(err) {
		t.Fatal("permit event or replay undid withdrawal", err)
	}

}

func TestS4ChatPeerFallback(t *testing.T) {
	// A stopped tier returns net.ErrClosed only once a valid route reaches forwarding.
	chat := &S4Chat{cfg: S4ChatConfig{Tier: &EasyTier{}}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	for _, direct := range []string{"https://" + address, address} {
		ep := &v1.S4SeederEndpoints{DirectAddress: direct, DirectSpkiSha256: s2Digest(nil), OverlayAddress: "10.0.0.2:443"}
		seed := &v1.S4Seeder{SeederDeviceRef: "seed", Endpoints: ep}
		source := chat.peerSource(seed, chatRow{}, "permit")
		if _, err := source.Dial(t.Context(), false); !errors.Is(err, net.ErrClosed) {
			t.Errorf("%q failed to reach overlay: %v", direct, err)
		}
	}
}

func chatRoomReply(out any, revision uint64, membership string) error {
	return s3SessionTestReply(out, revision, map[string]any{"items": []any{map[string]any{"room_id": "!chat:test", "membership": membership}}})
}
