package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

func TestHelperCloseWaitsForRegisteredProbesBeforeSendingShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, input, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer input.Close()
	h := &Helper{
		stdin: input, options: HelperOptions{RequestTimeout: 3 * time.Second, ShutdownTimeout: 2 * time.Second},
		pending: make(map[uint64]chan helperReply), outbox: make(chan helperRequest),
		stopped: make(chan struct{}), abandon: make(chan struct{}), done: make(chan struct{}),
	}
	var finish sync.Once
	defer finish.Do(func() { close(h.done) })

	// Keep the writer unavailable until both calls have registered.
	probes := make(chan error, 2)
	for range cap(probes) {
		go func() { _, err := h.Ping(ctx); probes <- err }()
	}
	waitForHelperState(t, ctx, h, func() bool { return len(h.pending) == 2 })
	closed := make(chan error, 1)
	go func() { closed <- h.Close() }()
	waitForHelperState(t, ctx, h, func() bool { return h.closing })
	if _, err := h.Ping(ctx); !errors.Is(err, ErrHelperClosed) {
		t.Fatalf("new probe during shutdown = %v", err)
	}

	ids := []uint64{takeOutgoing(t, ctx, h, pingMethod), takeOutgoing(t, ctx, h, pingMethod)}
	// Neither of the registered requests has a reply yet. Keep the writer ready
	// so an early shutdown frame would be observable.
	select {
	case request := <-h.outbox:
		t.Fatalf("frame before the probes drained: %s", request.frame)
	case <-time.After(100 * time.Millisecond):
	}
	for _, id := range ids {
		publishReply(t, h, id, `{"pong":true,"version":"0.1.0","ipcProtocolVersion":"0.1.0"}`)
	}
	for range ids {
		select {
		case err := <-probes:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("registered probe did not complete")
		}
	}
	id := takeOutgoing(t, ctx, h, shutdownMethod)
	publishReply(t, h, id, `{"shutdown":true}`)
	finish.Do(func() { close(h.done) })
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Close did not finish")
	}
}

func waitForHelperState(t *testing.T, ctx context.Context, h *Helper, condition func() bool) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		h.mu.Lock()
		ready := condition()
		h.mu.Unlock()
		if ready {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("helper did not reach the expected shutdown state")
		}
	}
}

func takeOutgoing(t *testing.T, ctx context.Context, h *Helper, method string) uint64 {
	t.Helper()
	select {
	case request := <-h.outbox:
		var frame struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal([]byte(request.frame), &frame); err != nil || frame.Method != method {
			t.Fatalf("frame = %s, want %s", request.frame, method)
		}
		return frame.ID
	case <-ctx.Done():
		t.Fatalf("no outgoing %s frame", method)
		return 0
	}
}

func publishReply(t *testing.T, h *Helper, id uint64, result string) {
	t.Helper()
	h.mu.Lock()
	received := h.pending[id]
	h.mu.Unlock()
	select {
	case received <- helperReply{ID: id, Result: json.RawMessage(result)}:
	default:
		t.Fatalf("no pending recipient for reply %d", id)
	}
}
