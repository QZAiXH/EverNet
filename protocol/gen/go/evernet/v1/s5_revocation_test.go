package v1_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	s5BeforeRevocation = "9007199254740993"
	s5RevokedCursor    = "9007199254740994"
	s5OtherCursor      = "9007199254740995"
	s5RevocationHead   = "9007199254740996"
	s5EmptyBatch       = `{"events":[],"scannedThroughCursor":"9007199254740996","headCursor":"9007199254740996"}`
)

type s5Revocations struct {
	v1.UnifiedRevocationServiceHTTPServer
}

type s5ProviderContextKey struct{}

func (s5Revocations) S5ListRevocations(ctx context.Context, request *v1.S5ListRevocationsRequest) (*v1.S5ListRevocationsResponse, error) {
	return &v1.S5ListRevocationsResponse{Batch: visibleBatch(ctx, request.GetAfterCursor())}, nil
}

func (s5Revocations) S5WatchRevocations(request *v1.S5WatchRevocationsRequest, stream v1.UnifiedRevocationService_S5WatchRevocationsServer) error {
	batch := visibleBatch(stream.Context(), request.GetAfterCursor())
	if err := stream.Send(&v1.S5WatchRevocationsResponse{Batch: batch}); err != nil {
		return err
	}
	if err := stream.Send(&v1.S5WatchRevocationsResponse{Batch: visibleBatch(stream.Context(), batch.GetScannedThroughCursor())}); err != nil {
		return err
	}
	return v1.ErrorReasonSpaceMembershipRevoked("membership revoked")
}

func visibleBatch(ctx context.Context, after string) *v1.S5RevocationBatch {
	batch := &v1.S5RevocationBatch{ScannedThroughCursor: s5RevocationHead, HeadCursor: s5RevocationHead}
	if after != s5BeforeRevocation {
		return batch
	}
	batch.ScannedThroughCursor = s5OtherCursor
	provider, _ := ctx.Value(s5ProviderContextKey{}).(string)
	if provider == "provider-a" {
		batch.Events = []*v1.S5RevocationEvent{
			{Seq: s5RevokedCursor, Domain: "network", SourceKind: "space_service", SourceId: "s", SpaceId: "space", DeviceRef: "d", Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED},
			{Seq: s5OtherCursor, Domain: "file", SourceKind: "private_file", SourceId: "f", GrantId: "g", DeviceRef: "d", ContentId: strings.Repeat("a", 64), Reason: v1.Reason_REASON_GRANT_REVOKED},
		}
	}
	return batch
}

