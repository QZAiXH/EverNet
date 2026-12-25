package bootstrap

import (
	"context"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func (h *desktopHost) admissionPaused() bool { return h.locked.Load() || h.paused.Load() }

type connectivityEvent uint8

const (
	systemSuspended connectivityEvent = iota
	systemResumed
	networkOffline
	networkOnline
)

// Native callbacks close admission immediately. Only the newest online
// transition may reopen it, even if an earlier RPC is still completing.
func (b *BootstrapBridge) changeConnectivity(event connectivityEvent) {
	h := &b.host
	h.mu.Lock()
	if h.cancelRecovery != nil {
		h.cancelRecovery()
	}
	switch event {
	case systemSuspended, systemResumed:
		h.suspended = event == systemSuspended
	case networkOffline, networkOnline:
		h.offline = event == networkOffline
	}
	h.paused.Store(true)
	h.state.Reconnecting = true
	state := h.state
	b.scheduleRecoveryLocked()
	h.mu.Unlock()
	h.platform.Notify(state)
}

func (b *BootstrapBridge) scheduleRecoveryLocked() {
	h := &b.host
	if !h.paused.Load() || h.suspended || h.offline || h.locked.Load() || h.draining.Load() {
		return
	}
	ctx, cancel := context.WithCancel(b.ctx)
	h.cancelRecovery = cancel
	go func() {
		defer cancel()
		for ctx.Err() == nil && !h.draining.Load() && !h.locked.Load() {
			b.operations.Lock()
			err := b.reconnect(ctx)
			b.operations.Unlock()
			if err == nil || ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(s3ProbeInterval):
			}
		}
	}()
}

func (b *BootstrapBridge) reconnect(ctx context.Context) error {
	h := &b.host
	if ctx.Err() != nil || h.locked.Load() || h.draining.Load() {
		return ctx.Err()
	}
	b.mu.Lock()
	s, active := b.s2, b.account != nil
	_, supportsRevocations := b.matrix.(core.S4RevocationStateRPC)
	autoRegister := supportsRevocations && !b.s3Blocked && b.s3Capable && active &&
		b.logout == logoutIdle && !b.s2LogoutUnknown && b.account.VerificationState == "verified" &&
		managedS3Homeserver(b.account.HomeserverURL, b.homeserver.DefaultURL)
	b.mu.Unlock()
	var syncer *core.RevocationSync
	if s != nil {
		var err error
		syncer, err = b.recoveryStream(ctx, s, autoRegister)
		if err != nil {
			return err
		}
		if syncer != nil {
			wait, stop := context.WithTimeout(ctx, 5*time.Second)
			err = syncer.Reconnect(wait)
			stop()
			if err != nil {
				return err
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if active {
		if err := b.restoreSession(); err != nil {
			return err
		}
		b.mu.Lock()
		if b.s2 != s {
			s = nil
		}
		if s != nil && b.logout == logoutIdle && !b.s2LogoutUnknown && b.account != nil && b.account.VerificationState == "verified" {
			b.startS3WithSessionLocked(s)
		}
		messaging := b.s3
		b.mu.Unlock()
		if messaging != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-messaging.ctx.Done():
				return messaging.ctx.Err()
			case <-messaging.ready:
			}
			if syncer != nil && s != nil {
				b.s3Core.BindRevocations(messaging.generation, syncer)
			}
			if err := b.s3Core.RefreshAndWait(ctx, messaging.generation); err != nil {
				return err
			}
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
	h.mu.Lock()
	if ctx.Err() != nil || h.locked.Load() || h.draining.Load() {
		h.mu.Unlock()
		return ctx.Err()
	}
	h.paused.Store(false)
	h.mu.Unlock()
	if s != nil && s.ctx.Err() == nil {
		s.resumeServices(grants)
	}
	b.mu.Lock()
	b.startS3Locked()
	b.requestProbeLocked()
	b.mu.Unlock()
	h.mu.Lock()
	if ctx.Err() != nil {
		h.mu.Unlock()
		return ctx.Err()
	}
	h.state.Reconnecting = false
	state := h.state
	h.mu.Unlock()
	h.platform.Notify(state)
	return nil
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
