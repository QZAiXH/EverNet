package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type desktopS3Session struct {
	files         desktopFiles
	ready         chan struct{}
	generation    uint64
	cancel        context.CancelFunc
	ctx           context.Context
	origin        string
	matrixCheck   uint64
	matrixApplied uint64
	matrixOffline bool
}

func newMatrixHealthClient() *http.Client {
	dialer := &net.Dialer{Timeout: probeTimeout}
	return &http.Client{
		Timeout: probeTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, err
				}
				if !strings.EqualFold(host, "localhost") {
					return dialer.DialContext(ctx, network, address)
				}
				addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
				if err != nil {
					return nil, err
				}
				for _, ip := range addresses {
					if !ip.IsLoopback() {
						return nil, net.InvalidAddrError("non-loopback Matrix localhost")
					}
				}
				for _, ip := range addresses {
					conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
					if err == nil {
						return conn, nil
					}
				}
				return nil, net.InvalidAddrError("Matrix localhost unavailable")
			},
			IdleConnTimeout:        2 * s3ProbeInterval,
			MaxResponseHeaderBytes: 16 * 1024,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func matrixUnavailable(ctx context.Context, client *http.Client, origin string) bool {
	if core.ValidateBootstrapURL(origin) != nil {
		return false
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(origin, "/")+"/health", nil)
	if err != nil {
		return false
	}
	reply, err := client.Do(request)
	if err != nil {
		var requestError *url.Error
		if errors.As(err, &requestError) {
			err = requestError.Err
		}
		var networkError net.Error
		return ctx.Err() == nil && (errors.As(err, &networkError) ||
			errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF))
	}
	defer reply.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(reply.Body, 1024))
	switch reply.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func (b *BootstrapBridge) checkS3MatrixHealth(session *desktopS3Session) {
	if b.matrixHealth == nil {
		return
	}
	b.mu.Lock()
	session.matrixCheck++
	probeSeq := session.matrixCheck
	b.mu.Unlock()

	offline := matrixUnavailable(session.ctx, b.matrixHealth, session.origin)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.s3 != session || probeSeq <= session.matrixApplied {
		return
	}
	reconnected := session.matrixOffline && !offline
	session.matrixOffline = offline
	session.matrixApplied = probeSeq
	if reconnected && session.generation != 0 {
		b.s3Core.Refresh(session.generation)
	}
}

func (b *BootstrapBridge) startS3Locked() {
	b.startS3WithSessionLocked(nil)
}

// Recovery can reuse the verified session while new admissions are paused.
func (b *BootstrapBridge) startS3WithSessionLocked(session *s2Session) {
	b.activeS3Locked()
	if b.s3 != nil || b.s3Blocked || !b.s3Capable || b.s3Suspended || b.restoring || b.account == nil || b.sessionGeneration == 0 ||
		b.diagnostics.ServerConfigInvalid || !managedS3Homeserver(b.account.HomeserverURL, b.homeserver.DefaultURL) {
		return
	}
	if session == nil {
		var err error
		session, err = b.s2SessionLocked()
		if err != nil {
			return
		}
	}
	identity := core.S3SessionIdentity{
		HelperGeneration: b.sessionGeneration,
		MXID:             b.account.MXID, DeviceID: b.account.DeviceID,
		HomeserverURL: b.account.HomeserverURL, ManagedHomeserverURL: b.homeserver.DefaultURL,
	}
	lifetime, stop := context.WithCancel(session.ctx)
	ctx, cancel := context.WithTimeout(lifetime, 5*time.Second)
	caller := b.matrix
	messaging := &desktopS3Session{ready: make(chan struct{}), cancel: stop, ctx: lifetime, origin: identity.ManagedHomeserverURL}
	b.s3 = messaging
	b.s2Sessions.Go(func() {
		defer close(messaging.ready)
		defer cancel()
		var reply struct {
			core.S3Version
			core.S3MatrixCapabilities
		}
		err := caller.Call(ctx, "matrix.capabilities", s3Scope{Generation: identity.HelperGeneration}, &reply)
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.s3 != messaging {
			return
		}
		if err != nil || ctx.Err() != nil || reply.SessionGeneration != identity.HelperGeneration || reply.Revision == 0 ||
			reply.APIVersion != 1 || !reply.RoomAdmission || !reply.TransactionRequestBinding {
			stop()
			b.s3 = nil
			return
		}
		generation, err := b.s3Core.StartSession(lifetime, session.client, identity)
		if err != nil {
			stop()
			b.s3 = nil
			return
		}
		messaging.files.open = func(ctx context.Context) (*fileService, error) {
			return b.openFiles(ctx, session, caller, identity, generation)
		}
		messaging.generation = generation
		b.startDiagnosticsLocked(session.fileCacheDir, generation)
		if _, ok := caller.(core.RevocationStateRPC); ok {
			b.s2Sessions.Go(func() {
				registration, err := session.client.EnsureRegistered(lifetime)
				if err == nil && registration.GetDevice() == nil {
					err = s2Failure(registration.GetFrozen().GetReason())
				}
				if err != nil {
					reportFileWorkerError(lifetime, "register_revocation_session", err)
					return
				}
				session.mu.Lock()
				if lifetime.Err() != nil {
					session.mu.Unlock()
					return
				}
				state, err := session.ensureRevocations(registration.GetDevice().DeviceRef)
				session.mu.Unlock()
				if err != nil {
					reportFileWorkerError(lifetime, "start_revocation_session", err)
					return
				}
				b.s3Core.BindRevocations(generation, state)
				// Existing caches may contain interrupted transfers. Open them even
				// if the restored window never visits the transfer screen.
				info, err := os.Stat(session.fileCacheDir)
				if err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						reportFileWorkerError(lifetime, "stat_transfer_cache", err)
					}
					return
				}
				if info.IsDir() && !b.admissionPaused() {
					_, err = messaging.files.ensureService(lifetime)
					reportFileWorkerError(lifetime, "restore_transfers", err)
				}
			})
		}
	})
}

