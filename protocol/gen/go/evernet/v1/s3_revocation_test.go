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
	s3BeforeRevocation = "9007199254740993"
	s3RevokedCursor    = "9007199254740994"
	s3OtherCursor      = "9007199254740995"
	s3RevocationHead   = "9007199254740996"
	s3LegacyEmptyBatch = `{"events":[],"scannedThroughCursor":"9007199254740996","headCursor":"9007199254740996"}`
)

type s3LegacyRevocations struct {
	v1.S2ControlPlaneServiceHTTPServer
}

type s3ProviderContextKey struct{}

func (s3LegacyRevocations) ListRevocations(ctx context.Context, request *v1.ListRevocationsRequest) (*v1.ListRevocationsResponse, error) {
	return &v1.ListRevocationsResponse{Batch: s3ProjectedBatch(ctx, request.GetAfterCursor())}, nil
}

func (s3LegacyRevocations) WatchRevocations(request *v1.WatchRevocationsRequest, stream v1.S2RevocationService_WatchRevocationsServer) error {
	batch := s3ProjectedBatch(stream.Context(), request.GetAfterCursor())
	if err := stream.Send(&v1.WatchRevocationsResponse{Batch: batch}); err != nil {
		return err
	}
	if err := stream.Send(&v1.WatchRevocationsResponse{Batch: s3ProjectedBatch(stream.Context(), batch.GetScannedThroughCursor())}); err != nil {
		return err
	}
	return v1.ErrorReasonPermitRevoked("permit revoked")
}

func s3ProjectedBatch(ctx context.Context, after string) *v1.RevocationBatch {
	batch := &v1.RevocationBatch{ScannedThroughCursor: s3RevocationHead, HeadCursor: s3RevocationHead}
	if after != s3BeforeRevocation {
		return batch
	}
	batch.ScannedThroughCursor = s3OtherCursor
	provider, _ := ctx.Value(s3ProviderContextKey{}).(string)
	if provider == "provider-a" {
		batch.Events = []*v1.RevocationEvent{
			{Cursor: s3RevokedCursor, PermitId: "space-permit", Reason: v1.LegacyRevocationReason(v1.Reason(27))},
			{Cursor: s3OtherCursor, PermitId: "other-permit", Reason: v1.LegacyRevocationReason(v1.Reason_REASON_GRANT_REVOKED)},
		}
	}
	return batch
}

