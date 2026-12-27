package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type revocationTestCloser struct {
	mu     sync.Mutex
	closed bool
}

func (c *revocationTestCloser) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

func (c *revocationTestCloser) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func readyRevocationSync(t *testing.T, id string) *RevocationSync {
	t.Helper()
	return readyContentSync(t, id, RevocationSyncConfig{StaleAfter: time.Minute})
}

func readyContentSync(t *testing.T, id string, cfg RevocationSyncConfig) *RevocationSync {
	t.Helper()
	s := NewRevocationSync(cfg)
	if err := s.RegisterContentSnapshot(t.Context(), RevocationSnapshot{ContentID: id}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyBatch(RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRevocationSyncDynamicSnapshotReopensOnlyAfterHeartbeat(t *testing.T) {
	s := readyRevocationSync(t, "content-a")
	if err := s.RegisterContentSnapshot(t.Context(), RevocationSnapshot{ContentID: "content-b", SnapshotCursor: 1, HeadCursor: 1}); err != nil {
		t.Fatal(err)
	}
	flow := &S4FileConnection{ContentID: "content-b", HardExp: time.Now().Add(time.Minute), conn: &revocationTestCloser{}}
	if _, err := s.Admit(t.Context(), flow); err == nil {
		t.Fatal("new content opened before a confirming heartbeat")
	}
	if err := s.ApplyBatch(RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
		t.Fatal(err)
	}
	release, err := s.Admit(t.Context(), flow)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestRevocationSyncWaitsForStateVersionWithinHandshakeContext(t *testing.T) {
	s := readyRevocationSync(t, "content-a")
	flow := &S4FileConnection{ContentID: "content-a", StateVersion: 2, HardExp: time.Now().Add(time.Minute), conn: &revocationTestCloser{}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := s.Admit(ctx, flow)
		result <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if err := s.ApplyBatch(RevocationBatch{ScannedThrough: 2, Head: 2}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestRevocationSyncFailClosedClosesFlowsOutsideAdmissionLock(t *testing.T) {
	s := readyRevocationSync(t, "content-a")
	closer := &revocationTestCloser{}
	flow := &S4FileConnection{ContentID: "content-a", HardExp: time.Now().Add(time.Minute), conn: closer}
	if _, err := s.Admit(t.Context(), flow); err != nil {
		t.Fatal(err)
	}
	s.FailClosed()
	if !closer.isClosed() {
		t.Fatal("fail-closed did not close active connection")
	}
	if _, err := s.Admit(t.Context(), &S4FileConnection{ContentID: "content-a", HardExp: time.Now().Add(time.Minute), conn: &revocationTestCloser{}}); err == nil {
		t.Fatal("fail-closed admitted a new connection")
	}
}

func TestRevocationSyncRestoreLoadsGlobalAndContentRevocationState(t *testing.T) {
	store := memoryRevocationStore{
		"global": {
			"stream": "global", "cursor": "7", "head_cursor": "9",
			"snapshot": S4FileState{
				"active_revoked_permit_ids":  []string{"permit-global"},
				"active_revoked_source_ids":  []string{"source-global"},
				"active_revoked_grant_ids":   []string{"grant-global"},
				"active_revoked_device_refs": []string{"device-global"},
			},
		},
		"content:content-a": {
			"stream": "content:content-a", "cursor": "7", "snapshot_cursor": "6", "head_cursor": "9",
			"snapshot": S4FileState{"active_revoked_device_refs": []string{"device-content"}},
		},
	}
	s := NewRevocationSync(RevocationSyncConfig{Store: store})
	if err := s.Restore(t.Context(), []string{"content-a"}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cursor != 7 || s.head != 9 {
		t.Fatalf("restored cursors = %d/%d, want 7/9", s.cursor, s.head)
	}
	for _, key := range []revocationKey{{permit: "permit-global"}, {source: "source-global"}, {grant: "grant-global"}, {device: "device-global"}} {
		if _, ok := s.revoked[key]; !ok {
			t.Fatalf("global revocation %v was not restored", key)
		}
	}
	content := s.contents["content-a"]
	if content == nil || content.snapshotCursor != 6 || content.targetCursor != 9 {
		t.Fatalf("content state = %+v", content)
	}
	if _, ok := content.revoked[revocationKey{device: "device-content"}]; !ok {
		t.Fatal("content revocation was not restored")
	}
}

func TestRevocationSyncHeartbeatRenewsProofUntil(t *testing.T) {
	now := time.Unix(1800000000, 0)
	s := NewRevocationSync(RevocationSyncConfig{
		StaleAfter: time.Minute,
		Now:        func() time.Time { return now },
		NewTimer:   func(time.Duration) *time.Timer { return time.NewTimer(time.Hour) },
	})
	if err := s.RegisterContentSnapshot(t.Context(), RevocationSnapshot{ContentID: "content-a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyBatch(RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)
	if err := s.ApplyBatch(RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	proofUntil, lastProof := s.proofUntil, s.lastProof
	s.mu.Unlock()
	if !proofUntil.Equal(now.Add(time.Minute)) || !lastProof.Equal(now) {
		t.Fatalf("heartbeat proof = %v/%v, want %v/%v", proofUntil, lastProof, now.Add(time.Minute), now)
	}
}

func TestRevocationSyncHardExpiryUsesInjectedTimerAndReleaseStopsIt(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var delays []time.Duration
	s := NewRevocationSync(RevocationSyncConfig{
		StaleAfter: time.Hour,
		Now:        func() time.Time { return now },
		NewTimer: func(delay time.Duration) *time.Timer {
			delays = append(delays, delay)
			return time.NewTimer(delay)
		},
	})
	if err := s.RegisterContentSnapshot(t.Context(), RevocationSnapshot{ContentID: "content-a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyBatch(RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
		t.Fatal(err)
	}
	closer := &revocationTestCloser{}
	flow := &S4FileConnection{ContentID: "content-a", HardExp: now.Add(20 * time.Millisecond), conn: closer}
	release, err := s.Admit(t.Context(), flow)
	if err != nil {
		t.Fatal(err)
	}
	if len(delays) < 2 || delays[len(delays)-1] != 20*time.Millisecond {
		t.Fatalf("hard expiry delay = %v, want 20ms", delays)
	}
	release()
	release()
	time.Sleep(50 * time.Millisecond)
	if closer.isClosed() {
		t.Fatal("released flow was closed by a stopped hard-expiry timer")
	}
}

func TestRevocationSyncRejectsAllRevocationDimensions(t *testing.T) {
	cases := []struct {
		name     string
		snapshot RevocationSnapshot
		flow     S4FileConnection
	}{
		{name: "permit", snapshot: RevocationSnapshot{ActiveRevokedPermitIDs: []string{"p"}}, flow: S4FileConnection{PermitID: "p"}},
		{name: "source", snapshot: RevocationSnapshot{ActiveRevokedSourceIDs: []string{"s"}}, flow: S4FileConnection{SourceID: "s"}},
		{name: "grant", snapshot: RevocationSnapshot{ActiveRevokedGrantIDs: []string{"g"}}, flow: S4FileConnection{GrantID: "g"}},
		{name: "device", snapshot: RevocationSnapshot{ActiveRevokedDeviceRefs: []string{"d"}}, flow: S4FileConnection{VisitorDeviceRef: "d"}},
		{name: "content gate", snapshot: RevocationSnapshot{}, flow: S4FileConnection{ContentID: "missing"}},
	}
	for i := range cases {
		test := &cases[i]
		t.Run(test.name, func(t *testing.T) {
			s := readyRevocationSync(t, "content-a")
			if test.name != "content gate" {
				if err := s.RegisterContentSnapshot(t.Context(), RevocationSnapshot{ContentID: "content-a", ActiveRevokedPermitIDs: test.snapshot.ActiveRevokedPermitIDs, ActiveRevokedSourceIDs: test.snapshot.ActiveRevokedSourceIDs, ActiveRevokedGrantIDs: test.snapshot.ActiveRevokedGrantIDs, ActiveRevokedDeviceRefs: test.snapshot.ActiveRevokedDeviceRefs}); err != nil {
					t.Fatal(err)
				}
				if err := s.ApplyBatch(RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
					t.Fatal(err)
				}
				test.flow.ContentID = "content-a"
			}
			test.flow.HardExp = time.Now().Add(time.Minute)
			test.flow.conn = &revocationTestCloser{}
			_, err := s.Admit(t.Context(), &test.flow)
			if !errors.Is(err, errS4PermitRevoked) && test.name != "content gate" {
				t.Fatalf("admission error = %v, want revoked", err)
			}
			if test.name == "content gate" && !errors.Is(err, ErrRevocationSyncUnavailable) {
				t.Fatalf("content admission error = %v, want unavailable", err)
			}
		})
	}
}

func TestRevocationSyncConcurrentReleaseAndDisconnectIsSafe(t *testing.T) {
	s := readyRevocationSync(t, "content-a")
	releases := make([]func(), 0, 32)
	for i := 0; i < 32; i++ {
		flow := &S4FileConnection{ContentID: "content-a", HardExp: time.Now().Add(time.Minute), conn: &revocationTestCloser{}}
		release, err := s.Admit(t.Context(), flow)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	var wg sync.WaitGroup
	for _, release := range releases {
		wg.Add(1)
		go func() { defer wg.Done(); release(); release() }()
	}
	wg.Add(1)
	go func() { defer wg.Done(); s.Disconnect(nil) }()
	wg.Wait()
	s.mu.Lock()
	remaining := len(s.flows)
	s.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("%d flows remained after concurrent release/disconnect", remaining)
	}
}

type memoryRevocationStore map[string]S4FileState

func (s memoryRevocationStore) Put(context.Context, S4FileState) error { return nil }
func (s memoryRevocationStore) Load(_ context.Context, state S4FileState) (S4FileState, bool, error) {
	stream, _ := state["stream"].(string)
	value, ok := s[stream]
	return value, ok, nil
}

type rebuildFeed struct {
	snapshotCalls []string
	listCalls     int
	cancel        context.CancelFunc
}

func (f *rebuildFeed) Snapshot(_ context.Context, id string) (RevocationSnapshot, error) {
	f.snapshotCalls = append(f.snapshotCalls, id)
	return RevocationSnapshot{ContentID: id, SnapshotCursor: 1, HeadCursor: 1}, nil
}
func (f *rebuildFeed) List(ctx context.Context, _ uint64) (RevocationBatch, error) {
	f.listCalls++
	switch f.listCalls {
	case 1:
		return RevocationBatch{}, nil
	case 2:
		return RevocationBatch{ScannedThrough: 1, Head: 1}, nil
	default:
		if f.cancel != nil {
			f.cancel()
		}
		return RevocationBatch{}, ctx.Err()
	}
}
func (f *rebuildFeed) WatchSSE(context.Context, uint64, func(RevocationBatch) error) error {
	if f.listCalls == 1 {
		return errInvalidSyncBatch
	}
	return context.Canceled
}
func (f *rebuildFeed) WatchWS(context.Context, uint64, func(RevocationBatch) error) error {
	return errors.New("WS fallback failed")
}

func TestRevocationSyncCursorInvalidRebuildsOneAtomicSnapshot(t *testing.T) {
	feed := &rebuildFeed{}
	s := NewRevocationSync(RevocationSyncConfig{Feed: feed, StaleAfter: time.Minute})
	for _, id := range []string{"content-b", "content-a"} {
		if err := s.RegisterContentSnapshot(t.Context(), RevocationSnapshot{ContentID: id}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	feed.cancel = cancel
	err := s.Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error = %v, want context canceled", err)
	}
	if len(feed.snapshotCalls) != 1 || feed.snapshotCalls[0] != "" {
		t.Fatalf("snapshot calls = %v, want one atomic cut", feed.snapshotCalls)
	}
}

type lowerHeadFeed struct {
	rebuildFeed
	after []uint64
}

func (f *lowerHeadFeed) List(ctx context.Context, after uint64) (RevocationBatch, error) {
	f.after = append(f.after, after)
	if len(f.after) == 1 {
		return RevocationBatch{}, &HTTPError{Reason: "REASON_REVOCATION_CURSOR_INVALID"}
	}
	f.cancel()
	return RevocationBatch{}, ctx.Err()
}

func (f *lowerHeadFeed) Snapshot(context.Context, string) (RevocationSnapshot, error) {
	return RevocationSnapshot{SnapshotCursor: 40, HeadCursor: 40, Events: []RevocationEvent{{
		Cursor: 39, Domain: "chat", SourceKind: "attachment", SourceID: "gone", Reason: v1.Reason_REASON_SOURCE_REVOKED,
	}}}, nil
}

func TestInvalidCursorResetsPersistedHeadAndRestarts(t *testing.T) {
	rpc := new(strictRevocationRPC)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	feed := new(lowerHeadFeed)
	feed.cancel = cancel
	open := func() *RevocationSync {
		store := NewHelperRevocationStore(rpc)
		store.prefix = "s5:device:"
		syncer := NewRevocationSync(RevocationSyncConfig{Feed: feed, Store: store})
		t.Cleanup(func() { syncer.Close() })
		if err := syncer.Restore(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		return syncer
	}
	first := open()
	if err := first.ApplyBatch(RevocationBatch{ScannedThrough: 42, Head: 42}); err != nil {
		t.Fatal(err)
	}
	first.Close()
	if err := open().Run(ctx); !errors.Is(err, context.Canceled) || len(feed.after) != 2 || feed.after[0] != 42 || feed.after[1] != 40 {
		t.Fatal("expected pulls at 42 then 40", feed.after, err)
	}
	restarted := open()
	if ready, _ := restarted.readerReady(); ready {
		t.Fatal("restart trusted stale proof")
	}
	if err := restarted.ApplyBatch(RevocationBatch{ScannedThrough: 40, Head: 40}); err != nil {
		t.Fatal(err)
	}
	if !restarted.fileAccessRevoked(chatRef("gone"), "", privateAccess{}) {
		t.Fatal("snapshot tombstone lost")
	}
	if err := restarted.ApplyBatch(RevocationBatch{ScannedThrough: 39, Head: 39}); err == nil {
		t.Fatal("incremental rollback")
	}
}

type batchWrites struct {
	memoryRevocationStore
	count int
}

func (w *batchWrites) Put(_ context.Context, state S4FileState) error {
	w.count++
	w.memoryRevocationStore[state["stream"].(string)] = state
	return nil
}

func TestRevocationSyncPersistsEmptyBatchProgress(t *testing.T) {
	w := &batchWrites{memoryRevocationStore: make(memoryRevocationStore)}
	s := NewRevocationSync(RevocationSyncConfig{Store: w})
	defer s.Close()
	if err := s.RegisterContentSnapshot(t.Context(), RevocationSnapshot{ContentID: "file"}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		cursor, head uint64
		writes       int
	}{{2, 2, 1}, {2, 4, 1}, {2, 4, 0}, {4, 4, 1}, {4, 4, 0}} {
		w.count = 0
		if err := s.ApplyBatch(RevocationBatch{ScannedThrough: step.cursor, Head: step.head}); err != nil {
			t.Fatal(err)
		}
		if w.count != step.writes {
			t.Fatalf("batch %+v: wrote %d", step, w.count)
		}
		for _, name := range []string{"global"} {
			if w.memoryRevocationStore[name]["cursor"] != formatRevocationCursor(step.cursor) || w.memoryRevocationStore[name]["head_cursor"] != formatRevocationCursor(step.head) {
				t.Fatalf("stale %s after %+v", name, step)
			}
		}
	}
}

func TestHelperStoreRestoreDeniesHistoricalRevocationsAfterCatchup(t *testing.T) {
	rpc := new(strictRevocationRPC)
	store := NewHelperRevocationStore(rpc)
	for stream, ref := range map[string]string{"global": "global-device", "content:abc": "content-device"} {
		if err := store.Put(t.Context(), S4FileState{"stream": stream, "cursor": "7", "snapshot_cursor": "7", "head_cursor": "7", "snapshot": S4FileState{"active_revoked_device_refs": []string{ref}}}); err != nil {
			t.Fatal(err)
		}
	}
	s := NewRevocationSync(RevocationSyncConfig{Store: NewHelperRevocationStore(rpc)})
	defer s.Close()
	if err := s.Restore(t.Context(), []string{"abc"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyBatch(RevocationBatch{ScannedThrough: 7, Head: 7}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"global-device", "content-device"} {
		release, err := s.Admit(t.Context(), &S4FileConnection{ContentID: "abc", VisitorDeviceRef: ref, HardExp: time.Now().Add(time.Minute), conn: &revocationTestCloser{}})
		if release != nil {
			release()
		}
		if !errors.Is(err, errS4PermitRevoked) {
			t.Errorf("restored %s admission: %v", ref, err)
		}
	}
}

func TestUnifiedGrantScopeSurvivesRestart(t *testing.T) {
	id := strings.Repeat("a", 64)
	rpc := new(strictRevocationRPC)
	open := func() *RevocationSync {
		s := NewRevocationSync(RevocationSyncConfig{Store: NewHelperRevocationStore(rpc)})
		t.Cleanup(func() { s.Close() })
		if err := s.Restore(t.Context(), []string{id}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	if err := s.RegisterContentSnapshot(t.Context(), RevocationSnapshot{ContentID: id}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyBatch(RevocationBatch{Head: 42, ScannedThrough: 42, Events: []RevocationEvent{{Cursor: 41, Domain: "file", SourceKind: "private_file", ContentID: id, SourceID: "A", GrantID: "G", PermitID: "old", SpaceID: "space", VisitorDeviceRef: "D", Reason: v1.Reason_REASON_GRANT_REVOKED}}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	restored := open()
	admit := func(source, grant, device string) error {
		release, err := restored.Admit(t.Context(), &S4FileConnection{ContentID: id, SourceID: source, GrantID: grant, VisitorDeviceRef: device, HardExp: time.Now().Add(time.Minute)})
		if release != nil {
			release()
		}
		return err
	}
	if admit("B", "H", "D") == nil {
		t.Fatal("opened before proof")
	}
	if err := restored.ApplyBatch(RevocationBatch{ScannedThrough: 42, Head: 42}); err != nil {
		t.Fatal(err)
	}
	if !IsS4PermitRevoked(admit("A", "G", "D")) {
		t.Fatal("lost grant tombstone")
	}
	for _, scope := range [][3]string{{"B", "H", "D"}, {"A", "H", "D"}, {"A", "G", "E"}} {
		if err := admit(scope[0], scope[1], scope[2]); err != nil {
			t.Fatalf("%v: %v", scope, err)
		}
	}
}

func TestUnifiedRejectsIncompleteScopeAndClosesBothGates(t *testing.T) {
	gate, feed, issuer, visitor := gateTestSetup(t, 3*time.Second)
	id := strings.Repeat("a", 64)
	state := gate.state.(*RevocationSync)
	if err := state.RegisterContentSnapshot(t.Context(), RevocationSnapshot{ContentID: id}); err != nil {
		t.Fatal(err)
	}
	feed.pulls <- testRevocationReply{batch: revocationBatch("40", "40")}
	expectCursor(t, feed.watching, 40)
	conn := pipeGate(t, gate)
	now := time.Now().Unix()
	expectGateOK(t, conn, visitor, issuer.issue(t, visitor.identity(), "p", "A", "provider", "service", "40", now+20, now+40))
	closer := new(revocationTestCloser)
	release, err := state.Admit(t.Context(), &S4FileConnection{ContentID: id, HardExp: time.Now().Add(time.Minute), conn: closer})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	err = state.ApplyBatch(RevocationBatch{ScannedThrough: 42, Head: 45, Events: []RevocationEvent{{Cursor: 42, Domain: "network", SourceKind: "direct_share", SourceID: "A", GrantID: "G", Reason: v1.Reason_REASON_GRANT_REVOKED}}})
	if err == nil || !closer.isClosed() {
		t.Fatal("accepted grant without registered device or retained file flow")
	}
	expectDisconnected(t, conn, time.Second)
}

type stalledRevocationStore struct {
	memoryRevocationStore
	entered chan struct{}
	release chan struct{}
}

func (w stalledRevocationStore) Put(context.Context, S4FileState) error {
	close(w.entered)
	<-w.release
	return errors.New("write failed")
}

func TestUnifiedDrainsBeforeBlockedPersistence(t *testing.T) {
	id := strings.Repeat("a", 64)
	s := readyRevocationSync(t, id)
	w := stalledRevocationStore{entered: make(chan struct{}), release: make(chan struct{})}
	s.store = w
	closer := new(revocationTestCloser)
	f := &S4FileConnection{ContentID: id, SourceID: "source", HardExp: time.Now().Add(time.Hour), conn: closer}
	release, err := s.Admit(t.Context(), f)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	done := make(chan error, 1)
	go func() {
		done <- s.ApplyBatch(RevocationBatch{Head: 2, ScannedThrough: 2, Events: []RevocationEvent{{Cursor: 2, Domain: "file", SourceKind: "private_file", SourceID: "source", ContentID: id, Reason: v1.Reason_REASON_SOURCE_REVOKED}}})
	}()
	<-w.entered
	closed := closer.isClosed()
	close(w.release)
	if !closed {
		t.Fatal("flow survived until store failure")
	}
	if err := <-done; !errors.Is(err, ErrRevocationSyncUnavailable) {
		t.Fatalf("persistence failure did not invalidate the unified stream: %v", err)
	}
	if _, err := s.Admit(t.Context(), &S4FileConnection{ContentID: id, HardExp: time.Now().Add(time.Hour)}); !errors.Is(err, ErrRevocationSyncUnavailable) {
		t.Fatal(err)
	}
}

func TestResetInvalidatesFutureContentAndRebasesRoomFlows(t *testing.T) {
	ctx := t.Context()
	rpc := new(strictRevocationRPC)
	s := NewRevocationSync(RevocationSyncConfig{Store: NewHelperRevocationStore(rpc)})
	defer s.Close()
	s.deviceRef = "D"
	for _, cut := range []RevocationSnapshot{{ContentID: "seed", SnapshotCursor: 42, HeadCursor: 42}, {ContentID: "target", SnapshotCursor: 39, HeadCursor: 42}, {ContentID: "reader", SnapshotCursor: 39, HeadCursor: 39}} {
		if err := s.RegisterContentSnapshot(ctx, cut); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ApplyBatch(RevocationBatch{Head: 42, ScannedThrough: 42}); err != nil {
		t.Fatal(err)
	}
	closer := new(revocationTestCloser)
	flow := attachmentReader("D", chatRef("one"), "reader", privateAccess{RoomID: "!room:test", RecordedSeq: 42})
	flow.HardExp = time.Now().Add(time.Minute)
	flow.conn = closer
	release, err := s.Admit(ctx, flow)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	batch := RevocationBatch{Head: 40, ScannedThrough: 40}
	if err := s.commit(ctx, batch, time.Now().Add(time.Minute), true); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"seed", "target"} {
		if ready, _, _ := s.seedingState(id, v1.S4FilePermitClaims{}); ready {
			t.Errorf("%s reopened before fresh cut", id)
		}
		if err := s.RegisterContentSnapshot(ctx, RevocationSnapshot{ContentID: id, SnapshotCursor: 40, HeadCursor: 40}); err != nil {
			t.Errorf("fresh cut %s: %v", id, err)
		}
		if rpc.stored["content:"+id]["cursor"] != "40" {
			t.Errorf("stale checkpoint %s", id)
		}
	}
	if err := s.ApplyBatch(batch); err != nil {
		t.Fatal(err)
	}
	if ready, _, _ := s.seedingState("seed", v1.S4FilePermitClaims{}); !ready {
		t.Error("fresh cut closed")
	}
	leave := RevocationEvent{Domain: "chat", SourceKind: "room", SourceID: "binding", VisitorDeviceRef: "D", SpaceID: "space", ResourceRef: "!room:test", Cursor: 41, Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED}
	if err := s.ApplyBatch(RevocationBatch{Head: 41, ScannedThrough: 41, Events: []RevocationEvent{leave}}); err != nil {
		t.Fatal(err)
	}
	if !closer.isClosed() {
		t.Error("room departure missed rebased flow")
	}
}

func TestResetReleasesStalePermitDemand(t *testing.T) {
	for _, scenario := range []string{"pending-at-reset", "tcp-cancel", "file-expiry"} {
		t.Run(scenario, func(t *testing.T) {
			s := readyRevocationSync(t, "file")
			defer s.Close()
			if err := s.ApplyBatch(RevocationBatch{Head: 42, ScannedThrough: 42}); err != nil {
				t.Fatal(err)
			}
			reset := func() {
				if err := s.commit(t.Context(), RevocationBatch{Head: 40, ScannedThrough: 40}, time.Now().Add(time.Minute), true); err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "pending-at-reset" {
				reset()
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			started, wake := context.WithCancel(ctx)
			defer wake()
			s.mu.Lock()
			s.streamStop = wake
			s.mu.Unlock()
			done := make(chan error, 1)
			exp := time.Now().Add(time.Minute)
			go func() {
				if scenario == "file-expiry" {
					_, err := s.Admit(ctx, &S4FileConnection{ContentID: "file", StateVersion: 42, HardExp: time.Now().Add(50 * time.Millisecond)})
					done <- err
					return
				}
				version := "42"
				if scenario == "pending-at-reset" {
					version = "43"
				}
				_, err := s.SubscribePermit(ctx, v1.PermitClaims{StateVersion: version, Exp: exp.Unix()}, func() {})
				done <- err
			}()
			<-started.Done()
			if ctx.Err() != nil {
				t.Fatal("permit never requested catch-up")
			}
			switch scenario {
			case "pending-at-reset":
				reset()
			case "tcp-cancel":
				cancel()
			}
			if err := <-done; err == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Errorf("stale admission did not terminate at reset, cancellation or expiry: %v", err)
			}
			if err := s.ApplyBatch(RevocationBatch{Head: 40, ScannedThrough: 40}); err != nil {
				t.Fatal(err)
			}
			var network NetworkRevocations = s
			unsubscribe, err := network.SubscribePermit(t.Context(), v1.PermitClaims{StateVersion: "40", Exp: exp.Unix()}, func() {})
			if err != nil {
				t.Errorf("current TCP blocked: %v", err)
			} else {
				unsubscribe()
			}
			var files FileGateRevocations = s
			release, err := files.Admit(t.Context(), &S4FileConnection{ContentID: "file", StateVersion: 40, HardExp: exp, conn: &revocationTestCloser{}})
			if err != nil {
				t.Errorf("current file blocked: %v", err)
			} else {
				release()
			}
		})
	}
}

func TestRoomRevocationsRebindAndFilterByDevice(t *testing.T) {
	s := NewRevocationSync(RevocationSyncConfig{Feed: NewRevocationFeed(nil, "local")})
	defer s.Close()
	var rooms ChatRevocations = s
	var first, second int
	apply := func(seq uint64, device string) {
		t.Helper()
		event := RevocationEvent{
			Cursor: seq, Domain: "chat", SourceKind: "room", SourceID: "binding",
			SpaceID: "space", VisitorDeviceRef: device, Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED,
		}
		if err := s.ApplyBatch(RevocationBatch{ScannedThrough: seq, Head: seq, Events: []RevocationEvent{event}}); err != nil {
			t.Fatal(err)
		}
	}
	rooms.BindRoomRevocations(func() { first++ })
	apply(1, "local")
	if first != 1 {
		t.Fatal("active room subscription missed the departure")
	}
	rooms.BindRoomRevocations(func() { second++ })
	apply(2, "other")
	apply(3, "local")
	rooms.BindRoomRevocations(nil)
	apply(4, "local")
	if first != 1 || second != 1 {
		t.Fatalf("room notifications after rebind and detach = %d, %d", first, second)
	}
}

func TestAttachmentSubscriptionDetachesBeforeReplacementBatch(t *testing.T) {
	s := NewRevocationSync(RevocationSyncConfig{})
	defer s.Close()
	var updates, pauses int
	var source AttachmentRevocations = s
	detach := source.SubscribeAttachments("local", func(update AttachmentUpdate) error {
		if update.DeviceRef != "local" || update.Head != 1 || update.Snapshot {
			t.Errorf("unexpected attachment update: %+v", update)
		}
		updates++
		return nil
	}, func() { pauses++ })
	if err := s.ApplyBatch(RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
		t.Fatal(err)
	}
	s.FailClosed()
	if updates != 1 || pauses != 1 {
		t.Fatalf("active subscriber got %d updates and %d pauses", updates, pauses)
	}
	detach()
	detach()
	if err := s.ApplyBatch(RevocationBatch{ScannedThrough: 2, Head: 2}); err != nil {
		t.Fatal(err)
	}
	s.FailClosed()
	if updates != 1 || pauses != 1 {
		t.Fatalf("detached subscriber got %d updates and %d pauses", updates, pauses)
	}
}