func managedS3Homeserver(accountURL, bootstrapURL string) bool {
	if core.ValidateBootstrapURL(accountURL) != nil || core.ValidateBootstrapURL(bootstrapURL) != nil {
		return false
	}
	account, _ := url.Parse(accountURL)
	trusted, _ := url.Parse(bootstrapURL)
	return account.Scheme == trusted.Scheme && strings.EqualFold(account.Host, trusted.Host) &&
		strings.TrimSuffix(account.EscapedPath(), "/") == strings.TrimSuffix(trusted.EscapedPath(), "/")
}

func (b *BootstrapBridge) endS3Locked() {
	if b.s3 != nil {
		b.stopDiagnosticsLocked()
		if b.s3.cancel != nil {
			b.s3.cancel()
		}
		b.s3.files.mu.Lock()
		clear(b.s3.files.selections)
		b.s3.files.mu.Unlock()
		b.s3Core.EndSession(b.s3.generation)
		b.s3 = nil
	}
}

func (b *BootstrapBridge) blockS3Locked() {
	b.endS3Locked()
	b.s3Blocked = true
}

func (b *BootstrapBridge) activeS3Locked() uint64 {
	if b.s3 == nil || b.s3.generation == 0 {
		return 0
	}
	generation := b.s3.generation
	if _, _, active := b.s3Core.Watch(generation); !active {
		b.blockS3Locked()
		return 0
	}
	return generation
}

type s3Scope struct {
	Generation uint64 `json:"session_generation"`
}

func (scope s3Scope) sessionGeneration() uint64 { return scope.Generation }

type s3Scoped interface {
	sessionGeneration() uint64
}

