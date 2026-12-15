package v1_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/go-kratos/kratos/v3/middleware"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/gorilla/websocket"
)

type s4RevocationFixture struct {
	v1.S4FileRevocationServiceHTTPServer
}

func (s4RevocationFixture) WatchFileRevocations(_ *v1.WatchFileRevocationsRequest, stream v1.S4FileRevocationService_WatchFileRevocationsServer) error {
	if err := stream.Send(&v1.WatchFileRevocationsResponse{Batch: s4TestFileRevocationBatch()}); err != nil {
		return err
	}
	return v1.ErrorReasonFileClosed("file closed")
}

type s4LegacyRevocationFixture struct {
	v1.S2ControlPlaneServiceHTTPServer
}

func (s4LegacyRevocationFixture) ListRevocations(context.Context, *v1.ListRevocationsRequest) (*v1.ListRevocationsResponse, error) {
	return &v1.ListRevocationsResponse{Batch: s4TestLegacyRevocationBatch()}, nil
}

func (s4LegacyRevocationFixture) WatchRevocations(_ *v1.WatchRevocationsRequest, stream v1.S2RevocationService_WatchRevocationsServer) error {
	if err := stream.Send(&v1.WatchRevocationsResponse{Batch: s4TestLegacyRevocationBatch()}); err != nil {
		return err
	}
	return v1.ErrorReasonFileClosed("S4 details must stay on the file revocation stream")
}

func s4TestFileRevocationBatch() *v1.S4FileRevocationBatch {
	return &v1.S4FileRevocationBatch{
		Events:               []*v1.S4FileRevocationEvent{{Cursor: "9007199254740994", Reason: v1.Reason_REASON_FILE_CLOSED}},
		ScannedThroughCursor: "9007199254740994", HeadCursor: "9007199254740994",
	}
}

func s4TestLegacyRevocationBatch() *v1.RevocationBatch {
	return &v1.RevocationBatch{
		Events: []*v1.RevocationEvent{
			{Cursor: "9007199254740994", PermitId: "legacy", Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED},
			{Cursor: "9007199254740995", PermitId: "legacy-2", Reason: v1.Reason_REASON_FILE_CLOSED},
		},
		ScannedThroughCursor: "9007199254740995", HeadCursor: "9007199254740995",
	}
}

func TestS4RevocationHTTPReasonIsolation(t *testing.T) {
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	v1.RegisterS2ControlPlaneServiceHTTPServer(server, s4LegacyRevocationFixture{})
	v1.RegisterS2RevocationServiceHTTPServer(server, s4LegacyRevocationFixture{})
	v1.RegisterS3SpaceServiceHTTPServer(server, s3ContractService{})
	v1.RegisterS4FileRevocationServiceHTTPServer(server, s4RevocationFixture{})
	for _, operation := range []string{v1.OperationS2ControlPlaneServiceListSpaces, v1.OperationS3SpaceServiceListSpaceRooms} {
		server.Use(operation, func(_ middleware.Handler) middleware.Handler {
			return func(_ context.Context, _ any) (any, error) {
				return nil, v1.ErrorReasonFileClosed("file closed")
			}
		})
	}
	for _, scenario := range []struct {
		path      string
		status    int
		fragments []string
	}{
		{"/v1/s2/revocations?afterCursor=0", http.StatusOK, []string{"REASON_PERMIT_REVOKED"}},
		{"/v1/s2/revocations/sse?afterCursor=0", http.StatusOK, []string{"REASON_PERMIT_REVOKED", "event: error", "REASON_INTERNAL"}},
		{"/v1/s2/spaces", http.StatusInternalServerError, []string{"REASON_INTERNAL"}},
		{"/v1/s2/spaces/space-a/rooms", http.StatusInternalServerError, []string{"REASON_INTERNAL"}},
		{"/v1/s4/fileRevocations/sse?afterCursor=9007199254740993", http.StatusOK, []string{"REASON_FILE_CLOSED", "event: error"}},
	} {
		for _, media := range []string{"application/json", "application/protojson"} {
			request := httptest.NewRequest(http.MethodGet, scenario.path, nil)
			request.Header.Set("Accept", media)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != scenario.status {
				t.Fatalf("%s: %d %s", scenario.path, response.Code, body)
			}
			for _, fragment := range scenario.fragments {
				if !strings.Contains(body, fragment) {
					t.Fatalf("%s: missing %q: %s", scenario.path, fragment, body)
				}
			}
			if strings.HasPrefix(scenario.path, "/v1/s2/") && (strings.Contains(body, "REASON_FILE_") || strings.Contains(body, "REASON_SPACE_MEMBERSHIP_REVOKED")) {
				t.Fatalf("%s leaked a new Reason: %s", scenario.path, body)
			}
		}
	}
	for _, reason := range v1.Reason_value {
		if (reason >= 28) != strings.HasPrefix(v1.Reason_name[reason], "REASON_FILE_") {
			t.Fatalf("Reason %d does not belong to the frozen S4 range", reason)
		}
	}
}