func TestS5RevocationVisibility(t *testing.T) {
	if reason := v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED; reason != 27 ||
		!v1.IsReasonSpaceMembershipRevoked(v1.ErrorReasonSpaceMembershipRevoked("membership revoked")) ||
		kerrors.FromError(v1.ErrorReasonSpaceMembershipRevoked("membership revoked")).Code != http.StatusGone {
		t.Fatalf("membership revocation reason = %v", reason)
	}
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	for _, operation := range []string{v1.OperationUnifiedRevocationServiceS5ListRevocations, v1.OperationUnifiedRevocationServiceS5WatchRevocations} {
		server.Use(operation, func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, request any) (any, error) {
				raw, _ := khttp.RequestFromServerContext(ctx)
				return next(context.WithValue(ctx, s5ProviderContextKey{}, raw.Header.Get("Authorization")), request)
			}
		})
	}
	v1.RegisterUnifiedRevocationServiceHTTPServer(server, s5Revocations{})
	membershipRevoked := v1.ErrorReasonSpaceMembershipRevoked("membership revoked")
	v1.RegisterUnifiedRevocationsWebSocket(server,
		func(ctx context.Context, request *http.Request) (context.Context, error) {
			if request.Header.Get("Authorization") == "revoked-provider" {
				return nil, fmt.Errorf("authorize subscription: %w", membershipRevoked)
			}
			return context.WithValue(ctx, s5ProviderContextKey{}, request.Header.Get("Authorization")), nil
		},
		func(request *v1.S5WatchRevocationsWebSocketRequest, stream v1.UnifiedRevocationsWebSocketStream) error {
			batch := visibleBatch(stream.Context(), request.GetAfterCursor())
			if err := stream.Send(batch); err != nil {
				return err
			}
			if err := stream.Send(visibleBatch(stream.Context(), batch.GetScannedThroughCursor())); err != nil {
				return err
			}
			return membershipRevoked
		})
	dialer, address := s2WebSocketTestDialer(t, server)
	t.Run("handshake membership revocation", func(t *testing.T) {
		conn, response, err := dialer.Dial(address+"?afterCursor="+s5BeforeRevocation,
			http.Header{"Authorization": {"revoked-provider"}})
		if conn != nil {
			conn.Close()
			t.Fatal("unexpected upgrade")
		}
		if err == nil || response == nil {
			t.Fatalf("expected HTTP error before upgrade, got %v (%v)", response, err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if response.StatusCode != http.StatusGone || err != nil {
			t.Fatalf("HTTP status %d, error %v", response.StatusCode, err)
		}
		assertS5Error(t, string(body), http.StatusGone, "REASON_SPACE_MEMBERSHIP_REVOKED", "membership revoked")
	})
	for _, provider := range []struct{ name, events string }{
		{"provider-a", `{"seq":"9007199254740994","domain":"network","sourceKind":"space_service","sourceId":"s","grantId":"","deviceRef":"d","contentId":"","reason":"REASON_SPACE_MEMBERSHIP_REVOKED","permitId":"","resourceRef":"","spaceId":"space"},
  {"seq":"9007199254740995","domain":"file","sourceKind":"private_file","sourceId":"f","grantId":"g","deviceRef":"d","contentId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","reason":"REASON_GRANT_REVOKED","permitId":"","resourceRef":"","spaceId":""}`},
		{"provider-b", ""},
	} {
		t.Run(provider.name, func(t *testing.T) {
			query := "?afterCursor=" + s5BeforeRevocation
			expected := `{"batch":{"events":[` + provider.events + `],"scannedThroughCursor":"9007199254740995","headCursor":"9007199254740996"}}`
			request := httptest.NewRequest(http.MethodGet, "/v1/s5/revocations"+query, nil)
			request.Header.Set("Authorization", provider.name)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("REST got %d: %s", response.Code, response.Body)
			}
			assertJSON(t, response.Body.String(), expected)

			request = httptest.NewRequest(http.MethodGet, "/v1/s5/revocations/sse"+query, nil)
			request.Header.Set("Authorization", provider.name)
			response = httptest.NewRecorder()
			server.ServeHTTP(response, request)
			var frames []string
			for line := range strings.SplitSeq(response.Body.String(), "\n") {
				if data, found := strings.CutPrefix(line, "data:"); found {
					frames = append(frames, data)
				}
			}
			heartbeat := `{"batch":` + s5EmptyBatch + `}`
			if response.Code != http.StatusOK || len(frames) != 3 || !strings.Contains(response.Body.String(), "event: error") {
				t.Fatalf("unexpected SSE response: %d %q", response.Code, response.Body.String())
			}
			assertJSON(t, frames[0], expected)
			assertJSON(t, frames[1], heartbeat)
			assertS5Error(t, frames[2], 410, "REASON_SPACE_MEMBERSHIP_REVOKED", "membership revoked")

			conn, _, err := dialer.Dial(address+query, http.Header{"Authorization": {provider.name}})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			for index := range 3 {
				kind, data, err := conn.ReadMessage()
				if err != nil || kind != websocket.TextMessage {
					t.Fatalf("WS frame %d: got %d %q (%v)", index, kind, data, err)
				}
				switch index {
				case 0:
					assertJSON(t, string(data), expected)
				case 1:
					assertJSON(t, string(data), heartbeat)
				case 2:
					assertJSON(t, string(data), `{"error":{"code":410,"reason":"REASON_SPACE_MEMBERSHIP_REVOKED","message":"membership revoked","metadata":{}}}`)
				}
			}
		})
	}
	if !v1.IsReasonSpaceMembershipRevoked(membershipRevoked) {
		t.Fatalf("response changed the original error: %v", membershipRevoked)
	}
}