func desktopS3Call[Input s3Scoped, Value any](b *BootstrapBridge, raw json.RawMessage,
	call func(context.Context, uint64, Input) core.S3Result[Value]) core.S3Result[Value] {
	var input Input
	if len(raw) > 256*1024 || !json.Valid(raw) {
		return core.S3Result[Value]{Reason: v1.Reason_REASON_INVALID_REQUEST.String()}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input.sessionGeneration() == 0 {
		version := core.S3Version{SessionGeneration: input.sessionGeneration()}
		b.mu.Lock()
		if current := b.activeS3Locked(); current != 0 && current == version.SessionGeneration {
			version, _, _ = b.s3Core.Watch(version.SessionGeneration)
		}
		b.mu.Unlock()
		return core.S3Result[Value]{S3Version: version, Reason: v1.Reason_REASON_INVALID_REQUEST.String()}
	}
	generation := input.sessionGeneration()
	stale := core.S3Result[Value]{S3Version: core.S3Version{SessionGeneration: generation}, Reason: "stale_session"}
	b.mu.Lock()
	if b.activeS3Locked() != generation {
		b.mu.Unlock()
		return stale
	}
	messaging := b.s3
	ctx := messaging.ctx
	b.mu.Unlock()

	result := call(ctx, generation, input)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.s3 != messaging || b.activeS3Locked() != generation {
		return stale
	}
	if result.Reason == v1.Reason_REASON_ACCOUNT_KEY_FROZEN.String() ||
		result.Reason == v1.Reason_REASON_DEVICE_AUTH_INVALID.String() {
		b.blockS3Locked()
	}
	return result
}

type s3PageInput struct {
	s3Scope
	core.S3PageRequest
}

type s3RoomInput struct {
	s3Scope
	RoomID string `json:"room_id"`
}

type s3RoomPageInput struct {
	s3RoomInput
	core.S3PageRequest
}

type s3RoomInviteInput struct {
	s3RoomInput
	InviteEventID string `json:"invite_event_id"`
}

type s3RoomJoinInput struct {
	s3RoomInput
	JoinEventID string `json:"join_event_id"`
}

type s3SpaceInput struct {
	s3Scope
	SpaceID string `json:"space_id"`
}

type s3SpaceMemberInput struct {
	s3SpaceInput
	MembershipID string `json:"membership_id"`
}

type s3OperationInput struct {
	s3Scope
	OperationID string `json:"operation_id"`
}

func (b *BootstrapBridge) ListRooms(raw json.RawMessage) core.S3Result[core.S3Page[core.S3Room]] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3PageInput) core.S3Result[core.S3Page[core.S3Room]] {
		return b.s3Core.ListRooms(ctx, generation, input.S3PageRequest)
	})
}

func (b *BootstrapBridge) ListRoomMembers(raw json.RawMessage) core.S3Result[core.S3Page[core.S3RoomMember]] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3RoomPageInput) core.S3Result[core.S3Page[core.S3RoomMember]] {
		return b.s3Core.ListRoomMembers(ctx, generation, input.RoomID, input.S3PageRequest)
	})
}

func (b *BootstrapBridge) ListTimeline(raw json.RawMessage) core.S3Result[core.S3Page[core.S3TimelineItem]] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3RoomPageInput) core.S3Result[core.S3Page[core.S3TimelineItem]] {
		return b.s3Core.ListTimeline(ctx, generation, input.RoomID, input.S3PageRequest)
	})
}

func (b *BootstrapBridge) MarkReadPrivately(raw json.RawMessage) core.S3Result[core.S3PrivateUnread] {
	type request struct {
		s3RoomInput
		EventID string `json:"event_id"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[core.S3PrivateUnread] {
		return b.s3Core.MarkReadPrivately(ctx, generation, input.RoomID, input.EventID)
	})
}

func (b *BootstrapBridge) GetContactCard(raw json.RawMessage) core.S3Result[string] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, _ s3Scope) core.S3Result[string] {
		return b.s3Core.GetContactCard(ctx, generation)
	})
}

func (b *BootstrapBridge) InspectContactCard(raw json.RawMessage) core.S3Result[core.S3ContactCard] {
	type request struct {
		s3Scope
		URI string `json:"uri"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[core.S3ContactCard] {
		return b.s3Core.InspectContactCard(ctx, generation, input.URI)
	})
}

func (b *BootstrapBridge) VerifyContact(raw json.RawMessage) core.S3Result[any] {
	type request struct {
		s3Scope
		Contact core.S3ContactCard `json:"contact"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[any] {
		return b.s3Core.VerifyContact(ctx, generation, input.Contact)
	})
}

func (b *BootstrapBridge) StartDirectChat(raw json.RawMessage) core.S3Result[core.S3RoomInvite] {
	type request struct {
		s3Scope
		MXID string `json:"mxid"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[core.S3RoomInvite] {
		return b.s3Core.StartDirectChat(ctx, generation, input.MXID)
	})
}

