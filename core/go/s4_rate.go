package core

import (
	"context"
	"io"
	"sync"
	"time"
)

// Concurrent transfers share one queue per direction. Changing the limit
// wakes the head immediately, including when the old rate was very low.
type transferRate struct {
	mu      sync.Mutex
	rate    int64
	changed chan struct{}
	queue   chan struct{}
}

func (r *transferRate) set(rate int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.queue == nil {
		r.queue = make(chan struct{}, 1)
	}
	if r.changed != nil {
		if rate == r.rate {
			return
		}
		close(r.changed)
	}
	r.rate = rate
	r.changed = make(chan struct{})
}

func (r *transferRate) wait(ctx context.Context, size int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r.queue <- struct{}{}:
	}
	defer func() { <-r.queue }()
	for {
		r.mu.Lock()
		rate, changed := r.rate, r.changed
		r.mu.Unlock()
		if rate == 0 {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(size) * time.Second / time.Duration(rate)):
			return nil
		case <-changed:
		}
	}
}

type pacedBody struct {
	io.ReadCloser
	ctx  context.Context
	rate *transferRate
}

func (b pacedBody) Read(buf []byte) (int, error) {
	// Keep a read affordable within a permit even at one byte per second.
	b.rate.mu.Lock()
	rate := b.rate.rate
	b.rate.mu.Unlock()
	limit := min(len(buf), s4MerkleBlockSize)
	if rate > 0 {
		limit = int(min(int64(limit), rate))
	}
	n, err := b.ReadCloser.Read(buf[:limit])
	if n > 0 {
		if stop := b.rate.wait(b.ctx, n); stop != nil {
			return 0, stop
		}
	}
	return n, err
}
