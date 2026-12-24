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

type ProductionS4RevocationFeed struct {
	client    *S2Client
	deviceRef string
}

func NewS4RevocationFeed(client *S2Client, deviceRef string) *ProductionS4RevocationFeed {
	return &ProductionS4RevocationFeed{client: client, deviceRef: deviceRef}
}

type S4RevocationSnapshot struct {
	Events                  []S4RevocationEvent
	ContentID               string
	SnapshotCursor          uint64
	HeadCursor              uint64
	ActiveRevokedPermitIDs  []string
	ActiveRevokedSourceIDs  []string
	ActiveRevokedGrantIDs   []string
	ActiveRevokedDeviceRefs []string
}

type S4RevocationBatch struct {
	Events         []S4RevocationEvent
	ScannedThrough uint64
	Head           uint64
}

func (feed *ProductionS4RevocationFeed) Snapshot(ctx context.Context, contentID string) (snapshot S4RevocationSnapshot, err error) {
	device, err := feed.device(ctx)
	if err != nil {
		return S4RevocationSnapshot{}, err
	}
	defer func() { feed.client.recordDeviceError(device, err) }()
	var out v1.GetRevocationSnapshotResponse
	if err = feed.read(ctx, device, "/v1/s5/revocations/snapshot", v1.S5SnapshotMaxBytes, out.UnmarshalJSON); err != nil {
		return snapshot, err
	}
	batch, err := convertS4RevocationBatch(out.Batch, 0)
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

func (feed *ProductionS4RevocationFeed) read(ctx context.Context, device *v1.RegisteredDevice, path string, limit int64, decode func([]byte) error) error {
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

func s4Snapshot(contentID string, responseSnapshot *v1.S4ContentRevocationSnapshot) (S4RevocationSnapshot, error) {
	if responseSnapshot == nil {
		return S4RevocationSnapshot{}, errInvalidRevocationBatch
	}
	snapshotCursor, err := parseS4FeedCursor(responseSnapshot.GetSnapshotCursor())
	if err != nil {
		return S4RevocationSnapshot{}, err
	}
	headCursor, err := parseS4FeedCursor(responseSnapshot.GetHeadCursor())
	if err != nil || snapshotCursor > headCursor {
		return S4RevocationSnapshot{}, errInvalidRevocationBatch
	}
	if responseSnapshot.GetContentId() != contentID {
		return S4RevocationSnapshot{}, errInvalidRevocationBatch
	}
	return S4RevocationSnapshot{
		ContentID: responseSnapshot.GetContentId(), SnapshotCursor: snapshotCursor, HeadCursor: headCursor,
		ActiveRevokedPermitIDs:  append([]string(nil), responseSnapshot.GetActiveRevokedPermitIds()...),
		ActiveRevokedSourceIDs:  append([]string(nil), responseSnapshot.GetActiveRevokedSourceIds()...),
		ActiveRevokedGrantIDs:   append([]string(nil), responseSnapshot.GetActiveRevokedGrantIds()...),
		ActiveRevokedDeviceRefs: append([]string(nil), responseSnapshot.GetActiveRevokedDeviceRefs()...),
	}, nil
}

func (feed *ProductionS4RevocationFeed) List(ctx context.Context, afterCursor uint64) (batch S4RevocationBatch, err error) {
	device, err := feed.device(ctx)
	if err != nil {
		return S4RevocationBatch{}, err
	}
	defer func() { feed.client.recordDeviceError(device, err) }()
	query := url.Values{"afterCursor": {fmtUint(afterCursor)}}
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
		return convertS4RevocationBatch(out.Batch, afterCursor)
	}
	return batch, err
}

func (feed *ProductionS4RevocationFeed) WatchSSE(ctx context.Context, afterCursor uint64, apply func(S4RevocationBatch) error) (err error) {
	device, err := feed.device(ctx)
	if err != nil {
		return err
	}
	defer func() { feed.client.recordDeviceError(device, err) }()
	path := s4RevocationQuery("/v1/s5/revocations/sse", url.Values{"afterCursor": {strconv.FormatUint(afterCursor, 10)}})
	response, err := feed.client.roundTrip(ctx, http.MethodGet, path, nil, "text/event-stream, application/protojson", device)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "text/event-stream" {
		return &HTTPError{Kind: HTTPInvalidResponse, StatusCode: response.StatusCode}
	}
	return readS4RevocationSSE(response.Body, afterCursor, apply)
}

func (feed *ProductionS4RevocationFeed) WatchWS(ctx context.Context, afterCursor uint64, apply func(S4RevocationBatch) error) (err error) {
	device, err := feed.device(ctx)
	if err != nil {
		return err
	}
	defer func() { feed.client.recordDeviceError(device, err) }()
	path := s4RevocationQuery("/v1/s5/revocations/ws", url.Values{"afterCursor": {strconv.FormatUint(afterCursor, 10)}})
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
			return decodeS4WebSocketHandshakeError(response, err)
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
		parsedBatch, err := convertS4RevocationBatch(frame.GetBatch(), afterCursor)
		afterCursor = parsedBatch.ScannedThrough
		if err != nil {
			return err
		}
		if apply == nil {
			return errors.New("nil S4 revocation batch callback")
		}
		if err := apply(parsedBatch); err != nil {
			return err
		}
	}
}

