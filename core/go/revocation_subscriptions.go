package core

import (
	"context"
	"io"
	"maps"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

// NetworkRevocations guards service gate connections and system mesh mappings.
type NetworkRevocations interface {
	DeviceRef() string
	SubscribePermit(context.Context, v1.PermitClaims, context.CancelFunc) (unsubscribe func(), err error)
}

// FileGateRevocations tracks file connections against content and global state.
type FileGateRevocations interface {
	Admit(context.Context, *S4FileConnection) (release func(), err error)
	Disconnect(func(*S4FileConnection) bool)
	FailClosed()
}

// ChatRevocations binds membership reconciliation for the current session.
type ChatRevocations interface {
	BindRoomRevocations(wake func())
}

// BindRoomRevocations replaces the room listener for future batches. A nil
// listener detaches it. An in-flight callback still belongs to its generation.
func (s *RevocationSync) BindRoomRevocations(wake func()) {
	s.mu.Lock()
	s.onRoom = wake
	s.mu.Unlock()
}

func (s *RevocationSync) subscribeChat(chat *S4Chat, ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deviceRef == "" {
		s.deviceRef = ref
	}
	s.chats[chat] = struct{}{}
}

func (s *RevocationSync) unsubscribeChat(chat *S4Chat) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.chats, chat)
}

func (s *RevocationSync) drainAllLocked() func() {
	closers := s.drainFlowsLocked(nil)
	for f := range s.active {
		closers = append(closers, f)
		delete(s.active, f)
	}
	chats := maps.Clone(s.chats)
	return func() {
		closeRevokedFlows(closers)
		for chat := range chats {
			chat.pauseReaders()
		}
	}
}

// Capture the affected flows and chat listeners under mu. The caller runs
// the returned work after unlocking, while admission is fenced by writing.
func (s *RevocationSync) dispatchLocked(b RevocationBatch, snapshot bool, ref string) func() error {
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
				*c = contentRevocationState{suspended: true, refresh: true}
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
	wake := s.onRoom
	return func() error {
		closeRevokedFlows(closers)
		if wake != nil {
			for _, e := range b.Events {
				if e.Domain == "chat" && e.SourceKind == "room" && (e.VisitorDeviceRef == "" || e.VisitorDeviceRef == ref) {
					wake()
					break
				}
			}
		}
		for chat := range chats {
			if err := chat.applyRevocations(b, snapshot); err != nil {
				return err
			}
		}
		return nil
	}
}
