package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/encoding/protojson"
)

type ProductionRevocationFeed struct {
	client    *S2Client
	deviceRef string
}

func NewRevocationFeed(client *S2Client, deviceRef string) *ProductionRevocationFeed {
	return &ProductionRevocationFeed{client: client, deviceRef: deviceRef}
}

type RevocationEvent struct {
	Domain, SourceKind, ResourceRef, SpaceID string
	Reason                                   v1.Reason
	ContentID                                string
	Cursor                                   uint64 `json:"cursor,string"`
	PermitID                                 string
	SourceID                                 string
	GrantID                                  string
	VisitorDeviceRef                         string
}

type RevocationSnapshot struct {
	Events                  []RevocationEvent
	ContentID               string
	SnapshotCursor          uint64
	HeadCursor              uint64
	ActiveRevokedPermitIDs  []string
	ActiveRevokedSourceIDs  []string
	ActiveRevokedGrantIDs   []string
	ActiveRevokedDeviceRefs []string
}

type RevocationBatch struct {
	Events         []RevocationEvent
	ScannedThrough uint64
	Head           uint64
}

func (feed *ProductionRevocationFeed) Snapshot(ctx context.Context, contentID string) (snapshot RevocationSnapshot, err error) {
	device, err := feed.device(ctx)
	if err != nil {
		return RevocationSnapshot{}, err
	}
	defer func() { feed.client.recordDeviceError(device, err) }()
	var out v1.GetRevocationSnapshotResponse
	if err = feed.read(ctx, device, "/v1/s5/revocations/snapshot", v1.S5SnapshotMaxBytes, out.UnmarshalJSON); err != nil {
		return snapshot, err
	}
	batch, err := convertRevocationBatch(out.Batch, 0)
	if err != nil {
		return snapshot, err
	}
	snapshot.ContentID = contentID
	snapshot.HeadCursor = batch.Head
	snapshot.SnapshotCursor = batch.Head
	for _, e := range batch.Events {
		if contentID == "" || e.ContentID == contentID {
			snapshot.Events = append(snapshot.Events, e)
		}
	}
	return snapshot, nil
}

func (feed *ProductionRevocationFeed) read(ctx context.Context, device *v1.RegisteredDevice, path string, limit int64, decode func([]byte) error) error {
	response, err := feed.client.roundTrip(ctx, http.MethodGet, path, nil, "application/protojson", device)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return err
	}
	if err = decode(data); err != nil {
		return errors.Join(errInvalidRevocationBatch, err)
	}
	return nil
}

func contentRevocationSnapshot(contentID string, responseSnapshot *v1.S4ContentRevocationSnapshot) (RevocationSnapshot, error) {
	if responseSnapshot == nil {
		return RevocationSnapshot{}, errInvalidRevocationBatch
	}
	snapshotCursor, err := parseFeedCursor(responseSnapshot.GetSnapshotCursor())
	if err != nil {
		return RevocationSnapshot{}, err
	}
	headCursor, err := parseFeedCursor(responseSnapshot.GetHeadCursor())
	if err != nil || snapshotCursor > headCursor {
		return RevocationSnapshot{}, errInvalidRevocationBatch
	}
	if responseSnapshot.GetContentId() != contentID {
		return RevocationSnapshot{}, errInvalidRevocationBatch
	}
	return RevocationSnapshot{
		ContentID: responseSnapshot.GetContentId(), SnapshotCursor: snapshotCursor, HeadCursor: headCursor,
		ActiveRevokedPermitIDs:  append([]string(nil), responseSnapshot.GetActiveRevokedPermitIds()...),
		ActiveRevokedSourceIDs:  append([]string(nil), responseSnapshot.GetActiveRevokedSourceIds()...),
		ActiveRevokedGrantIDs:   append([]string(nil), responseSnapshot.GetActiveRevokedGrantIds()...),
		ActiveRevokedDeviceRefs: append([]string(nil), responseSnapshot.GetActiveRevokedDeviceRefs()...),
	}, nil
}

