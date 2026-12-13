package core

import (
	"context"
	"errors"
	"net/http"
	"slices"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const (
	s3DepartureResponseRooms = 64
	s3DepartureListRooms     = 1024
	s3DepartureBatch         = 16
	s3DepartureReceiptLimit  = 256
)

type S3DepartureRoom struct {
	MatrixRoomID string `json:"matrix_room_id"`
	BindingID    string `json:"binding_id"`
	Status       string `json:"status"`
}

type S3SpaceDeparture struct {
	SpaceID      string            `json:"space_id"`
	DepartureID  string            `json:"departure_id"`
	MXID         string            `json:"mxid"`
	MembershipID string            `json:"membership_id"`
	Rooms        []S3DepartureRoom `json:"rooms"`
}

type S3DepartureResult struct {
	State        string            `json:"state"`
	SpaceID      string            `json:"space_id,omitempty"`
	MembershipID string            `json:"membership_id,omitempty"`
	Departure    *S3SpaceDeparture `json:"departure,omitempty"`
}

type S3DepartureConfirmation struct {
	SpaceID      string `json:"space_id"`
	DepartureID  string `json:"departure_id"`
	MatrixRoomID string `json:"matrix_room_id"`
	MembershipID string `json:"membership_id"`
	BindingID    string `json:"binding_id"`
}

type s3DepartureReceipt struct {
	DepartureID  string `json:"departure_id"`
	RoomID       string `json:"room_id"`
	TargetMXID   string `json:"target_mxid"`
	BindingID    string `json:"binding_id"`
	MembershipID string `json:"membership_id"`
	State        string `json:"state"`
	Receipt      string `json:"receipt"`
	confirmed    bool
}

type s3DepartureRequest struct {
	spaceID      string
	target       string
	membershipID string
}

func projectDeparture(departure *v1.SpaceDeparture, roomLimit int) (S3SpaceDeparture, error) {
	if len(departure.GetRooms()) > roomLimit || !validS3Segment(departure.GetSpaceId()) || !validS3Segment(departure.GetDepartureId()) ||
		!validS3MatrixID(departure.GetMxid(), '@') || !validS3Segment(departure.GetMembershipId()) {
		return S3SpaceDeparture{}, ErrHelperProtocol
	}
	value := S3SpaceDeparture{SpaceID: departure.SpaceId, DepartureID: departure.DepartureId,
		MXID: departure.Mxid, MembershipID: departure.MembershipId, Rooms: make([]S3DepartureRoom, 0, len(departure.Rooms))}
	seen := make(map[string]bool)
	for _, room := range departure.Rooms {
		if !validS3MatrixID(room.GetMatrixRoomId(), '!') || !validS3Segment(room.GetBindingId()) || seen[room.MatrixRoomId] {
			return S3SpaceDeparture{}, ErrHelperProtocol
		}
		seen[room.MatrixRoomId] = true
		item := S3DepartureRoom{MatrixRoomID: room.MatrixRoomId, BindingID: room.BindingId}
		switch room.GetStatus() {
		case v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_PENDING:
			item.Status = "pending"
		case v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_CONFIRMED:
			item.Status = "confirmed"
		default:
			return S3SpaceDeparture{}, ErrHelperProtocol
		}
		value.Rooms = append(value.Rooms, item)
	}
	return value, nil
}

func (core *S3Core) LeaveSpace(ctx context.Context, generation uint64, spaceID, membershipID string) S3Result[S3DepartureResult] {
	return core.departSpace(ctx, generation, spaceID, "", membershipID, true)
}

func (core *S3Core) RemoveSpaceMember(ctx context.Context, generation uint64, spaceID, mxid, membershipID string) S3Result[S3DepartureResult] {
	return core.departSpace(ctx, generation, spaceID, mxid, membershipID, false)
}

func (core *S3Core) departSpace(ctx context.Context, generation uint64, spaceID, target, membershipID string, self bool) S3Result[S3DepartureResult] {
	return s3RunSpace(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3DepartureResult, error) {
		if self {
			target = session.mxid
		} else if target == session.mxid {
			return S3DepartureResult{}, &HTTPError{Kind: HTTPStatus, Reason: v1.Reason_REASON_FORBIDDEN.String()}
		}
		if !validS3Segment(spaceID) || !validS3Segment(membershipID) || !validS3MatrixID(target, '@') {
			return S3DepartureResult{}, errInvalidS3Input
		}
		request := s3DepartureRequest{spaceID: spaceID, target: target, membershipID: membershipID}
		index := slices.Index(session.pendingDepartures, request)
		if index < 0 && len(session.pendingDepartures) >= 128 {
			return S3DepartureResult{}, &HTTPError{Kind: HTTPStatus, StatusCode: http.StatusServiceUnavailable}
		}
		value, err := session.commitDeparture(ctx, request)
		if index >= 0 {
			session.pendingDepartures = slices.Delete(session.pendingDepartures, index, index+1)
		}
		if value.State == "pending_commit" {
			session.pendingDepartures = append(session.pendingDepartures, request)
		}
		if value.Departure != nil {
			session.rememberDepartureTargets([]S3SpaceDeparture{*value.Departure})
		}
		if err == nil {
			session.requestDepartureRefresh()
		}
		return value, err
	})
}

