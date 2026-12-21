package core

import (
	"context"
	"encoding/base64"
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

func (s *S4Seeding) register(ctx context.Context, b *S4Blocks, index *uint64) error {
	ch, err := s.Client.CreateSeederChallenge(ctx, b.id, index)
	if err != nil {
		return err
	}
	if ch.ContentId != b.id || ch.BlockIndex >= uint64(b.count) || index != nil && ch.BlockIndex != *index {
		return errS4Content
	}
	p, ok := b.ReadBlock(b.id, uint32(ch.BlockIndex))
	if !ok {
		return errS4InvalidProof
	}
	enc := base64.RawURLEncoding.EncodeToString
	proof := &v1.S4SeederProof{ChallengeId: ch.ChallengeId, Nonce: ch.Nonce, Block: enc(p.Leaf)}
	for _, h := range p.Siblings {
		proof.SiblingHashes = append(proof.SiblingHashes, enc(h[:]))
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
	snap, err := s4Snapshot(b.id, reg.Snapshot)
	if err != nil {
		return err
	}
	if err = s.Sync.RegisterContentSnapshot(ctx, snap); err != nil {
		return err
	}
	for {
		ready, revoked, changed := s.state(b.id)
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

func (s *S4Seeding) state(id string) (bool, bool, <-chan struct{}) {
	syncer := s.Sync
	syncer.mu.Lock()
	defer syncer.mu.Unlock()
	c := syncer.contents[id]
	flow := &S4FileConnection{GrantID: s.Self.GrantID, VisitorDeviceRef: s.Self.VisitorDeviceRef, PermitID: s.Self.PermitID, SourceID: s.Self.SourceID}
	return c != nil && c.open && syncer.now().Before(syncer.proofUntil), syncer.closed || c == nil || syncer.isRevokedLocked(flow, c), syncer.changed
}

func (s *S4Seeding) monitor(ctx context.Context, b *S4Blocks, cancel context.CancelCauseFunc) {
	for {
		_, revoked, changed := s.state(b.id)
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := s.Client.UnregisterSeeder(ctx, s.SeederID)
	if err == nil {
		s.SeederID = ""
	}
	return err
}
