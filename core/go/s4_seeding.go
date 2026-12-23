package core

import (
	"context"
	"encoding/base64"
	"sync"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

// S4Seeding uses the same running synchronizer and block store as the local gate.
// Self identifies the downloader's permit on the revocation stream.
type S4Seeding struct {
	Client    *S2Client
	Endpoints *v1.S4SeederEndpoints
	Sync      *S4RevocationSynchronizer
	Self      v1.S4FilePermitClaims
	SeederID  string
}

func (s *S4Seeding) valid() bool {
	return s != nil && s.Client != nil && s.Endpoints != nil && s.Sync != nil && s.Sync.store != nil && s.Self.VisitorDeviceRef != ""
}

func (s *S4Seeding) challenge(ctx context.Context, b *S4Blocks, index *uint64) (*v1.S4SeederProof, error) {
	ch, err := s.Client.CreateSeederChallenge(ctx, b.id, index)
	if err != nil {
		return nil, err
	}
	if ch.ContentId != b.id || ch.BlockIndex >= uint64(b.count) || index != nil && ch.BlockIndex != *index {
		return nil, errS4Content
	}
	p, ok := b.ReadBlock(b.id, uint32(ch.BlockIndex))
	if !ok {
		return nil, errS4InvalidProof
	}
	enc := base64.RawURLEncoding.EncodeToString
	proof := &v1.S4SeederProof{ChallengeId: ch.ChallengeId, Nonce: ch.Nonce, Block: enc(p.Leaf)}
	for _, h := range p.Siblings {
		proof.SiblingHashes = append(proof.SiblingHashes, enc(h[:]))
	}
	return proof, nil
}

func (s *S4Seeding) renew(ctx context.Context, b *S4Blocks, index *uint64, expiry time.Time) error {
	for {
		remaining := time.Until(expiry)
		if remaining <= 0 {
			return context.DeadlineExceeded
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(remaining / 2):
		}
		lease, cancel := context.WithDeadline(ctx, expiry)
		proof, err := s.challenge(lease, b, index)
		if err != nil {
			cancel()
			return err
		}
		res, err := s.Client.RenewSeeder(lease, s.SeederID, proof)
		cancel()
		if err != nil {
			return err
		}
		expiry = time.Unix(res.LeaseExp, 0)
	}
}

func (r *s4Download) register(index *uint64) error {
	s, ctx, b := r.opt.Seeding, r.lifetime, r.b
	proof, err := s.challenge(ctx, b, index)
	if err != nil {
		return err
	}
	reg, err := s.Client.RegisterSeeder(ctx, &v1.RegisterSeederRequest{ContentId: b.id, Proof: proof, Endpoints: s.Endpoints})
	if err != nil {
		return err
	}
	id := reg.GetSeeder().GetSeederId()
	if id == "" || s.SeederID != "" && s.SeederID != id {
		return errS4Content
	}
	s.SeederID = id
	if reg.Seeder.Partial != (index != nil) {
		return errS4Content
	}
	// The lease is already running while the snapshot and feed catch up.
	r.expiry = time.Unix(reg.Seeder.LeaseExp, 0)
	if index != nil {
		expiry := r.expiry
		if !expiry.After(time.Now()) {
			return context.DeadlineExceeded
		}
		partial, stop := context.WithCancel(ctx)
		var renewal sync.WaitGroup
		renewal.Go(func() {
			if err := s.renew(partial, b, index, expiry); err != nil && partial.Err() == nil {
				r.cancel(err)
			}
		})
		r.stopRenewal = sync.OnceFunc(func() { stop(); renewal.Wait() })
	}
	snap, err := s4Snapshot(b.id, reg.Snapshot)
	if err != nil {
		return err
	}
	if err = s.Sync.RegisterContentSnapshot(ctx, snap); err != nil {
		return err
	}
	for {
		ready, revoked, changed := s.Sync.seedingState(b.id, s.Self)
		if revoked {
			return errS4PermitRevoked
		}
		if ready {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
	b.mu.Lock()
	b.full = index == nil
	b.shared = true
	b.mu.Unlock()
	return nil
}

func (s *S4Seeding) monitor(ctx context.Context, b *S4Blocks, cancel context.CancelCauseFunc) {
	for {
		_, revoked, changed := s.Sync.seedingState(b.id, s.Self)
		if revoked {
			cancel(errS4PermitRevoked)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

func (s *S4Seeding) stop(b *S4Blocks) error {
	b.mu.Lock()
	b.shared = false
	b.mu.Unlock()
	s.Sync.Disconnect(func(f *S4FileConnection) bool { return f.ContentID == b.id })
	if s.SeederID == "" {
		return nil
	}
	err := s.Client.unregisterLease(s.SeederID)
	if err == nil {
		s.SeederID = ""
	}
	return err
}

func (client *S2Client) unregisterLease(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return client.UnregisterSeeder(ctx, id)
}
