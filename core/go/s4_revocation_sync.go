package core

import (
	"context"
	"errors"
	"io"
	"sort"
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
	permit, source, grant, device string
}

func (key s4RevocationKey) empty() bool {
	return key.permit == "" && key.source == "" && key.grant == "" && key.device == ""
}
func (key s4RevocationKey) matches(flow *S4FileConnection) bool {
	return key.permit != "" && key.permit == flow.PermitID ||
		key.source != "" && key.source == flow.SourceID ||
		key.grant != "" && key.grant == flow.GrantID ||
		key.device != "" && key.device == flow.VisitorDeviceRef
}

type s4ContentState struct {
	snapshotCursor uint64
	targetCursor   uint64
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

type S4RevocationSynchronizer struct {
	mu         sync.Mutex
	feed       S4RevocationFeed
	store      S4RevocationStore
	staleAfter time.Duration
	now        func() time.Time
	newTimer   func(time.Duration) *time.Timer

	cursor     uint64
	head       uint64
	proofUntil time.Time
	proofTimer *time.Timer
	proofDone  chan struct{}
	wanted     uint64
	changed    chan struct{}
	streamStop context.CancelFunc
	closed     bool
	revoked    map[s4RevocationKey]struct{}
	contents   map[string]*s4ContentState
	flows      map[*S4FileConnection]struct{}
	legacy     map[string]map[io.Closer]struct{}
	lastProof  time.Time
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
	return &S4RevocationSynchronizer{
		feed: c.Feed, store: c.Store, staleAfter: c.StaleAfter, now: c.Now, newTimer: c.NewTimer,
		changed: make(chan struct{}), revoked: make(map[s4RevocationKey]struct{}),
		contents: make(map[string]*s4ContentState), flows: make(map[*S4FileConnection]struct{}),
		legacy: make(map[string]map[io.Closer]struct{}),
	}
}

func (s *S4RevocationSynchronizer) signalLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *S4RevocationSynchronizer) ensureContentLocked(id string) *s4ContentState {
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

func (s *S4RevocationSynchronizer) Track(content string, closer io.Closer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastProof.IsZero() {
		s.lastProof = s.now()
	}
	if s.legacy[content] == nil {
		s.legacy[content] = make(map[io.Closer]struct{})
	}
	s.legacy[content][closer] = struct{}{}
	s.ensureContentLocked(content).open = true
}

func (s *S4RevocationSynchronizer) Apply(event S4RevocationEvent) error {
	s.mu.Lock()
	if event.Cursor <= s.cursor {
		s.mu.Unlock()
		return errS4InvalidBatch
	}
	closers := s.drainLegacyLocked(func(content string) bool { return content == event.ContentID })
	s.cursor = event.Cursor
	s.head = event.Cursor
	s.lastProof = s.now()
	s.mu.Unlock()
	closeS4Closers(closers)
	return nil
}

func (s *S4RevocationSynchronizer) Enforce(now time.Time) {
	s.mu.Lock()
	if s.lastProof.IsZero() || now.Sub(s.lastProof) < s.staleAfter {
		s.mu.Unlock()
		return
	}
	s.proofUntil = time.Time{}
	s.stopProofTimerLocked()
	s.signalLocked()
	closers := s.drainFlowsLocked(nil)
	closers = append(closers, s.drainLegacyLocked(nil)...)
	s.mu.Unlock()
	closeS4Closers(closers)
}

func (s *S4RevocationSynchronizer) Admit(ctx context.Context, flow *S4FileConnection) (func(), error) {
	if flow == nil {
		return nil, errS4RevocationsUnavailable
	}
	for {
		s.mu.Lock()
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
		if s.closed || ctx.Err() != nil || !now.Before(s.proofUntil) || !now.Before(flow.HardExp) || !c.open || s.cursor < c.targetCursor {
			s.mu.Unlock()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errS4RevocationsUnavailable
		}
		if s.cursor < flow.StateVersion {
			if flow.StateVersion > s.wanted {
				s.wanted = flow.StateVersion
				if s.streamStop != nil {
					s.streamStop()
				}
			}
			changed := s.changed
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-changed:
			}
			continue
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

func (s *S4RevocationSynchronizer) armHardExpiryLocked(flow *S4FileConnection) bool {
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

func (s *S4RevocationSynchronizer) isRevokedLocked(flow *S4FileConnection, c *s4ContentState) bool {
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

func (s *S4RevocationSynchronizer) drainFlowsLocked(match func(*S4FileConnection) bool) []io.Closer {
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

func (s *S4RevocationSynchronizer) drainLegacyLocked(match func(string) bool) []io.Closer {
	var closers []io.Closer
	for content, set := range s.legacy {
		if match != nil && !match(content) {
			continue
		}
		for closer := range set {
			closers = append(closers, closer)
		}
		delete(s.legacy, content)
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

func (s *S4RevocationSynchronizer) Disconnect(match func(*S4FileConnection) bool) {
	s.mu.Lock()
	closers := s.drainFlowsLocked(match)
	s.mu.Unlock()
	closeS4Closers(closers)
}

func (s *S4RevocationSynchronizer) FailClosed() {
	s.mu.Lock()
	closers := s.drainFlowsLocked(nil)
	s.cursor, s.head, s.wanted = 0, 0, 0
	s.proofUntil, s.lastProof = time.Time{}, time.Time{}
	for key := range s.revoked {
		delete(s.revoked, key)
	}
	for _, c := range s.contents {
		c.open = false
		for key := range c.revoked {
			delete(c.revoked, key)
		}
	}
	s.stopProofTimerLocked()
	s.signalLocked()
	s.mu.Unlock()
	closeS4Closers(closers)
}

func (s *S4RevocationSynchronizer) Close() error {
	s.mu.Lock()
	s.closed = true
	closers := s.drainFlowsLocked(nil)
	s.stopProofTimerLocked()
	if s.streamStop != nil {
		s.streamStop()
		s.streamStop = nil
	}
	s.signalLocked()
	s.mu.Unlock()
	closeS4Closers(closers)
	return nil
}

func (s *S4RevocationSynchronizer) Restore(ctx context.Context, contentIDs []string) error {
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

func (s *S4RevocationSynchronizer) RegisterContentSnapshot(ctx context.Context, snapshot S4RevocationSnapshot) error {
	if snapshot.ContentID == "" || snapshot.SnapshotCursor > snapshot.HeadCursor {
		return errS4InvalidBatch
	}
	s.mu.Lock()
	c := s.ensureContentLocked(snapshot.ContentID)
	c.snapshotCursor = snapshot.SnapshotCursor
	c.targetCursor = maxS4(snapshot.SnapshotCursor, snapshot.HeadCursor, s.head)
	c.open = false
	c.revoked = snapshotKeys(snapshot)
	state := s.contentStateLocked(snapshot.ContentID, c)
	if s.streamStop != nil {
		s.streamStop()
	}
	s.signalLocked()
	s.mu.Unlock()
	if s.store != nil {
		if err := s.store.Put(ctx, state); err != nil {
			return err
		}
	}
	return nil
}

func snapshotKeys(snapshot S4RevocationSnapshot) map[s4RevocationKey]struct{} {
	keys := make(map[s4RevocationKey]struct{})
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

func (s *S4RevocationSynchronizer) contentStateLocked(id string, c *s4ContentState) S4FileState {
	return makeS4State("content:"+id, maxS4(s.cursor, c.snapshotCursor), c.snapshotCursor, maxS4(s.head, c.targetCursor), c.revoked)
}

func makeS4State(stream string, cursor, snapshotCursor, head uint64, revoked map[s4RevocationKey]struct{}) S4FileState {
	return S4FileState{"stream": stream, "cursor": formatS4Cursor(cursor), "snapshot_cursor": formatS4Cursor(snapshotCursor), "head_cursor": formatS4Cursor(head), "snapshot": snapshotMap(revoked)}
}

func snapshotMap(revoked map[s4RevocationKey]struct{}) S4FileState {
	permits, sources, grants, devices := []string{}, []string{}, []string{}, []string{}
	for key := range revoked {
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
	return S4FileState{"active_revoked_permit_ids": permits, "active_revoked_source_ids": sources, "active_revoked_grant_ids": grants, "active_revoked_device_refs": devices}
}

func formatS4Cursor(value uint64) string { return strconvFormatUint(value) }
func strconvFormatUint(value uint64) string {
	// Kept as a small named seam so state creation cannot accidentally use a non-canonical cursor.
	return fmtUint(value)
}

func (s *S4RevocationSynchronizer) ApplyBatch(batch S4RevocationBatch) error {
	return s.applyBatch(batch, s.now().Add(s.staleAfter))
}

func (s *S4RevocationSynchronizer) applyBatch(batch S4RevocationBatch, proofUntil time.Time) error {
	s.mu.Lock()
	if batch.ScannedThrough > batch.Head || batch.ScannedThrough < s.cursor || batch.Head < s.head {
		closers := s.resetInvalidLocked()
		s.mu.Unlock()
		closeS4Closers(closers)
		return errS4InvalidBatch
	}
	previous := s.cursor
	for _, event := range batch.Events {
		if event.Cursor <= previous || event.Cursor > batch.ScannedThrough {
			closers := s.resetInvalidLocked()
			s.mu.Unlock()
			closeS4Closers(closers)
			return errS4InvalidBatch
		}
		previous = event.Cursor
		key := s4RevocationKey{permit: event.PermitID, source: event.SourceID, grant: event.GrantID, device: event.VisitorDeviceRef}
		if !key.empty() {
			s.revoked[key] = struct{}{}
			if event.ContentID != "" {
				s.ensureContentLocked(event.ContentID).revoked[key] = struct{}{}
			}
		}
	}
	var revoked []io.Closer
	if len(batch.Events) > 0 {
		revoked = s.drainFlowsLocked(func(f *S4FileConnection) bool { return s.isRevokedLocked(f, s.contents[f.ContentID]) })
	}
	persist := len(batch.Events) > 0 || batch.ScannedThrough != s.cursor || batch.Head != s.head
	s.cursor, s.head = batch.ScannedThrough, batch.Head
	if s.cursor == s.head && s.cursor >= s.wanted {
		s.proofUntil = proofUntil
		s.lastProof = s.now()
		s.resetProofTimerLocked(proofUntil)
		for _, c := range s.contents {
			if s.cursor >= c.targetCursor {
				c.open = true
			}
		}
	}
	s.signalLocked()
	state := makeS4State("global", s.cursor, s.cursor, s.head, s.revoked)
	contentStates := make(map[string]S4FileState, len(s.contents))
	for id, c := range s.contents {
		contentStates[id] = s.contentStateLocked(id, c)
	}
	s.mu.Unlock()
	closeS4Closers(revoked)
	if s.store != nil {
		if persist {
			if err := s.store.Put(context.Background(), state); err != nil {
				return err
			}
			for _, value := range contentStates {
				if err := s.store.Put(context.Background(), value); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *S4RevocationSynchronizer) resetInvalidLocked() []io.Closer {
	closers := s.drainFlowsLocked(nil)
	s.cursor, s.head, s.wanted = 0, 0, 0
	s.proofUntil, s.lastProof = time.Time{}, time.Time{}
	for key := range s.revoked {
		delete(s.revoked, key)
	}
	for _, c := range s.contents {
		c.open = false
		for key := range c.revoked {
			delete(c.revoked, key)
		}
	}
	s.stopProofTimerLocked()
	s.signalLocked()
	return closers
}

func (s *S4RevocationSynchronizer) resetProofTimerLocked(until time.Time) {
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
				closers := s.drainFlowsLocked(nil)
				s.proofUntil = time.Time{}
				s.signalLocked()
				s.mu.Unlock()
				closeS4Closers(closers)
				return
			}
			s.mu.Unlock()
		case <-done:
		}
	}()
}

func (s *S4RevocationSynchronizer) stopProofTimerLocked() {
	if s.proofTimer != nil {
		s.proofTimer.Stop()
		s.proofTimer = nil
	}
	if s.proofDone != nil {
		close(s.proofDone)
		s.proofDone = nil
	}
}

func (s *S4RevocationSynchronizer) Run(ctx context.Context) error {
	if s.feed == nil {
		return errors.New("S4 revocation feed unavailable")
	}
	for ctx.Err() == nil {
		s.mu.Lock()
		cursor, wanted := s.cursor, s.wanted
		s.mu.Unlock()
		started := s.now()
		batch, err := s.feed.List(ctx, cursor)
		if err != nil {
			if isS4CursorInvalid(err) {
				if err = s.rebuild(ctx); err == nil {
					continue
				}
			}
			if !waitS4Retry(ctx) {
				return ctx.Err()
			}
			continue
		}
		if err = s.applyBatch(batch, started.Add(s.staleAfter)); err != nil {
			if err = s.rebuild(ctx); err != nil {
				return err
			}
			continue
		}
		s.mu.Lock()
		caught := s.cursor == s.head && s.cursor >= wanted
		s.mu.Unlock()
		if !caught {
			continue
		}
		streamCtx, stop := context.WithTimeout(ctx, s.staleAfter/2)
		s.mu.Lock()
		s.streamStop = stop
		cursor = s.cursor
		s.mu.Unlock()
		err = s.feed.WatchSSE(streamCtx, cursor, func(batch S4RevocationBatch) error { return s.applyBatch(batch, s.now().Add(s.staleAfter)) })
		streamErr := err
		stop()
		s.mu.Lock()
		s.streamStop = nil
		s.mu.Unlock()
		if err != nil && !errors.Is(err, io.EOF) {
			streamCtx, stop = context.WithTimeout(ctx, s.staleAfter/2)
			s.mu.Lock()
			s.streamStop = stop
			cursor = s.cursor
			s.mu.Unlock()
			wsErr := s.feed.WatchWS(streamCtx, cursor, func(batch S4RevocationBatch) error { return s.applyBatch(batch, s.now().Add(s.staleAfter)) })
			err = wsErr
			stop()
			s.mu.Lock()
			s.streamStop = nil
			s.mu.Unlock()
		}
		if isS4CursorInvalid(streamErr) || errors.Is(streamErr, errS4InvalidBatch) {
			err = streamErr
		}
		if isS4CursorInvalid(err) || errors.Is(err, errS4InvalidBatch) {
			if err = s.rebuild(ctx); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func (s *S4RevocationSynchronizer) rebuild(ctx context.Context) error {
	s.FailClosed()
	s.mu.Lock()
	ids := make([]string, 0, len(s.contents))
	for id := range s.contents {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		snapshot, err := s.feed.Snapshot(ctx, id)
		if err != nil {
			return err
		}
		if err := s.RegisterContentSnapshot(ctx, snapshot); err != nil {
			return err
		}
	}
	for {
		s.mu.Lock()
		cursor := s.cursor
		s.mu.Unlock()
		batch, err := s.feed.List(ctx, cursor)
		if err != nil {
			return err
		}
		if err := s.applyBatch(batch, s.now().Add(s.staleAfter)); err != nil {
			return err
		}
		s.mu.Lock()
		done := s.cursor == s.head
		s.mu.Unlock()
		if done {
			return nil
		}
	}
}

func isS4CursorInvalid(err error) bool {
	var failure *HTTPError
	return errors.As(err, &failure) && failure.Reason == "REASON_REVOCATION_CURSOR_INVALID"
}

func waitS4Retry(ctx context.Context) bool {
	timer := time.NewTimer(200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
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
			ActiveRevokedPermitIDs:  wire.ActiveRevokedPermitIDs,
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

func (syncer *S4RevocationSynchronizer) seedingState(id string, self v1.S4FilePermitClaims) (bool, bool, <-chan struct{}) {
	syncer.mu.Lock()
	defer syncer.mu.Unlock()
	c := syncer.contents[id]
	flow := &S4FileConnection{GrantID: self.GrantID, VisitorDeviceRef: self.VisitorDeviceRef, PermitID: self.PermitID, SourceID: self.SourceID}
	return c != nil && c.open && syncer.now().Before(syncer.proofUntil), syncer.closed || c == nil || syncer.isRevokedLocked(flow, c), syncer.changed
}

func (s *S4RevocationSynchronizer) fileAccessRevoked(source, content string, access privateAccess) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.contents[content]
	if state == nil {
		state = &s4ContentState{}
	}
	return s.isRevokedLocked(&S4FileConnection{SourceID: source, GrantID: access.GrantID, VisitorDeviceRef: access.Visitor}, state)
}

func (s *S4RevocationSynchronizer) chatChanges() <-chan struct{} {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}
