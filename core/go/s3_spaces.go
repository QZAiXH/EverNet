package core

import (
	"context"
	"errors"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type S3CreatedSpaceInvite struct {
	InviteID  string    `json:"invite_id"`
	Code      string    `json:"code"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	MaxUses   uint32    `json:"max_uses"`
}

type S3SpaceInvite struct {
	InviteID  string     `json:"invite_id"`
	CreatedAt *time.Time `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	MaxUses   uint32     `json:"max_uses"`
	UsedCount uint32     `json:"used_count"`
	Status    string     `json:"status"`
}

type S3SpaceMember struct {
	MXID         string `json:"mxid"`
	MembershipID string `json:"membership_id"`
	Role         string `json:"role"`
}

type S3SpaceRoom struct {
	MatrixRoomID   string `json:"matrix_room_id"`
	Name           string `json:"name"`
	CreatorMXID    string `json:"creator_mxid"`
	BindingID      string `json:"binding_id"`
	SendGeneration string `json:"send_generation"`
	Frozen         bool   `json:"frozen"`
}

func validS3Timestamp(timestamp *timestamppb.Timestamp) bool {
	return timestamp != nil && timestamp.IsValid()
}

func (core *S3Core) CreateS3SpaceInvite(ctx context.Context, generation uint64, spaceID string, options *v1.S3SpaceInviteOptions) S3Result[S3CreatedSpaceInvite] {
	return s3RunSpace(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3CreatedSpaceInvite, error) {
		reply, err := session.client.CreateS3SpaceInvite(ctx, spaceID, options)
		if err != nil {
			return S3CreatedSpaceInvite{}, err
		}
		if !validS3Timestamp(reply.CreatedAt) || !validS3Timestamp(reply.ExpiresAt) ||
			!validS3Segment(reply.InviteId) || !validS2Ref(reply.Code) || reply.MaxUses == 0 || reply.MaxUses > 100 {
			return S3CreatedSpaceInvite{}, ErrHelperProtocol
		}
		return S3CreatedSpaceInvite{InviteID: reply.InviteId, Code: reply.Code, MaxUses: reply.MaxUses,
			CreatedAt: reply.CreatedAt.AsTime(), ExpiresAt: reply.ExpiresAt.AsTime()}, nil
	})
}

func (core *S3Core) ListSpaceInvites(ctx context.Context, generation uint64, spaceID string) S3Result[[]S3SpaceInvite] {
	return s3RunSpace(ctx, core, generation, func(ctx context.Context, session *s3Session) ([]S3SpaceInvite, error) {
		reply, err := session.client.ListSpaceInvites(ctx, spaceID)
		if err != nil {
			return nil, err
		}
		items := make([]S3SpaceInvite, 0, len(reply.Invites))
		for _, invite := range reply.Invites {
			status := s3InviteStatus(invite.GetStatus())
			if status == "" || !validS3Segment(invite.GetInviteId()) || !validS3Timestamp(invite.GetExpiresAt()) ||
				invite.GetMaxUses() == 0 || invite.GetMaxUses() > 100 || invite.GetUsedCount() > invite.GetMaxUses() {
				return nil, ErrHelperProtocol
			}
			item := S3SpaceInvite{InviteID: invite.InviteId, ExpiresAt: invite.ExpiresAt.AsTime(), MaxUses: invite.MaxUses,
				UsedCount: invite.UsedCount, Status: status}
			if invite.CreatedAt != nil {
				if !invite.CreatedAt.IsValid() {
					return nil, ErrHelperProtocol
				}
				createdAt := invite.CreatedAt.AsTime()
				item.CreatedAt = &createdAt
			}
			items = append(items, item)
		}
		return items, nil
	})
}

func s3InviteStatus(status v1.S3SpaceInviteStatus) string {
	switch status {
	case v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_ACTIVE:
		return "active"
	case v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_EXPIRED:
		return "expired"
	case v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_EXHAUSTED:
		return "exhausted"
	case v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_REVOKED:
		return "revoked"
	default:
		return ""
	}
}

func (core *S3Core) RevokeSpaceInvite(ctx context.Context, generation uint64, spaceID, inviteID string) S3Result[any] {
	return s3RunSpace(ctx, core, generation, func(ctx context.Context, session *s3Session) (any, error) {
		return nil, session.client.RevokeSpaceInvite(ctx, spaceID, inviteID)
	})
}

func (core *S3Core) ListSpaceMembers(ctx context.Context, generation uint64, spaceID string) S3Result[[]S3SpaceMember] {
	return s3RunSpace(ctx, core, generation, func(ctx context.Context, session *s3Session) ([]S3SpaceMember, error) {
		reply, err := session.client.ListSpaceMembers(ctx, spaceID)
		if err != nil {
			return nil, err
		}
		items := make([]S3SpaceMember, 0, len(reply.Members))
		for _, member := range reply.Members {
			if !validS3MatrixID(member.GetMxid(), '@') || !validS3Segment(member.GetMembershipId()) {
				return nil, ErrHelperProtocol
			}
			item := S3SpaceMember{MXID: member.Mxid, MembershipID: member.MembershipId}
			switch member.Role {
			case v1.S3SpaceMemberRole_S3_SPACE_MEMBER_ROLE_OWNER:
				item.Role = "owner"
			case v1.S3SpaceMemberRole_S3_SPACE_MEMBER_ROLE_MEMBER:
				item.Role = "member"
			default:
				return nil, ErrHelperProtocol
			}
			items = append(items, item)
		}
		return items, nil
	})
}

