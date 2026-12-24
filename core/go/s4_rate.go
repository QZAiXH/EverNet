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

// Target 125 ms per turn so a 4:1 upload queue can rotate through
// multiple peers within their idle timeout. One byte is the minimum.
func (r *transferRate) slice(size int) (int, int64, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	size = min(size, s4MerkleBlockSize)
	if r.rate > 0 {
		size = int(min(int64(size), max(1, r.rate/8)))
	}
	return size, r.rate, r.changed
}

// Recompute the reservation if the limit changes while waiting.
func (r *transferRate) next(ctx context.Context, size int) (int, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case r.queue <- struct{}{}:
	}
	defer func() { <-r.queue }()
	for {
		n, rate, changed := r.slice(size)
		if rate == 0 {
			return n, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(time.Duration(n) * time.Second / time.Duration(rate)):
			return n, nil
		case <-changed:
		}
	}
}

func (r *transferRate) wait(ctx context.Context, size int) error {
	for size > 0 {
		n, err := r.next(ctx, size)
		if err != nil {
			return err
		}
		size -= n
	}
	return nil
}

type pacedBody struct {
	io.ReadCloser
	ctx  context.Context
	rate *transferRate
}

func (b pacedBody) Read(buf []byte) (int, error) {
	limit, _, _ := b.rate.slice(len(buf))
	n, err := b.ReadCloser.Read(buf[:limit])
	if n > 0 {
		if stop := b.rate.wait(b.ctx, n); stop != nil {
			return 0, stop
		}
	}
	return n, err
}
