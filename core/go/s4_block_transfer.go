package core

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"sync"
	"time"
)

var enf = binary.BigEndian

const (
	getBlocks        = 1
	getBitfield      = 2
	blockData        = 0x10
	blockUnavailable = 0x11
	bitfield         = 0x12
	have             = 0x13
)

func batchLimit(sharing bool) uint32 {
	if sharing {
		return 64
	}
	return 8
}

// One FIFO per class. Only contested turns consume the four-block quota.
type S4GateUploadScheduler struct {
	mu     sync.Mutex
	busy   bool
	quota  int
	queues [2][]chan struct{}
}

func (s *S4GateUploadScheduler) acquire(ctx context.Context, sharing, continuing bool) bool {
	turn := make(chan struct{})
	class := 0
	if sharing {
		class = 1
	}
	s.mu.Lock()
	if s.busy {
		s.queues[class] = append(s.queues[class], turn)
		if continuing {
			s.nextLocked()
		}
		s.mu.Unlock()
		select {
		case <-turn:
		case <-ctx.Done():
			s.mu.Lock()
			q := s.queues[class]
			if i := slices.Index(q, turn); i >= 0 {
				s.queues[class] = slices.Delete(q, i, i+1)
			} else {
				// Dispatch won the race. Pass our granted turn on.
				s.nextLocked()
			}
			s.mu.Unlock()
			return false
		}
	} else {
		s.busy = true
		s.mu.Unlock()
	}
	return true
}

func (s *S4GateUploadScheduler) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextLocked()
}

func (s *S4GateUploadScheduler) nextLocked() {
	class := 0
	switch {
	case len(s.queues[0]) == 0 && len(s.queues[1]) == 0:
		s.busy = false
		s.quota = 0
		return
	case len(s.queues[0]) == 0:
		class = 1
	case len(s.queues[1]) > 0 && s.quota < 4:
		class = 1
		s.quota++
	default:
		s.quota = 0
	}
	q := s.queues[class]
	s.queues[class] = q[1:]
	close(q[0])
}

func indexedFrame(kind byte, i uint32) []byte { return enf.AppendUint32([]byte{kind}, i) }

func (g *S4FileGate) serveBlocks(ctx context.Context, c net.Conn, id string, sharing bool) {
	store := g.cfg.BlockStore
	count := blockCount(store.Size(id))
	var mu sync.Mutex
	write := func(frame []byte) error {
		mu.Lock()
		defer mu.Unlock()
		if err := c.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
			return err
		}
		_, err := c.Write(frame)
		return err
	}
	var unsubscribe func()
	done := make(chan struct{})
	var wg sync.WaitGroup
	defer func() {
		close(done)
		if unsubscribe != nil {
			unsubscribe()
		}
		c.Close()
		wg.Wait()
	}()
	for {
		var req [9]byte
		if _, err := io.ReadFull(c, req[:1]); err != nil {
			return
		}
		switch req[0] {
		case getBitfield:
			var events <-chan uint32
			if unsubscribe == nil {
				events, unsubscribe = store.SubscribeHave(id)
			}
			field := store.Bitfield(id)
			if write(append(enf.AppendUint32(indexedFrame(bitfield, count), uint32(len(field))), field...)) != nil {
				return
			}
			if events != nil {
				wg.Go(func() {
					for {
						select {
						case <-done:
							return
						case i, ok := <-events:
							if !ok || write(indexedFrame(have, i)) != nil {
								c.Close()
								return
							}
						}
					}
				})
			}
		case getBlocks:
			if _, err := io.ReadFull(c, req[1:]); err != nil {
				return
			}
			start, n := enf.Uint32(req[1:]), enf.Uint32(req[5:])
			if start >= count || n == 0 || n > batchLimit(sharing) || n > count-start {
				return
			}
			for i := start; i < start+n; i++ {
				if !g.cfg.Scheduler.acquire(ctx, sharing, i != start) {
					return
				}
				if ctx.Err() != nil || !store.Has(id) {
					g.cfg.Scheduler.release()
					return
				}
				p, ok := store.ReadBlock(id, i)
				frame := indexedFrame(blockUnavailable, i)
				if ok {
					if pool, managed := store.(*S4SeedPool); managed {
						if err := pool.waitUpload(ctx, id, len(p.Leaf)); err != nil || !pool.Has(id) {
							g.cfg.Scheduler.release()
							return
						}
					}
					frame[0] = blockData
					frame = enf.AppendUint32(frame, uint32(len(p.Leaf)))
					frame = append(frame, p.Leaf...)
					frame = append(frame, byte(len(p.Siblings)))
					for _, s := range p.Siblings {
						frame = append(frame, s[:]...)
					}
				}
				err := write(frame)
				if err != nil || i+1 == start+n {
					g.cfg.Scheduler.release()
				}
				if err != nil {
					return
				}
			}
		default:
			return
		}
	}
}
