package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"sync"
	"time"
)

type S4Source struct {
	Partial bool
	Dial    func(context.Context, bool) (*S4Peer, error)
}

type S4DownloadOptions struct {
	shareVerified  func()
	rate           *transferRate
	SharingEnabled bool
	Seeding        *S4Seeding
	progress       func() error
}

func (opt S4DownloadOptions) sharing() bool {
	return opt.SharingEnabled || opt.shareVerified != nil
}

type S4FileDownloader struct {
	Blocks *S4Blocks
	SHA256 [32]byte
}

type s4Download struct {
	expiry      time.Time
	lifetime    context.Context
	stopRenewal func()
	b           *S4Blocks
	opt         S4DownloadOptions
	mu          sync.Mutex
	pending     map[uint32]bool
	changed     chan struct{}
	first       sync.Once
	startErr    error
	cancel      context.CancelCauseFunc
}

func (d S4FileDownloader) Download(ctx context.Context, sources []S4Source, opt S4DownloadOptions) (data []byte, err error) {
	return d.download(ctx, sources, opt, d.verify)
}

func (d S4FileDownloader) download(ctx context.Context, sources []S4Source, opt S4DownloadOptions, verify func(context.Context) ([]byte, error)) (data []byte, err error) {
	b := d.Blocks
	if b == nil || b.count == 0 {
		return nil, errS4Content
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	run := &s4Download{lifetime: ctx, b: b, opt: opt, pending: make(map[uint32]bool), changed: make(chan struct{}), cancel: cancel}

	var cleanup func() error
	if opt.SharingEnabled {
		if !opt.Seeding.valid() {
			return nil, errors.New("missing S4 sharing configuration")
		}
		run.stopRenewal = func() {}
		cleanup = sync.OnceValue(func() error {
			run.stopRenewal()
			return opt.Seeding.stop(b)
		})
		defer func() {
			if err != nil {
				err = errors.Join(err, cleanup())
			}
		}()

		first, resumed := b.firstVerified()
		if resumed {
			run.start(first)
		}
	}
	sources = slices.Clone(sources)
	slices.SortStableFunc(sources, func(a, b S4Source) int {
		if a.Partial == b.Partial {
			return 0
		}
		if a.Partial {
			return 1
		}
		return -1
	})
	workers := 1
	if opt.sharing() {
		workers = 4
	}
	work, stop := context.WithCancel(ctx)
	defer stop()
	jobs := make(chan S4Source, len(sources))
	for _, source := range sources {
		jobs <- source
	}
	close(jobs)
	var wg sync.WaitGroup
	var failure error
	var mu sync.Mutex
	for range min(workers, len(sources)) {
		wg.Go(func() {
			for source := range jobs {
				if work.Err() != nil || b.complete() {
					return
				}
				e := run.fetch(work, source)
				if b.complete() {
					stop()
					return
				}
				if e != nil {
					mu.Lock()
					failure = e
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if !b.complete() {
		return nil, errors.Join(io.ErrUnexpectedEOF, failure)
	}
	if opt.SharingEnabled {
		// A long verification must not keep a revoked seed online. Disarm
		// before upgrade so unregister and full registration never overlap.
		disarm := context.AfterFunc(ctx, func() { cleanup() })
		data, err = verify(ctx)
		disarm()
	} else {
		data, err = verify(ctx)
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if err != nil {
		return nil, err
	}
	if opt.SharingEnabled {
		// Join any in-flight renewal before changing the seeder to full.
		run.stopRenewal()
		if err = run.register(nil); err != nil {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return data, nil
}

func (r *s4Download) start(i uint32) {
	if !r.opt.SharingEnabled {
		return
	}
	r.first.Do(func() {
		index := uint64(i)
		r.startErr = r.register(&index)
		if r.startErr != nil {
			r.cancel(r.startErr)
			return
		}
		go r.opt.Seeding.monitor(r.lifetime, r.b, r.cancel)
	})
}

func (r *s4Download) claim(field []byte, limit uint32) (start, n uint32, wait <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for i := range r.b.count {
		if r.b.verified(i) || r.pending[i] || field != nil && field[i/8]&(0x80>>(i%8)) == 0 {
			if n > 0 {
				break
			}
			continue
		}
		if n == 0 {
			start = i
		}
		r.pending[i] = true
		n++
		if n == limit {
			break
		}
	}
	if n == 0 && len(r.pending) > 0 {
		wait = r.changed
	}
	return
}

func (r *s4Download) release(start, n uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range n {
		delete(r.pending, start+i)
	}
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *s4Download) fetch(ctx context.Context, src S4Source) error {
	if src.Dial == nil {
		return errS4Content
	}
	sharing := r.opt.sharing()
	p, err := src.Dial(ctx, sharing)
	if err != nil {
		return err
	}
	defer p.Close()
	stop := context.AfterFunc(ctx, func() { p.Close() })
	defer stop()
	if p.Size != r.b.size || p.Sharing != sharing {
		return errS4Content
	}
	var field []byte
	if p.Partial {
		if field, err = p.Subscribe(); err != nil {
			return err
		}
	}
	limit := batchLimit(p.Sharing)
	for !r.b.complete() && ctx.Err() == nil {
		start, n, wait := r.claim(field, limit)
		if n == 0 {
			if wait != nil {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-wait:
					continue
				}
			}
			if field == nil {
				return io.ErrUnexpectedEOF
			}
			if err = p.readHave(field); err != nil {
				return err
			}
			continue
		}
		err = p.pull(start, n, field, func(proof S4MerkleProof) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if r.opt.rate != nil {
				if err := r.opt.rate.wait(ctx, len(proof.Leaf)); err != nil {
					return err
				}
			}
			if err := r.b.Put(proof); err != nil {
				return err
			}
			if r.opt.shareVerified != nil {
				r.first.Do(r.opt.shareVerified)
			}
			r.start(uint32(proof.Index))
			return r.startErr
		})
		r.release(start, n)
		if err == nil && r.opt.progress != nil {
			if e := r.opt.progress(); e != nil {
				r.cancel(e)
				return e
			}
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (p *S4Peer) Subscribe() ([]byte, error) {
	if err := p.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return nil, err
	}
	if _, err := p.Write([]byte{getBitfield}); err != nil {
		return nil, err
	}
	var hdr [9]byte
	if _, err := io.ReadFull(peerIdleReader{p}, hdr[:]); err != nil {
		return nil, err
	}
	count := blockCount(p.Size)
	size := (uint64(count) + 7) / 8
	if hdr[0] != bitfield || enf.Uint32(hdr[1:]) != count || uint64(enf.Uint32(hdr[5:])) != size {
		return nil, errS4Content
	}
	field := make([]byte, size)
	_, err := io.ReadFull(peerIdleReader{p}, field)
	return field, err
}

// Reset the idle deadline on each underlying read, including short reads
// within one ENF1 frame. The flow lifetime still bounds the transfer.
type peerIdleReader struct{ peer *S4Peer }

func (r peerIdleReader) Read(buf []byte) (int, error) {
	if err := r.peer.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return 0, err
	}
	return r.peer.Read(buf)
}

func (p *S4Peer) header(field []byte) (byte, uint32, error) {
	var h [5]byte
	if _, err := io.ReadFull(peerIdleReader{p}, h[:]); err != nil {
		return 0, 0, err
	}
	i := enf.Uint32(h[1:])
	if i >= blockCount(p.Size) {
		return 0, 0, errS4Content
	}
	if h[0] == have {
		if field == nil {
			return 0, 0, errS4Content
		}
		field[i/8] |= 0x80 >> (i % 8)
	}
	return h[0], i, nil
}

func (p *S4Peer) readHave(field []byte) error {
	typ, _, err := p.header(field)
	if err != nil {
		return err
	}
	if typ != have {
		return errS4Content
	}
	return nil
}

func (p *S4Peer) pull(start, n uint32, field []byte, accept func(S4MerkleProof) error) error {
	if err := p.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	if _, err := p.Write(enf.AppendUint32(indexedFrame(getBlocks, start), n)); err != nil {
		return err
	}
	for k := uint32(0); k < n; {
		kind, i, err := p.header(field)
		if err != nil {
			return err
		}
		if kind == have {
			continue
		}
		if i != start+k {
			return errS4Content
		}
		k++
		if kind == blockUnavailable && field != nil {
			field[i/8] &^= 0x80 >> (i % 8)
			continue
		}
		if kind != blockData {
			return errS4Content
		}
		var size [4]byte
		if _, err = io.ReadFull(peerIdleReader{p}, size[:]); err != nil {
			return err
		}
		length := enf.Uint32(size[:])
		if length == 0 || length > s4MerkleBlockSize {
			return errS4Content
		}
		proof := S4MerkleProof{Index: int(i), Leaf: make([]byte, length)}
		if _, err = io.ReadFull(peerIdleReader{p}, proof.Leaf); err != nil {
			return err
		}
		if _, err = io.ReadFull(peerIdleReader{p}, size[:1]); err != nil {
			return err
		}
		if size[0] > 32 {
			return errS4InvalidProof
		}
		proof.Siblings = make([][32]byte, size[0])
		for j := range proof.Siblings {
			if _, err = io.ReadFull(peerIdleReader{p}, proof.Siblings[j][:]); err != nil {
				return err
			}
		}
		if err = accept(proof); err != nil {
			return err
		}
	}
	return nil
}

func (d S4FileDownloader) verify(ctx context.Context) ([]byte, error) {
	b := d.Blocks
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	data := make([]byte, 0, b.size)
	digest := sha256.New()
	leaves := make([][32]byte, 0, b.count)
	for i := range b.count {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		p, ok := b.ReadBlock(b.id, i)
		if !ok {
			return nil, errS4Content
		}
		digest.Write(p.Leaf)
		leaves = append(leaves, sha256.Sum256(p.Leaf))
		data = append(data, p.Leaf...)
	}
	tree, err := buildS4MerkleTreeFromLeaves(ctx, leaves, nil)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if tree.Root() != b.root || [32]byte(digest.Sum(nil)) != d.SHA256 {
		return nil, errS4Content
	}
	return data, nil
}
