package core

import (
	"context"
	"errors"
	"io"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const (
	revocationGrace = 30 * time.Second
	revocationRetry = 200 * time.Millisecond
)

var (
	errInvalidRevocationBatch = errors.New("invalid unified revocation batch")
	errRevocationsUnavailable = errors.New("S2 revocations not caught up")
	errPermitRevoked          = errors.New("S2 Permit revoked")
)

// RevocationSync owns the single signed subscription for a registration.
type S4RevocationSynchronizer = RevocationSync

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

func (client *S2Client) StartRevocationSync(ctx context.Context, ref string) (*RevocationSync, error) {
	return client.startRevocationSync(ctx, ctx, ref)
}

func (client *S2Client) startRevocationSync(ctx, lifetime context.Context, ref string) (*RevocationSync, error) {
	if !validS2Ref(ref) {
		return nil, errInvalidS2Reference
	}
	client.subscriptionMu.Lock()
	defer client.subscriptionMu.Unlock()
	device, err := client.registeredDevice(ctx, ref)
	if err != nil {
		return nil, err
	}
	if current := client.subscription; current != nil {
		if current.ActiveFor(ref) {
			return current, nil
		}
		current.Close()
	}
	cfg := S4RevocationConfig{Feed: NewS4RevocationFeed(client, ref)}
	if helper, ok := client.rpc.(S4RevocationStateRPC); ok {
		store := NewHelperS4RevocationStore(helper)
		store.prefix = "s5:" + s2Digest([]byte(client.plane.baseURL+"\x00"+device.Mxid+"\x00"+ref)) + ":"
		cfg.Store = store
	}
	state := NewS4RevocationSynchronizer(cfg)
	if err := state.Restore(ctx, nil); err != nil {
		return nil, err
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.registration.GetDevice() != device {
		return nil, errS2RegistrationChanged
	}
	state.paused = client.AdmissionPaused
	state.start(lifetime, ref)
	client.stopSubscription = state.cancel
	client.subscription = state
	return state, nil
}

func (s *RevocationSync) start(ctx context.Context, ref string) {
	ctx, s.cancel = context.WithCancel(ctx)
	s.deviceRef = ref
	s.done = make(chan struct{})
	go func() { defer close(s.done); s.failure = s.Run(ctx) }()
}

func (s *RevocationSync) ActiveFor(ref string) bool {
	if s == nil || s.deviceRef != ref {
		return false
	}
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

func (s *RevocationSync) Done() <-chan struct{} { return s.done }
func (s *RevocationSync) Err() error            { <-s.done; return s.failure }
func (s *RevocationSync) DeviceRef() string     { return s.deviceRef }

func (s *RevocationSync) Run(ctx context.Context) error {
	s.mu.Lock()
	if s.running || s.closed || s.feed == nil {
		s.mu.Unlock()
		return errRevocationsUnavailable
	}
	s.running = true
	s.mu.Unlock()
	defer s.shutdown()
	rebuild := false
	for ctx.Err() == nil {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return context.Canceled
		}
		cursor, requestID := s.cursor, s.requested
		request, stop := context.WithTimeout(ctx, s.staleAfter)
		s.pullStop = stop
		s.mu.Unlock()
		until := s.now().Add(s.staleAfter)
		var b S4RevocationBatch
		var err error
		if rebuild {
			var cut S4RevocationSnapshot
			cut, err = s.feed.Snapshot(request, "")
			b = S4RevocationBatch{Events: cut.Events, ScannedThrough: cut.SnapshotCursor, Head: cut.HeadCursor}
		} else {
			b, err = s.feed.List(request, cursor)
		}
		stop()
		s.mu.Lock()
		s.pullStop = nil
		s.mu.Unlock()
		if err == nil {
			err = s.commit(ctx, b, until, rebuild)
			if errors.Is(err, errS4RevocationsUnavailable) {
				return err
			}
			if err == nil {
				if rebuild {
					rebuild = false
					continue
				}
				remaining := until.Sub(s.now())
				if remaining <= 0 {
					continue
				}
				stream, cancel := context.WithTimeout(ctx, remaining/2)
				s.mu.Lock()
				if requestID != s.requested {
					s.mu.Unlock()
					cancel()
					continue
				}
				if s.closed || b.ScannedThrough < b.Head || b.ScannedThrough < s.wantedLocked() {
					s.mu.Unlock()
					cancel()
					if b.ScannedThrough == cursor && !waitForRevocationRetry(ctx) {
						return ctx.Err()
					}
					continue
				}
				s.streamStop = cancel
				if s.refreshed != requestID {
					s.refreshed = requestID
					s.signalLocked()
				}
				s.mu.Unlock()
				started := time.Now()
				err = s.feed.WatchSSE(stream, b.ScannedThrough, func(page S4RevocationBatch) error {
					// A buffered push cannot prove a newer observation than the signed pull.
					return s.commit(ctx, page, until, false)
				})
				early := stream.Err() == nil && time.Since(started) < revocationRetry
				cancel()
				s.mu.Lock()
				s.streamStop = nil
				s.mu.Unlock()
				if !early && (err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
					continue
				}
			}
		}
		var failure *HTTPError
		if errors.Is(err, errS2RegistrationChanged) || errors.Is(err, errS4RevocationsUnavailable) || errors.As(err, &failure) && s2DeviceInvalid(failure.Reason) {
			return err
		}
		if isS4CursorInvalid(err) || errors.Is(err, errInvalidRevocationBatch) || errors.Is(err, errS4InvalidBatch) {
			s.FailClosed()
			if !rebuild {
				rebuild = true
				continue
			}
		}
		if !waitForRevocationRetry(ctx) {
			break
		}
	}
	return ctx.Err()
}

func waitForRevocationRetry(ctx context.Context) bool {
	timer := time.NewTimer(revocationRetry)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Reconnect waits for a pull started after this request to reach the
// current head. A buffered SSE event or pre-sleep proof cannot satisfy it.
func (s *RevocationSync) Reconnect(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requested++
	wanted := s.requested
	if s.pullStop != nil {
		s.pullStop()
	}
	if s.streamStop != nil {
		s.streamStop()
	}
	for !s.closed {
		if s.refreshed >= wanted && !s.writing && s.cursor >= s.head && s.now().Before(s.proofUntil) {
			return nil
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		s.mu.Lock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return errRevocationsUnavailable
}

func (s *RevocationSync) admissionPaused() bool { return s.paused != nil && s.paused() }

// GrantRevoked checks source and grant tombstones before requesting a permit.
func (s *RevocationSync) GrantRevoked(g *v1.Grant) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deniedLocked(v1.PermitClaims{SourceID: g.SourceId, ResourceRef: g.ResourceRef, GrantID: g.GrantId, VisitorDeviceRef: g.VisitorDeviceRef})
}

func (s *RevocationSync) awaitProof(ctx context.Context) error {
	for {
		s.mu.Lock()
		ready := !s.closed && !s.writing && s.cursor >= s.head && s.now().Before(s.proofUntil)
		changed := s.changed
		s.mu.Unlock()
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return s.Err()
		case <-changed:
		}
	}
}

func (s *RevocationSync) wantedLocked() uint64 {
	var wanted uint64
	for version := range s.waiters {
		wanted = max(wanted, version)
	}
	return wanted
}

// Wait for one change with mu released. Recheck the permit under the same
// lock on return, so a rollback cannot revive a pre-reset attempt.
func (s *RevocationSync) waitVersionLocked(ctx context.Context, version uint64, remaining time.Duration, unavailable error) error {
	epoch := s.epoch
	if version > s.wantedLocked() && s.streamStop != nil {
		s.streamStop()
	}
	s.waiters[version]++
	changed := s.changed
	s.mu.Unlock()
	timer := time.NewTimer(remaining)
	var err error
	select {
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = unavailable
	case <-changed:
	}
	timer.Stop()
	s.mu.Lock()
	if epoch != s.epoch {
		return unavailable
	}
	s.waiters[version]--
	if s.waiters[version] == 0 {
		delete(s.waiters, version)
		if err != nil {
			s.signalLocked()
		}
	}
	return err
}

func (state *RevocationSync) admit(ctx context.Context, claims v1.PermitClaims, flow *gateFlow) error {
	version, _ := parseS2Cursor(claims.StateVersion)
	state.mu.Lock()
	for {
		revoked := state.deniedLocked(claims)
		now := state.now()
		if revoked {
			state.mu.Unlock()
			return errPermitRevoked
		}
		if state.admissionPaused() || state.closed || state.writing || ctx.Err() != nil || now.Unix() >= claims.Exp || !now.Before(state.proofUntil) {
			state.mu.Unlock()
			return errRevocationsUnavailable
		}
		if state.cursor >= version {
			if state.cursor < state.head || state.cursor < state.wantedLocked() {
				state.mu.Unlock()
				return errRevocationsUnavailable
			}
			flow.claims = claims
			state.active[flow] = struct{}{}
			state.mu.Unlock()
			return nil
		}
		if err := state.waitVersionLocked(ctx, version, time.Unix(claims.Exp, 0).Sub(now), errRevocationsUnavailable); err != nil {
			state.mu.Unlock()
			return err
		}
	}
}

func (state *RevocationSync) remove(flow *gateFlow) {
	state.mu.Lock()
	defer state.mu.Unlock()
	delete(state.active, flow)
}
