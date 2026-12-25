package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

var s3HelperMethods = []string{
	"matrix.capabilities", "contact.card", "contact.inspect", "contact.verify",
	"rooms.list", "room.members", "room.invites", "room.create", "room.invite",
	"room.accept", "room.decline", "room.leave", "room.kick", "room.revoke_invite",
	"room.confirm_members", "room.read_markers", "room.timeline", "room.clear_local", "room.restore_local",
	"message.enqueue", "message.list", "message.status", "message.retry", "message.cancel",
}

var (
	errInvalidS3Input = errors.New("invalid S3 input")
	errS3StaleSession = errors.New("stale S3 session")
	errS3StaleReply   = errors.New("stale S3 helper reply")
	errS3NotFound     = errors.New("S3 object unavailable")
)

const (
	s3RefreshInterval = 5 * time.Second
	s3RPCTimeout      = 5 * time.Second
	s3RequestTimeout  = 15 * time.Second
)

type S3Version struct {
	SessionGeneration uint64 `json:"session_generation"`
	Revision          uint64 `json:"revision"`
}

type S3Result[Value any] struct {
	S3Version
	OK     bool   `json:"ok"`
	Value  *Value `json:"value,omitzero"`
	Reason string `json:"reason,omitempty"`
}

type S3Core struct {
	mu         sync.Mutex
	generation uint64
	session    *s3Session
}

type S3SessionIdentity struct {
	HelperGeneration     uint64
	MXID                 string
	DeviceID             string
	HomeserverURL        string
	ManagedHomeserverURL string
}

type s3SessionKey struct{}

type s3Session struct {
	client            *S2Client
	ctx               context.Context
	cancel            context.CancelFunc
	generation        uint64
	helperGeneration  uint64
	mxid              string
	deviceID          string
	serial            chan struct{}
	spaceSerial       chan struct{}
	wake              chan struct{}
	confirmWake       chan struct{}
	changed           chan struct{}
	revision          uint64
	helperRevision    atomic.Uint64
	transferRevision  atomic.Uint64
	attachmentEvents  sync.Map // room and event ID to S4SourceRef
	restoreCursors    []s3RestoreCursor
	departureCursor   int
	pendingDepartures []s3DepartureRequest
	departureTargets  map[S3DepartureConfirmation]string
	binding           map[string]s3RoomCreation
	receipts          map[S3DepartureConfirmation]s3DepartureReceipt
}

