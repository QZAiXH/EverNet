package bootstrap

import (
	"context"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func (b *BootstrapBridge) reconnect(ctx context.Context) error {
	if ctx.Err() != nil || b.recoveryBlocked() {
		return ctx.Err()
	}
	b.mu.Lock()
	s, active := b.s2, b.account != nil
	autoRegister := b.canRegisterForRecoveryLocked()
	b.mu.Unlock()
	var chat core.ChatRevocations
	if s != nil {
		stream, err := b.recoveryStream(ctx, s, autoRegister)
		if err != nil {
			return err
		}
		if stream != nil {
			wait, stop := context.WithTimeout(ctx, 5*time.Second)
			err = stream.Reconnect(wait)
			stop()
			if err != nil {
				return err
			}
			chat = stream
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if active {
		var err error
		s, err = b.restoreForReconnect(ctx, s, chat)
		if err != nil {
			return err
		}
	}
	var grants []*v1.Grant
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.restartOverlays(b.host.activeFiles()); err != nil {
			return err
		}
		if s.mesh != nil || len(s.visitors) > 0 {
			reply, err := s.client.ListGrants(ctx, "")
			if err != nil {
				return err
			}
			grants = reply.GetGrants()
		}
	}
	if !b.reopenAdmission(ctx) {
		return ctx.Err()
	}
	if s != nil && s.ctx.Err() == nil {
		s.resumeServices(grants)
	}
	return b.finishReconnect(ctx)
}

func (b *BootstrapBridge) recoveryStream(ctx context.Context, s *s2Session, autoRegister bool) (*core.RevocationSync, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref := s.registration.DeviceRef
	if ref == "" && s.revocations != nil {
		ref = s.revocations.DeviceRef()
	}
	// Startup registration runs asynchronously and may have failed before
	// the first stream existed. Retry it while admission is still closed.
	if ref == "" {
		if !autoRegister || s.blocked != v1.Reason_REASON_UNSPECIFIED {
			return nil, nil
		}
		reply, err := s.client.EnsureRegistered(ctx)
		if err != nil {
			return nil, b.recoveryStreamError(s, err)
		}
		b.applyS2Registration(s, registrationView(reply), false)
		if s.registration.State == "frozen" {
			return nil, nil
		}
		ref = s.registration.DeviceRef
	}
	stream, err := s.ensureRevocations(ref)
	if err != nil {
		return nil, b.recoveryStreamError(s, err)
	}
	return stream, nil
}

func (b *BootstrapBridge) recoveryStreamError(s *s2Session, err error) error {
	reason := s2Reason(err)
	if !b.blockChatOnIdentityFailure(s, reason) {
		return err
	}
	s.recordFailure(reason)
	return nil
}

func (s *s2Session) restartOverlays(files *fileService) error {
	if s.tier != nil {
		if err := s.tier.Reconnect(); err != nil {
			return err
		}
	}
	for _, gate := range s.gates {
		if gate.tier != nil {
			if err := gate.tier.Reconnect(); err != nil {
				return err
			}
		}
	}
	if files != nil && files.tier != nil {
		return files.tier.Reconnect()
	}
	return nil
}

func (s *s2Session) resumeServices(grants []*v1.Grant) {
	eligible := make([]*v1.Grant, 0, len(grants))
	for _, grant := range grants {
		if s.approved(grant, time.Now()) != nil || s.revocations == nil || s.revocations.GrantRevoked(grant) {
			continue
		}
		eligible = append(eligible, grant)
		proxy := s.visitors[grant.GrantId]
		if proxy == nil {
			continue
		}
		// Never exchange a pre-sleep grant for a later deadline.
		if !proxy.HardExp().Equal(grant.HardExp.AsTime()) || !proxy.HardExp().After(time.Now()) {
			s.closeVisitor(grant.GrantId)
			continue
		}
		if proxy.Closed() {
			if _, err := s.connect(grant); err != nil {
				reportFileWorkerError(s.ctx, "restore_proxy", err)
			}
		}
	}
	s.pruneVisitors(eligible)
	if m := s.mesh; m != nil {
		m.mu.Lock()
		var mapped []*v1.Grant
		for _, g := range eligible {
			prior, ok := m.mapped[g.SourceId]
			if ok && prior.id == g.GrantId && prior.hardExp.Equal(g.HardExp.AsTime()) && prior.hardExp.After(time.Now()) {
				mapped = append(mapped, g)
			}
		}
		m.mu.Unlock()
		s.syncMesh(mapped)
	}
}