func (session *s3Session) commitDeparture(ctx context.Context, request s3DepartureRequest) (S3DepartureResult, error) {
	var departure *v1.SpaceDeparture
	var err error
	if request.target == session.mxid {
		departure, err = session.client.LeaveSpace(ctx, request.spaceID, request.membershipID)
	} else {
		departure, err = session.client.RemoveSpaceMember(ctx, request.spaceID, request.target, request.membershipID)
	}
	if err != nil && !s3DepartureUncertain(err) {
		return S3DepartureResult{}, err
	}
	value, projectionErr := projectDeparture(departure, s3DepartureResponseRooms)
	if err != nil || projectionErr != nil || request != departureRequest(value) {
		return S3DepartureResult{State: "pending_commit", SpaceID: request.spaceID, MembershipID: request.membershipID}, nil
	}
	return S3DepartureResult{State: "revoked", Departure: &value}, nil
}

func s3DepartureUncertain(err error) bool {
	return s3IsUnavailable(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func departureRequest(departure S3SpaceDeparture) s3DepartureRequest {
	return s3DepartureRequest{spaceID: departure.SpaceID, target: departure.MXID, membershipID: departure.MembershipID}
}

func (departure S3SpaceDeparture) confirmation(room S3DepartureRoom) S3DepartureConfirmation {
	return S3DepartureConfirmation{SpaceID: departure.SpaceID, DepartureID: departure.DepartureID, MatrixRoomID: room.MatrixRoomID,
		BindingID: room.BindingID, MembershipID: departure.MembershipID}
}

func (session *s3Session) rememberDepartureTargets(departures []S3SpaceDeparture) {
	targets := make(map[S3DepartureConfirmation]string)
	for _, departure := range departures {
		for _, room := range departure.Rooms {
			key := departure.confirmation(room)
			if room.Status == "pending" {
				targets[key] = departure.MXID
			} else {
				delete(session.departureTargets, key)
			}
		}
	}
	for key, target := range session.departureTargets {
		if len(targets) >= s3DepartureListRooms {
			break
		}
		if _, present := targets[key]; !present {
			targets[key] = target
		}
	}
	session.departureTargets = targets
}

func (session *s3Session) listDepartures(ctx context.Context) ([]S3SpaceDeparture, error) {
	reply, err := session.client.ListSpaceDepartures(ctx)
	if err != nil {
		return nil, err
	}
	if len(reply.Departures) > s3DepartureListRooms {
		return nil, ErrHelperProtocol
	}
	departures := make([]S3SpaceDeparture, 0, len(reply.Departures))
	seen := make(map[string]bool)
	remaining := s3DepartureListRooms
	for _, wire := range reply.Departures {
		value, err := projectDeparture(wire, remaining)
		if err != nil || seen[value.DepartureID] {
			return nil, ErrHelperProtocol
		}
		remaining -= len(value.Rooms)
		seen[value.DepartureID] = true
		departures = append(departures, value)
	}
	return departures, nil
}

func (core *S3Core) ListSpaceDepartures(ctx context.Context, generation uint64) S3Result[[]S3SpaceDeparture] {
	return s3RunSpace(ctx, core, generation, func(ctx context.Context, session *s3Session) ([]S3SpaceDeparture, error) {
		departures, err := session.listDepartures(ctx)
		if err == nil {
			session.rememberDepartureTargets(departures)
		}
		return departures, err
	})
}

func (core *S3Core) ConfirmSpaceDeparture(ctx context.Context, generation uint64, input S3DepartureConfirmation) S3Result[S3SpaceDeparture] {
	return s3RunSpace(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3SpaceDeparture, error) {
		if !validS3Segment(input.SpaceID) || !validS3Segment(input.DepartureID) || !validS3Segment(input.MembershipID) ||
			!validS3Segment(input.BindingID) || !validS3MatrixID(input.MatrixRoomID, '!') {
			return S3SpaceDeparture{}, errInvalidS3Input
		}
		if proof, ok := session.receipts[input]; ok {
			return session.submitDepartureReceipt(ctx, input, proof)
		}
		if target, ok := session.departureTargets[input]; ok {
			return session.confirmDepartureRoom(ctx, input, target)
		}
		departures, err := session.listDepartures(ctx)
		if err != nil {
			return S3SpaceDeparture{}, err
		}
		for _, departure := range departures {
			if departure.SpaceID != input.SpaceID || departure.DepartureID != input.DepartureID || departure.MembershipID != input.MembershipID {
				continue
			}
			for _, room := range departure.Rooms {
				if room.MatrixRoomID == input.MatrixRoomID && room.BindingID == input.BindingID {
					if room.Status == "confirmed" {
						return departure, nil
					}
					return session.confirmDepartureRoom(ctx, input, departure.MXID)
				}
			}
		}
		return S3SpaceDeparture{}, errS3NotFound
	})
}

func (core *S3Core) refreshDepartures(ctx context.Context, session *s3Session) {
	ctx = context.WithValue(ctx, s3SessionKey{}, session)
	if !acquireS3(ctx, session.spaceSerial) {
		return
	}
	defer func() { <-session.spaceSerial }()
	defer core.signalSession(session)
	departures, err := session.listDepartures(ctx)
	if s3SessionInvalid(err) {
		core.EndSession(session.generation)
		return
	}
	departures, err = session.retryPendingDeparture(ctx, departures)
	if s3SessionInvalid(err) {
		core.EndSession(session.generation)
		return
	}
	var pending []S3DepartureConfirmation
	targets := make(map[S3DepartureConfirmation]string)
	for _, departure := range departures {
		for _, room := range departure.Rooms {
			if room.Status == "pending" {
				key := departure.confirmation(room)
				pending = append(pending, key)
				targets[key] = departure.MXID
			}
		}
	}
	for key, proof := range session.receipts {
		if !proof.confirmed && targets[key] == "" {
			pending = append(pending, key)
			targets[key] = proof.TargetMXID
		}
	}
	for range min(len(pending), s3DepartureBatch) {
		if ctx.Err() != nil {
			break
		}
		index := session.departureCursor % len(pending)
		session.departureCursor = index + 1
		task := pending[index]
		_, err := session.confirmDepartureRoom(ctx, task, targets[task])
		if s3SessionInvalid(err) {
			core.EndSession(session.generation)
			return
		}
	}
}

func (session *s3Session) retryPendingDeparture(ctx context.Context, departures []S3SpaceDeparture) ([]S3SpaceDeparture, error) {
	if len(session.pendingDepartures) == 0 || ctx.Err() != nil {
		return departures, ctx.Err()
	}
	committed := make(map[s3DepartureRequest]bool, len(departures))
	for _, departure := range departures {
		committed[departureRequest(departure)] = true
	}
	session.pendingDepartures = slices.DeleteFunc(session.pendingDepartures, func(request s3DepartureRequest) bool {
		return committed[request]
	})
	if len(session.pendingDepartures) == 0 {
		return departures, nil
	}
	request := session.pendingDepartures[0]
	result, err := session.commitDeparture(ctx, request)
	session.pendingDepartures = slices.Delete(session.pendingDepartures, 0, 1)
	if result.State == "pending_commit" {
		session.pendingDepartures = append(session.pendingDepartures, request)
	}
	if result.Departure != nil {
		departures = append(departures, *result.Departure)
	}
	return departures, err
}

func (session *s3Session) confirmDepartureRoom(ctx context.Context, key S3DepartureConfirmation, target string) (S3SpaceDeparture, error) {
	if proof, ok := session.receipts[key]; ok {
		if proof.TargetMXID != target {
			return S3SpaceDeparture{}, ErrHelperProtocol
		}
		return session.submitDepartureReceipt(ctx, key, proof)
	}
	if len(session.receipts) >= s3DepartureReceiptLimit {
		for previous, cached := range session.receipts {
			if cached.confirmed {
				delete(session.receipts, previous)
				break
			}
		}
		if len(session.receipts) >= s3DepartureReceiptLimit {
			return S3SpaceDeparture{}, &HTTPError{Kind: HTTPStatus, StatusCode: http.StatusServiceUnavailable}
		}
	}
	proof, err := session.departureProof(ctx, key, target)
	if err != nil {
		return S3SpaceDeparture{}, err
	}
	session.receipts[key] = proof
	return session.submitDepartureReceipt(ctx, key, proof)
}

func (session *s3Session) departureProof(ctx context.Context, key S3DepartureConfirmation, target string) (s3DepartureReceipt, error) {
	if !acquireS3(ctx, session.serial) {
		return s3DepartureReceipt{}, ctx.Err()
	}
	defer func() { <-session.serial }()
	params := map[string]any{
		"room_id": key.MatrixRoomID, "departure_id": key.DepartureID,
		"binding_id": key.BindingID, "membership_id": key.MembershipID,
	}
	method := "room.leave"
	if target != session.mxid {
		method = "room.kick"
		params["mxid"] = target
	}
	var reply struct {
		Proof s3DepartureReceipt `json:"org.evernet.departure_receipt"`
	}
	err := session.rpc(ctx, method, params, &reply)
	var rejected *HelperRPCError
	if errors.As(err, &rejected) && rejected.Code == -32016 {
		invite, lookupErr := session.departureInvite(ctx, target, key.MatrixRoomID)
		if lookupErr != nil {
			return s3DepartureReceipt{}, lookupErr
		}
		if validS3MatrixID(invite, '$') {
			params["invite_event_id"] = invite
			method = "room.decline"
			if target != session.mxid {
				method = "room.revoke_invite"
			}
			err = session.rpc(ctx, method, params, &reply)
		}
	}
	if err != nil {
		return s3DepartureReceipt{}, err
	}
	proof := reply.Proof
	if proof.DepartureID != key.DepartureID || proof.RoomID != key.MatrixRoomID ||
		proof.TargetMXID != target || proof.MembershipID != key.MembershipID ||
		proof.BindingID != key.BindingID || (proof.State != "left" && proof.State != "absent") ||
		proof.Receipt == "" || len(proof.Receipt) > 8192 {
		return s3DepartureReceipt{}, ErrHelperProtocol
	}
	return proof, nil
}

func (session *s3Session) submitDepartureReceipt(ctx context.Context, key S3DepartureConfirmation, proof s3DepartureReceipt) (S3SpaceDeparture, error) {
	confirmed, err := session.client.confirmSpaceDeparture(ctx, key.SpaceID, key.DepartureID, &v1.SpaceDepartureConfirmation{
		MatrixRoomId: key.MatrixRoomID, BindingId: key.BindingID, MembershipId: key.MembershipID, Receipt: proof.Receipt,
	})
	if err != nil {
		if !s3DepartureUncertain(err) {
			delete(session.receipts, key)
		}
		return S3SpaceDeparture{}, err
	}
	value, err := projectDeparture(confirmed, s3DepartureResponseRooms)
	if err != nil || value.SpaceID != key.SpaceID || value.DepartureID != key.DepartureID ||
		value.MXID != proof.TargetMXID || value.MembershipID != key.MembershipID {
		return S3SpaceDeparture{}, ErrHelperProtocol
	}
	for _, current := range value.Rooms {
		if current.MatrixRoomID == key.MatrixRoomID && current.BindingID == key.BindingID && current.Status == "confirmed" {
			proof.confirmed = true
			session.receipts[key] = proof
			delete(session.departureTargets, key)
			return value, nil
		}
	}
	return S3SpaceDeparture{}, ErrHelperProtocol
}

func (session *s3Session) departureInvite(ctx context.Context, target, roomID string) (string, error) {
	if target == session.mxid {
		return session.ownDepartureInvite(ctx, roomID)
	}
	var query S3PageRequest
	for range 64 {
		page, err := s3Page[S3RoomMember](ctx, session, "room.members", roomID, query, 64)
		if err != nil {
			return "", err
		}
		for _, member := range page.Items {
			if member.MXID == target && member.Membership == "invited" {
				return member.InviteEventID, nil
			}
		}
		if page.NextCursor == nil || *page.NextCursor > target {
			break
		}
		if *page.NextCursor <= query.Cursor {
			return "", ErrHelperProtocol
		}
		query.Cursor = *page.NextCursor
	}
	return "", nil
}

func (session *s3Session) ownDepartureInvite(ctx context.Context, roomID string) (string, error) {
	var query S3PageRequest
	for range 64 {
		page, err := s3Page[S3RoomInvite](ctx, session, "room.invites", "", query, 64)
		if err != nil {
			return "", err
		}
		for _, invite := range page.Items {
			if invite.RoomID == roomID && invite.InviteeMXID == session.mxid {
				return invite.InviteEventID, nil
			}
		}
		if page.NextCursor == nil || *page.NextCursor > roomID {
			break
		}
		if *page.NextCursor <= query.Cursor {
			return "", ErrHelperProtocol
		}
		query.Cursor = *page.NextCursor
	}
	return "", nil
}
