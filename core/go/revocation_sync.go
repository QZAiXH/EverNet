package core

import (
	"context"
	"errors"
	"maps"
	"sync"
	"time"
)

var (
	errFileRevocationsUnavailable = errors.New("S4 revocations unavailable")
	errS4PermitRevoked            = errors.New("S4 permit revoked")
	errInvalidSyncBatch           = errors.New("invalid S4 revocation batch")
)

// IsS4PermitRevoked reports whether err indicates a revoked file permit.
func IsS4PermitRevoked(err error) bool {
	return errors.Is(err, errS4PermitRevoked)
}

type RevocationFeed interface {
	Snapshot(context.Context, string) (RevocationSnapshot, error)
	List(context.Context, uint64) (RevocationBatch, error)
	WatchSSE(context.Context, uint64, func(RevocationBatch) error) error
	WatchWS(context.Context, uint64, func(RevocationBatch) error) error
}

type RevocationStore interface {
	Put(context.Context, S4FileState) error
	Load(context.Context, S4FileState) (S4FileState, bool, error)
}

type RevocationSyncConfig struct {
	Feed       RevocationFeed
	Store      RevocationStore
	StaleAfter time.Duration
	Now        func() time.Time
	NewTimer   func(time.Duration) *time.Timer
}

// RevocationSync owns one cursor and freshness proof for all domains of a registration.
type RevocationSync struct {
	// Keep attachment publication and restoration on one side of a snapshot reset.
	reset      sync.RWMutex
	deviceRef  string
	chats      map[*S4Chat]struct{}
	onRoom     func()
	active     map[*gateFlow]struct{}
	running    bool
	cancel     context.CancelFunc
	done       chan struct{}
	failure    error
	update     chan struct{}
	writing    bool
	mu         sync.Mutex
	feed       RevocationFeed
	store      RevocationStore
	keyRPC     BusinessRPC
	staleAfter time.Duration
	now        func() time.Time
	newTimer   func(time.Duration) *time.Timer

	cursor               uint64
	head                 uint64
	proofUntil           time.Time
	proofTimer           *time.Timer
	proofDone            chan struct{}
	waiters              map[uint64]int
	epoch                uint64
	changed              chan struct{}
	streamStop, pullStop context.CancelFunc
	requested, refreshed uint64
	paused               func() bool
	closed               bool
	revoked              map[revocationKey]struct{}
	contents             map[string]*contentRevocationState
	flows                map[*S4FileConnection]struct{}
	lastProof            time.Time
}

func NewRevocationSync(c RevocationSyncConfig) *RevocationSync {
	if c.StaleAfter <= 0 {
		c.StaleAfter = revocationGrace
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.NewTimer == nil {
		c.NewTimer = time.NewTimer
	}
	var ref string
	if feed, ok := c.Feed.(*ProductionRevocationFeed); ok {
		ref = feed.deviceRef
	}
	var keys BusinessRPC
	if store, ok := c.Store.(*HelperRevocationStore); ok {
		keys, _ = store.helper.(BusinessRPC)
	}
	return &RevocationSync{
		deviceRef:  ref,
		keyRPC:     keys,
		feed:       c.Feed,
		store:      c.Store,
		staleAfter: c.StaleAfter,
		now:        c.Now,
		newTimer:   c.NewTimer,
		update:     make(chan struct{}, 1),
		changed:    make(chan struct{}),
		waiters:    make(map[uint64]int),
		chats:      make(map[*S4Chat]struct{}),
		active:     make(map[*gateFlow]struct{}),
		revoked:    make(map[revocationKey]struct{}),
		contents:   make(map[string]*contentRevocationState),
		flows:      make(map[*S4FileConnection]struct{}),
	}
}

func (s *RevocationSync) signalLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *RevocationSync) Enforce(now time.Time) {
	s.mu.Lock()
	if s.proofUntil.IsZero() || now.Before(s.proofUntil) {
		s.mu.Unlock()
		return
	}
	s.proofUntil = time.Time{}
	s.stopProofTimerLocked()
	s.signalLocked()
	drain := s.drainAllLocked()
	s.mu.Unlock()
	drain()
}

func (s *RevocationSync) FailClosed() {
	s.mu.Lock()
	drain := s.drainAllLocked()
	s.proofUntil, s.lastProof = time.Time{}, time.Time{}
	for _, c := range s.contents {
		c.open = false
	}
	s.stopProofTimerLocked()
	s.signalLocked()
	s.mu.Unlock()
	drain()
}

