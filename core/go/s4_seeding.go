package core

import (
	"context"
	"encoding/base64"
	"errors"
	"sync"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type seedRevocations interface {
	canSeed() bool
	RegisterContentSnapshot(context.Context, RevocationSnapshot) error
	waitForRenewal(context.Context, string, time.Duration) bool
	suspendContent(string)
	seedingState(string, v1.S4FilePermitClaims) (bool, bool, <-chan struct{})
}

func (s *RevocationSync) canSeed() bool {
	return s != nil && s.store != nil
}

// S4Seeding uses the same running synchronizer and block store as the local gate.
// Self identifies the downloader's permit on the revocation stream.
type S4Seeding struct {
	Client    *S2Client
	Endpoints *v1.S4SeederEndpoints
	Sync      seedRevocations
	Self      v1.S4FilePermitClaims
	SeederID  string
}

func (s *S4Seeding) valid() bool {
	return s != nil && s.Client != nil && s.Endpoints != nil && s.Sync != nil && s.Sync.canSeed() && s.Self.VisitorDeviceRef != ""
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

// A reset can invalidate the content cut even while the lease is live.
// Wake for a new registration without extending the normal renewal deadline.
func (s *RevocationSync) waitForRenewal(ctx context.Context, id string, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		s.mu.Lock()
		state, changed := s.contents[id], s.changed
		refresh := state != nil && state.refresh
		s.mu.Unlock()
		if refresh {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		case <-changed:
		}
	}
}

func (s *S4Seeding) renew(ctx context.Context, b *S4Blocks, index *uint64, expiry time.Time) error {
	for ctx.Err() == nil {
		remaining := time.Until(expiry)
		if remaining > 0 && s.Sync.waitForRenewal(ctx, b.id, remaining/2) {
			lease, cancel := context.WithDeadline(ctx, expiry)
			proof, err := s.challenge(lease, b, index)
			if err == nil {
				res, renewErr := s.Client.RenewSeeder(lease, s.SeederID, proof)
				if renewErr != nil && lease.Err() == nil {
					var failure *HTTPError
					if !errors.As(renewErr, &failure) || failure.Reason != v1.Reason_REASON_NOT_FOUND.String() {
						cancel()
						return renewErr
					}
				}
				if renewErr == nil && time.Now().Before(expiry) && res.LeaseExp > time.Now().Unix() {
					cancel()
					expiry = time.Unix(res.LeaseExp, 0)
					continue
				}
			} else if lease.Err() == nil {
				cancel()
				return err
			}
			cancel()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The server may have skipped events during a lease gap. Keep this
		// content closed until a new registration cut has been installed.
		s.Sync.suspendContent(b.id)
		next, err := s.registerCut(ctx, b, index)
		if err != nil {
			return err
		}
		expiry = next
	}
	return ctx.Err()
}

func (s *S4Seeding) registerCut(ctx context.Context, b *S4Blocks, index *uint64) (time.Time, error) {
	proof, err := s.challenge(ctx, b, index)
	if err != nil {
		return time.Time{}, err
	}
	reg, err := s.Client.RegisterSeeder(ctx, &v1.RegisterSeederRequest{ContentId: b.id, Proof: proof, Endpoints: s.Endpoints})
	if err != nil {
		return time.Time{}, err
	}
	id := reg.GetSeeder().GetSeederId()
	if id == "" {
		return time.Time{}, errS4Content
	}
	s.SeederID = id
	if reg.Seeder.Partial != (index != nil) {
		return time.Time{}, errS4Content
	}

	expiry := time.Unix(reg.Seeder.LeaseExp, 0)
	if !expiry.After(time.Now()) {
		return time.Time{}, context.DeadlineExceeded
	}
	snap, err := contentRevocationSnapshot(b.id, reg.Snapshot)
	if err != nil {
		return time.Time{}, err
	}
	if err = s.Sync.RegisterContentSnapshot(ctx, snap); err != nil {
		return time.Time{}, err
	}
	return expiry, nil
}

func (r *s4Download) register(index *uint64) error {
	s, ctx, b := r.opt.Seeding, r.lifetime, r.b
	expiry, err := s.registerCut(ctx, b, index)
	if err != nil {
		return err
	}
	if index != nil || r.keepLease {
		lease, stop := context.WithCancel(ctx)
		var renewal sync.WaitGroup
		renewal.Go(func() {
			if err := s.renew(lease, b, index, expiry); err != nil && lease.Err() == nil {
				r.cancel(err)
			}
		})
		r.stopRenewal = sync.OnceFunc(func() { stop(); renewal.Wait() })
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
	s.Sync.suspendContent(b.id)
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