func (b *BootstrapBridge) CreateTemporaryRoom(raw json.RawMessage) core.S3Result[core.S3Room] {
	type request struct {
		s3Scope
		Name string `json:"name"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[core.S3Room] {
		return b.s3Core.CreateTemporaryRoom(ctx, generation, input.Name)
	})
}

func (b *BootstrapBridge) CreateSpaceRoom(raw json.RawMessage) core.S3Result[core.S3Room] {
	type request struct {
		s3SpaceInput
		Name string `json:"name"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[core.S3Room] {
		return b.s3Core.CreateSpaceRoom(ctx, generation, input.SpaceID, input.Name)
	})
}

func (b *BootstrapBridge) InviteToRoom(raw json.RawMessage) core.S3Result[core.S3RoomInvite] {
	type request struct {
		s3RoomInput
		MXID string `json:"mxid"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[core.S3RoomInvite] {
		return b.s3Core.InviteToRoom(ctx, generation, input.RoomID, input.MXID)
	})
}

func (b *BootstrapBridge) ListRoomInvites(raw json.RawMessage) core.S3Result[core.S3Page[core.S3RoomInvite]] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3PageInput) core.S3Result[core.S3Page[core.S3RoomInvite]] {
		return b.s3Core.ListRoomInvites(ctx, generation, input.S3PageRequest)
	})
}

func (b *BootstrapBridge) AcceptRoomInvite(raw json.RawMessage) core.S3Result[core.S3Room] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3RoomInviteInput) core.S3Result[core.S3Room] {
		return b.s3Core.AcceptRoomInvite(ctx, generation, input.RoomID, input.InviteEventID)
	})
}

func (b *BootstrapBridge) DeclineRoomInvite(raw json.RawMessage) core.S3Result[any] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3RoomInviteInput) core.S3Result[any] {
		return b.s3Core.DeclineRoomInvite(ctx, generation, input.RoomID, input.InviteEventID)
	})
}

func (b *BootstrapBridge) RevokeRoomInvite(raw json.RawMessage) core.S3Result[any] {
	type request struct {
		s3RoomInviteInput
		MXID string `json:"mxid"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[any] {
		return b.s3Core.RevokeRoomInvite(ctx, generation, input.RoomID, input.MXID, input.InviteEventID)
	})
}

func (b *BootstrapBridge) LeaveRoom(raw json.RawMessage) core.S3Result[any] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3RoomJoinInput) core.S3Result[any] {
		return b.s3Core.LeaveRoom(ctx, generation, input.RoomID, input.JoinEventID)
	})
}

func (b *BootstrapBridge) RemoveRoomMember(raw json.RawMessage) core.S3Result[any] {
	type request struct {
		s3RoomJoinInput
		MXID string `json:"mxid"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[any] {
		return b.s3Core.RemoveRoomMember(ctx, generation, input.RoomID, input.MXID, input.JoinEventID)
	})
}

func (b *BootstrapBridge) SendChatOperation(raw json.RawMessage) core.S3Result[core.S3Operation] {
	type request struct {
		s3OperationInput
		RoomID string            `json:"room_id"`
		Action core.S3ChatAction `json:"action"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[core.S3Operation] {
		return b.s3Core.SendChatOperation(ctx, generation, input.RoomID, input.OperationID, input.Action)
	})
}

func (b *BootstrapBridge) ListChatOperations(raw json.RawMessage) core.S3Result[core.S3Page[core.S3Operation]] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3RoomPageInput) core.S3Result[core.S3Page[core.S3Operation]] {
		return b.s3Core.ListChatOperations(ctx, generation, input.RoomID, input.S3PageRequest)
	})
}

func (b *BootstrapBridge) RetryChatOperation(raw json.RawMessage) core.S3Result[core.S3Operation] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3OperationInput) core.S3Result[core.S3Operation] {
		return b.s3Core.RetryChatOperation(ctx, generation, input.OperationID)
	})
}

func (b *BootstrapBridge) CancelChatOperation(raw json.RawMessage) core.S3Result[core.S3Operation] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3OperationInput) core.S3Result[core.S3Operation] {
		return b.s3Core.CancelChatOperation(ctx, generation, input.OperationID)
	})
}

func (b *BootstrapBridge) ClearRoomHistory(raw json.RawMessage) core.S3Result[core.S3HistoryClearance] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3RoomInput) core.S3Result[core.S3HistoryClearance] {
		return b.s3Core.ClearRoomHistory(ctx, generation, input.RoomID)
	})
}