func (feed *ProductionRevocationFeed) List(ctx context.Context, afterCursor uint64) (batch RevocationBatch, err error) {
	device, err := feed.device(ctx)
	if err != nil {
		return RevocationBatch{}, err
	}
	defer func() { feed.client.recordDeviceError(device, err) }()
	query := url.Values{"afterCursor": {formatRevocationCursor(afterCursor)}}
	for limit := 100; limit > 0; limit /= 2 {
		query.Set("limit", strconv.Itoa(limit))
		var out v1.S5ListRevocationsResponse
		err = feed.read(ctx, device, s2Query("/v1/s5/revocations", query), v1.S4PageMaxBytes, out.UnmarshalJSON)
		if errors.Is(err, v1.ErrS4PageTooLarge) {
			continue
		}
		if err != nil {
			return batch, err
		}
		return convertRevocationBatch(out.Batch, afterCursor)
	}
	return batch, err
}

func (feed *ProductionRevocationFeed) WatchSSE(ctx context.Context, afterCursor uint64, apply func(RevocationBatch) error) (err error) {
	device, err := feed.device(ctx)
	if err != nil {
		return err
	}
	defer func() { feed.client.recordDeviceError(device, err) }()
	path := revocationQuery("/v1/s5/revocations/sse", url.Values{"afterCursor": {strconv.FormatUint(afterCursor, 10)}})
	response, err := feed.client.roundTrip(ctx, http.MethodGet, path, nil, "text/event-stream, application/protojson", device)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "text/event-stream" {
		return &HTTPError{Kind: HTTPInvalidResponse, StatusCode: response.StatusCode}
	}
	return readRevocationSSE(response.Body, afterCursor, apply)
}

func (feed *ProductionRevocationFeed) WatchWS(ctx context.Context, afterCursor uint64, apply func(RevocationBatch) error) (err error) {
	device, err := feed.device(ctx)
	if err != nil {
		return err
	}
	defer func() { feed.client.recordDeviceError(device, err) }()
	path := revocationQuery("/v1/s5/revocations/ws", url.Values{"afterCursor": {strconv.FormatUint(afterCursor, 10)}})
	request, err := feed.client.newRequest(ctx, http.MethodGet, path, nil, "application/protojson", device)
	if err != nil {
		return err
	}
	wsURL, err := url.Parse(request.URL.String())
	if err != nil {
		return err
	}
	if wsURL.Scheme == "https" {
		wsURL.Scheme = "wss"
	} else {
		wsURL.Scheme = "ws"
	}
	conn, response, err := websocket.Dial(ctx, wsURL.String(), &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: feed.client.plane.transport},
		HTTPHeader: request.Header,
	})
	if err != nil {
		if response != nil {
			return decodeRevocationWebSocketHandshakeError(response, err)
		}
		return err
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(v1.S4PageMaxBytes)
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) == websocket.StatusNormalClosure || ctx.Err() != nil {
				return io.EOF
			}
			return err
		}
		if kind != websocket.MessageText {
			return errInvalidRevocationBatch
		}
		frame, err := v1.DecodeS5WatchRevocationsWebSocketResponse(data)
		if err != nil {
			return err
		}
		if failure := frame.GetError(); failure != nil {
			return &HTTPError{Kind: HTTPStatus, StatusCode: http.StatusForbidden, Code: int(failure.GetCode()), Reason: failure.GetReason(), Message: failure.GetMessage()}
		}
		parsedBatch, err := convertRevocationBatch(frame.GetBatch(), afterCursor)
		afterCursor = parsedBatch.ScannedThrough
		if err != nil {
			return err
		}
		if apply == nil {
			return errors.New("nil revocation batch callback")
		}
		if err := apply(parsedBatch); err != nil {
			return err
		}
	}
}

func (feed *ProductionRevocationFeed) device(ctx context.Context) (*v1.RegisteredDevice, error) {
	if feed == nil || feed.client == nil {
		return nil, ErrHelperProtocol
	}
	return feed.client.registeredDevice(ctx, feed.deviceRef)
}

