package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/encoding/protojson"
)

const S2RevocationsWebSocketPath = "/v1/s2/revocations/ws"

const websocketWriteTimeout = 5 * time.Second

type S2RevocationsWebSocketStream interface {
	Context() context.Context
	Send(*RevocationBatch) error
}

func RegisterS2RevocationsWebSocket(
	server *khttp.Server,
	authorize func(context.Context, *http.Request) (context.Context, error),
	watch func(*WatchRevocationsWebSocketRequest, S2RevocationsWebSocketStream) error,
) {
	if authorize == nil || watch == nil {
		panic("S2 revocation WebSocket requires authorization and watch handlers")
	}
	upgrader := websocket.Upgrader{HandshakeTimeout: websocketWriteTimeout, Error: writeWebSocketUpgradeError}
	server.Route("/").GET(S2RevocationsWebSocketPath, func(ctx khttp.Context) error {
		request := ctx.Request()
		query, err := url.ParseQuery(request.URL.RawQuery)
		cursors := query["afterCursor"]
		if err != nil || len(query) != 1 || len(cursors) != 1 || !validWebSocketCursor(cursors[0]) {
			return ErrorReasonRevocationCursorInvalid("invalid afterCursor")
		}
		authorized, err := authorize(request.Context(), request)
		if err != nil {
			return publicWebSocketError(err)
		}
		if authorized == nil {
			return ErrorReasonInternal("revocation stream failed")
		}
		conn, err := upgrader.Upgrade(ctx.Response(), request, nil)
		if err != nil {
			return nil
		}
		defer conn.Close()
		streamContext, cancel := context.WithCancelCause(context.WithoutCancel(authorized))
		defer cancel(nil)
		clientFrameError := ErrorReasonInvalidRequest("revocation stream accepts no client application frames")
		go func() {
			_, _, err := conn.NextReader()
			if err == nil {
				err = clientFrameError
			}
			cancel(err)
		}()
		stream := &s2RevocationsWebSocketStream{context: streamContext, conn: conn}
		err = watch(&WatchRevocationsWebSocketRequest{AfterCursor: cursors[0]}, stream)
		if cause := context.Cause(streamContext); cause != nil {
			if cause != clientFrameError {
				return nil
			}
			err = cause
		}
		if err != nil {
			failure := publicWebSocketError(err)
			_ = stream.write(&WatchRevocationsWebSocketResponse{Outcome: &WatchRevocationsWebSocketResponse_Error{
				Error: &ErrorResponse{Code: failure.Code, Reason: failure.Reason, Message: failure.Message, Metadata: failure.Metadata},
			}})
		}
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(websocketWriteTimeout))
		return nil
	})
}

func validWebSocketCursor(cursor string) bool {
	value, err := strconv.ParseUint(cursor, 10, 64)
	return err == nil && strconv.FormatUint(value, 10) == cursor
}

func publicWebSocketError(err error) *kerrors.Error {
	failure := kerrors.FromError(err)
	reason := Reason(Reason_value[failure.Reason])
	if reason == Reason_REASON_UNSPECIFIED {
		return ErrorReasonInternal("revocation stream failed")
	}
	if legacy := LegacyRevocationReason(reason); legacy != reason {
		failure = kerrors.Clone(failure)
		failure.Reason = legacy.String()
	}
	return failure
}

func writeWebSocketUpgradeError(writer http.ResponseWriter, request *http.Request, status int, _ error) {
	failure := ErrorReasonInvalidRequest("invalid WebSocket upgrade")
	switch status {
	case http.StatusForbidden:
		failure = ErrorReasonForbidden("WebSocket upgrade forbidden")
	case http.StatusInternalServerError:
		failure = ErrorReasonInternal("WebSocket upgrade failed")
	}
	khttp.DefaultErrorEncoder(writer, request, failure)
}

type s2RevocationsWebSocketStream struct {
	context context.Context
	conn    *websocket.Conn
}

func (stream *s2RevocationsWebSocketStream) Context() context.Context { return stream.context }

func (stream *s2RevocationsWebSocketStream) Send(batch *RevocationBatch) error {
	if err := stream.context.Err(); err != nil {
		return err
	}
	if batch == nil {
		return ErrorReasonInternal("missing revocation batch")
	}
	return stream.write(&WatchRevocationsWebSocketResponse{Outcome: &WatchRevocationsWebSocketResponse_Batch{Batch: batch}})
}

func (stream *s2RevocationsWebSocketStream) write(message *WatchRevocationsWebSocketResponse) error {
	data, err := marshalHTTPJSON.Marshal(message)
	if err != nil {
		return err
	}
	if err := stream.conn.SetWriteDeadline(time.Now().Add(websocketWriteTimeout)); err != nil {
		return err
	}
	return stream.conn.WriteMessage(websocket.TextMessage, data)
}

func DecodeWatchRevocationsWebSocketResponse(data []byte) (*WatchRevocationsWebSocketResponse, error) {
	var branches map[string]json.RawMessage
	if err := json.Unmarshal(data, &branches); err != nil {
		return nil, err
	}
	if len(branches) != 1 {
		return nil, fmt.Errorf("revocation WebSocket message must contain exactly one outcome")
	}
	var response WatchRevocationsWebSocketResponse
	if err := protojson.Unmarshal(data, &response); err != nil {
		return nil, err
	}
	if response.GetOutcome() == nil {
		return nil, fmt.Errorf("revocation WebSocket message is missing its outcome")
	}
	return &response, nil
}
