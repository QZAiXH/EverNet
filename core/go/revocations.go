package core

import (
	"context"
	"errors"
	"sync"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const (
	revocationGrace = 30 * time.Second
	revocationRetry = 200 * time.Millisecond
)

var (
	errInvalidRevocationBatch = errors.New("invalid S2 revocation batch")
	errRevocationsUnavailable = errors.New("S2 revocations not caught up")
	errPermitRevoked          = errors.New("S2 Permit revoked")
)

type revocationFeed interface {
	pull(context.Context, uint64) (*v1.RevocationBatch, error)
	watch(context.Context, uint64, func(*v1.RevocationBatch) error) error
}

type RevocationSync struct {
	deviceRef string
	grace     time.Duration
	cancel    context.CancelFunc
	done      chan struct{}

	mu         sync.Mutex
	scanned    uint64
	head       uint64
	proofUntil time.Time
	timer      *time.Timer
	streamStop context.CancelFunc
	wanted     uint64
	changed    chan struct{}
	revoked    map[string]struct{}
	active     map[*gateFlow]struct{}
	closed     bool
}

type gateFlow struct {
	permitID string
	cancel   context.CancelFunc
}

func (client *S2Client) StartRevocationSync(ctx context.Context, deviceRef string) (*RevocationSync, error) {
	if !validS2Ref(deviceRef) {
		return nil, errInvalidS2Reference
	}
	if _, err := client.registeredDevice(ctx, deviceRef); err != nil {
		return nil, err
	}
	return startRevocationSync(ctx, s2RevocationFeed{client: client, deviceRef: deviceRef}, deviceRef, revocationGrace), nil
}

func startRevocationSync(ctx context.Context, feed revocationFeed, deviceRef string, grace time.Duration) *RevocationSync {
	ctx, cancel := context.WithCancel(ctx)
	state := &RevocationSync{
		deviceRef: deviceRef, grace: grace, cancel: cancel, done: make(chan struct{}),
		changed: make(chan struct{}), revoked: make(map[string]struct{}), active: make(map[*gateFlow]struct{}),
	}
	go state.run(ctx, feed)
	return state
}

func (state *RevocationSync) Close() error {
	state.cancel()
	<-state.done
	return nil
}

func (state *RevocationSync) run(ctx context.Context, feed revocationFeed) {
	defer close(state.done)
	defer func() {
		state.mu.Lock()
		defer state.mu.Unlock()
		state.closed = true
		state.invalidateLocked()
	}()
	var waitBeforeWatch bool
	for ctx.Err() == nil {
		state.mu.Lock()
		cursor := state.scanned
		wantedAtPull := state.wanted
		state.mu.Unlock()
		requestStarted := time.Now()
		proofUntil := requestStarted.Add(state.grace)
		request, stop := context.WithDeadline(ctx, proofUntil)
		batch, err := feed.pull(request, cursor)
		stop()
		if err == nil {
			err = state.apply(batch, proofUntil)
		}
		if err != nil {
			if state.handleFeedError(err) || !waitForRevocationRetry(ctx) {
				return
			}
			continue
		}
		state.mu.Lock()
		scanned, head := state.scanned, state.head
		state.mu.Unlock()
		if scanned < head {
			if cursor == scanned && !waitForRevocationRetry(ctx) {
				return
			}
			continue
		}
		if waitBeforeWatch {
			waitBeforeWatch = false
			if !waitForRevocationRetry(ctx) {
				return
			}
		}
		now := time.Now()
		if !now.Before(proofUntil) {
			continue
		}
		stream, stopStream := context.WithDeadline(ctx, now.Add(proofUntil.Sub(now)/2))
		state.mu.Lock()
		if state.wanted > wantedAtPull && state.scanned < state.wanted {
			state.mu.Unlock()
			stopStream()
			continue
		}
		state.streamStop = stopStream
		wanted := state.wanted
		state.mu.Unlock()
		started := time.Now()
		err = feed.watch(stream, scanned, func(batch *v1.RevocationBatch) error {
			return state.apply(batch, time.Time{})
		})
		endedEarly := stream.Err() == nil && time.Since(started) < revocationRetry
		stopStream()
		if state.handleFeedError(err) {
			return
		}
		state.mu.Lock()
		state.streamStop = nil
		requestedPull := state.wanted != wanted
		state.mu.Unlock()
		waitBeforeWatch = !requestedPull && endedEarly
	}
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

func (state *RevocationSync) handleFeedError(err error) bool {
	var failure *HTTPError
	reset := errors.Is(err, errInvalidRevocationBatch)
	if errors.As(err, &failure) {
		if s2DeviceInvalid(failure.Reason) {
			return true
		}
		reset = reset || failure.Reason == v1.Reason_REASON_REVOCATION_CURSOR_INVALID.String()
	}
	if reset {
		state.mu.Lock()
		defer state.mu.Unlock()
		state.resetLocked()
	}
	return errors.Is(err, errS2RegistrationChanged)
}

func (state *RevocationSync) apply(batch *v1.RevocationBatch, proofUntil time.Time) error {
	scanned, scanOK := parseS2Cursor(batch.GetScannedThroughCursor())
	head, headOK := parseS2Cursor(batch.GetHeadCursor())
	state.mu.Lock()
	defer state.mu.Unlock()
	if !scanOK || !headOK || scanned < state.scanned || head < state.head || scanned > head {
		state.resetLocked()
		return errInvalidRevocationBatch
	}
	previous := state.scanned
	for _, event := range batch.GetEvents() {
		cursor, valid := parseS2Cursor(event.GetCursor())
		if !valid || cursor <= previous || cursor > scanned || event.GetPermitId() == "" {
			state.resetLocked()
			return errInvalidRevocationBatch
		}
		previous = cursor
	}
	for _, event := range batch.GetEvents() {
		state.revoked[event.GetPermitId()] = struct{}{}
	}
	if len(batch.GetEvents()) != 0 {
		for flow := range state.active {
			if _, revoked := state.revoked[flow.permitID]; revoked {
				flow.cancel()
				delete(state.active, flow)
			}
		}
	}
	state.scanned, state.head = scanned, head
	now := time.Now()
	if scanned == head && scanned >= state.wanted && now.Before(proofUntil) {
		if !now.Before(state.proofUntil) {
			state.invalidateLocked()
		}
		state.proofUntil = proofUntil
		if state.timer != nil {
			state.timer.Stop()
		}
		state.timer = time.AfterFunc(time.Until(proofUntil), state.expireProof)
	}
	state.signalLocked()
	return nil
}

func (state *RevocationSync) expireProof() {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !time.Now().Before(state.proofUntil) {
		state.invalidateLocked()
	}
}

func (state *RevocationSync) resetLocked() {
	state.scanned, state.head, state.wanted = 0, 0, 0
	clear(state.revoked)
	state.invalidateLocked()
}

func (state *RevocationSync) invalidateLocked() {
	state.proofUntil = time.Time{}
	if state.timer != nil {
		state.timer.Stop()
		state.timer = nil
	}
	for flow := range state.active {
		flow.cancel()
	}
	clear(state.active)
	state.signalLocked()
}

func (state *RevocationSync) signalLocked() {
	close(state.changed)
	state.changed = make(chan struct{})
}

func (state *RevocationSync) admit(ctx context.Context, claims v1.PermitClaims, flow *gateFlow) error {
	version, _ := parseS2Cursor(claims.StateVersion)
	for {
		state.mu.Lock()
		_, revoked := state.revoked[claims.PermitID]
		now := time.Now()
		if revoked {
			state.mu.Unlock()
			return errPermitRevoked
		}
		if state.closed || ctx.Err() != nil || now.Unix() >= claims.Exp || !now.Before(state.proofUntil) {
			state.mu.Unlock()
			return errRevocationsUnavailable
		}
		if state.scanned >= version {
			if state.scanned < state.head || state.scanned < state.wanted {
				state.mu.Unlock()
				return errRevocationsUnavailable
			}
			state.active[flow] = struct{}{}
			state.mu.Unlock()
			return nil
		}
		if version > state.wanted {
			state.wanted = version
			if state.streamStop != nil {
				state.streamStop()
			}
		}
		changed := state.changed
		state.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (state *RevocationSync) remove(flow *gateFlow) {
	state.mu.Lock()
	defer state.mu.Unlock()
	delete(state.active, flow)
}
