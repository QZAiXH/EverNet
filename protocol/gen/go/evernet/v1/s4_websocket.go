package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/encoding/protojson"
)

type S4RevocationsWebSocketStream interface {
	Context() context.Context
	Send(*S4FileRevocationBatch) error
}

func RegisterS4RevocationsWebSocket(
	server *khttp.Server,
	authorize func(context.Context, *http.Request) (context.Context, error),
	watch func(*WatchFileRevocationsWebSocketRequest, S4RevocationsWebSocketStream) error,
) {
	if authorize == nil || watch == nil {
		panic("S4 revocation WebSocket requires authorization and watch handlers")
	}
	upgrader := websocket.Upgrader{HandshakeTimeout: websocketWriteTimeout, Error: writeWebSocketUpgradeError}
	server.Route("/").GET(S4RevocationsWebSocketPath, func(ctx khttp.Context) error {
		request := ctx.Request()
		query, err := url.ParseQuery(request.URL.RawQuery)
		cursors := query["afterCursor"]
		if err != nil || len(query) != 1 || len(cursors) != 1 || !validWebSocketCursor(cursors[0]) {
			return ErrorReasonRevocationCursorInvalid("invalid afterCursor")
		}
		authorized, err := authorize(request.Context(), request)
		if err != nil {
			return publicS4WebSocketError(err)
		}
		if authorized == nil {
			return ErrorReasonInternal("file revocation stream failed")
		}
		conn, err := upgrader.Upgrade(ctx.Response(), request, nil)
		if err != nil {
			return nil
		}
		defer conn.Close()
		streamContext, cancel := context.WithCancelCause(context.WithoutCancel(authorized))
		defer cancel(nil)
		clientFrameError := ErrorReasonInvalidRequest("file revocation stream accepts no client application frames")
		go func() {
			_, _, err := conn.NextReader()
			if err == nil {
				err = clientFrameError
			}
			cancel(err)
		}()
		stream := &s4RevocationsWebSocketStream{context: streamContext, conn: conn}
		err = watch(&WatchFileRevocationsWebSocketRequest{AfterCursor: cursors[0]}, stream)
		if cause := context.Cause(streamContext); cause != nil {
			if cause != clientFrameError {
				return nil
			}
			err = cause
		}
		if err != nil {
			failure := publicS4WebSocketError(err)
			_ = stream.write(&WatchFileRevocationsWebSocketResponse{Outcome: &WatchFileRevocationsWebSocketResponse_Error{
				Error: &ErrorResponse{Code: failure.Code, Reason: failure.Reason, Message: failure.Message, Metadata: failure.Metadata},
			}})
		}
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(websocketWriteTimeout))
		return nil
	})
}

func publicS4WebSocketError(err error) *kerrors.Error {
	failure := kerrors.FromError(err)
	if Reason_value[failure.Reason] == 0 {
		return ErrorReasonInternal("file revocation stream failed")
	}
	return failure
}

type s4RevocationsWebSocketStream struct {
	context context.Context
	conn    *websocket.Conn
}

func (stream *s4RevocationsWebSocketStream) Context() context.Context { return stream.context }

func (stream *s4RevocationsWebSocketStream) Send(batch *S4FileRevocationBatch) error {
	if err := stream.context.Err(); err != nil {
		return err
	}
	if batch == nil {
		return ErrorReasonInternal("missing file revocation batch")
	}
	return stream.write(&WatchFileRevocationsWebSocketResponse{Outcome: &WatchFileRevocationsWebSocketResponse_Batch{Batch: batch}})
}

func (stream *s4RevocationsWebSocketStream) write(message *WatchFileRevocationsWebSocketResponse) error {
	data, err := marshalHTTPJSON.Marshal(message)
	if err != nil {
		return err
	}
	if len(data) > S4PageMaxBytes {
		return ErrorReasonRevocationNotCaughtUp("file revocation frame exceeds byte limit")
	}
	if err := stream.conn.SetWriteDeadline(time.Now().Add(websocketWriteTimeout)); err != nil {
		return err
	}
	return stream.conn.WriteMessage(websocket.TextMessage, data)
}

func DecodeWatchFileRevocationsWebSocketResponse(data []byte) (*WatchFileRevocationsWebSocketResponse, error) {
	if len(data) > S4PageMaxBytes {
		return nil, ErrS4PageTooLarge
	}
	var branches map[string]json.RawMessage
	if err := json.Unmarshal(data, &branches); err != nil {
		return nil, err
	}
	if len(branches) != 1 {
		return nil, ErrorReasonInvalidRequest("file revocation WebSocket frame requires one outcome")
	}
	var response WatchFileRevocationsWebSocketResponse
	if err := protojson.Unmarshal(data, &response); err != nil {
		return nil, err
	}
	if response.GetBatch() == nil && response.GetError() == nil {
		return nil, ErrorReasonInvalidRequest("file revocation WebSocket frame requires one outcome")
	}
	if batch := response.GetBatch(); batch != nil {
		if err := validateS4RevocationBatch(data, batch); err != nil {
			return nil, err
		}
	}
	return &response, nil
}
