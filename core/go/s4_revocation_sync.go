package core

import (
	"context"
	"errors"
	"io"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

var (
	errS4RevocationsUnavailable = errors.New("S4 revocations unavailable")
	errS4PermitRevoked          = errors.New("S4 permit revoked")
	errS4InvalidBatch           = errors.New("invalid S4 revocation batch")
)

// IsS4PermitRevoked reports whether err indicates a revoked file permit.
func IsS4PermitRevoked(err error) bool {
	return errors.Is(err, errS4PermitRevoked)
}

type S4RevocationFeed interface {
	Snapshot(context.Context, string) (S4RevocationSnapshot, error)
	List(context.Context, uint64) (S4RevocationBatch, error)
	WatchSSE(context.Context, uint64, func(S4RevocationBatch) error) error
	WatchWS(context.Context, uint64, func(S4RevocationBatch) error) error
}

type S4RevocationStore interface {
	Put(context.Context, S4FileState) error
	Load(context.Context, S4FileState) (S4FileState, bool, error)
}

type s4RevocationKey struct {
	event                         S4RevocationEvent
	permit, source, grant, device string
}

func eventKey(e S4RevocationEvent) s4RevocationKey { return s4RevocationKey{event: e} }
func (key s4RevocationKey) matches(flow *S4FileConnection) bool {
	e := key.event
	if e.Cursor == 0 {
		// Independent deny lists occur only in a seeder's content snapshot.
		return key.permit != "" && key.permit == flow.PermitID || key.source != "" && key.source == flow.SourceID || key.grant != "" && key.grant == flow.GrantID || key.device != "" && key.device == flow.VisitorDeviceRef
	}
	if e.SourceKind == "room" {
		return e.VisitorDeviceRef != "" && e.VisitorDeviceRef == flow.VisitorDeviceRef &&
			flow.roomID != "" && e.ResourceRef == flow.roomID && flow.recordedSeq < e.Cursor
	}
	if e.Domain == "network" {
		return false
	}
	if flow.ResourceRef != "" && e.SourceKind != "" && (e.SourceKind == "attachment") != strings.HasPrefix(flow.ResourceRef, "chat:") {
		return false
	}
	if e.SourceID != flow.SourceID || e.VisitorDeviceRef != "" && e.VisitorDeviceRef != flow.VisitorDeviceRef {
		return false
	}
	if e.SourceKind == "attachment" {
		return e.PermitID == "" || e.PermitID == flow.PermitID
	}
	return (e.ContentID == "" || e.ContentID == flow.ContentID) &&
		(e.ResourceRef == "" || e.ResourceRef == flow.ResourceRef) &&
		(e.GrantID == "" || e.GrantID == flow.GrantID)
}

type s4ContentState struct {
	snapshotCursor uint64
	targetCursor   uint64
	suspended      bool
	refresh        bool
	open           bool
	revoked        map[s4RevocationKey]struct{}
}

type S4RevocationConfig struct {
	Feed       S4RevocationFeed
	Store      S4RevocationStore
	StaleAfter time.Duration
	Now        func() time.Time
	NewTimer   func(time.Duration) *time.Timer
}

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
	feed       S4RevocationFeed
	store      S4RevocationStore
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
	revoked              map[s4RevocationKey]struct{}
	contents             map[string]*s4ContentState
	flows                map[*S4FileConnection]struct{}
	lastProof            time.Time
}

