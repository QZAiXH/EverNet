package core

import (
	"context"
	"io"
	"strings"
	"sync"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type revocationKey struct {
	event                         RevocationEvent
	permit, source, grant, device string
}

func eventKey(e RevocationEvent) revocationKey { return revocationKey{event: e} }
func (key revocationKey) matches(flow *S4FileConnection) bool {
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

type contentRevocationState struct {
	snapshotCursor uint64
	targetCursor   uint64
	suspended      bool
	refresh        bool
	open           bool
	revoked        map[revocationKey]struct{}
}

func (s *RevocationSync) ensureContentLocked(id string) *contentRevocationState {
	c := s.contents[id]
	if c == nil {
		c = &contentRevocationState{revoked: make(map[revocationKey]struct{})}
		s.contents[id] = c
	}
	if c.revoked == nil {
		c.revoked = make(map[revocationKey]struct{})
	}
	return c
}

func (s *RevocationSync) Admit(ctx context.Context, flow *S4FileConnection) (func(), error) {
	if flow == nil {
		return nil, ErrRevocationSyncUnavailable
	}
	s.mu.Lock()
	for {
		c := s.contents[flow.ContentID]
		if c == nil {
			s.mu.Unlock()
			return nil, ErrRevocationSyncUnavailable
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
			return nil, ErrRevocationSyncUnavailable
		}
		if s.cursor < flow.StateVersion {
			if err := s.waitVersionLocked(ctx, flow.StateVersion, flow.HardExp.Sub(now), ErrRevocationSyncUnavailable); err != nil {
				s.mu.Unlock()
				return nil, err
			}
			continue
		}
		if s.cursor < s.head || s.cursor < s.wantedLocked() {
			s.mu.Unlock()
			return nil, ErrRevocationSyncUnavailable
		}
		s.flows[flow] = struct{}{}
		if !s.armHardExpiryLocked(flow) {
			delete(s.flows, flow)
			s.mu.Unlock()
			return nil, ErrRevocationSyncUnavailable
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
			closeRevokedFlows(closers)
		case <-done:
		}
	}()
	return true
}

func (s *RevocationSync) isRevokedLocked(flow *S4FileConnection, c *contentRevocationState) bool {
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

func closeRevokedFlows(closers []io.Closer) {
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
	closeRevokedFlows(closers)
}

func (s *RevocationSync) suspendContent(id string) {
	s.mu.Lock()
	c := s.ensureContentLocked(id)
	c.suspended = true
	c.open = false
	closers := s.drainFlowsLocked(func(f *S4FileConnection) bool { return f.ContentID == id })
	s.signalLocked()
	s.mu.Unlock()
	closeRevokedFlows(closers)
}

func (s *RevocationSync) RegisterContentSnapshot(ctx context.Context, snapshot RevocationSnapshot) error {
	select {
	case s.update <- struct{}{}:
		defer func() { <-s.update }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if snapshot.ContentID == "" || snapshot.SnapshotCursor > snapshot.HeadCursor || (RevocationBatch{Events: snapshot.Events, ScannedThrough: snapshot.SnapshotCursor, Head: snapshot.HeadCursor}).validate(0, false) != nil {
		return errInvalidSyncBatch
	}
	s.mu.Lock()
	c := s.ensureContentLocked(snapshot.ContentID)
	if snapshot.SnapshotCursor < c.snapshotCursor {
		s.mu.Unlock()
		return errInvalidSyncBatch
	}
	c.suspended = false
	c.refresh = false
	c.snapshotCursor = snapshot.SnapshotCursor
	c.targetCursor = max(snapshot.SnapshotCursor, snapshot.HeadCursor, s.head)
	c.open = false
	c.revoked = snapshotKeys(snapshot)
	state := s.contentStateLocked(snapshot.ContentID, c)
	closers := s.drainFlowsLocked(func(f *S4FileConnection) bool { return f.ContentID == snapshot.ContentID && s.isRevokedLocked(f, c) })
	if s.streamStop != nil {
		s.streamStop()
	}
	s.signalLocked()
	s.mu.Unlock()
	closeRevokedFlows(closers)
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
		state = &contentRevocationState{}
	}
	return s.isRevokedLocked(attachmentReader(s.deviceRef, ref, content, access), state)
}

func (s *RevocationSync) chatChanges() <-chan struct{} {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

func attachmentReader(deviceRef string, ref S4SourceRef, content string, access privateAccess) *S4FileConnection {
	device := access.Visitor
	if device == "" {
		device = deviceRef
	}
	return &S4FileConnection{roomID: access.RoomID, recordedSeq: access.RecordedSeq, PermitID: access.PermitID, SpaceID: access.SpaceID, ResourceRef: ref.ResourceRef, SourceID: ref.SourceID, ContentID: content, GrantID: access.GrantID, VisitorDeviceRef: device}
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

func (s *RevocationSync) withdrawnAttachments(ctx context.Context, room string, cursor uint64) (map[string]bool, error) {
	if s.feed == nil {
		return nil, ErrRevocationSyncUnavailable
	}
	cut, err := s.feed.Snapshot(ctx, "")
	if err != nil {
		return nil, err
	}
	if cut.SnapshotCursor != cut.HeadCursor || cut.SnapshotCursor < cursor {
		return nil, ErrRevocationSyncUnavailable
	}
	withdrawn := make(map[string]bool)
	for _, e := range cut.Events {
		if e.SourceKind == "room" && e.ResourceRef == room && e.appliesToReader(s.deviceRef) && e.Cursor > cursor {
			return nil, errS4PermitRevoked
		}
		if e.SourceKind == "attachment" && e.PermitID == "" && e.VisitorDeviceRef == "" && e.Reason == v1.Reason_REASON_SOURCE_REVOKED {
			withdrawn[e.SourceID] = true
		}
	}
	return withdrawn, nil
}
