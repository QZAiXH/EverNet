package v1_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/gorilla/websocket"
)

func TestS2WebSocketContract(t *testing.T) {
	const basePath = "/v1/s5/revocations/ws"
	const query = "?afterCursor=" + contractCursor
	const terminal = `{"error":{"code":403,"reason":"REASON_DEVICE_REVOKED","message":"test device revoked","metadata":{"deviceRef":"provider-device-1"}}}`
	type authenticatedProvider struct{}
	server := khttp.NewServer()
	v1.RegisterUnifiedRevocationsWebSocket(server,
		func(ctx context.Context, request *http.Request) (context.Context, error) {
			if request.Header.Get("Authorization") != "test-device-signature" {
				return nil, v1.ErrorReasonDeviceAuthRequired("missing device signature")
			}
			if request.RequestURI != basePath+query {
				return nil, v1.ErrorReasonDeviceAuthInvalid("unexpected signed request target")
			}
			return context.WithValue(ctx, authenticatedProvider{}, "provider-device-1"), nil
		},
		func(request *v1.S5WatchRevocationsWebSocketRequest, stream v1.UnifiedRevocationsWebSocketStream) error {
			provider, _ := stream.Context().Value(authenticatedProvider{}).(string)
			if request.GetAfterCursor() != contractCursor || provider != "provider-device-1" {
				return v1.ErrorReasonInternal("invalid subscription context")
			}
			if err := stream.Send(contractBatch()); err != nil {
				return err
			}
			return v1.ErrorReasonDeviceRevoked("test device revoked").WithMetadata(map[string]string{"deviceRef": provider})
		},
	)
	dialer, address := s2WebSocketTestDialer(t, server)
	headers := http.Header{"Authorization": {"test-device-signature"}}

	for _, tt := range []struct {
		name, query, body string
		headers           http.Header
		status            int
	}{
		{"unauthenticated", query, `{"code":401,"reason":"REASON_DEVICE_AUTH_REQUIRED","message":"missing device signature"}`, nil, 401},
		{"invalid signature", "?afterCursor=0", `{"code":401,"reason":"REASON_DEVICE_AUTH_INVALID","message":"unexpected signed request target"}`, headers, 401},
		{"missing cursor", "", `{"code":400,"reason":"REASON_REVOCATION_CURSOR_INVALID","message":"invalid afterCursor"}`, headers, 400},
		{"duplicate cursor", query + "&afterCursor=0", `{"code":400,"reason":"REASON_REVOCATION_CURSOR_INVALID","message":"invalid afterCursor"}`, headers, 400},
		{"noncanonical cursor", "?afterCursor=01", `{"code":400,"reason":"REASON_REVOCATION_CURSOR_INVALID","message":"invalid afterCursor"}`, headers, 400},
		{"overflowed cursor", "?afterCursor=18446744073709551616", `{"code":400,"reason":"REASON_REVOCATION_CURSOR_INVALID","message":"invalid afterCursor"}`, headers, 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn, response, err := dialer.Dial(address+tt.query, tt.headers)
			if conn != nil {
				conn.Close()
				t.Fatal("unexpected upgrade")
			}
			if err == nil || response == nil || response.StatusCode != tt.status {
				t.Fatalf("expected HTTP %d before upgrade, got %v (%v)", tt.status, response, err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			assertJSON(t, string(body), tt.body)
		})
	}

	t.Run("signed query only and terminal error", func(t *testing.T) {
		streamHeaders := headers.Clone()
		streamHeaders.Set("Accept", "application/protobuf")
		conn, _, err := dialer.Dial(address+query, streamHeaders)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			`{"batch":{"events":[],"scannedThroughCursor":"9007199254740994","headCursor":"9007199254740995"}}`,
			terminal,
		} {
			kind, data, err := conn.ReadMessage()
			if err != nil || kind != websocket.TextMessage {
				t.Fatalf("expected JSON text frame, got kind %d and error %v", kind, err)
			}
			assertJSON(t, string(data), want)
			if _, err := v1.DecodeS5WatchRevocationsWebSocketResponse(data); err != nil {
				t.Fatal(err)
			}
		}
		if _, data, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
			t.Fatalf("expected close after the structured error, got %s (%v)", data, err)
		}
	})
}

func TestS2WebSocketRejectsClientApplicationFrames(t *testing.T) {
	server := khttp.NewServer()
	v1.RegisterUnifiedRevocationsWebSocket(server,
		func(ctx context.Context, _ *http.Request) (context.Context, error) { return ctx, nil },
		func(_ *v1.S5WatchRevocationsWebSocketRequest, stream v1.UnifiedRevocationsWebSocketStream) error {
			<-stream.Context().Done()
			return stream.Context().Err()
		},
	)
	dialer, address := s2WebSocketTestDialer(t, server)
	conn, _, err := dialer.Dial(address+"?afterCursor=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"afterCursor":"1"}`)); err != nil {
		t.Fatal(err)
	}
	kind, data, err := conn.ReadMessage()
	if err != nil || kind != websocket.TextMessage {
		t.Fatalf("expected JSON text frame, got kind %d and error %v", kind, err)
	}
	assertJSON(t, string(data), `{"error":{"code":400,"reason":"REASON_INVALID_REQUEST","message":"revocation stream accepts no client application frames","metadata":{}}}`)
	if _, data, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("expected close after rejecting the client frame, got %s (%v)", data, err)
	}
}

func s2WebSocketTestDialer(t *testing.T, handler http.Handler) (websocket.Dialer, string) {
	t.Helper()
	endpoint := httptest.NewTestServer(t, handler)
	transport := endpoint.Client().Transport.(*http.Transport)
	dialer := websocket.Dialer{NetDialContext: transport.DialContext, HandshakeTimeout: 3 * time.Second}
	return dialer, "ws" + strings.TrimPrefix(endpoint.URL, "http") + "/v1/s5/revocations/ws"
}

func TestS2WebSocketResponseRejectsInvalidOutcomes(t *testing.T) {
	for _, data := range []string{
		`{}`,
		`{"batch":null}`,
		`{"batch":{},"error":{}}`,
		`{"batch":null,"error":{}}`,
		`{"batch":{},"batch":{}}`,
		`{"batch":{},"unknown":true}`,
	} {
		if _, err := v1.DecodeS5WatchRevocationsWebSocketResponse([]byte(data)); err == nil {
			t.Errorf("accepted invalid frame %s", data)
		}
	}
}
