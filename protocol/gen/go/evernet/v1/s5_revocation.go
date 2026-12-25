package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// A snapshot is an atomic set and cannot use the incremental page retry policy.
const S5SnapshotMaxBytes = 16 * 1024 * 1024

var ErrS5SnapshotTooLarge = errors.New("revocation snapshot exceeds 16 MiB")

func parseCursor(cursor string) (uint64, bool) {
	value, err := strconv.ParseUint(cursor, 10, 64)
	return value, err == nil && strconv.FormatUint(value, 10) == cursor
}

func validCursor(cursor string) bool {
	_, ok := parseCursor(cursor)
	return ok
}

func bindS5Query(ctx khttp.Context, input any) error {
	q, err := url.ParseQuery(ctx.Request().URL.RawQuery)
	if err != nil {
		return ErrorReasonInvalidRequest("invalid query")
	}
	switch req := input.(type) {
	case *S5ListRevocationsRequest:
		if values, ok := q["limit"]; ok {
			limit, err := strconv.ParseUint(q.Get("limit"), 10, 32)
			if len(values) != 1 || err != nil || limit < 1 || limit > 100 {
				return ErrorReasonInvalidRequest("invalid limit")
			}
			n := uint32(limit)
			req.Limit = &n
			q.Del("limit")
		}
		req.AfterCursor = q.Get("afterCursor")
	case *S5WatchRevocationsRequest:
		req.AfterCursor = q.Get("afterCursor")
	default:
		if len(q) != 0 {
			return ErrorReasonInvalidRequest("unexpected query")
		}
		return nil
	}
	if len(q) != 1 || len(q["afterCursor"]) != 1 || !validCursor(q.Get("afterCursor")) {
		return ErrorReasonRevocationCursorInvalid("invalid afterCursor").WithMetadata(map[string]string{"field": "afterCursor"})
	}
	return nil
}

func validEventScope(e *S5RevocationEvent) bool {
	if strings.TrimSpace(e.SourceId) == "" || e.GrantId != "" && e.DeviceRef == "" {
		return false
	}
	switch e.Reason {
	case Reason_REASON_SPACE_MEMBERSHIP_REVOKED:
		if e.SpaceId == "" || e.DeviceRef == "" {
			return false
		}
	case Reason_REASON_DEVICE_REVOKED, Reason_REASON_ACCOUNT_KEY_FROZEN:
		if e.DeviceRef == "" {
			return false
		}
	case Reason_REASON_GRANT_REVOKED, Reason_REASON_GRANT_EXPIRED:
		if e.GrantId == "" {
			return false
		}
	case Reason_REASON_PERMIT_REVOKED, Reason_REASON_PERMIT_EXPIRED:
		if e.PermitId == "" {
			return false
		}
	case Reason_REASON_FILE_CLOSED:
		if e.Domain != "file" {
			return false
		}
	case Reason_REASON_SERVICE_CLOSED:
		if e.Domain != "network" {
			return false
		}
	case Reason_REASON_SOURCE_REVOKED:
	default:
		return false
	}
	switch e.Domain {
	case "chat":
		return (e.SourceKind == "room" || e.SourceKind == "attachment") && e.ContentId == ""
	case "network":
		return (e.SourceKind == "space_service" || (e.SourceKind == "direct_share" && e.SpaceId == "")) && e.ContentId == ""
	case "file":
		return (e.SourceKind == "attachment" || e.SourceKind == "private_file") && s4ContentID.MatchString(e.ContentId)
	}
	return false
}

// ValidateAfter checks the exclusive persisted cursor before applying a page.
// A snapshot starts at zero and must also cover the entire committed head.
func (b *S5RevocationBatch) ValidateAfter(after string, snapshot bool) error {
	previous, validAfter := parseCursor(after)
	scanned, validScan := parseCursor(b.GetScannedThroughCursor())
	head, validHead := parseCursor(b.GetHeadCursor())
	if !validAfter || !validScan || !validHead {
		return ErrorReasonRevocationCursorInvalid("invalid cursor")
	}
	if previous > scanned || scanned > head || snapshot && (previous != 0 || scanned != head) {
		return ErrorReasonRevocationCursorInvalid("inconsistent watermarks")
	}
	for _, e := range b.Events {
		seq, ok := parseCursor(e.GetSeq())
		if !ok || seq <= previous || seq > scanned || !validEventScope(e) {
			return ErrorReasonInvalidRequest("invalid revocation event")
		}
		previous = seq
	}
	return nil
}

type revocationResponse interface {
	proto.Message
	GetBatch() *S5RevocationBatch
}

// Inspect the original JSON so an omitted event list cannot become an empty
// heartbeat when the negotiated codec discards field presence.
func decodeRevocations(data []byte, out revocationResponse, after string) error {
	snapshot, isSnapshot := out.(*GetRevocationSnapshotResponse)
	if isSnapshot && len(data) > S5SnapshotMaxBytes {
		return ErrS5SnapshotTooLarge
	}
	if !isSnapshot && len(data) > S4PageMaxBytes {
		return ErrS4PageTooLarge
	}
	if err := protojson.Unmarshal(data, out); err != nil {
		return err
	}
	batch := out.GetBatch()
	if isSnapshot && snapshot.SnapshotCursor != batch.GetHeadCursor() {
		return ErrorReasonRevocationCursorInvalid("snapshot cursor differs from head")
	}
	if ws, ok := out.(*S5WatchRevocationsWebSocketResponse); ok && ws.GetError() != nil {
		return nil
	}
	var frame struct {
		Batch struct{ Events json.RawMessage }
	}
	if json.Unmarshal(data, &frame) != nil || !bytes.HasPrefix(frame.Batch.Events, []byte("[")) {
		return ErrorReasonInvalidRequest("missing revocation events")
	}
	return batch.ValidateAfter(after, isSnapshot)
}

func (m *S5ListRevocationsResponse) UnmarshalJSON(data []byte) error {
	return decodeRevocations(data, m, "0")
}

func (m *GetRevocationSnapshotResponse) UnmarshalJSON(data []byte) error {
	return decodeRevocations(data, m, "0")
}

func (m *S5WatchRevocationsResponse) UnmarshalJSON(data []byte) error {
	return decodeRevocations(data, m, "0")
}

func invokeRevocations(ctx context.Context, client *khttp.Client, path, after string, out revocationResponse, opts ...khttp.CallOption) error {
	var raw httpbody.HttpBody
	if err := client.Invoke(ctx, "GET", path, nil, &raw, opts...); err != nil {
		return err
	}
	return decodeRevocations(raw.GetData(), out, after)
}

func receiveRevocations(stream khttp.ClientStream) (*S5WatchRevocationsResponse, error) {
	var raw httpbody.HttpBody
	if err := stream.Recv(&raw); err != nil {
		return nil, err
	}
	var frame S5WatchRevocationsResponse
	if err := frame.UnmarshalJSON(raw.GetData()); err != nil {
		return nil, errors.Join(err, stream.CloseSend())
	}
	return &frame, nil
}