func (b *BootstrapBridge) RestoreRoomHistory(raw json.RawMessage) core.S3Result[core.S3RecoveryResult] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3RoomPageInput) core.S3Result[core.S3RecoveryResult] {
		return b.s3Core.RestoreRoomHistory(ctx, generation, input.RoomID, input.S3PageRequest)
	})
}

func (b *BootstrapBridge) CreateS3SpaceInvite(raw json.RawMessage) core.S3Result[core.S3CreatedSpaceInvite] {
	type request struct {
		s3SpaceInput
		Options *struct {
			MaxUses    *uint32 `json:"max_uses"`
			TTLSeconds *uint32 `json:"ttl_seconds"`
		} `json:"options"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[core.S3CreatedSpaceInvite] {
		var options *v1.S3SpaceInviteOptions
		if input.Options != nil {
			options = &v1.S3SpaceInviteOptions{MaxUses: input.Options.MaxUses, TtlSeconds: input.Options.TTLSeconds}
		}
		return b.s3Core.CreateS3SpaceInvite(ctx, generation, input.SpaceID, options)
	})
}

func (b *BootstrapBridge) ListSpaceInvites(raw json.RawMessage) core.S3Result[[]core.S3SpaceInvite] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3SpaceInput) core.S3Result[[]core.S3SpaceInvite] {
		return b.s3Core.ListSpaceInvites(ctx, generation, input.SpaceID)
	})
}

func (b *BootstrapBridge) RevokeSpaceInvite(raw json.RawMessage) core.S3Result[any] {
	type request struct {
		s3SpaceInput
		InviteID string `json:"invite_id"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[any] {
		return b.s3Core.RevokeSpaceInvite(ctx, generation, input.SpaceID, input.InviteID)
	})
}

func (b *BootstrapBridge) ListSpaceMembers(raw json.RawMessage) core.S3Result[[]core.S3SpaceMember] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3SpaceInput) core.S3Result[[]core.S3SpaceMember] {
		return b.s3Core.ListSpaceMembers(ctx, generation, input.SpaceID)
	})
}

func (b *BootstrapBridge) ListSpaceRooms(raw json.RawMessage) core.S3Result[[]core.S3SpaceRoom] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3SpaceInput) core.S3Result[[]core.S3SpaceRoom] {
		return b.s3Core.ListSpaceRooms(ctx, generation, input.SpaceID)
	})
}

func (b *BootstrapBridge) UnbindSpaceRoom(raw json.RawMessage) core.S3Result[any] {
	type request struct {
		s3SpaceInput
		MatrixRoomID string `json:"matrix_room_id"`
		BindingID    string `json:"binding_id"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[any] {
		return b.s3Core.UnbindSpaceRoom(ctx, generation, input.SpaceID, input.MatrixRoomID, input.BindingID)
	})
}

func (b *BootstrapBridge) LeaveSpace(raw json.RawMessage) core.S3Result[core.S3DepartureResult] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input s3SpaceMemberInput) core.S3Result[core.S3DepartureResult] {
		return b.s3Core.LeaveSpace(ctx, generation, input.SpaceID, input.MembershipID)
	})
}

func (b *BootstrapBridge) RemoveSpaceMember(raw json.RawMessage) core.S3Result[core.S3DepartureResult] {
	type request struct {
		s3SpaceMemberInput
		MXID string `json:"mxid"`
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[core.S3DepartureResult] {
		return b.s3Core.RemoveSpaceMember(ctx, generation, input.SpaceID, input.MXID, input.MembershipID)
	})
}

func (b *BootstrapBridge) ListSpaceDepartures(raw json.RawMessage) core.S3Result[[]core.S3SpaceDeparture] {
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, _ s3Scope) core.S3Result[[]core.S3SpaceDeparture] {
		return b.s3Core.ListSpaceDepartures(ctx, generation)
	})
}

func (b *BootstrapBridge) ConfirmSpaceDeparture(raw json.RawMessage) core.S3Result[core.S3SpaceDeparture] {
	type request struct {
		s3Scope
		core.S3DepartureConfirmation
	}
	return desktopS3Call(b, raw, func(ctx context.Context, generation uint64, input request) core.S3Result[core.S3SpaceDeparture] {
		return b.s3Core.ConfirmSpaceDeparture(ctx, generation, input.S3DepartureConfirmation)
	})
}
