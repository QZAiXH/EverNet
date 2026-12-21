package core

import (
	"context"
	"sync"
	"testing"
	"time"
)

type s4SyncTestCloser struct {
	mu     sync.Mutex
	closed bool
}

func (c *s4SyncTestCloser) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

func (c *s4SyncTestCloser) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func s4ReadySynchronizer(t *testing.T, id string) *S4RevocationSynchronizer {
	t.Helper()
	s := NewS4RevocationSynchronizer(S4RevocationConfig{StaleAfter: time.Minute})
	if err := s.RegisterContentSnapshot(t.Context(), S4RevocationSnapshot{ContentID: id, SnapshotCursor: 0, HeadCursor: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyBatch(S4RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestS4SynchronizerDynamicSnapshotReopensOnlyAfterHeartbeat(t *testing.T) {
	s := s4ReadySynchronizer(t, "content-a")
	if err := s.RegisterContentSnapshot(t.Context(), S4RevocationSnapshot{ContentID: "content-b", SnapshotCursor: 1, HeadCursor: 1}); err != nil {
		t.Fatal(err)
	}
	flow := &S4FileConnection{ContentID: "content-b", HardExp: time.Now().Add(time.Minute), conn: &s4SyncTestCloser{}}
	if _, err := s.Admit(t.Context(), flow); err == nil {
		t.Fatal("new content opened before a confirming heartbeat")
	}
	if err := s.ApplyBatch(S4RevocationBatch{ScannedThrough: 1, Head: 1}); err != nil {
		t.Fatal(err)
	}
	release, err := s.Admit(t.Context(), flow)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestS4SynchronizerWaitsForStateVersionWithinHandshakeContext(t *testing.T) {
	s := s4ReadySynchronizer(t, "content-a")
	flow := &S4FileConnection{ContentID: "content-a", StateVersion: 2, HardExp: time.Now().Add(time.Minute), conn: &s4SyncTestCloser{}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := s.Admit(ctx, flow)
		result <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if err := s.ApplyBatch(S4RevocationBatch{ScannedThrough: 2, Head: 2}); err != nil {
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

func TestS4SynchronizerFailClosedClosesFlowsOutsideAdmissionLock(t *testing.T) {
	s := s4ReadySynchronizer(t, "content-a")
	closer := &s4SyncTestCloser{}
	flow := &S4FileConnection{ContentID: "content-a", HardExp: time.Now().Add(time.Minute), conn: closer}
	if _, err := s.Admit(t.Context(), flow); err != nil {
		t.Fatal(err)
	}
	s.FailClosed()
	if !closer.isClosed() {
		t.Fatal("fail-closed did not close active connection")
	}
	if _, err := s.Admit(t.Context(), &S4FileConnection{ContentID: "content-a", HardExp: time.Now().Add(time.Minute), conn: &s4SyncTestCloser{}}); err == nil {
		t.Fatal("fail-closed admitted a new connection")
	}
}
