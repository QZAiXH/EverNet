package core

import (
	"context"
	"errors"
	"slices"
)

type S3PageRequest struct {
	Cursor   string `json:"cursor,omitempty"`
	Limit    *int   `json:"limit,omitempty"`
	MaxBytes *int   `json:"max_bytes,omitempty"`
}

type S3Page[Item any] struct {
	Items      []Item  `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

type S3ContactCard struct {
	MXID                 string `json:"mxid"`
	MasterKeyFingerprint string `json:"master_key_fingerprint"`
	Homeserver           string `json:"homeserver,omitempty"`
}

type S3MatrixCapabilities struct {
	APIVersion                int  `json:"api_version"`
	RoomAdmission             bool `json:"room_admission"`
	TransactionRequestBinding bool `json:"transaction_request_binding"`
}

type S3ChatAction struct {
	Kind          string  `json:"kind"`
	TargetEventID string  `json:"target_event_id,omitempty"`
	Text          *string `json:"text,omitempty"`
}

type S3Operation struct {
	OperationID    string       `json:"operation_id"`
	RoomID         string       `json:"room_id"`
	Action         S3ChatAction `json:"action"`
	State          string       `json:"state"`
	Reason         string       `json:"reason,omitempty"`
	EventID        string       `json:"event_id,omitempty"`
	PendingMembers []string     `json:"pending_members,omitempty"`
}

type s3OperationWire struct {
	OperationID    string        `json:"operation_id"`
	RoomID         string        `json:"room_id"`
	TransactionID  string        `json:"txn_id"`
	Action         *S3ChatAction `json:"action"`
	EventID        string        `json:"event_id"`
	State          string        `json:"state"`
	LastError      string        `json:"last_error"`
	PendingMembers []string      `json:"pending_members"`
	Cleared        bool          `json:"cleared"`
	Redacted       bool          `json:"redacted"`
}

type S3TimelineItem struct {
	EventID        string  `json:"event_id"`
	SenderMXID     string  `json:"sender_mxid"`
	TimestampMS    uint64  `json:"timestamp_ms"`
	OperationID    string  `json:"operation_id,omitempty"`
	Kind           string  `json:"kind"`
	Text           *string `json:"text,omitempty"`
	ReplyToEventID string  `json:"reply_to_event_id,omitempty"`
	Edited         *bool   `json:"edited,omitempty"`
}

type S3PrivateUnread struct {
	UnreadCount       uint64  `json:"unread_count"`
	LastReadEventID   *string `json:"last_read_event_id"`
	CountIsLowerBound bool    `json:"unread_count_is_lower_bound,omitempty"`
}

type S3HistoryClearance struct {
	RoomID          string  `json:"room_id"`
	BoundaryEventID *string `json:"boundary_event_id"`
}

type S3RecoveryResult struct {
	RoomID           string  `json:"room_id"`
	KeyRecovery      *string `json:"key_recovery"`
	CiphertextStatus string  `json:"ciphertext_status"`
	NextCursor       *string `json:"next_cursor"`
}

type s3RecoveryItem struct {
	EventID          string  `json:"event_id"`
	KeyRecovery      *string `json:"key_recovery"`
	CiphertextStatus string  `json:"ciphertext_status"`
}

const (
	s3RestorePageBudget  = 3
	s3RestoreCursorLimit = 64
)

type s3RestoreCursor struct {
	roomID string
	start  string
	next   string
}

func (query S3PageRequest) params(roomID string, limit int) (map[string]any, error) {
	params := make(map[string]any)
	if roomID != "" {
		if !validS3MatrixID(roomID, '!') {
			return nil, errInvalidS3Input
		}
		params["room_id"] = roomID
	}
	if query.Cursor != "" {
		if len(query.Cursor) > 1024 {
			return nil, errInvalidS3Input
		}
		params["cursor"] = query.Cursor
	}
	if query.Limit != nil {
		if *query.Limit < 1 || *query.Limit > limit {
			return nil, errInvalidS3Input
		}
		params["limit"] = *query.Limit
	}
	if query.MaxBytes != nil {
		if *query.MaxBytes < 256 || *query.MaxBytes > 96*1024 {
			return nil, errInvalidS3Input
		}
		params["max_bytes"] = *query.MaxBytes
	}
	return params, nil
}

func s3Page[Item any](ctx context.Context, session *s3Session, method string, roomID string, query S3PageRequest, limit int) (S3Page[Item], error) {
	var page S3Page[Item]
	params, err := query.params(roomID, limit)
	if err != nil {
		return page, err
	}
	if err := session.rpc(ctx, method, params, &page); err != nil {
		return page, err
	}
	if page.Items == nil || len(page.Items) > limit || (query.Limit != nil && len(page.Items) > *query.Limit) ||
		(page.NextCursor != nil && (*page.NextCursor == "" || *page.NextCursor == query.Cursor || len(*page.NextCursor) > 1024)) {
		return page, ErrHelperProtocol
	}
	return page, nil
}

func s3Call[Value any](ctx context.Context, core *S3Core, generation uint64, method string, params map[string]any) S3Result[Value] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (Value, error) {
		var value Value
		err := session.rpc(ctx, method, params, &value)
		return value, err
	})
}

func (core *S3Core) MatrixMessagingCapabilities(ctx context.Context, generation uint64) S3Result[S3MatrixCapabilities] {
	return s3Call[S3MatrixCapabilities](ctx, core, generation, "matrix.capabilities", map[string]any{})
}

func (core *S3Core) GetContactCard(ctx context.Context, generation uint64) S3Result[string] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (string, error) {
		var reply struct {
			Card string `json:"card"`
		}
		if err := session.rpc(ctx, "contact.card", map[string]any{}, &reply); err != nil {
			return "", err
		}
		if reply.Card == "" {
			return "", ErrHelperProtocol
		}
		return reply.Card, nil
	})
}

func (core *S3Core) InspectContactCard(ctx context.Context, generation uint64, uri string) S3Result[S3ContactCard] {
	return s3Call[S3ContactCard](ctx, core, generation, "contact.inspect", map[string]any{"uri": uri})
}

func (core *S3Core) VerifyContact(ctx context.Context, generation uint64, contact S3ContactCard) S3Result[any] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (any, error) {
		var reply struct {
			S3ContactCard
			Verified bool `json:"verified"`
		}
		if err := session.rpc(ctx, "contact.verify", map[string]any{"contact": contact}, &reply); err != nil {
			return nil, err
		}
		if !reply.Verified || reply.MXID != contact.MXID || reply.MasterKeyFingerprint != contact.MasterKeyFingerprint {
			return nil, ErrHelperProtocol
		}
		session.requestRefresh()
		return nil, nil
	})
}

func (core *S3Core) ListTimeline(ctx context.Context, generation uint64, roomID string, query S3PageRequest) S3Result[S3Page[S3TimelineItem]] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3Page[S3TimelineItem], error) {
		if roomID == "" {
			return S3Page[S3TimelineItem]{}, errInvalidS3Input
		}
		page, err := s3Page[S3TimelineItem](ctx, session, "room.timeline", roomID, query, 24)
		if err != nil {
			return S3Page[S3TimelineItem]{}, err
		}
		for index := range page.Items {
			item := &page.Items[index]
			switch item.Kind {
			case "message":
				if item.Text == nil || item.Edited == nil {
					return S3Page[S3TimelineItem]{}, ErrHelperProtocol
				}
			case "redacted", "undecryptable":
				item.Text, item.Edited, item.ReplyToEventID = nil, nil, ""
			default:
				return S3Page[S3TimelineItem]{}, ErrHelperProtocol
			}
		}
		return page, nil
	})
}

func (core *S3Core) MarkReadPrivately(ctx context.Context, generation uint64, roomID, eventID string) S3Result[S3PrivateUnread] {
	return s3Call[S3PrivateUnread](ctx, core, generation, "room.read_markers", map[string]any{
		"room_id": roomID, "m.read.private": eventID,
	})
}

func (core *S3Core) ClearRoomHistory(ctx context.Context, generation uint64, roomID string) S3Result[S3HistoryClearance] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3HistoryClearance, error) {
		var value S3HistoryClearance
		err := session.rpc(ctx, "room.clear_local", map[string]any{"room_id": roomID}, &value)
		if err == nil {
			session.resetRestoreCursors(roomID, nil)
		}
		return value, err
	})
}

func (session *s3Session) resetRestoreCursors(roomID string, start *string) {
	session.restoreCursors = slices.DeleteFunc(session.restoreCursors, func(saved s3RestoreCursor) bool {
		return saved.roomID == roomID && (start == nil || saved.start == *start)
	})
}

func (core *S3Core) RestoreRoomHistory(ctx context.Context, generation uint64, roomID string, query S3PageRequest) S3Result[S3RecoveryResult] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3RecoveryResult, error) {
		if roomID == "" {
			return S3RecoveryResult{}, errInvalidS3Input
		}
		cursor := s3RestoreCursor{roomID: roomID, start: query.Cursor}
		for _, saved := range session.restoreCursors {
			if saved.roomID == roomID && saved.start == cursor.start {
				query.Cursor = saved.next
			}
		}
		for range s3RestorePageBudget {
			value, err := session.restorePage(ctx, roomID, query)
			if err != nil {
				var failure *HelperRPCError
				if errors.Is(err, ErrHelperProtocol) || (errors.As(err, &failure) && failure.Code == -32602) {
					session.resetRestoreCursors(roomID, &cursor.start)
				}
				return S3RecoveryResult{}, err
			}
			if value.NextCursor != nil {
				cursor.next = *value.NextCursor
				if cursor.next == "" || len(cursor.next) > 1024 || cursor.next == cursor.start || slices.Contains(session.restoreCursors, cursor) {
					session.resetRestoreCursors(roomID, &cursor.start)
					return S3RecoveryResult{}, ErrHelperProtocol
				}
			}
			if value.KeyRecovery != nil || value.NextCursor == nil {
				session.resetRestoreCursors(roomID, &cursor.start)
				if value.KeyRecovery == nil {
					value.KeyRecovery, err = session.recoveryBackupStatus(ctx)
				}
				return value, err
			}
			if len(session.restoreCursors) == s3RestoreCursorLimit {
				session.restoreCursors = session.restoreCursors[1:]
			}
			session.restoreCursors = append(session.restoreCursors, cursor)
			query.Cursor = cursor.next
		}
		return S3RecoveryResult{}, errors.New("S3 recovery page budget exhausted")
	})
}

func (session *s3Session) restorePage(ctx context.Context, roomID string, query S3PageRequest) (S3RecoveryResult, error) {
	params, err := query.params(roomID, 24)
	if err != nil {
		return S3RecoveryResult{}, err
	}
	var reply struct {
		S3RecoveryResult
		Items []s3RecoveryItem `json:"items"`
	}
	if err := session.rpc(ctx, "room.restore_local", params, &reply); err != nil {
		return S3RecoveryResult{}, err
	}
	if reply.RoomID != roomID || len(reply.Items) > 24 || (query.Limit != nil && len(reply.Items) > *query.Limit) {
		return S3RecoveryResult{}, ErrHelperProtocol
	}
	value := S3RecoveryResult{RoomID: roomID, NextCursor: reply.NextCursor}
	if err := value.includeRecovery(reply.KeyRecovery, reply.CiphertextStatus); err != nil {
		return S3RecoveryResult{}, err
	}
	for _, item := range reply.Items {
		if !validS3MatrixID(item.EventID, '$') || value.includeRecovery(item.KeyRecovery, item.CiphertextStatus) != nil {
			return S3RecoveryResult{}, ErrHelperProtocol
		}
	}
	return value, nil
}

func (value *S3RecoveryResult) includeRecovery(key *string, ciphertext string) error {
	switch ciphertext {
	case "present_undecryptable":
		value.CiphertextStatus = ciphertext
	case "present_decrypted":
		if value.CiphertextStatus != "present_undecryptable" {
			value.CiphertextStatus = ciphertext
		}
	case "absent_or_redacted":
		if value.CiphertextStatus == "" {
			value.CiphertextStatus = ciphertext
		}
		if key == nil {
			return nil
		}
	default:
		return ErrHelperProtocol
	}
	if key == nil {
		return ErrHelperProtocol
	}
	priority := map[string]int{"local_present": 1, "restored_from_backup": 2, "backup_unavailable": 3, "missing_recovery_key": 4}
	if priority[*key] == 0 {
		return ErrHelperProtocol
	}
	if value.KeyRecovery == nil || priority[*key] > priority[*value.KeyRecovery] {
		value.KeyRecovery = key
	}
	return nil
}

func (session *s3Session) recoveryBackupStatus(ctx context.Context) (*string, error) {
	ctx, cancel := context.WithTimeout(ctx, s3RPCTimeout)
	defer cancel()
	var status *struct {
		MXID        string `json:"mxid"`
		DeviceID    string `json:"deviceId"`
		Generation  uint64 `json:"sessionGeneration"`
		BackupState string `json:"backupState"`
	}
	if err := session.client.rpc.Call(ctx, "session.status", nil, &status); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if status == nil || status.Generation > session.helperGeneration {
		return nil, errS3StaleSession
	}
	if status.Generation < session.helperGeneration {
		return nil, errS3StaleReply
	}
	if status.MXID != session.mxid || status.DeviceID != session.deviceID {
		return nil, errS3StaleSession
	}
	if status.BackupState != "disabled" {
		return nil, ErrHelperProtocol
	}
	unavailable := "backup_unavailable"
	return &unavailable, nil
}

func (action S3ChatAction) valid() bool {
	validText := action.Text != nil && len(*action.Text) > 0 && len(*action.Text) <= 8192
	switch action.Kind {
	case "text":
		return validText && action.TargetEventID == ""
	case "edit", "reply":
		return validText && validS3MatrixID(action.TargetEventID, '$')
	case "redact":
		return action.Text == nil && validS3MatrixID(action.TargetEventID, '$')
	default:
		return false
	}
}

func (operation s3OperationWire) project() (*S3Operation, error) {
	if !validS3Segment(operation.OperationID) || operation.TransactionID != operation.OperationID ||
		!validS3MatrixID(operation.RoomID, '!') {
		return nil, ErrHelperProtocol
	}
	if operation.Action == nil || operation.Cleared || operation.Redacted {
		return nil, nil
	}
	if !operation.Action.valid() {
		return nil, ErrHelperProtocol
	}
	value := &S3Operation{OperationID: operation.OperationID, RoomID: operation.RoomID, Action: *operation.Action,
		State: operation.State, EventID: operation.EventID, PendingMembers: operation.PendingMembers}
	switch operation.State {
	case "sent":
		if !validS3MatrixID(operation.EventID, '$') {
			return nil, ErrHelperProtocol
		}
	case "sending", "reconciling", "cancelled":
		if operation.EventID != "" {
			return nil, ErrHelperProtocol
		}
		if operation.State == "sending" && operation.LastError != "" {
			value.State = "failed"
			switch operation.LastError {
			case "sender_join_expired":
				value.Reason = "REASON_INVALID_REQUEST"
			case "verification_required", "admission_required":
				value.Reason = "REASON_FORBIDDEN"
			default:
				value.Reason = "REASON_UNAVAILABLE"
			}
		}
	default:
		return nil, ErrHelperProtocol
	}
	return value, nil
}

func (core *S3Core) SendChatOperation(ctx context.Context, generation uint64, roomID, operationID string, action S3ChatAction) S3Result[S3Operation] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3Operation, error) {
		if action.Kind == "edit" {
			if _, known := session.attachmentEvents.Load(chatEvent{roomID, action.TargetEventID}); known {
				return S3Operation{}, errInvalidS3Input
			}
		}
		if !validS3MatrixID(roomID, '!') || !action.valid() {
			return S3Operation{}, errInvalidS3Input
		}
		return session.chatOperation(ctx, "message.enqueue", roomID, operationID, map[string]any{"room_id": roomID, "action": action})
	})
}

func (core *S3Core) ListChatOperations(ctx context.Context, generation uint64, roomID string, query S3PageRequest) S3Result[S3Page[S3Operation]] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3Page[S3Operation], error) {
		if roomID == "" {
			return S3Page[S3Operation]{}, errInvalidS3Input
		}
		page, err := s3Page[s3OperationWire](ctx, session, "message.list", roomID, query, 24)
		if err != nil {
			return S3Page[S3Operation]{}, err
		}
		value := S3Page[S3Operation]{Items: make([]S3Operation, 0, len(page.Items)), NextCursor: page.NextCursor}
		for _, item := range page.Items {
			operation, err := item.project()
			if err != nil || item.RoomID != roomID {
				return S3Page[S3Operation]{}, ErrHelperProtocol
			}
			if operation != nil {
				value.Items = append(value.Items, *operation)
			}
		}
		return value, nil
	})
}

func (core *S3Core) RetryChatOperation(ctx context.Context, generation uint64, operationID string) S3Result[S3Operation] {
	return core.chatOperation(ctx, generation, "message.retry", operationID)
}

func (core *S3Core) CancelChatOperation(ctx context.Context, generation uint64, operationID string) S3Result[S3Operation] {
	return core.chatOperation(ctx, generation, "message.cancel", operationID)
}

func (core *S3Core) ChatOperationStatus(ctx context.Context, generation uint64, operationID string) S3Result[S3Operation] {
	return core.chatOperation(ctx, generation, "message.status", operationID)
}

func (core *S3Core) chatOperation(ctx context.Context, generation uint64, method, operationID string) S3Result[S3Operation] {
	return s3Run(ctx, core, generation, func(ctx context.Context, session *s3Session) (S3Operation, error) {
		return session.chatOperation(ctx, method, "", operationID, map[string]any{})
	})
}

func (session *s3Session) chatOperation(ctx context.Context, method, roomID, operationID string, params map[string]any) (S3Operation, error) {
	if !validS3Segment(operationID) {
		return S3Operation{}, errInvalidS3Input
	}
	params["operation_id"] = operationID
	var reply s3OperationWire
	if err := session.rpc(ctx, method, params, &reply); err != nil {
		return S3Operation{}, err
	}
	if reply.OperationID != operationID || (roomID != "" && reply.RoomID != roomID) {
		return S3Operation{}, ErrHelperProtocol
	}
	value, err := reply.project()
	if err != nil {
		return S3Operation{}, err
	}
	if value == nil {
		return S3Operation{}, errS3NotFound
	}
	return *value, nil
}
