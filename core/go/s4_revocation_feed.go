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

// ProductionS4RevocationFeed is the authenticated client for the independent
// S4 file revocation stream. It deliberately does not share S2 revocation
// response types or endpoints.
type ProductionS4RevocationFeed struct {
	client    *S2Client
	deviceRef string
}

func NewS4RevocationFeed(client *S2Client, deviceRef string) *ProductionS4RevocationFeed {
	return &ProductionS4RevocationFeed{client: client, deviceRef: deviceRef}
}

type S4RevocationSnapshot struct {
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
	path := "/v1/s4/fileContents/" + url.PathEscape(contentID) + "/revocationSnapshot"
	response, err := feed.client.roundTrip(ctx, http.MethodGet, path, nil, "application/protojson", device)
	if err != nil {
		return S4RevocationSnapshot{}, err
	}
	defer response.Body.Close()
	var output v1.GetContentRevocationSnapshotResponse
	if err := v1.ReadS4Page(response.Body, &output); err != nil {
		return S4RevocationSnapshot{}, &HTTPError{Kind: HTTPInvalidResponse, StatusCode: response.StatusCode, cause: err}
	}
	return s4Snapshot(contentID, output.GetSnapshot())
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
	query := url.Values{"afterCursor": {strconv.FormatUint(afterCursor, 10)}, "limit": {"100"}}
	response, err := feed.client.roundTrip(ctx, http.MethodGet, s4RevocationQuery("/v1/s4/fileRevocations", query), nil, "application/protojson", device)
	if err != nil {
		return S4RevocationBatch{}, err
	}
	defer response.Body.Close()
	var output v1.ListFileRevocationsResponse
	if err := v1.ReadS4Page(response.Body, &output); err != nil {
		return S4RevocationBatch{}, &HTTPError{Kind: HTTPInvalidResponse, StatusCode: response.StatusCode, cause: err}
	}
	return convertS4RevocationBatch(output.GetBatch())
}

func (feed *ProductionS4RevocationFeed) WatchSSE(ctx context.Context, afterCursor uint64, apply func(S4RevocationBatch) error) (err error) {
	device, err := feed.device(ctx)
	if err != nil {
		return err
	}
	defer func() { feed.client.recordDeviceError(device, err) }()
	path := s4RevocationQuery("/v1/s4/fileRevocations/sse", url.Values{"afterCursor": {strconv.FormatUint(afterCursor, 10)}})
	response, err := feed.client.roundTrip(ctx, http.MethodGet, path, nil, "text/event-stream, application/protojson", device)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "text/event-stream" {
		return &HTTPError{Kind: HTTPInvalidResponse, StatusCode: response.StatusCode}
	}
	return readS4RevocationSSE(response.Body, apply)
}

func (feed *ProductionS4RevocationFeed) WatchWS(ctx context.Context, afterCursor uint64, apply func(S4RevocationBatch) error) (err error) {
	device, err := feed.device(ctx)
	if err != nil {
		return err
	}
	defer func() { feed.client.recordDeviceError(device, err) }()
	path := s4RevocationQuery("/v1/s4/fileRevocations/ws", url.Values{"afterCursor": {strconv.FormatUint(afterCursor, 10)}})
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
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) == websocket.StatusNormalClosure || ctx.Err() != nil {
				return io.EOF
			}
			return err
		}
		frame, err := v1.DecodeWatchFileRevocationsWebSocketResponse(data)
		if err != nil {
			return err
		}
		if failure := frame.GetError(); failure != nil {
			return &HTTPError{Kind: HTTPStatus, StatusCode: http.StatusForbidden, Code: int(failure.GetCode()), Reason: failure.GetReason(), Message: failure.GetMessage()}
		}
		parsedBatch, err := convertS4RevocationBatch(frame.GetBatch())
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

func (feed *ProductionS4RevocationFeed) GetContentRevocationSnapshot(ctx context.Context, contentID string) (S4RevocationSnapshot, error) {
	return feed.Snapshot(ctx, contentID)
}
func (feed *ProductionS4RevocationFeed) ListFileRevocations(ctx context.Context, afterCursor uint64) (S4RevocationBatch, error) {
	return feed.List(ctx, afterCursor)
}
func (feed *ProductionS4RevocationFeed) WatchFileRevocations(ctx context.Context, afterCursor uint64, apply func(S4RevocationBatch) error) error {
	return feed.WatchSSE(ctx, afterCursor, apply)
}
func (feed *ProductionS4RevocationFeed) WatchFileRevocationsWebSocket(ctx context.Context, afterCursor uint64, apply func(S4RevocationBatch) error) error {
	return feed.WatchWS(ctx, afterCursor, apply)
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

func convertS4RevocationBatch(batch *v1.S4FileRevocationBatch) (S4RevocationBatch, error) {
	if batch == nil {
		return S4RevocationBatch{}, errInvalidRevocationBatch
	}
	scanned, err := parseS4FeedCursor(batch.GetScannedThroughCursor())
	if err != nil {
		return S4RevocationBatch{}, err
	}
	head, err := parseS4FeedCursor(batch.GetHeadCursor())
	if err != nil || scanned > head {
		return S4RevocationBatch{}, errInvalidRevocationBatch
	}
	out := S4RevocationBatch{ScannedThrough: scanned, Head: head, Events: make([]S4RevocationEvent, 0, len(batch.GetEvents()))}
	previous := uint64(0)
	for index, event := range batch.GetEvents() {
		if event == nil {
			return S4RevocationBatch{}, errInvalidRevocationBatch
		}
		cursor, err := parseS4FeedCursor(event.GetCursor())
		if err != nil || cursor > scanned || (index > 0 && cursor <= previous) {
			return S4RevocationBatch{}, errInvalidRevocationBatch
		}
		previous = cursor
		out.Events = append(out.Events, S4RevocationEvent{
			Cursor: cursor, ContentID: event.GetContentId(), PermitID: event.GetPermitId(),
			SourceID: event.GetSourceId(), GrantID: event.GetGrantId(), VisitorDeviceRef: event.GetVisitorDeviceRef(),
		})
	}
	return out, nil
}

func readS4RevocationSSE(body io.Reader, apply func(S4RevocationBatch) error) error {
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
		var message v1.WatchFileRevocationsResponse
		if err := protojson.Unmarshal([]byte(payload), &message); err != nil {
			return &HTTPError{Kind: HTTPInvalidResponse, cause: err}
		}
		batch, err := convertS4RevocationBatch(message.GetBatch())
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