func TestS4RevocationBatchRequiresAllFields(t *testing.T) {
	const path = "/v1/s4/fileRevocations"
	const emptyPage = `{"batch":{"events":[],"scannedThroughCursor":"9007199254740994","headCursor":"9007199254740995"}}`
	const nextPage = `{"batch":{"events":[{"cursor":"9007199254740995"}],"scannedThroughCursor":"9007199254740995","headCursor":"9007199254740995"}}`
	for _, scenario := range []struct {
		name  string
		frame string
		valid bool
	}{
		{"empty advancing page", emptyPage, true},
		{"missing events", strings.Replace(emptyPage, `"events":[],`, "", 1), false},
		{"null events", strings.Replace(emptyPage, `"events":[]`, `"events":null`, 1), false},
		{"incorrectly cased events", strings.Replace(emptyPage, `"events":[]`, `"Events":[]`, 1), false},
		{"missing scanned cursor", strings.Replace(emptyPage, `"scannedThroughCursor":"9007199254740994",`, "", 1), false},
		{"missing head cursor", strings.Replace(emptyPage, `,"headCursor":"9007199254740995"`, "", 1), false},
		{"null head cursor", strings.Replace(emptyPage, `"headCursor":"9007199254740995"`, `"headCursor":null`, 1), false},
		{"missing batch", `{}`, false},
	} {
		for _, media := range []string{"application/json", "application/protojson"} {
			t.Run("REST/"+media+"/"+scenario.name, func(t *testing.T) {
				var requests int
				client, err := khttp.NewClient(t.Context(), khttp.WithEndpoint("https://control.example.test"),
					khttp.WithTransport(s2RoundTripper(func(request *http.Request) (*http.Response, error) {
						requests++
						response := httptest.NewRecorder()
						response.Header().Set("Content-Type", media)
						frame := scenario.frame
						if request.URL.Query().Get("afterCursor") == "9007199254740994" {
							frame = nextPage
						}
						_, _ = response.WriteString(frame)
						return response.Result(), nil
					})))
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				revocations := v1.NewS4FileRevocationServiceHTTPClient(client)
				page, err := revocations.ListFileRevocations(t.Context(), &v1.ListFileRevocationsRequest{AfterCursor: "9007199254740993"})
				if !scenario.valid {
					if err == nil || page != nil || requests != 1 {
						t.Fatalf("invalid batch returned %v, %v after %d requests", page, err, requests)
					}
					return
				}
				cursor := checkS4EmptyRevocationPage(t, page.GetBatch(), err)
				continued, err := revocations.ListFileRevocations(t.Context(), &v1.ListFileRevocationsRequest{AfterCursor: cursor})
				if err != nil || len(continued.GetBatch().GetEvents()) != 1 {
					t.Fatalf("REST continuation = %v, %v", continued, err)
				}
			})
		}
		t.Run("WS/"+scenario.name, func(t *testing.T) {
			page, err := v1.DecodeWatchFileRevocationsWebSocketResponse([]byte(scenario.frame))
			if !scenario.valid {
				if err == nil || page != nil {
					t.Fatalf("invalid batch returned %v, %v", page, err)
				}
				return
			}
			checkS4EmptyRevocationPage(t, page.GetBatch(), err)
			continued, err := v1.DecodeWatchFileRevocationsWebSocketResponse([]byte(nextPage))
			if err != nil || len(continued.GetBatch().GetEvents()) != 1 {
				t.Fatalf("WS continuation = %v, %v", continued, err)
			}
		})
		t.Run("SSE/"+scenario.name, func(t *testing.T) {
			transport := s2RoundTripper(func(request *http.Request) (*http.Response, error) {
				if request.URL.Path != path+"/sse" {
					t.Fatalf("unexpected SSE path %s", request.URL.Path)
				}
				response := httptest.NewRecorder()
				response.Header().Set("Content-Type", "text/event-stream")
				_, _ = response.WriteString("event: message\ndata: " + scenario.frame + "\n\nevent: message\ndata: " + nextPage + "\n\n")
				return response.Result(), nil
			})
			client, err := khttp.NewClient(t.Context(), khttp.WithEndpoint("https://control.example.test"), khttp.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			stream, err := v1.NewS4FileRevocationServiceHTTPClient(client).WatchFileRevocations(t.Context(),
				&v1.WatchFileRevocationsRequest{AfterCursor: "9007199254740993"})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.CloseSend()
			page, err := stream.Recv()
			if !scenario.valid {
				if err == nil || page != nil {
					t.Fatalf("invalid batch returned %v, %v", page, err)
				}
				return
			}
			checkS4EmptyRevocationPage(t, page.GetBatch(), err)
			continued, err := stream.Recv()
			if err != nil || len(continued.GetBatch().GetEvents()) != 1 {
				t.Fatalf("SSE continuation = %v, %v", continued, err)
			}
		})
	}
}

func checkS4EmptyRevocationPage(t *testing.T, page *v1.S4FileRevocationBatch, err error) string {
	t.Helper()
	if err != nil || len(page.GetEvents()) != 0 || page.GetScannedThroughCursor() != "9007199254740994" ||
		page.GetHeadCursor() != "9007199254740995" {
		t.Fatalf("empty advancing batch = %v, %v", page, err)
	}
	return page.GetScannedThroughCursor()
}

func TestS4RevocationWebSocketWire(t *testing.T) {
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	authorize := func(ctx context.Context, request *http.Request) (context.Context, error) {
		if request.Header.Get("Authorization") != "EverNet-S2 fixture" {
			return nil, v1.ErrorReasonDeviceAuthRequired("device signature required")
		}
		return ctx, nil
	}
	v1.RegisterS4RevocationsWebSocket(server, authorize,
		func(request *v1.WatchFileRevocationsWebSocketRequest, stream v1.S4RevocationsWebSocketStream) error {
			if request.GetAfterCursor() != "9007199254740993" {
				return v1.ErrorReasonRevocationCursorInvalid("wrong cursor")
			}
			if err := stream.Send(s4TestFileRevocationBatch()); err != nil {
				return err
			}
			return v1.ErrorReasonFileClosed("file closed")
		})
	v1.RegisterS2RevocationsWebSocket(server, authorize,
		func(_ *v1.WatchRevocationsWebSocketRequest, stream v1.S2RevocationsWebSocketStream) error {
			if err := stream.Send(s4TestLegacyRevocationBatch()); err != nil {
				return err
			}
			return v1.ErrorReasonFileClosed("S4 details must stay on the file revocation stream")
		})
	listener := &s4PipeListener{connections: make(chan net.Conn), closed: make(chan struct{})}
	httpServer := &http.Server{Handler: server}
	go httpServer.Serve(listener)
	t.Cleanup(func() { httpServer.Close() })
	dialer := websocket.Dialer{HandshakeTimeout: time.Second, NetDialContext: listener.dial}
	for _, scenario := range []struct{ path, message, terminal string }{
		{v1.S4RevocationsWebSocketPath, "REASON_FILE_CLOSED", "REASON_FILE_CLOSED"},
		{v1.S2RevocationsWebSocketPath, "REASON_PERMIT_REVOKED", "REASON_INTERNAL"},
	} {
		address := "ws://control.example.test" + scenario.path + "?afterCursor=9007199254740993"
		denied, response, err := dialer.DialContext(t.Context(), address, nil)
		if err == nil || denied != nil || response == nil || response.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unsigned upgrade was not rejected: %v %v", response, err)
		}
		response.Body.Close()
		conn, _, err := dialer.DialContext(t.Context(), address, http.Header{"Authorization": {"EverNet-S2 fixture"}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(time.Second))
		for index, reason := range []string{scenario.message, scenario.terminal} {
			kind, data, err := conn.ReadMessage()
			if err != nil || kind != websocket.TextMessage || !strings.Contains(string(data), reason) {
				t.Fatalf("%s frame %d: %s, %v", scenario.path, index, data, err)
			}
			if scenario.path == v1.S4RevocationsWebSocketPath {
				response, err := v1.DecodeWatchFileRevocationsWebSocketResponse(data)
				if err != nil || (index == 0 && response.GetBatch().GetHeadCursor() != "9007199254740994") || (index == 1 && response.GetError().GetReason() != reason) {
					t.Fatalf("invalid structured outcome: %s, %v", data, err)
				}
			} else if strings.Contains(string(data), "REASON_FILE_") || strings.Contains(string(data), "REASON_SPACE_MEMBERSHIP_REVOKED") {
				t.Fatalf("S2 WebSocket leaked a new Reason: %s", data)
			}
		}
		if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
			t.Fatalf("%s did not close normally: %v", scenario.path, err)
		}
	}
	for _, invalid := range []string{`{}`, `{"batch":null}`, `{"batch":null,"error":{"reason":"REASON_FILE_CLOSED"}}`, `{"batch":{},"error":{}}`} {
		if _, err := v1.DecodeWatchFileRevocationsWebSocketResponse([]byte(invalid)); err == nil {
			t.Fatalf("accepted invalid S4 WebSocket frame: %s", invalid)
		}
	}
}

type s4PipeListener struct {
	connections chan net.Conn
	closed      chan struct{}
	once        sync.Once
}

func (listener *s4PipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-listener.connections:
		return conn, nil
	case <-listener.closed:
		return nil, net.ErrClosed
	}
}

func (listener *s4PipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (listener *s4PipeListener) Close() error {
	listener.once.Do(func() { close(listener.closed) })
	return nil
}

func (listener *s4PipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case listener.connections <- server:
		return client, nil
	case <-ctx.Done():
		client.Close()
		server.Close()
		return nil, ctx.Err()
	}
}