func (feed *ProductionS4RevocationFeed) device(ctx context.Context) (*v1.RegisteredDevice, error) {
	if feed == nil || feed.client == nil {
		return nil, ErrHelperProtocol
	}
	return feed.client.registeredDevice(ctx, feed.deviceRef)
}

func s4RevocationQuery(path string, query url.Values) string {
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

func parseS4FeedCursor(value string) (uint64, error) {
	cursor, ok := parseS2Cursor(value)
	if !ok {
		return 0, errInvalidRevocationBatch
	}
	return cursor, nil
}

func (b S4RevocationBatch) validate(after uint64, snapshot bool) error {
	wire := v1.S5RevocationBatch{ScannedThroughCursor: fmtUint(b.ScannedThrough), HeadCursor: fmtUint(b.Head)}
	for _, e := range b.Events {
		wire.Events = append(wire.Events, &v1.S5RevocationEvent{Seq: fmtUint(e.Cursor), Domain: e.Domain, SourceKind: e.SourceKind, SourceId: e.SourceID, GrantId: e.GrantID, DeviceRef: e.VisitorDeviceRef, ContentId: e.ContentID, PermitId: e.PermitID, ResourceRef: e.ResourceRef, SpaceId: e.SpaceID, Reason: e.Reason})
	}
	return wire.ValidateAfter(fmtUint(after), snapshot)
}

func convertS4RevocationBatch(batch *v1.S5RevocationBatch, after uint64) (S4RevocationBatch, error) {
	if batch.ValidateAfter(fmtUint(after), false) != nil {
		return S4RevocationBatch{}, errInvalidRevocationBatch
	}
	scanned, _ := parseS2Cursor(batch.ScannedThroughCursor)
	head, _ := parseS2Cursor(batch.HeadCursor)
	out := S4RevocationBatch{ScannedThrough: scanned, Head: head}
	for _, e := range batch.Events {
		seq, _ := parseS2Cursor(e.Seq)
		out.Events = append(out.Events, S4RevocationEvent{Cursor: seq, Domain: e.Domain, SourceKind: e.SourceKind, SourceID: e.SourceId, GrantID: e.GrantId, VisitorDeviceRef: e.DeviceRef, ContentID: e.ContentId, PermitID: e.PermitId, SpaceID: e.SpaceId, ResourceRef: e.ResourceRef, Reason: e.Reason})
	}
	return out, nil
}

func readS4RevocationSSE(body io.Reader, after uint64, apply func(S4RevocationBatch) error) error {
	if apply == nil {
		return errors.New("nil S4 revocation batch callback")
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
			return errors.New("unexpected S4 revocation event")
		}
		var message v1.S5WatchRevocationsResponse
		if err := message.UnmarshalJSON([]byte(strings.TrimSuffix(payload, "\n"))); err != nil {
			return errors.Join(errInvalidRevocationBatch, err)
		}
		batch, err := convertS4RevocationBatch(message.GetBatch(), after)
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

func decodeS4WebSocketHandshakeError(response *http.Response, fallback error) error {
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