func (core *S3Core) ListSpaceRooms(ctx context.Context, generation uint64, spaceID string) S3Result[[]S3SpaceRoom] {
	return s3RunSpace(ctx, core, generation, func(ctx context.Context, session *s3Session) ([]S3SpaceRoom, error) {
		reply, err := session.client.ListSpaceRooms(ctx, spaceID)
		if err != nil {
			return nil, err
		}
		rooms := make([]S3SpaceRoom, 0, len(reply.Rooms))
		for _, room := range reply.Rooms {
			if !validSpaceRoom(room) {
				return nil, ErrHelperProtocol
			}
			rooms = append(rooms, S3SpaceRoom{MatrixRoomID: room.MatrixRoomId, Name: room.Name, CreatorMXID: room.CreatorMxid,
				BindingID: room.BindingId, SendGeneration: room.SendGeneration, Frozen: room.Frozen})
		}
		return rooms, nil
	})
}

func validSpaceRoom(room *v1.S3SpaceRoom) bool {
	_, generationOK := parseS2Cursor(room.GetSendGeneration())
	return validS3MatrixID(room.GetMatrixRoomId(), '!') && validS3MatrixID(room.GetCreatorMxid(), '@') &&
		validS3Segment(room.GetBindingId()) && generationOK
}

func (core *S3Core) CreateSpaceRoom(ctx context.Context, generation uint64, spaceID, name string) S3Result[S3Room] {
	return s3RunSpace(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3Room, error) {
		bound, err := session.bindCreatedSpaceRoom(ctx, spaceID, name)
		if err != nil {
			return S3Room{}, err
		}
		wire, err := session.waitForBoundRoom(ctx, bound.MatrixRoomId)
		if err != nil {
			return S3Room{}, err
		}
		currentGeneration, currentOK := parseS2Cursor(wire.SendGeneration)
		boundGeneration, _ := parseS2Cursor(bound.SendGeneration)
		if wire.Kind != "space_room" || wire.SpaceID != spaceID || wire.BindingID != bound.BindingId || wire.Membership != "joined" ||
			!currentOK || currentGeneration < boundGeneration ||
			(bound.Frozen && currentGeneration == boundGeneration && !wire.Frozen && (wire.Send == nil || wire.Send.State != "frozen")) {
			return S3Room{}, ErrHelperProtocol
		}
		room, err := session.projectRoom(ctx, wire)
		if err != nil {
			return S3Room{}, err
		}
		delete(session.binding, spaceID)
		return room, nil
	})
}

func (session *s3Session) waitForBoundRoom(ctx context.Context, roomID string) (s3RoomWire, error) {
	const maxRetries = 12
	for retries := 0; ; retries++ {
		if !acquireS3(ctx, session.serial) {
			return s3RoomWire{}, ctx.Err()
		}
		wire, err := session.findRoom(ctx, roomID)
		<-session.serial
		if err != errS3NotFound || retries == maxRetries {
			return wire, err
		}
		select {
		case <-ctx.Done():
			return s3RoomWire{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (session *s3Session) bindCreatedSpaceRoom(ctx context.Context, spaceID, name string) (*v1.S3SpaceRoom, error) {
	created, pending := session.binding[spaceID]
	if !validS3Segment(spaceID) || len(name) > 512 || (pending && name != created.Name) {
		return nil, errInvalidS3Input
	}
	if !pending {
		if len(session.binding) >= 32 {
			return nil, &HTTPError{Kind: HTTPStatus, StatusCode: 503}
		}
		prepared, err := session.client.prepareSpaceRoom(ctx, spaceID)
		if err != nil {
			return nil, err
		}
		credential := prepared.GetRoomCreationCredential()
		if !validS3Timestamp(prepared.GetExpiresAt()) || !prepared.GetExpiresAt().AsTime().After(time.Now()) ||
			credential == "" || len(credential) > 8192 {
			return nil, ErrHelperProtocol
		}
		params := map[string]any{"space_id": spaceID, "name": name, "owner_credential": credential}
		if !acquireS3(ctx, session.serial) {
			return nil, ctx.Err()
		}
		err = session.rpc(ctx, "room.create", params, &created)
		<-session.serial
		if err != nil {
			return nil, err
		}
		if !validS3MatrixID(created.RoomID, '!') || created.Receipt == "" || len(created.Receipt) > 8192 {
			return nil, ErrHelperProtocol
		}
		created.Credential, created.Name = credential, name
		session.binding[spaceID] = created
	}
	bound, err := session.client.bindSpaceRoom(ctx, spaceID, &v1.SpaceRoomBinding{
		MatrixRoomId: created.RoomID, RoomCreationCredential: created.Credential, CreationReceipt: created.Receipt,
	})
	if err != nil {
		if !s3IsUnavailable(err) {
			delete(session.binding, spaceID)
		}
		return nil, err
	}
	room := bound.GetRoom()
	if !validSpaceRoom(room) || room.MatrixRoomId != created.RoomID || room.CreatorMxid != session.mxid ||
		(created.BindingID != "" && created.BindingID != room.BindingId) {
		return nil, ErrHelperProtocol
	}
	created.BindingID = room.BindingId
	session.binding[spaceID] = created
	return room, nil
}

func (core *S3Core) UnbindSpaceRoom(ctx context.Context, generation uint64, spaceID, roomID, bindingID string) S3Result[any] {
	return s3RunSpace(ctx, core, generation, func(ctx context.Context, session *s3Session) (any, error) {
		err := session.client.UnbindSpaceRoom(ctx, spaceID, roomID, bindingID)
		if err == nil && session.binding[spaceID].BindingID == bindingID {
			delete(session.binding, spaceID)
		}
		return nil, err
	})
}

func s3IsUnavailable(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && (httpErr.Kind != HTTPStatus || httpErr.StatusCode >= 500 ||
		httpErr.Reason == v1.Reason_REASON_UNAVAILABLE.String())
}