func NewS4RevocationSynchronizer(c S4RevocationConfig) *S4RevocationSynchronizer {
	if c.StaleAfter <= 0 {
		c.StaleAfter = 30 * time.Second
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.NewTimer == nil {
		c.NewTimer = time.NewTimer
	}
	var ref string
	if feed, ok := c.Feed.(*ProductionS4RevocationFeed); ok {
		ref = feed.deviceRef
	}
	var keys BusinessRPC
	if store, ok := c.Store.(*HelperS4RevocationStore); ok {
		keys, _ = store.helper.(BusinessRPC)
	}
	return &S4RevocationSynchronizer{deviceRef: ref, keyRPC: keys,
		update:  make(chan struct{}, 1),
		waiters: make(map[uint64]int),
		chats:   make(map[*S4Chat]struct{}), active: make(map[*gateFlow]struct{}), feed: c.Feed, store: c.Store, staleAfter: c.StaleAfter, now: c.Now, newTimer: c.NewTimer,
		changed: make(chan struct{}), revoked: make(map[s4RevocationKey]struct{}),
		contents: make(map[string]*s4ContentState), flows: make(map[*S4FileConnection]struct{}),
	}
}

func (s *RevocationSync) signalLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *RevocationSync) ensureContentLocked(id string) *s4ContentState {
	c := s.contents[id]
	if c == nil {
		c = &s4ContentState{revoked: make(map[s4RevocationKey]struct{})}
		s.contents[id] = c
	}
	if c.revoked == nil {
		c.revoked = make(map[s4RevocationKey]struct{})
	}
	return c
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

func (s *RevocationSync) Admit(ctx context.Context, flow *S4FileConnection) (func(), error) {
	if flow == nil {
		return nil, errS4RevocationsUnavailable
	}
	s.mu.Lock()
	for {
		c := s.contents[flow.ContentID]
		if c == nil {
			s.mu.Unlock()
			return nil, errS4RevocationsUnavailable
		}
		if s.isRevokedLocked(flow, c) {
			s.mu.Unlock()
			return nil, errS4PermitRevoked
		}
		now := s.now()
		if s.admissionPaused() || s.closed || s.writing || ctx.Err() != nil || !now.Before(s.proofUntil) || !now.Before(flow.HardExp) || !c.open || s.cursor < c.targetCursor {
			s.mu.Unlock()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errS4RevocationsUnavailable
		}
		if s.cursor < flow.StateVersion {
			if err := s.waitVersionLocked(ctx, flow.StateVersion, flow.HardExp.Sub(now), errS4RevocationsUnavailable); err != nil {
				s.mu.Unlock()
				return nil, err
			}
			continue
		}
		if s.cursor < s.head || s.cursor < s.wantedLocked() {
			s.mu.Unlock()
			return nil, errS4RevocationsUnavailable
		}
		s.flows[flow] = struct{}{}
		if !s.armHardExpiryLocked(flow) {
			delete(s.flows, flow)
			s.mu.Unlock()
			return nil, errS4RevocationsUnavailable
		}
		s.mu.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() {
				if flow.stopTimer != nil {
					flow.stopTimer()
				}
				s.mu.Lock()
				delete(s.flows, flow)
				s.mu.Unlock()
			})
		}, nil
	}
}

func (s *RevocationSync) armHardExpiryLocked(flow *S4FileConnection) bool {
	done := make(chan struct{})
	timer := s.newTimer(flow.HardExp.Sub(s.now()))
	if timer == nil {
		return false
	}
	var once sync.Once
	flow.stopTimer = func() {
		once.Do(func() {
			timer.Stop()
			close(done)
		})
	}
	go func() {
		select {
		case <-timer.C:
			s.mu.Lock()
			closers := s.drainFlowsLocked(func(candidate *S4FileConnection) bool { return candidate == flow })
			s.mu.Unlock()
			closeS4Closers(closers)
		case <-done:
		}
	}()
	return true
}

func (s *RevocationSync) isRevokedLocked(flow *S4FileConnection, c *s4ContentState) bool {
	for key := range s.revoked {
		if key.matches(flow) {
			return true
		}
	}
	for key := range c.revoked {
		if key.matches(flow) {
			return true
		}
	}
	return false
}

func (s *RevocationSync) drainFlowsLocked(match func(*S4FileConnection) bool) []io.Closer {
	closers := make([]io.Closer, 0, len(s.flows))
	for flow := range s.flows {
		if match != nil && !match(flow) {
			continue
		}
		flow.closed = true
		if flow.stopTimer != nil {
			flow.stopTimer()
		}
		closers = append(closers, flow.conn)
		delete(s.flows, flow)
	}
	if len(closers) > 0 {
		s.signalLocked()
	}
	return closers
}

func closeS4Closers(closers []io.Closer) {
	for _, closer := range closers {
		if closer != nil {
			_ = closer.Close()
		}
	}
}

