package core

import (
	"context"
	"errors"
	"strings"
)

type S3Room struct {
	RoomID        string             `json:"room_id"`
	Name          string             `json:"name"`
	Membership    string             `json:"membership"`
	InviteEventID string             `json:"invite_event_id,omitempty"`
	JoinEventID   string             `json:"join_event_id,omitempty"`
	Unread        S3PrivateUnread    `json:"unread"`
	Kind          string             `json:"kind"`
	PeerMXID      string             `json:"peer_mxid,omitempty"`
	Trust         *S3DirectTrust     `json:"trust,omitempty"`
	Send          *S3RoomSendState   `json:"send,omitempty"`
	Permissions   *S3RoomPermissions `json:"permissions,omitempty"`
	SpaceID       string             `json:"space_id,omitempty"`
	BindingID     string             `json:"binding_id,omitempty"`
}

type S3DirectTrust struct {
	State         string `json:"state"`
	LocalVerified *bool  `json:"local_verified,omitempty"`
	PeerConfirmed *bool  `json:"peer_confirmed,omitempty"`
	InviteEventID string `json:"invite_event_id,omitempty"`
	JoinEventID   string `json:"join_event_id,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

type S3RoomSendState struct {
	State          string            `json:"state"`
	SendGeneration string            `json:"send_generation"`
	PendingMembers []S3PendingMember `json:"pending_members,omitempty"`
	DepartureIDs   *[]string         `json:"departure_ids,omitzero"`
}

type S3PendingMember struct {
	MXID   string `json:"mxid"`
	Reason string `json:"reason"`
}

type S3RoomPermissions struct {
	CanInvite bool `json:"can_invite"`
	CanKick   bool `json:"can_kick"`
	CanLeave  bool `json:"can_leave"`
}

type S3RoomMember struct {
	MXID            string `json:"mxid"`
	Membership      string `json:"membership"`
	JoinEventID     string `json:"join_event_id,omitempty"`
	InviteEventID   string `json:"invite_event_id,omitempty"`
	CanRemove       *bool  `json:"can_remove,omitempty"`
	CanRevokeInvite *bool  `json:"can_revoke_invite,omitempty"`
}

type S3RoomInvite struct {
	RoomID        string `json:"room_id"`
	InviterMXID   string `json:"inviter_mxid"`
	InviteeMXID   string `json:"invitee_mxid"`
	InviteEventID string `json:"invite_event_id"`
}

type s3RoomWire struct {
	S3Room
	Frozen         bool   `json:"frozen"`
	SendGeneration string `json:"send_generation"`
}

type s3RoomMembersWire struct {
	S3Page[S3RoomMember]
	SendGeneration string `json:"send_generation"`
}

type s3RoomCreation struct {
	RoomID     string `json:"room_id"`
	Receipt    string `json:"creation_receipt"`
	Credential string `json:"-"`
	BindingID  string `json:"-"`
	Name       string `json:"-"`
}

const s3DirectConfirmationPageSize = 8
const s3ObservationStart = "observe:"

var errS3MemberUnavailable = errors.New("room list member lookup unavailable")

func s3RoomPosition(cursor string) string {
	return strings.TrimPrefix(strings.TrimPrefix(cursor, s3ObservationStart), "denied:")
}

func (session *s3Session) refreshDirectConfirmations(ctx context.Context, cursor string) (string, bool, error) {
	limit := s3DirectConfirmationPageSize
	if cursor == "" {
		cursor = s3ObservationStart
	}
	if !acquireS3(ctx, session.serial) {
		return cursor, false, ctx.Err()
	}
	page, err := s3Page[s3RoomWire](ctx, session, "rooms.list", "", S3PageRequest{Cursor: cursor, Limit: &limit}, 64)
	<-session.serial
	if err != nil {
		return cursor, false, err
	}
	position := s3RoomPosition(cursor)
	if page.NextCursor != nil && s3RoomPosition(*page.NextCursor) <= position {
		return cursor, false, ErrHelperProtocol
	}
	attempted := false
	for _, room := range page.Items {
		if !validS3MatrixID(room.RoomID, '!') || room.RoomID <= position {
			return cursor, attempted, ErrHelperProtocol
		}
		if room.Kind == "dm" && room.Membership == "joined" && validS3MatrixID(room.JoinEventID, '$') &&
			room.Send != nil && (room.Send.State == "pending_verification" || room.Send.State == "syncing_members") {
			if !acquireS3(ctx, session.serial) {
				return cursor, attempted, ctx.Err()
			}
			_, err := session.confirmRoomMembers(ctx, room.RoomID)
			<-session.serial
			attempted = true
			if s3SessionInvalid(err) {
				return cursor, attempted, err
			}
		}
		position = room.RoomID
	}
	if page.NextCursor != nil {
		if s3RoomPosition(*page.NextCursor) < position {
			return cursor, attempted, ErrHelperProtocol
		}
		return *page.NextCursor, attempted, nil
	}
	return "", attempted, nil
}

func (core *S3Core) ListRooms(ctx context.Context, generation uint64, query S3PageRequest) S3Result[S3Page[S3Room]] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3Page[S3Room], error) {
		wire, err := s3Page[s3RoomWire](ctx, session, "rooms.list", "", query, 64)
		if err != nil {
			return S3Page[S3Room]{}, err
		}
		page := S3Page[S3Room]{Items: make([]S3Room, 0, len(wire.Items)), NextCursor: wire.NextCursor}
		interrupted, restricted := false, false
		for _, item := range wire.Items {
			room, err := session.projectRoom(ctx, item)
			switch {
			case errors.Is(err, errS3MemberUnavailable):
				interrupted = true
			case err != nil:
				return S3Page[S3Room]{}, err
			case room.Membership != "joined", room.Trust != nil && room.Trust.State != "verified",
				room.Send != nil && room.Send.State != "ready":
				restricted = true
			}
			page.Items = append(page.Items, room)
		}
		if interrupted && !restricted {
			return S3Page[S3Room]{}, errS3MemberUnavailable
		}
		return page, nil
	})
}

func (session *s3Session) projectRoom(ctx context.Context, wire s3RoomWire) (S3Room, error) {
	room := wire.S3Room
	if !validS3MatrixID(room.RoomID, '!') || !validS3Segment(wire.SendGeneration) {
		return S3Room{}, ErrHelperProtocol
	}
	switch room.Membership {
	case "joined":
		if !validS3MatrixID(room.JoinEventID, '$') {
			return S3Room{}, ErrHelperProtocol
		}
	case "invited":
		if !validS3MatrixID(room.InviteEventID, '$') {
			return S3Room{}, ErrHelperProtocol
		}
	case "left":
	default:
		return S3Room{}, ErrHelperProtocol
	}
	if room.Kind == "dm" {
		if !validS3MatrixID(room.PeerMXID, '@') || room.PeerMXID == session.mxid {
			return S3Room{}, ErrHelperProtocol
		}
		trust, err := session.directTrust(ctx, wire)
		room.Trust, room.Send, room.Permissions = &trust, nil, nil
		return room, err
	} else if (room.Kind != "space_room" && room.Kind != "temporary_group") ||
		(room.Kind == "space_room" && (!validS3Segment(room.SpaceID) || !validS3Segment(room.BindingID))) ||
		room.Send == nil || room.Permissions == nil || room.Send.SendGeneration != wire.SendGeneration {
		return S3Room{}, ErrHelperProtocol
	} else if wire.Frozen || room.Send.State == "frozen" {
		if room.Send.State != "frozen" || room.Send.DepartureIDs == nil {
			departures := []string{}
			room.Send = &S3RoomSendState{State: "frozen", SendGeneration: wire.SendGeneration, DepartureIDs: &departures}
		}
		room.Permissions = &S3RoomPermissions{CanLeave: room.Permissions.CanLeave}
	}
	return room, nil
}

func (session *s3Session) directTrust(ctx context.Context, wire s3RoomWire) (S3DirectTrust, error) {
	unconfirmed := false
	pending := S3DirectTrust{State: "pending_verification", LocalVerified: &unconfirmed,
		PeerConfirmed: &unconfirmed, InviteEventID: wire.InviteEventID}
	if wire.Membership == "left" {
		return S3DirectTrust{State: "invalidated", Reason: "membership_changed"}, nil
	}
	if wire.Membership != "joined" || wire.Frozen || wire.Send == nil ||
		wire.Send.State == "frozen" || wire.Send.SendGeneration != wire.SendGeneration {
		return pending, nil
	}
	for _, member := range wire.Send.PendingMembers {
		if member.MXID == wire.PeerMXID {
			switch member.Reason {
			case "key_changed":
				return S3DirectTrust{State: "invalidated", Reason: "key_changed"}, nil
			case "no_trusted_device":
				return S3DirectTrust{State: "invalidated", Reason: "untrusted_devices"}, nil
			}
		}
	}
	verified := (wire.Send.State == "ready" || wire.Send.State == "rotating_keys") && len(wire.Send.PendingMembers) == 0
	if trust := wire.Trust; trust != nil {
		if !validS3MatrixID(trust.InviteEventID, '$') || trust.InviteEventID == wire.JoinEventID {
			return pending, nil
		}
		if trust.State == "pending_join" && wire.InviteEventID == "" && !verified {
			return S3DirectTrust{State: "pending_join", InviteEventID: trust.InviteEventID}, nil
		}
		if !validS3MatrixID(trust.JoinEventID, '$') || trust.JoinEventID == trust.InviteEventID ||
			(wire.InviteEventID == "" && trust.JoinEventID == wire.JoinEventID) ||
			(wire.InviteEventID != "" && (wire.InviteEventID != trust.InviteEventID || wire.JoinEventID != trust.JoinEventID)) {
			return pending, nil
		}
		if trust.State == "pending_join_confirmation" || (trust.State == "verified" && verified) {
			return S3DirectTrust{State: trust.State, InviteEventID: trust.InviteEventID, JoinEventID: trust.JoinEventID}, nil
		}
		return pending, nil
	}
	var members s3RoomMembersWire
	if err := session.rpc(ctx, "room.members", map[string]any{"room_id": wire.RoomID}, &members); err != nil {
		if s3SessionInvalid(err) || errors.Is(err, errS3StaleReply) {
			return pending, err
		}
		var failure *HelperRPCError
		if verified && (errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &failure) && failure.Code == -32001)) {
			return pending, errS3MemberUnavailable
		}
		if ctx.Err() != nil {
			return pending, err
		}
		return pending, nil
	}
	if wire.SendGeneration != members.SendGeneration || members.NextCursor != nil || len(members.Items) > 2 {
		return pending, nil
	}
	var own, peer *S3RoomMember
	for index := range members.Items {
		member := &members.Items[index]
		switch member.MXID {
		case session.mxid:
			own = member
		case wire.PeerMXID:
			peer = member
		}
	}
	if own == nil || own.Membership != "joined" || own.JoinEventID != wire.JoinEventID || own.InviteEventID != wire.InviteEventID || peer == nil {
		return pending, nil
	}
	if peer.Membership == "invited" && validS3MatrixID(peer.InviteEventID, '$') {
		return S3DirectTrust{State: "pending_join", InviteEventID: peer.InviteEventID}, nil
	}
	anchor, join := own.InviteEventID, own.JoinEventID
	if anchor == "" {
		anchor, join = peer.InviteEventID, peer.JoinEventID
	}
	if peer.Membership != "joined" || !validS3MatrixID(peer.JoinEventID, '$') ||
		!validS3MatrixID(anchor, '$') || !validS3MatrixID(join, '$') {
		return pending, nil
	}
	if verified {
		return S3DirectTrust{State: "verified", InviteEventID: anchor, JoinEventID: join}, nil
	}
	return S3DirectTrust{State: "pending_join_confirmation", InviteEventID: anchor, JoinEventID: join}, nil
}

func (core *S3Core) ConfirmRoomMembers(ctx context.Context, generation uint64, roomID string) S3Result[[]string] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) ([]string, error) {
		if !validS3MatrixID(roomID, '!') {
			return nil, errInvalidS3Input
		}
		return session.confirmRoomMembers(ctx, roomID)
	})
}

func (session *s3Session) confirmRoomMembers(ctx context.Context, roomID string) ([]string, error) {
	var reply struct {
		RoomID       string   `json:"room_id"`
		PendingUsers []string `json:"pending_users"`
	}
	if err := session.rpc(ctx, "room.confirm_members", map[string]any{"room_id": roomID}, &reply); err != nil {
		return nil, err
	}
	if reply.RoomID != roomID || reply.PendingUsers == nil {
		return nil, ErrHelperProtocol
	}
	return reply.PendingUsers, nil
}

func (core *S3Core) ListRoomMembers(ctx context.Context, generation uint64, roomID string, query S3PageRequest) S3Result[S3Page[S3RoomMember]] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3Page[S3RoomMember], error) {
		if !validS3MatrixID(roomID, '!') {
			return S3Page[S3RoomMember]{}, errInvalidS3Input
		}
		page, err := s3Page[S3RoomMember](ctx, session, "room.members", roomID, query, 64)
		for index := range page.Items {
			if page.Items[index].Membership == "joined" {
				page.Items[index].InviteEventID = ""
			}
		}
		return page, err
	})
}

func (invite S3RoomInvite) valid() bool {
	return validS3MatrixID(invite.RoomID, '!') && validS3MatrixID(invite.InviterMXID, '@') &&
		validS3MatrixID(invite.InviteeMXID, '@') && validS3MatrixID(invite.InviteEventID, '$')
}

func (core *S3Core) ListRoomInvites(ctx context.Context, generation uint64, query S3PageRequest) S3Result[S3Page[S3RoomInvite]] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3Page[S3RoomInvite], error) {
		page, err := s3Page[S3RoomInvite](ctx, session, "room.invites", "", query, 64)
		if err != nil {
			return page, err
		}
		for _, invite := range page.Items {
			if !invite.valid() || invite.InviteeMXID != session.mxid {
				return S3Page[S3RoomInvite]{}, ErrHelperProtocol
			}
		}
		return page, nil
	})
}

func (core *S3Core) StartDirectChat(ctx context.Context, generation uint64, mxid string) S3Result[S3RoomInvite] {
	return core.roomInvite(ctx, generation, "room.create", "", mxid, map[string]any{"direct_user": mxid})
}

func (core *S3Core) InviteToRoom(ctx context.Context, generation uint64, roomID, mxid string) S3Result[S3RoomInvite] {
	return core.roomInvite(ctx, generation, "room.invite", roomID, mxid, map[string]any{"room_id": roomID, "mxid": mxid})
}

func (core *S3Core) roomInvite(ctx context.Context, generation uint64, method, roomID, mxid string, params map[string]any) S3Result[S3RoomInvite] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3RoomInvite, error) {
		var invite S3RoomInvite
		if !validS3MatrixID(mxid, '@') || mxid == session.mxid || (method == "room.invite" && !validS3MatrixID(roomID, '!')) {
			return invite, errInvalidS3Input
		}
		if err := session.rpc(ctx, method, params, &invite); err != nil {
			return invite, err
		}
		if !invite.valid() || invite.InviterMXID != session.mxid || invite.InviteeMXID != mxid ||
			(roomID != "" && invite.RoomID != roomID) {
			return invite, errS3NotFound
		}
		return invite, nil
	})
}

func (core *S3Core) CreateTemporaryRoom(ctx context.Context, generation uint64, name string) S3Result[S3Room] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3Room, error) {
		var created s3RoomCreation
		if err := session.rpc(ctx, "room.create", map[string]any{"name": name}, &created); err != nil {
			return S3Room{}, err
		}
		if !validS3MatrixID(created.RoomID, '!') {
			return S3Room{}, ErrHelperProtocol
		}
		room := S3Room{RoomID: created.RoomID, Name: name, Kind: "temporary_group", Membership: "joined",
			Permissions: &S3RoomPermissions{CanInvite: true, CanKick: true, CanLeave: true}}
		return session.joinedRoom(ctx, room, "")
	})
}

func (session *s3Session) joinedRoom(ctx context.Context, room S3Room, expectedJoin string) (S3Room, error) {
	const limit = 64
	params := map[string]any{"room_id": room.RoomID, "limit": limit}
	var cursor string
	for range 64 {
		var members s3RoomMembersWire
		if err := session.rpc(ctx, "room.members", params, &members); err != nil {
			return S3Room{}, err
		}
		if members.Items == nil || len(members.Items) > limit || !validS3Segment(members.SendGeneration) {
			return S3Room{}, ErrHelperProtocol
		}
		for _, member := range members.Items {
			if member.MXID != session.mxid {
				continue
			}
			if member.Membership != "joined" || !validS3MatrixID(member.JoinEventID, '$') ||
				(expectedJoin != "" && member.JoinEventID != expectedJoin) {
				return S3Room{}, ErrHelperProtocol
			}
			room.Membership, room.JoinEventID = "joined", member.JoinEventID
			if room.Kind == "dm" {
				if !validS3MatrixID(room.InviteEventID, '$') || room.InviteEventID != member.InviteEventID {
					return S3Room{}, ErrHelperProtocol
				}
				room.Trust = &S3DirectTrust{State: "pending_join_confirmation",
					InviteEventID: room.InviteEventID, JoinEventID: member.JoinEventID}
			} else {
				room.Send = &S3RoomSendState{State: "syncing_members", SendGeneration: members.SendGeneration}
			}
			return room, nil
		}
		if members.NextCursor == nil {
			break
		}
		if *members.NextCursor <= cursor {
			return S3Room{}, ErrHelperProtocol
		}
		cursor = *members.NextCursor
		params["cursor"] = cursor
	}
	return S3Room{}, errS3NotFound
}

func (core *S3Core) AcceptRoomInvite(ctx context.Context, generation uint64, roomID, inviteID string) S3Result[S3Room] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3Room, error) {
		if !validS3MatrixID(roomID, '!') || !validS3MatrixID(inviteID, '$') {
			return S3Room{}, errInvalidS3Input
		}
		wire, err := session.findRoom(ctx, roomID)
		if err != nil {
			return S3Room{}, err
		}
		if wire.Membership != "invited" || wire.InviteEventID != inviteID {
			return S3Room{}, errS3NotFound
		}
		room, err := session.projectRoom(ctx, wire)
		if err != nil {
			return S3Room{}, err
		}
		var accepted struct {
			RoomID      string `json:"room_id"`
			JoinEventID string `json:"join_event_id"`
		}
		if err := session.rpc(ctx, "room.accept", map[string]any{"room_id": roomID, "invite_event_id": inviteID}, &accepted); err != nil {
			return S3Room{}, err
		}
		if accepted.RoomID != roomID || !validS3MatrixID(accepted.JoinEventID, '$') {
			return S3Room{}, ErrHelperProtocol
		}
		room, err = session.joinedRoom(ctx, room, accepted.JoinEventID)
		if err != nil {
			return S3Room{}, err
		}
		if room.Kind != "dm" {
			room.Permissions.CanLeave = true
		}
		session.requestRefresh()
		return room, nil
	})
}

func (session *s3Session) findRoom(ctx context.Context, roomID string) (s3RoomWire, error) {
	query := S3PageRequest{Cursor: s3ObservationStart}
	for range 64 {
		page, err := s3Page[s3RoomWire](ctx, session, "rooms.list", "", query, 64)
		if err != nil {
			return s3RoomWire{}, err
		}
		for _, room := range page.Items {
			if room.RoomID == roomID {
				return room, nil
			}
		}
		if page.NextCursor == nil || s3RoomPosition(*page.NextCursor) > roomID {
			break
		}
		if s3RoomPosition(*page.NextCursor) <= s3RoomPosition(query.Cursor) {
			return s3RoomWire{}, ErrHelperProtocol
		}
		query.Cursor = *page.NextCursor
	}
	return s3RoomWire{}, errS3NotFound
}

func (core *S3Core) DeclineRoomInvite(ctx context.Context, generation uint64, roomID, inviteID string) S3Result[any] {
	return core.changeMembership(ctx, generation, "room.decline", roomID, "", "invite_event_id", inviteID)
}

func (core *S3Core) RevokeRoomInvite(ctx context.Context, generation uint64, roomID, mxid, inviteID string) S3Result[any] {
	return core.changeMembership(ctx, generation, "room.revoke_invite", roomID, mxid, "invite_event_id", inviteID)
}

func (core *S3Core) LeaveRoom(ctx context.Context, generation uint64, roomID, joinID string) S3Result[any] {
	return core.changeMembership(ctx, generation, "room.leave", roomID, "", "join_event_id", joinID)
}

func (core *S3Core) RemoveRoomMember(ctx context.Context, generation uint64, roomID, mxid, joinID string) S3Result[any] {
	return core.changeMembership(ctx, generation, "room.kick", roomID, mxid, "join_event_id", joinID)
}

func (core *S3Core) changeMembership(ctx context.Context, generation uint64, method, roomID, mxid, field, eventID string) S3Result[any] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (any, error) {
		if !validS3MatrixID(roomID, '!') || !validS3MatrixID(eventID, '$') {
			return nil, errInvalidS3Input
		}
		params := map[string]any{"room_id": roomID, field: eventID}
		if method == "room.kick" || method == "room.revoke_invite" {
			if !validS3MatrixID(mxid, '@') || mxid == session.mxid {
				return nil, errInvalidS3Input
			}
			params["mxid"] = mxid
		}
		err := session.rpc(ctx, method, params, nil)
		if err == nil {
			session.requestRefresh()
		}
		return nil, err
	})
}