func TestS5RevocationErrors(t *testing.T) {
	for _, scenario := range []struct {
		err             *kerrors.Error
		code            int
		reason, message string
	}{
		{v1.ErrorReasonForbidden("space owner required"), 403, "REASON_FORBIDDEN", "space owner required"},
		{v1.ErrorReasonSourceRevoked("source revoked"), 410, "REASON_SOURCE_REVOKED", "source revoked"},
		{v1.ErrorReasonGrantRevoked("grant revoked"), 410, "REASON_GRANT_REVOKED", "grant revoked"},
		{v1.ErrorReasonPermitRevoked("permit revoked"), 410, "REASON_PERMIT_REVOKED", "permit revoked"},
	} {
		request := httptest.NewRequest(http.MethodGet, "/v1/s5/revocations?afterCursor=0", nil)
		response := httptest.NewRecorder()
		khttp.DefaultErrorEncoder(response, request, scenario.err)
		body, err := io.ReadAll(response.Body)
		if response.Code != scenario.code || err != nil {
			t.Fatalf("HTTP status %d, error %v", response.Code, err)
		}
		assertS5Error(t, string(body), scenario.code, scenario.reason, scenario.message)
	}
}

func assertS5Error(t *testing.T, body string, code int, reason, message string) {
	t.Helper()
	var got v1.ErrorResponse
	if err := protojson.Unmarshal([]byte(body), &got); err != nil ||
		int(got.GetCode()) != code || got.GetReason() != reason || got.GetMessage() != message || len(got.GetMetadata()) != 0 {
		t.Fatalf("error body = %s, want %d %s %q (%v)", body, code, reason, message, err)
	}
}

func TestS5RejectIncompleteFrames(t *testing.T) {
	for _, frame := range []string{
		`{"batch":{"scannedThroughCursor":"1","headCursor":"1"}}`,
		`{"batch":{"events":[],"scannedThroughCursor":"2","headCursor":"1"}}`,
		`{"batch":{"events":[{"seq":"1","domain":"chat"}],"scannedThroughCursor":"1","headCursor":"1"}}`,
		`{"batch":{"events":[{"seq":"2","domain":"file","sourceKind":"attachment","sourceId":"a","reason":"REASON_SOURCE_REVOKED"}],"scannedThroughCursor":"1","headCursor":"2"}}`,
	} {
		if _, err := v1.DecodeS5WatchRevocationsWebSocketResponse([]byte(frame)); err == nil {
			t.Errorf("accepted %s", frame)
		}
	}
}

func TestS5SignedQueryScope(t *testing.T) {
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	v1.RegisterUnifiedRevocationServiceHTTPServer(server, s2ContractService{})
	for _, extra := range []string{"&limit=0", "&limit=101", "&deviceRef=other", "&afterCursor=" + contractCursor} {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/s5/revocations?afterCursor="+contractCursor+extra, nil))
		if rec.Code != 400 {
			t.Errorf("%s returned %d", extra, rec.Code)
		}
	}
}

func TestS5RejectStaleOrAmbiguousEvents(t *testing.T) {
	for _, e := range []*v1.S5RevocationEvent{
		{Seq: "7", Domain: "chat", SourceKind: "room", SourceId: "r", Reason: v1.Reason_REASON_SOURCE_REVOKED},
		{Seq: "8", Domain: "network", SourceKind: "direct_share", SourceId: "s", Reason: v1.Reason_REASON_FILE_CLOSED},
		{Seq: "8", Domain: "file", SourceKind: "attachment", SourceId: "f", ContentId: strings.Repeat("a", 64), Reason: v1.Reason_REASON_DEVICE_REVOKED},
		{Seq: "8", Domain: "network", SourceKind: "direct_share", SourceId: "s", SpaceId: "a", DeviceRef: "d", Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED},
	} {
		batch := &v1.S5RevocationBatch{Events: []*v1.S5RevocationEvent{e}, ScannedThroughCursor: "8", HeadCursor: "9"}
		if err := batch.ValidateAfter("7", false); err == nil {
			t.Errorf("accepted %v", e)
		}
	}
}