func (s *RevocationSync) Disconnect(match func(*S4FileConnection) bool) {
	s.mu.Lock()
	closers := s.drainFlowsLocked(match)
	s.mu.Unlock()
	closeS4Closers(closers)
}

func (s *RevocationSync) drainAllLocked() func() {
	closers := s.drainFlowsLocked(nil)
	for f := range s.active {
		closers = append(closers, f)
		delete(s.active, f)
	}
	chats := maps.Clone(s.chats)
	return func() {
		closeS4Closers(closers)
		for chat := range chats {
			chat.pauseReaders()
		}
	}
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

func (s *RevocationSync) Restore(ctx context.Context, contentIDs []string) error {
	if s.store == nil {
		return nil
	}
	s.mu.Lock()
	s.contents = make(map[string]*s4ContentState)
	for _, id := range contentIDs {
		s.ensureContentLocked(id)
	}
	s.mu.Unlock()
	global, found, err := s.store.Load(ctx, S4FileState{"stream": "global"})
	if err != nil {
		return err
	}
	s.mu.Lock()
	if found {
		s.cursor = stateCursor(global, "cursor")
		s.head = stateCursor(global, "head_cursor")
		loadKeysInto(s.revoked, global["snapshot"])
	}
	s.proofUntil = time.Time{}
	s.mu.Unlock()
	for _, id := range sortedStrings(contentIDs) {
		state, found, err := s.store.Load(ctx, S4FileState{"stream": "content:" + id})
		if err != nil {
			return err
		}
		s.mu.Lock()
		c := s.ensureContentLocked(id)
		c.open = false
		c.suspended = !found
		if found {
			c.snapshotCursor = stateCursor(state, "snapshot_cursor")
			persistedHead := stateCursor(state, "head_cursor")
			c.targetCursor = maxS4(c.snapshotCursor, persistedHead, s.head)
			loadKeysInto(c.revoked, state["snapshot"])
		}
		s.mu.Unlock()
	}
	return nil
}

func (s *RevocationSync) suspendContent(id string) {
	s.mu.Lock()
	c := s.ensureContentLocked(id)
	c.suspended = true
	c.open = false
	closers := s.drainFlowsLocked(func(f *S4FileConnection) bool { return f.ContentID == id })
	s.signalLocked()
	s.mu.Unlock()
	closeS4Closers(closers)
}

func (s *RevocationSync) RegisterContentSnapshot(ctx context.Context, snapshot S4RevocationSnapshot) error {
	select {
	case s.update <- struct{}{}:
		defer func() { <-s.update }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if snapshot.ContentID == "" || snapshot.SnapshotCursor > snapshot.HeadCursor || (S4RevocationBatch{Events: snapshot.Events, ScannedThrough: snapshot.SnapshotCursor, Head: snapshot.HeadCursor}).validate(0, false) != nil {
		return errS4InvalidBatch
	}
	s.mu.Lock()
	c := s.ensureContentLocked(snapshot.ContentID)
	if snapshot.SnapshotCursor < c.snapshotCursor {
		s.mu.Unlock()
		return errS4InvalidBatch
	}
	c.suspended = false
	c.refresh = false
	c.snapshotCursor = snapshot.SnapshotCursor
	c.targetCursor = maxS4(snapshot.SnapshotCursor, snapshot.HeadCursor, s.head)
	c.open = false
	c.revoked = snapshotKeys(snapshot)
	state := s.contentStateLocked(snapshot.ContentID, c)
	closers := s.drainFlowsLocked(func(f *S4FileConnection) bool { return f.ContentID == snapshot.ContentID && s.isRevokedLocked(f, c) })
	if s.streamStop != nil {
		s.streamStop()
	}
	s.signalLocked()
	s.mu.Unlock()
	closeS4Closers(closers)
	if s.store != nil {
		if err := s.store.Put(ctx, state); err != nil {
			s.mu.Lock()
			delete(s.contents, snapshot.ContentID)
			s.mu.Unlock()
			s.FailClosed()
			return err
		}
	}
	return nil
}

func snapshotKeys(snapshot S4RevocationSnapshot) map[s4RevocationKey]struct{} {
	keys := make(map[s4RevocationKey]struct{})
	for _, e := range snapshot.Events {
		keys[eventKey(e)] = struct{}{}
	}
	add := func(values []string, makeKey func(string) s4RevocationKey) {
		for _, value := range values {
			if value != "" {
				keys[makeKey(value)] = struct{}{}
			}
		}
	}
	add(snapshot.ActiveRevokedPermitIDs, func(v string) s4RevocationKey { return s4RevocationKey{permit: v} })
	add(snapshot.ActiveRevokedSourceIDs, func(v string) s4RevocationKey { return s4RevocationKey{source: v} })
	add(snapshot.ActiveRevokedGrantIDs, func(v string) s4RevocationKey { return s4RevocationKey{grant: v} })
	add(snapshot.ActiveRevokedDeviceRefs, func(v string) s4RevocationKey { return s4RevocationKey{device: v} })
	return keys
}

func (s *RevocationSync) contentStateLocked(id string, c *s4ContentState) S4FileState {
	return makeS4State("content:"+id, maxS4(s.cursor, c.snapshotCursor), c.snapshotCursor, maxS4(s.head, c.targetCursor), c.revoked)
}

func makeS4State(stream string, cursor, snapshotCursor, head uint64, revoked map[s4RevocationKey]struct{}) S4FileState {
	return S4FileState{"stream": stream, "cursor": formatS4Cursor(cursor), "snapshot_cursor": formatS4Cursor(snapshotCursor), "head_cursor": formatS4Cursor(head), "snapshot": snapshotMap(revoked)}
}

func snapshotMap(revoked map[s4RevocationKey]struct{}) S4FileState {
	permits, sources, grants, devices := []string{}, []string{}, []string{}, []string{}
	var events []S4RevocationEvent
	for key := range revoked {
		if key.event.Cursor != 0 {
			events = append(events, key.event)
			continue
		}
		if key.permit != "" {
			permits = append(permits, key.permit)
		}
		if key.source != "" {
			sources = append(sources, key.source)
		}
		if key.grant != "" {
			grants = append(grants, key.grant)
		}
		if key.device != "" {
			devices = append(devices, key.device)
		}
	}
	sort.Strings(permits)
	sort.Strings(sources)
	sort.Strings(grants)
	sort.Strings(devices)
	sort.Slice(events, func(i, j int) bool { return events[i].Cursor < events[j].Cursor })
	return S4FileState{"events": events, "active_revoked_permit_ids": permits, "active_revoked_source_ids": sources, "active_revoked_grant_ids": grants, "active_revoked_device_refs": devices}
}

func formatS4Cursor(value uint64) string { return strconvFormatUint(value) }
func strconvFormatUint(value uint64) string {
	// Kept as a small named seam so state creation cannot accidentally use a non-canonical cursor.
	return fmtUint(value)
}

func (s *RevocationSync) ApplyBatch(batch S4RevocationBatch) error {
	return s.commit(context.Background(), batch, s.now().Add(s.staleAfter), false)
}

// Serialize durable transitions without holding the gate mutex across helper
// calls. The previous proof must still be able to expire during a slow write.
func (s *RevocationSync) commit(ctx context.Context, b S4RevocationBatch, until time.Time, snapshot bool) error {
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
		return errS4InvalidBatch
	}
	changed := snapshot || s.cursor != b.ScannedThrough || s.head != b.Head
	next := s.revoked
	if snapshot {
		next = make(map[s4RevocationKey]struct{})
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
		var closers []io.Closer
		if snapshot {
			if b.Head < s.head {
				s.epoch++
				clear(s.waiters)
			}
			for flow := range s.flows {
				if flow.roomID != "" {
					flow.recordedSeq = min(flow.recordedSeq, b.Head)
				}
			}
			for _, c := range s.contents {
				if c.targetCursor > b.Head {
					*c = s4ContentState{suspended: true, refresh: true}
				}
			}
			closers = s.drainFlowsLocked(func(f *S4FileConnection) bool { return s.contents[f.ContentID].refresh })
		}
		if len(b.Events) > 0 || snapshot {
			for f := range s.active {
				if s.deniedLocked(f.claims) {
					closers = append(closers, f)
					delete(s.active, f)
				}
			}
			closers = append(closers, s.drainFlowsLocked(func(f *S4FileConnection) bool { return s.isRevokedLocked(f, s.contents[f.ContentID]) })...)
		}

		chats := maps.Clone(s.chats)
		wake, ref := s.onRoom, s.deviceRef
		s.mu.Unlock()
		closeS4Closers(closers)
		if wake != nil {
			for _, e := range b.Events {
				if e.Domain == "chat" && e.SourceKind == "room" && (e.VisitorDeviceRef == "" || e.VisitorDeviceRef == ref) {
					wake()
					break
				}
			}
		}
		var err error
		for chat := range chats {
			if err = chat.applyRevocations(b, snapshot); err != nil {
				break
			}
		}
		if err == nil && s.keyRPC != nil {
			err = s.revokeStoredKeys(ctx, ref, b.Events)
		}
		if err == nil && s.store != nil {
			state := makeS4State("global", b.ScannedThrough, b.ScannedThrough, b.Head, next)
			if snapshot {
				state["authoritative_reset"] = true
			}
			err = s.store.Put(ctx, state)
		}
		s.mu.Lock()
		s.writing = false
		if err != nil || s.closed {
			s.proofUntil = time.Time{}
			s.mu.Unlock()
			s.FailClosed()
			return errors.Join(err, errS4RevocationsUnavailable)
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

func isS4CursorInvalid(err error) bool {
	var failure *HTTPError
	return errors.As(err, &failure) && failure.Reason == "REASON_REVOCATION_CURSOR_INVALID"
}

func stateCursor(state S4FileState, key string) uint64 {
	value, ok := state[key].(string)
	if !ok {
		return 0
	}
	parsed, ok := parseS2Cursor(value)
	if !ok {
		return 0
	}
	return parsed
}

func loadKeysInto(dst map[s4RevocationKey]struct{}, value any) {
	if dst == nil {
		return
	}
	// HelperS4RevocationStore returns the canonical wire struct even when
	// the underlying RPC decoded a JSON object.
	if wire, ok := value.(s4RevocationSnapshotWire); ok {
		for key := range snapshotKeys(S4RevocationSnapshot{
			Events: wire.Events, ActiveRevokedPermitIDs: wire.ActiveRevokedPermitIDs,
			ActiveRevokedSourceIDs:  wire.ActiveRevokedSourceIDs,
			ActiveRevokedGrantIDs:   wire.ActiveRevokedGrantIDs,
			ActiveRevokedDeviceRefs: wire.ActiveRevokedDeviceRefs,
		}) {
			dst[key] = struct{}{}
		}
		return
	}
	snapshot, ok := value.(map[string]any)
	if !ok {
		if typed, ok := value.(S4FileState); ok {
			snapshot = map[string]any(typed)
		} else {
			return
		}
	}
	if events, ok := snapshot["events"].([]S4RevocationEvent); ok {
		for _, e := range events {
			dst[eventKey(e)] = struct{}{}
		}
	}
	load := func(name string, makeKey func(string) s4RevocationKey) {
		if values, ok := snapshot[name].([]any); ok {
			for _, value := range values {
				if text, ok := value.(string); ok && text != "" {
					dst[makeKey(text)] = struct{}{}
				}
			}
		}
		if values, ok := snapshot[name].([]string); ok {
			for _, text := range values {
				if text != "" {
					dst[makeKey(text)] = struct{}{}
				}
			}
		}
	}
	load("active_revoked_permit_ids", func(v string) s4RevocationKey { return s4RevocationKey{permit: v} })
	load("active_revoked_source_ids", func(v string) s4RevocationKey { return s4RevocationKey{source: v} })
	load("active_revoked_grant_ids", func(v string) s4RevocationKey { return s4RevocationKey{grant: v} })
	load("active_revoked_device_refs", func(v string) s4RevocationKey { return s4RevocationKey{device: v} })
}

func sortedStrings(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}
func maxS4(values ...uint64) uint64 {
	var result uint64
	for _, value := range values {
		if value > result {
			result = value
		}
	}
	return result
}

// fmtUint is isolated to keep the state wire formatting canonical without importing formatting code into callers.
func fmtUint(value uint64) string {
	if value == 0 {
		return "0"
	}
	var digits [20]byte
	index := len(digits)
	for value > 0 {
		index--
		digits[index] = byte('0' + value%10)
		value /= 10
	}
	return string(digits[index:])
}

func (syncer *RevocationSync) seedingState(id string, self v1.S4FilePermitClaims) (bool, bool, <-chan struct{}) {
	syncer.mu.Lock()
	defer syncer.mu.Unlock()
	c := syncer.contents[id]
	flow := &S4FileConnection{ContentID: id, ResourceRef: self.ResourceRef, GrantID: self.GrantID, VisitorDeviceRef: self.VisitorDeviceRef, PermitID: self.PermitID, SourceID: self.SourceID}
	// A neutral seeder has no reader source or grant. Loss of its
	// registration still ends the lease for the affected content.
	revoked := syncer.closed || c == nil || syncer.isRevokedLocked(flow, c)
	for key := range syncer.revoked {
		e := key.event
		if e.Domain == "file" && e.ContentID == id && e.VisitorDeviceRef == self.VisitorDeviceRef && s2DeviceInvalid(e.Reason.String()) {
			revoked = true
			break
		}
	}
	return c != nil && c.open && syncer.now().Before(syncer.proofUntil), revoked, syncer.changed
}

func (s *RevocationSync) fileAccessRevoked(ref S4SourceRef, content string, access privateAccess) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.contents[content]
	if state == nil {
		state = &s4ContentState{}
	}
	return s.isRevokedLocked(s.reader(ref, content, access), state)
}

func (s *RevocationSync) chatChanges() <-chan struct{} {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

func (s *RevocationSync) reader(ref S4SourceRef, content string, access privateAccess) *S4FileConnection {
	device := access.Visitor
	if device == "" {
		device = s.deviceRef
	}
	return &S4FileConnection{roomID: access.RoomID, recordedSeq: access.RecordedSeq, PermitID: access.PermitID, SpaceID: access.SpaceID, ResourceRef: ref.ResourceRef, SourceID: ref.SourceID, ContentID: content, GrantID: access.GrantID, VisitorDeviceRef: device}
}

func (e S4RevocationEvent) appliesToReader(device string) bool {
	if e.SourceKind == "room" {
		return device != "" && e.VisitorDeviceRef == device && e.ResourceRef != ""
	}
	return e.Domain != "network" && (e.VisitorDeviceRef == "" || e.VisitorDeviceRef == device)
}

func (e S4RevocationEvent) keyEvent() S4FileState {
	return S4FileState{
		"source_kind": e.SourceKind, "source_id": e.SourceID, "resource_ref": e.ResourceRef,
		"content_id": e.ContentID, "grant_id": e.GrantID, "permit_id": e.PermitID,
		"space_id": e.SpaceID, "seq": formatS4Cursor(e.Cursor),
	}
}

// Apply even when the chat is closed. SQLCipher owns the durable binding.
func (s *RevocationSync) revokeStoredKeys(ctx context.Context, device string, events []S4RevocationEvent) error {
	for _, e := range events {
		if !e.appliesToReader(device) {
			continue
		}
		call, cancel := context.WithTimeout(ctx, s3RPCTimeout)
		err := s.keyRPC.Call(call, "file.revoke_key", e.keyEvent(), &struct{}{})
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *RevocationSync) attachmentObservation(room string) (cursor, departure uint64) {
	if s == nil {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.revoked {
		e := key.event
		if e.SourceKind == "room" && e.ResourceRef == room && e.appliesToReader(s.deviceRef) {
			departure = max(departure, e.Cursor)
		}
	}
	return s.cursor, departure
}

func (s *RevocationSync) readerReady() (bool, <-chan struct{}) {
	if s == nil {
		return true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && s.now().Before(s.proofUntil) && s.cursor >= s.head && s.cursor >= s.wantedLocked(), s.changed
}
