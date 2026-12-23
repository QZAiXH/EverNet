package core

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

// S4SeedPool is the session's gate BlockStore. Pass the same instance to
// S4ChatConfig.Seeds. Only caught-up leases become visible to the gate.
type S4SeedPool struct {
	Endpoints *v1.S4SeederEndpoints
	active    sync.Map
}

type seedLease struct {
	ctx     context.Context
	upload  *transferRate
	seeding S4Seeding
	blocks  *S4Blocks
	cancel  context.CancelCauseFunc
	ready   chan struct{}
	done    chan struct{}
	err     error
	stopErr error
	partial bool
}

func (p *S4SeedPool) seed(id string) *S4Blocks {
	if value, ok := p.active.Load(id); ok {
		lease := value.(*seedLease)
		s := &lease.seeding
		ready, revoked, _ := s.Sync.seedingState(id, s.Self)
		if ready && !revoked && lease.ctx.Err() == nil {
			return lease.blocks
		}
	}
	return &S4Blocks{}
}
func (p *S4SeedPool) Has(id string) bool        { return p.seed(id).Has(id) }
func (p *S4SeedPool) Size(id string) uint64     { return p.seed(id).Size(id) }
func (p *S4SeedPool) IsPartial(id string) bool  { return p.seed(id).IsPartial(id) }
func (p *S4SeedPool) Bitfield(id string) []byte { return p.seed(id).Bitfield(id) }
func (p *S4SeedPool) ReadBlock(id string, i uint32) (S4MerkleProof, bool) {
	return p.seed(id).ReadBlock(id, i)
}
func (p *S4SeedPool) SubscribeHave(id string) (<-chan uint32, func()) {
	return p.seed(id).SubscribeHave(id)
}

func (c *S4Chat) startSeedLocked(id string, blocks *S4Blocks, partial bool) *seedLease {
	if existing := c.leases[id]; existing != nil {
		return existing
	}
	ctx, cancel := context.WithCancelCause(c.ctx)
	pool := c.cfg.Seeds
	lease := &seedLease{
		ctx: ctx, upload: &c.upload,
		seeding: S4Seeding{Client: c.session.client, Sync: c.cfg.Sync, Endpoints: pool.Endpoints},
		blocks:  blocks, partial: partial, cancel: cancel,
		ready: make(chan struct{}), done: make(chan struct{}),
	}
	// Registration upserts the same device/content pair. If it fails
	// before returning an ID, the old registration still needs cleanup.
	pending := c.pendingStops[id]
	delete(c.pendingStops, id)
	c.leases[id] = lease
	go func() {
		defer close(lease.done)
		defer cancel(nil)
		lease.err = lease.run(ctx, pool, id, c.path(id+".age"))
		if cause := context.Cause(ctx); cause != nil && errors.Is(lease.err, context.Canceled) {
			lease.err = cause
		}
		reportTransferError(lease.err)
		pool.active.Delete(id)
		if lease.seeding.SeederID != "" {
			lease.stopErr = lease.seeding.stop(lease.blocks)
			lease.err = errors.Join(lease.err, lease.stopErr)
		} else {
			lease.seeding.SeederID = pending
		}
	}()
	return lease
}

func (l *seedLease) run(ctx context.Context, pool *S4SeedPool, id, path string) error {
	s := &l.seeding
	if l.blocks == nil {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		b, err := NewS4Seed(data)
		if err != nil || b.id != id {
			return errS4Content
		}
		l.blocks = b
	}
	if err := s.Client.EnsureFileEncryptionKeyBound(ctx); err != nil {
		return err
	}
	device, err := s.Client.registeredDevice(ctx, "")
	if err != nil {
		return err
	}
	session := ctx.Value(s3SessionKey{}).(*s3Session)
	if device.Mxid != session.mxid || device.DeviceId != session.deviceID || device.DeviceRef == "" {
		return errS3StaleSession
	}
	// Source and grant revocation govern readers. Only device revocation
	// disqualifies the holder of anonymous ciphertext.
	s.Self.VisitorDeviceRef = device.DeviceRef
	var index *uint64
	if l.partial {
		first, ok := l.blocks.firstVerified()
		if !ok {
			return errS4Content
		}
		i := uint64(first)
		index = &i
	}
	run := s4Download{lifetime: ctx, b: l.blocks, opt: S4DownloadOptions{Seeding: s}, cancel: l.cancel}
	if err := run.register(index); err != nil {
		if run.stopRenewal != nil {
			run.stopRenewal()
		}
		return err
	}
	if l.partial {
		defer run.stopRenewal()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !run.expiry.After(time.Now()) {
		return context.DeadlineExceeded
	}
	pool.active.Store(id, l)
	close(l.ready)
	go s.monitor(ctx, l.blocks, l.cancel)
	if l.partial {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.renew(ctx, l.blocks, nil, run.expiry)
}

func (c *S4Chat) stopSeedLocked(id string) error {
	if l := c.leases[id]; l != nil {
		l.cancel(nil)
		<-l.done
		delete(c.leases, id)
		if l.seeding.SeederID != "" {
			c.pendingStops[id] = l.seeding.SeederID
		}
		if l.stopErr != nil {
			return l.stopErr
		}
	}
	if pending := c.pendingStops[id]; pending != "" {
		if err := c.session.client.unregisterLease(pending); err != nil {
			return err
		}
		delete(c.pendingStops, id)
	}
	return nil
}

func (c *S4Chat) publishSeed(ctx context.Context, b *S4Blocks) error {
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return errS3StaleSession
	}
	l := c.startSeedLocked(b.id, b, false)
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-l.done:
		return l.err
	case <-l.ready:
		return nil
	}
}

func (c *S4Chat) reconcileSeedsLocked() error {
	if c.cfg.Seeds == nil || c.ctx.Err() != nil {
		return nil
	}
	wanted := map[string]bool{}
	for _, id := range c.pool.owners {
		wanted[id] = true
	}
	if c.sharingLocked() {
		for id := range c.pool.entries {
			wanted[id] = true
		}
	}
	for id := range wanted {
		if c.pool.entries[id].Size <= 0 || c.pool.uncertain[id] || c.pool.removed[id] {
			delete(wanted, id)
		}
	}
	var failure error
	for id := range c.pendingStops {
		if !wanted[id] && !c.publishing[id] {
			failure = errors.Join(failure, c.stopSeedLocked(id))
		}
	}
	for id, l := range c.leases {
		if c.publishing[id] {
			continue
		}
		select {
		case <-l.done:
		default:
			if wanted[id] || l.partial && c.sharingLocked() {
				continue
			}
		}
		failure = errors.Join(failure, c.stopSeedLocked(id))
	}
	for id := range wanted {
		if !c.publishing[id] {
			c.startSeedLocked(id, nil, false)
		}
	}
	return failure
}

func (p *S4SeedPool) waitUpload(ctx context.Context, id string, n int) error {
	value, ok := p.active.Load(id)
	if !ok {
		return errS4Content
	}
	l := value.(*seedLease)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(l.ctx, cancel)
	defer stop()
	return l.upload.wait(ctx, n)
}

func (c *S4Chat) beginPublication(id string) func() {
	c.mu.Lock()
	c.publishing[id] = true
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.publishing, id)
		c.mu.Unlock()
	}
}