func TestS3LegacyRevocationProjection(t *testing.T) {
	if reason := v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED; reason != 27 ||
		!v1.IsReasonSpaceMembershipRevoked(v1.ErrorReasonSpaceMembershipRevoked("membership revoked")) ||
		kerrors.FromError(v1.ErrorReasonSpaceMembershipRevoked("membership revoked")).Code != http.StatusGone {
		t.Fatalf("membership revocation reason = %v", reason)
	}
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	for _, operation := range []string{v1.OperationS2ControlPlaneServiceListRevocations, v1.OperationS2RevocationServiceWatchRevocations} {
		server.Use(operation, func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, request any) (any, error) {
				raw, _ := khttp.RequestFromServerContext(ctx)
				return next(context.WithValue(ctx, s3ProviderContextKey{}, raw.Header.Get("Authorization")), request)
			}
		})
	}
	v1.RegisterS2ControlPlaneServiceHTTPServer(server, s3LegacyRevocations{})
	v1.RegisterS2RevocationServiceHTTPServer(server, s3LegacyRevocations{})
	membershipRevoked := v1.ErrorReasonSpaceMembershipRevoked("permit revoked")
	v1.RegisterS2RevocationsWebSocket(server,
		func(ctx context.Context, request *http.Request) (context.Context, error) {
			if request.Header.Get("Authorization") == "revoked-provider" {
				return nil, fmt.Errorf("authorize subscription: %w", membershipRevoked)
			}
			return context.WithValue(ctx, s3ProviderContextKey{}, request.Header.Get("Authorization")), nil
		},
		func(request *v1.WatchRevocationsWebSocketRequest, stream v1.S2RevocationsWebSocketStream) error {
			batch := s3ProjectedBatch(stream.Context(), request.GetAfterCursor())
			if err := stream.Send(batch); err != nil {
				return err
			}
			if err := stream.Send(s3ProjectedBatch(stream.Context(), batch.GetScannedThroughCursor())); err != nil {
				return err
			}
			return membershipRevoked
		})
	dialer, address := s2WebSocketTestDialer(t, server)
	t.Run("handshake membership revocation", func(t *testing.T) {
		conn, response, err := dialer.Dial(address+"?afterCursor="+s3BeforeRevocation,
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
		assertS3LegacyError(t, string(body), http.StatusGone, "REASON_PERMIT_REVOKED", "permit revoked")
	})
	for _, provider := range []struct{ name, events string }{
		{"provider-a", `{"cursor":"9007199254740994","permitId":"space-permit","reason":"REASON_PERMIT_REVOKED"},` +
			`{"cursor":"9007199254740995","permitId":"other-permit","reason":"REASON_GRANT_REVOKED"}`},
		{"provider-b", ""},
	} {
		t.Run(provider.name, func(t *testing.T) {
			query := "?afterCursor=" + s3BeforeRevocation
			expected := `{"batch":{"events":[` + provider.events + `],"scannedThroughCursor":"9007199254740995","headCursor":"9007199254740996"}}`
			request := httptest.NewRequest(http.MethodGet, "/v1/s2/revocations"+query, nil)
			request.Header.Set("Authorization", provider.name)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("REST got %d: %s", response.Code, response.Body)
			}
			assertJSON(t, response.Body.String(), expected)

			request = httptest.NewRequest(http.MethodGet, "/v1/s2/revocations/sse"+query, nil)
			request.Header.Set("Authorization", provider.name)
			response = httptest.NewRecorder()
			server.ServeHTTP(response, request)
			var frames []string
			for line := range strings.SplitSeq(response.Body.String(), "\n") {
				if data, found := strings.CutPrefix(line, "data:"); found {
					frames = append(frames, data)
				}
			}
			heartbeat := `{"batch":` + s3LegacyEmptyBatch + `}`
			if response.Code != http.StatusOK || len(frames) != 3 || !strings.Contains(response.Body.String(), "event: error") {
				t.Fatalf("unexpected SSE response: %d %q", response.Code, response.Body.String())
			}
			assertJSON(t, frames[0], expected)
			assertJSON(t, frames[1], heartbeat)
			assertS3LegacyError(t, frames[2], 410, "REASON_PERMIT_REVOKED", "permit revoked")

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
					assertJSON(t, string(data), `{"error":{"code":410,"reason":"REASON_PERMIT_REVOKED","message":"permit revoked","metadata":{}}}`)
				}
			}
		})
	}
	if !v1.IsReasonSpaceMembershipRevoked(membershipRevoked) {
		t.Fatalf("legacy response changed the original error: %v", membershipRevoked)
	}
}

func TestS3LegacyRevocationErrors(t *testing.T) {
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
		request := httptest.NewRequest(http.MethodGet, "/v1/s2/revocations?afterCursor=0", nil)
		response := httptest.NewRecorder()
		khttp.DefaultErrorEncoder(response, request, scenario.err)
		body, err := io.ReadAll(response.Body)
		if response.Code != scenario.code || err != nil {
			t.Fatalf("HTTP status %d, error %v", response.Code, err)
		}
		assertS3LegacyError(t, string(body), scenario.code, scenario.reason, scenario.message)
	}
}

func assertS3LegacyError(t *testing.T, body string, code int, reason, message string) {
	t.Helper()
	var got v1.ErrorResponse
	if err := protojson.Unmarshal([]byte(body), &got); err != nil ||
		int(got.GetCode()) != code || got.GetReason() != reason || got.GetMessage() != message || len(got.GetMetadata()) != 0 {
		t.Fatalf("error body = %s, want %d %s %q (%v)", body, code, reason, message, err)
	}
}