func (s *RevocationSync) Close() error {
	if s.cancel != nil {
		s.cancel()
		<-s.done
	} else {
		s.shutdown()
	}
	return nil
}

func (s *RevocationSync) shutdown() {
	s.mu.Lock()
	s.closed = true
	drain := s.drainAllLocked()
	s.stopProofTimerLocked()
	if s.streamStop != nil {
		s.streamStop()
		s.streamStop = nil
	}
	s.signalLocked()
	s.mu.Unlock()
	drain()
}

func (s *RevocationSync) ApplyBatch(batch RevocationBatch) error {
	return s.commit(context.Background(), batch, s.now().Add(s.staleAfter), false)
}

// Serialize durable transitions without holding the gate mutex across helper
// calls. The previous proof must still be able to expire during a slow write.
func (s *RevocationSync) commit(ctx context.Context, b RevocationBatch, until time.Time, snapshot bool) error {
	select {
	case s.update <- struct{}{}:
		defer func() { <-s.update }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if snapshot {
		s.reset.Lock()
		defer s.reset.Unlock()
	}
	s.mu.Lock()
	previous := s.cursor
	if snapshot {
		previous = 0
	}
	invalid := !snapshot && b.Head < s.head || b.validate(previous, snapshot) != nil
	if invalid || s.closed {
		s.mu.Unlock()
		s.FailClosed()
		return errInvalidSyncBatch
	}
	changed := snapshot || s.cursor != b.ScannedThrough || s.head != b.Head
	next := s.revoked
	if snapshot {
		next = make(map[revocationKey]struct{})
	} else if len(b.Events) > 0 {
		next = maps.Clone(s.revoked)
	}
	for _, e := range b.Events {
		next[eventKey(e)] = struct{}{}
	}
	if !s.proofUntil.IsZero() && !s.now().Before(s.proofUntil) {
		s.proofUntil = time.Time{}
		drain := s.drainAllLocked()
		s.mu.Unlock()
		drain()
		s.mu.Lock()
	}
	if changed {
		s.writing = true
		// Fence admission and close affected sockets before any blocking RPC.
		// The durable cursor moves only after every callback succeeds.
		s.revoked = next
		device := s.deviceRef
		dispatch := s.dispatchLocked(b, snapshot, device)
		s.mu.Unlock()
		err := dispatch()
		if err == nil {
			err = s.persistBatch(ctx, b, snapshot, next, device)
		}
		s.mu.Lock()
		s.writing = false
		if err != nil || s.closed {
			s.proofUntil = time.Time{}
			s.mu.Unlock()
			s.FailClosed()
			return errors.Join(err, errFileRevocationsUnavailable)
		}
	}
	s.cursor, s.head, s.revoked = b.ScannedThrough, b.Head, next
	if s.cursor == s.head && s.cursor >= s.wantedLocked() && s.now().Before(until) {
		s.proofUntil = until
		s.lastProof = s.now()
		s.resetProofTimerLocked(until)
		for _, c := range s.contents {
			c.open = !c.suspended && s.cursor >= c.targetCursor
		}
	}
	s.signalLocked()
	s.mu.Unlock()
	return nil
}

func (s *RevocationSync) resetProofTimerLocked(until time.Time) {
	s.stopProofTimerLocked()
	timer := s.newTimer(until.Sub(s.now()))
	if timer == nil {
		return
	}
	s.proofTimer = timer
	s.proofDone = make(chan struct{})
	done := s.proofDone
	go func() {
		select {
		case <-timer.C:
			s.mu.Lock()
			if s.proofDone == done && !s.now().Before(s.proofUntil) {
				drain := s.drainAllLocked()
				s.proofUntil = time.Time{}
				s.signalLocked()
				s.mu.Unlock()
				drain()
				return
			}
			s.mu.Unlock()
		case <-done:
		}
	}()
}

func (s *RevocationSync) stopProofTimerLocked() {
	if s.proofTimer != nil {
		s.proofTimer.Stop()
		s.proofTimer = nil
	}
	if s.proofDone != nil {
		close(s.proofDone)
		s.proofDone = nil
	}
}

func isRevocationCursorInvalid(err error) bool {
	var failure *HTTPError
	return errors.As(err, &failure) && failure.Reason == "REASON_REVOCATION_CURSOR_INVALID"
}