func revocationQuery(path string, query url.Values) string {
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

func parseFeedCursor(value string) (uint64, error) {
	cursor, ok := parseS2Cursor(value)
	if !ok {
		return 0, errInvalidRevocationBatch
	}
	return cursor, nil
}

func (b RevocationBatch) validate(after uint64, snapshot bool) error {
	wire := v1.S5RevocationBatch{ScannedThroughCursor: formatRevocationCursor(b.ScannedThrough), HeadCursor: formatRevocationCursor(b.Head)}
	for _, e := range b.Events {
		wire.Events = append(wire.Events, &v1.S5RevocationEvent{Seq: formatRevocationCursor(e.Cursor), Domain: e.Domain, SourceKind: e.SourceKind, SourceId: e.SourceID, GrantId: e.GrantID, DeviceRef: e.VisitorDeviceRef, ContentId: e.ContentID, PermitId: e.PermitID, ResourceRef: e.ResourceRef, SpaceId: e.SpaceID, Reason: e.Reason})
	}
	return wire.ValidateAfter(formatRevocationCursor(after), snapshot)
}

func convertRevocationBatch(batch *v1.S5RevocationBatch, after uint64) (RevocationBatch, error) {
	if batch.ValidateAfter(formatRevocationCursor(after), false) != nil {
		return RevocationBatch{}, errInvalidRevocationBatch
	}
	scanned, _ := parseS2Cursor(batch.ScannedThroughCursor)
	head, _ := parseS2Cursor(batch.HeadCursor)
	out := RevocationBatch{ScannedThrough: scanned, Head: head}
	for _, e := range batch.Events {
		seq, _ := parseS2Cursor(e.Seq)
		out.Events = append(out.Events, RevocationEvent{Cursor: seq, Domain: e.Domain, SourceKind: e.SourceKind, SourceID: e.SourceId, GrantID: e.GrantId, VisitorDeviceRef: e.DeviceRef, ContentID: e.ContentId, PermitID: e.PermitId, SpaceID: e.SpaceId, ResourceRef: e.ResourceRef, Reason: e.Reason})
	}
	return out, nil
}

func readRevocationSSE(body io.Reader, after uint64, apply func(RevocationBatch) error) error {
	if apply == nil {
		return errors.New("nil revocation batch callback")
	}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), maxHTTPBodyBytes+1)
	kind := ""
	var data strings.Builder
	flush := func() error {
		if data.Len() == 0 {
			kind = ""
			return nil
		}
		payload := data.String()
		data.Reset()
		currentKind := kind
		kind = ""
		if currentKind == "error" {
			var failure v1.ErrorResponse
			if err := protojson.Unmarshal([]byte(payload), &failure); err != nil || failure.GetReason() == "" {
				return &HTTPError{Kind: HTTPInvalidResponse}
			}
			return &HTTPError{Kind: HTTPStatus, StatusCode: int(failure.GetCode()), Code: int(failure.GetCode()), Reason: failure.GetReason(), Message: failure.GetMessage()}
		}
		if currentKind != "" && currentKind != "message" {
			return errors.New("unexpected revocation event")
		}
		var message v1.S5WatchRevocationsResponse
		if err := message.UnmarshalJSON([]byte(strings.TrimSuffix(payload, "\n"))); err != nil {
			return errors.Join(errInvalidRevocationBatch, err)
		}
		batch, err := convertRevocationBatch(message.GetBatch(), after)
		after = batch.ScannedThrough
		if err != nil {
			return err
		}
		return apply(batch)
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			kind = value
		case "data":
			if data.Len()+len(value)+1 > maxHTTPBodyBytes {
				return &HTTPError{Kind: HTTPInvalidResponse}
			}
			data.WriteString(value)
			data.WriteByte('\n')
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if data.Len() != 0 {
		if err := flush(); err != nil {
			return err
		}
	}
	return io.EOF
}

func decodeRevocationWebSocketHandshakeError(response *http.Response, fallback error) error {
	if response.Body == nil {
		return fallback
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPBodyBytes+1))
	if err != nil || len(data) > maxHTTPBodyBytes {
		return fallback
	}
	var failure v1.ErrorResponse
	if json.Unmarshal(data, &failure) != nil || failure.GetReason() == "" {
		return fallback
	}
	return &HTTPError{Kind: HTTPStatus, StatusCode: response.StatusCode, Code: int(failure.GetCode()), Reason: failure.GetReason(), Message: failure.GetMessage()}
}