func (core *S3Core) StartSession(ctx context.Context, client *S2Client, identity S3SessionIdentity) (uint64, error) {
	if client == nil || identity.HelperGeneration == 0 || !validS3MatrixID(identity.MXID, '@') ||
		identity.DeviceID == "" || ctx.Err() != nil || !matchesManagedHomeserver(identity) {
		return 0, errInvalidS3Input
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	if current := core.session; current != nil && current.ctx.Err() == nil && current.client == client &&
		current.helperGeneration == identity.HelperGeneration && current.mxid == identity.MXID && current.deviceID == identity.DeviceID {
		return current.generation, nil
	}
	core.endSessionLocked()
	client.resetFileBindingForLogin()
	core.generation = max(core.generation+1, identity.HelperGeneration)
	sessionCtx, cancel := context.WithCancel(ctx)
	session := &s3Session{
		client: client, ctx: sessionCtx, cancel: cancel, generation: core.generation,
		helperGeneration: identity.HelperGeneration, mxid: identity.MXID, deviceID: identity.DeviceID,
		serial: make(chan struct{}, 1), spaceSerial: make(chan struct{}, 1),
		wake: make(chan struct{}, 1), confirmWake: make(chan struct{}, 1), changed: make(chan struct{}),
		binding:  make(map[string]s3RoomCreation),
		receipts: make(map[S3DepartureConfirmation]s3DepartureReceipt),
	}
	core.session = session
	go core.runSession(session)
	return session.generation, nil
}

func matchesManagedHomeserver(identity S3SessionIdentity) bool {
	actual, err := parseBootstrapURL(identity.HomeserverURL)
	if err != nil {
		return false
	}
	expected, err := parseBootstrapURL(identity.ManagedHomeserverURL)
	return err == nil && actual.Scheme == expected.Scheme && strings.EqualFold(actual.Host, expected.Host) &&
		strings.TrimSuffix(actual.EscapedPath(), "/") == strings.TrimSuffix(expected.EscapedPath(), "/")
}

func (core *S3Core) EndSession(generation uint64) {
	core.mu.Lock()
	defer core.mu.Unlock()
	if core.session != nil && core.session.generation == generation {
		core.endSessionLocked()
	}
}

func (core *S3Core) endSessionLocked() {
	if core.session != nil {
		core.session.cancel()
		close(core.session.changed)
		core.session = nil
	}
}

func (core *S3Core) ObserveHelperNotification(generation uint64, notification HelperNotification) {
	if notification.Method != "event.session_changed" {
		return
	}
	var event struct {
		Generation uint64 `json:"sessionGeneration"`
		LoggedOut  bool   `json:"loggedOut"`
	}
	if json.Unmarshal(notification.Params, &event) != nil {
		return
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	session := core.session
	if session == nil || session.generation != generation || event.Generation < session.helperGeneration {
		return
	}
	if event.Generation > session.helperGeneration || event.LoggedOut {
		core.endSessionLocked()
		return
	}
	session.requestRefresh()
}

// BindRevocations wakes membership reconciliation even before the file
// service opens. A stale generation cannot signal a replacement session.
func (core *S3Core) BindRevocations(generation uint64, s *RevocationSync) {
	core.mu.Lock()
	defer core.mu.Unlock()
	session := core.session
	if session == nil || session.generation != generation {
		return
	}
	s.mu.Lock()
	s.onRoom = func() {
		session.requestRefresh()
		core.signalSession(session)
	}
	s.mu.Unlock()
}

func (core *S3Core) Refresh(generation uint64) {
	core.mu.Lock()
	defer core.mu.Unlock()
	if session := core.session; session != nil && session.generation == generation {
		session.requestRefresh()
	}
}

// RefreshAndWait reconciles the current generation after reconnect. A
// background notification or a refresh started before restore cannot satisfy it.
func (core *S3Core) RefreshAndWait(ctx context.Context, generation uint64) error {
	core.mu.Lock()
	session := core.session
	core.mu.Unlock()
	if session == nil || session.generation != generation {
		return errS3StaleSession
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(session.ctx, cancel)
	defer stop()

	var cursor string
	for {
		// Each page can require an additional member RPC per room. Bound
		// that work independently of earlier pages and the departure pass.
		page, finish := context.WithTimeout(ctx, s3RequestTimeout+s3DirectConfirmationPageSize*s3RPCTimeout)
		next, _, err := session.refreshDirectConfirmations(page, cursor)
		if err == nil {
			err = page.Err()
		}
		finish()
		if err != nil {
			if s3SessionInvalid(err) {
				core.EndSession(generation)
			}
			return err
		}
		if next == "" {
			break
		}
		cursor = next
	}
	departures, finish := context.WithTimeout(ctx, s3RequestTimeout)
	defer finish()
	core.refreshDepartures(departures, session)
	if session.ctx.Err() != nil {
		return errS3StaleSession
	}
	return departures.Err()
}

func (core *S3Core) Watch(generation uint64) (S3Version, <-chan struct{}, bool) {
	core.mu.Lock()
	defer core.mu.Unlock()
	if session := core.session; session != nil && session.generation == generation && session.ctx.Err() == nil {
		return S3Version{SessionGeneration: generation, Revision: session.revision}, session.changed, true
	}
	return S3Version{SessionGeneration: generation}, nil, false
}

func (core *S3Core) signalSession(session *s3Session) {
	core.mu.Lock()
	defer core.mu.Unlock()
	if core.session == session && session.ctx.Err() == nil {
		session.revision = max(session.revision+1, session.helperRevision.Load())
		close(session.changed)
		session.changed = make(chan struct{})
	}
}

func (session *s3Session) requestRefresh() {
	select {
	case session.confirmWake <- struct{}{}:
	default:
	}
	session.requestDepartureRefresh()
}

func (session *s3Session) requestDepartureRefresh() {
	select {
	case session.wake <- struct{}{}:
	default:
	}
}

func (core *S3Core) runSession(session *s3Session) {
	defer core.EndSession(session.generation)
	if helper, ok := session.client.rpc.(*Helper); ok {
		go func() {
			select {
			case <-session.ctx.Done():
			case <-helper.stopped:
				core.EndSession(session.generation)
			}
		}()
	}
	ticker := time.NewTicker(s3RefreshInterval)
	defer ticker.Stop()
	go core.runDirectConfirmations(session)
	session.requestRefresh()
	for {
		select {
		case <-session.ctx.Done():
			return
		case <-ticker.C:
		case <-session.wake:
		}
		ctx, cancel := context.WithTimeout(session.ctx, s3RequestTimeout)
		core.refreshDepartures(ctx, session)
		cancel()
	}
}

func (core *S3Core) runDirectConfirmations(session *s3Session) {
	ticker := time.NewTicker(s3RefreshInterval)
	defer ticker.Stop()
	var cursor string
	for {
		select {
		case <-session.ctx.Done():
			return
		case <-ticker.C:
		case <-session.confirmWake:
		}
		ctx, cancel := context.WithTimeout(session.ctx, s3RequestTimeout)
		next, attempted, err := session.refreshDirectConfirmations(ctx, cursor)
		cancel()
		if s3SessionInvalid(err) {
			core.EndSession(session.generation)
			return
		}
		cursor = next
		if attempted {
			core.signalSession(session)
		}
	}
}

func acquireS3(ctx context.Context, lock chan struct{}) bool {
	select {
	case <-ctx.Done():
		return false
	case lock <- struct{}{}:
		if ctx.Err() != nil {
			<-lock
			return false
		}
		return true
	}
}

func s3Run[Value any](ctx context.Context, core *S3Core, generation uint64, operation func(context.Context, *s3Session) (Value, error)) S3Result[Value] {
	return s3RunOperation(ctx, core, generation, true, operation)
}

func s3RunSpace[Value any](ctx context.Context, core *S3Core, generation uint64, operation func(context.Context, *s3Session) (Value, error)) S3Result[Value] {
	return s3RunOperation(ctx, core, generation, false, operation)
}

func s3RunOperation[Value any](ctx context.Context, core *S3Core, generation uint64, serializeHelper bool, operation func(context.Context, *s3Session) (Value, error)) S3Result[Value] {
	core.mu.Lock()
	session := core.session
	core.mu.Unlock()
	result := S3Result[Value]{S3Version: S3Version{SessionGeneration: generation}, Reason: "stale_session"}
	if session == nil || session.generation != generation || session.ctx.Err() != nil {
		return result
	}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, s3SessionKey{}, session), s3RequestTimeout)
	stop := context.AfterFunc(session.ctx, cancel)
	defer stop()
	defer cancel()
	var value Value
	var err error
	serial := session.serial
	if !serializeHelper {
		serial = session.spaceSerial
	}
	if !acquireS3(ctx, serial) {
		err = ctx.Err()
	} else {
		defer func() { <-serial }()
		value, err = operation(ctx, session)
	}
	core.mu.Lock()
	defer core.mu.Unlock()
	if core.session != session || session.ctx.Err() != nil {
		return result
	}
	if s3SessionInvalid(err) {
		core.endSessionLocked()
		return result
	}
	session.revision = max(session.revision+1, session.helperRevision.Load())
	result.Revision = session.revision
	if err != nil {
		result.Reason = s3Reason(err)
		return result
	}
	result.OK, result.Value, result.Reason = true, &value, ""
	return result
}

func s3SessionInvalid(err error) bool {
	var httpErr *HTTPError
	var rpcErr *HelperRPCError
	return errors.Is(err, errS3StaleSession) || errors.Is(err, ErrHelperExited) || errors.Is(err, ErrHelperClosed) ||
		(errors.As(err, &rpcErr) && (rpcErr.Code == -32002 || rpcErr.Code == -32021)) ||
		(errors.As(err, &httpErr) && httpErr.Reason == v1.Reason_REASON_DEVICE_REVOKED.String())
}

func (session *s3Session) rpc(ctx context.Context, method string, params map[string]any, output any) error {
	ctx, cancel := context.WithTimeout(ctx, s3RPCTimeout)
	defer cancel()
	if ctx.Err() != nil || session.ctx.Err() != nil {
		return context.Canceled
	}
	params["session_generation"] = session.helperGeneration
	var reply json.RawMessage
	if err := session.client.rpc.Call(ctx, method, params, &reply); err != nil {
		var failure *HelperRPCError
		if errors.As(err, &failure) && (failure.Code == -32002 || failure.Code == -32021) {
			return errS3StaleSession
		}
		return err
	}
	if ctx.Err() != nil || session.ctx.Err() != nil {
		return context.Canceled
	}
	var version S3Version
	if len(reply) > maxIPCFrameBytes || json.Unmarshal(reply, &version) != nil || version.SessionGeneration == 0 || version.Revision == 0 {
		return ErrHelperProtocol
	}
	if version.SessionGeneration != session.helperGeneration || version.Revision <= session.helperRevision.Load() {
		return errS3StaleReply
	}
	session.helperRevision.Store(version.Revision)
	if output != nil && json.Unmarshal(reply, output) != nil {
		return ErrHelperProtocol
	}
	return nil
}

func s3Reason(err error) string {
	var failure *HTTPError
	var rpc *HelperRPCError
	switch {
	case errors.Is(err, errS3StaleSession):
		return "stale_session"
	case errors.Is(err, errInvalidS3Input):
		return v1.Reason_REASON_INVALID_REQUEST.String()
	case errors.Is(err, errS3NotFound):
		return v1.Reason_REASON_NOT_FOUND.String()
	case errors.As(err, &failure):
		if v1.Reason_value[failure.Reason] > 0 {
			return failure.Reason
		}
	case errors.As(err, &rpc):
		switch rpc.Code {
		case -32602:
			return v1.Reason_REASON_INVALID_REQUEST.String()
		case -32016, -32017, -32018, -32020:
			return v1.Reason_REASON_FORBIDDEN.String()
		case -32019:
			return v1.Reason_REASON_NOT_FOUND.String()
		}
	}
	return v1.Reason_REASON_UNAVAILABLE.String()
}
