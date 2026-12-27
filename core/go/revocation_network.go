package core

import (
	"context"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type gateFlow struct {
	claims v1.PermitClaims
	cancel context.CancelFunc
}

func (f *gateFlow) Close() error { f.cancel(); return nil }

func (s *RevocationSync) deniedLocked(c v1.PermitClaims) bool {
	for key := range s.revoked {
		e := key.event
		if e.Domain == "network" && e.SourceID == c.SourceID && (e.ResourceRef == "" || e.ResourceRef == c.ResourceRef) &&
			(e.PermitID == "" || e.PermitID == c.PermitID) && (e.GrantID == "" || e.GrantID == c.GrantID) &&
			(e.VisitorDeviceRef == "" || e.VisitorDeviceRef == c.VisitorDeviceRef) {
			return true
		}
	}
	return false
}

// GrantRevoked checks source and grant tombstones before requesting a permit.
func (s *RevocationSync) GrantRevoked(g *v1.Grant) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deniedLocked(v1.PermitClaims{SourceID: g.SourceId, ResourceRef: g.ResourceRef, GrantID: g.GrantId, VisitorDeviceRef: g.VisitorDeviceRef})
}

// SubscribePermit admits and registers a verified permit atomically. Revocation
// cancels its lifetime. The caller unsubscribes when the flow ends normally.
func (state *RevocationSync) SubscribePermit(ctx context.Context, claims v1.PermitClaims, cancel context.CancelFunc) (func(), error) {
	if cancel == nil {
		return nil, ErrRevocationsNotCaughtUp
	}
	version, _ := parseS2Cursor(claims.StateVersion)
	state.mu.Lock()
	for {
		revoked := state.deniedLocked(claims)
		now := state.now()
		if revoked {
			state.mu.Unlock()
			return nil, errPermitRevoked
		}
		if state.admissionPaused() || state.closed || state.writing || ctx.Err() != nil || now.Unix() >= claims.Exp || !now.Before(state.proofUntil) {
			state.mu.Unlock()
			return nil, ErrRevocationsNotCaughtUp
		}
		if state.cursor >= version {
			if state.cursor < state.head || state.cursor < state.wantedLocked() {
				state.mu.Unlock()
				return nil, ErrRevocationsNotCaughtUp
			}
			flow := &gateFlow{claims: claims, cancel: cancel}
			state.active[flow] = struct{}{}
			state.mu.Unlock()
			return func() {
				state.mu.Lock()
				delete(state.active, flow)
				state.mu.Unlock()
			}, nil
		}
		if err := state.waitVersionLocked(ctx, version, time.Unix(claims.Exp, 0).Sub(now), ErrRevocationsNotCaughtUp); err != nil {
			state.mu.Unlock()
			return nil, err
		}
	}
}
