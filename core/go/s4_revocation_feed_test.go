package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QZAiXH/EverNet/protocol"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestProductionS4RevocationFeedRESTAndSSE(t *testing.T) {
	rpc := makeTestBusinessRPC("DEV-S4", 4)
	var seenQuery string
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		seenQuery = request.URL.RawQuery
		if request.URL.RequestURI() == "/v1/s5/revocations/snapshot" {
			fmt.Fprint(writer, `{"snapshotCursor":"7","batch":{"events":[],"scannedThroughCursor":"7","headCursor":"7"}}`)
			return
		}
		if request.URL.Path == "/v1/s5/revocations" {
			writer.Header().Set("Content-Type", "application/protojson")
			testWriteProto(t, writer, &v1.S5ListRevocationsResponse{Batch: &v1.S5RevocationBatch{
				Events: []*v1.S5RevocationEvent{{Seq: "8", Domain: "network", SourceKind: "direct_share", SourceId: "s", Reason: v1.Reason_REASON_SOURCE_REVOKED}}, ScannedThroughCursor: "8", HeadCursor: "9",
			}})
			return
		}
		if request.URL.Path == "/v1/s5/revocations/sse" {
			writer.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			fmt.Fprint(writer, "event: message\ndata: {\"batch\":{\"events\":[],\"scannedThroughCursor\":\"9\",\"headCursor\":\"9\"}}\n\n")
			fmt.Fprint(writer, "\n")
			return
		}
		http.NotFound(writer, request)
	})
	registerS3TestDevice(client, rpc.identity())
	feed := NewS4RevocationFeed(client, "s3-device")
	content := strings.Repeat("a", 64)
	snapshot, err := feed.Snapshot(t.Context(), content)
	if err != nil || snapshot.SnapshotCursor != 7 || snapshot.HeadCursor != 7 || snapshot.ContentID != content {
		t.Fatalf("snapshot = %+v, err=%v", snapshot, err)
	}
	page, err := feed.List(t.Context(), 7)
	if err != nil || page.ScannedThrough != 8 || page.Head != 9 || len(page.Events) != 1 || page.Events[0].Cursor != 8 {
		t.Fatalf("page = %+v, err=%v", page, err)
	}
	if seenQuery != "afterCursor=7&limit=100" {
		t.Fatalf("query = %q, want canonical ordering", seenQuery)
	}
	var batches []S4RevocationBatch
	err = feed.WatchSSE(t.Context(), 8, func(batch S4RevocationBatch) error {
		batches = append(batches, batch)
		return nil
	})
	if !errors.Is(err, io.EOF) || len(batches) != 1 || batches[0].ScannedThrough != 9 {
		t.Fatalf("SSE batches = %+v, err=%v", batches, err)
	}
}

func TestProductionS4RevocationFeedSSEErrorAndContentType(t *testing.T) {
	rpc := makeTestBusinessRPC("DEV-S4-ERR", 5)
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/s5/revocations/sse" {
			if request.URL.Query().Get("afterCursor") == "2" {
				writer.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(writer, "event: error\ndata: {\"code\":403,\"reason\":\"REASON_REVOCATION_CURSOR_INVALID\",\"message\":\"stale\"}\n\n")
				return
			}
			writer.Header().Set("Content-Type", "application/json")
			return
		}
		http.NotFound(writer, request)
	})
	registerS3TestDevice(client, rpc.identity())
	feed := NewS4RevocationFeed(client, "s3-device")
	err := feed.WatchSSE(t.Context(), 2, func(S4RevocationBatch) error { return nil })
	var failure *HTTPError
	if !errors.As(err, &failure) || failure.Reason != "REASON_REVOCATION_CURSOR_INVALID" {
		t.Fatalf("SSE error = %v, want cursor invalid", err)
	}
	err = feed.WatchSSE(t.Context(), 3, func(S4RevocationBatch) error { return nil })
	if !errors.As(err, &failure) || failure.Kind != HTTPInvalidResponse {
		t.Fatalf("content type error = %v", err)
	}
}

func TestProductionS4RevocationFeedWebSocketReceivesOnlyServerFrames(t *testing.T) {
	rpc := makeTestBusinessRPC("DEV-S4-WS", 6)
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/s5/revocations/ws" || request.URL.RawQuery != "afterCursor=4" {
			t.Fatalf("unexpected WS request %s?%s", request.URL.Path, request.URL.RawQuery)
		}
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		data, _ := protojson.Marshal(&v1.S5WatchRevocationsWebSocketResponse{Outcome: &v1.S5WatchRevocationsWebSocketResponse_Batch{
			Batch: &v1.S5RevocationBatch{Events: []*v1.S5RevocationEvent{{Seq: "5", Domain: "network", SourceKind: "direct_share", SourceId: "s", Reason: v1.Reason_REASON_SOURCE_REVOKED}}, ScannedThroughCursor: "5", HeadCursor: "5"},
		}})
		_ = conn.WriteMessage(websocket.TextMessage, data)
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	})
	registerS3TestDevice(client, rpc.identity())
	feed := NewS4RevocationFeed(client, "s3-device")
	var got S4RevocationBatch
	err := feed.WatchWS(t.Context(), 4, func(batch S4RevocationBatch) error { got = batch; return nil })
	if !errors.Is(err, io.EOF) || got.ScannedThrough != 5 || len(got.Events) != 1 || got.Events[0].Cursor != 5 {
		t.Fatalf("WS batch = %+v, err=%v", got, err)
	}
}

var _ = context.Background

func TestProductionS4RevocationFeedRejectsLegacySnapshot(t *testing.T) {
	rpc := makeTestBusinessRPC("DEV-S4-CONTENT-MISMATCH", 7)
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/protojson")
		testWriteProto(t, writer, &v1.GetContentRevocationSnapshotResponse{Snapshot: &v1.S4ContentRevocationSnapshot{
			ContentId: "different-content", SnapshotCursor: "1", HeadCursor: "1",
		}})
	})
	registerS3TestDevice(client, rpc.identity())
	_, err := NewS4RevocationFeed(client, "s3-device").Snapshot(t.Context(), "requested-content")
	if !errors.Is(err, errInvalidRevocationBatch) {
		t.Fatalf("snapshot mismatch error = %v, want invalid batch", err)
	}
}

func TestProductionS4RevocationFeedRecordsDeviceInvalidationForEveryMethod(t *testing.T) {
	methods := []struct {
		name string
		call func(*ProductionS4RevocationFeed) error
	}{
		{name: "snapshot", call: func(feed *ProductionS4RevocationFeed) error {
			_, err := feed.Snapshot(t.Context(), "content")
			return err
		}},
		{name: "list", call: func(feed *ProductionS4RevocationFeed) error {
			_, err := feed.List(t.Context(), 0)
			return err
		}},
		{name: "sse", call: func(feed *ProductionS4RevocationFeed) error {
			return feed.WatchSSE(t.Context(), 0, func(S4RevocationBatch) error { return nil })
		}},
		{name: "websocket", call: func(feed *ProductionS4RevocationFeed) error {
			return feed.WatchWS(t.Context(), 0, func(S4RevocationBatch) error { return nil })
		}},
	}
	for _, method := range methods {
		t.Run(method.name, func(t *testing.T) {
			rpc := makeTestBusinessRPC("DEV-S4-INVALID-"+method.name, 8)
			client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(http.StatusForbidden)
				testWriteProto(t, writer, &v1.ErrorResponse{Code: 403, Reason: v1.Reason_REASON_DEVICE_REVOKED.String(), Message: "revoked"})
			})
			registerS3TestDevice(client, rpc.identity())
			err := method.call(NewS4RevocationFeed(client, "s3-device"))
			var failure *HTTPError
			if !errors.As(err, &failure) || failure.Reason != v1.Reason_REASON_DEVICE_REVOKED.String() {
				t.Fatalf("error = %v, want device revoked", err)
			}
			client.mu.Lock()
			blocked := client.blocked
			registration := client.registration
			client.mu.Unlock()
			if blocked != v1.Reason_REASON_DEVICE_REVOKED.String() || registration != nil {
				t.Fatalf("device state blocked=%q registration=%v", blocked, registration)
			}
		})
	}
}

func TestProductionS4RevocationFeedWebSocketHandshakeError(t *testing.T) {
	rpc := makeTestBusinessRPC("DEV-S4-WS-HANDSHAKE", 9)
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusForbidden)
		testWriteProto(t, writer, &v1.ErrorResponse{Code: 403, Reason: v1.Reason_REASON_DEVICE_REVOKED.String(), Message: "revoked"})
	})
	registerS3TestDevice(client, rpc.identity())
	feed := NewS4RevocationFeed(client, "s3-device")
	err := feed.WatchWS(t.Context(), 0, func(S4RevocationBatch) error { return nil })
	var failure *HTTPError
	if !errors.As(err, &failure) || failure.Reason != v1.Reason_REASON_DEVICE_REVOKED.String() {
		t.Fatalf("handshake error = %v, want device revoked", err)
	}
}

func TestProductionS4RevocationFeedWebSocketErrorFrames(t *testing.T) {
	for _, test := range []struct {
		name   string
		reason v1.Reason
	}{
		{name: "error frame", reason: v1.Reason_REASON_DEVICE_REVOKED},
		{name: "cursor invalid", reason: v1.Reason_REASON_REVOCATION_CURSOR_INVALID},
	} {
		t.Run(test.name, func(t *testing.T) {
			rpc := makeTestBusinessRPC("DEV-S4-WS-ERROR-"+test.name, 10)
			client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(writer, request, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				data, _ := protojson.Marshal(&v1.S5WatchRevocationsWebSocketResponse{Outcome: &v1.S5WatchRevocationsWebSocketResponse_Error{
					Error: &v1.ErrorResponse{Code: 403, Reason: test.reason.String(), Message: "stream failure"},
				}})
				_ = conn.WriteMessage(websocket.TextMessage, data)
			})
			registerS3TestDevice(client, rpc.identity())
			err := NewS4RevocationFeed(client, "s3-device").WatchWS(t.Context(), 0, func(S4RevocationBatch) error { return nil })
			var failure *HTTPError
			if !errors.As(err, &failure) || failure.Reason != test.reason.String() {
				t.Fatalf("WS error = %v, want %s", err, test.reason.String())
			}
		})
	}
}

func TestProductionS4RevocationFeedWebSocketRejectsInvalidServerFrames(t *testing.T) {
	frames := []struct {
		name string
		data []byte
	}{
		{name: "invalid cursor", data: func() []byte {
			value, _ := protojson.Marshal(&v1.S5WatchRevocationsWebSocketResponse{Outcome: &v1.S5WatchRevocationsWebSocketResponse_Batch{
				Batch: &v1.S5RevocationBatch{Events: []*v1.S5RevocationEvent{{Seq: "bad", ContentId: "c"}}, ScannedThroughCursor: "1", HeadCursor: "1"},
			}})
			return value
		}()},
		{name: "multiple outcomes", data: []byte(`{"batch":{"events":[],"scannedThroughCursor":"1","headCursor":"1"},"error":{"code":403,"reason":"REASON_DEVICE_REVOKED"}}`)},
	}
	for _, test := range frames {
		t.Run(test.name, func(t *testing.T) {
			rpc := makeTestBusinessRPC("DEV-S4-WS-BAD-"+test.name, 11)
			client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
				upgrader := websocket.Upgrader{}
				conn, err := upgrader.Upgrade(writer, request, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.WriteMessage(websocket.TextMessage, test.data)
			})
			registerS3TestDevice(client, rpc.identity())
			err := NewS4RevocationFeed(client, "s3-device").WatchWS(t.Context(), 0, func(S4RevocationBatch) error { return nil })
			if err == nil {
				t.Fatal("invalid WS frame was accepted")
			}
		})
	}
}

func TestProductionS4RevocationFeedWebSocketNeverAcceptsClientFrames(t *testing.T) {
	rpc := makeTestBusinessRPC("DEV-S4-WS-SERVER-ONLY", 12)
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		data, _ := protojson.Marshal(&v1.S5WatchRevocationsWebSocketResponse{Outcome: &v1.S5WatchRevocationsWebSocketResponse_Batch{
			Batch: &v1.S5RevocationBatch{Events: []*v1.S5RevocationEvent{{Seq: "1", Domain: "chat", SourceKind: "room", SourceId: "r", Reason: v1.Reason_REASON_SOURCE_REVOKED}}, ScannedThroughCursor: "1", HeadCursor: "1"},
		}})
		_ = conn.WriteMessage(websocket.TextMessage, data)
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, _, readErr := conn.ReadMessage(); readErr == nil {
			t.Error("received an unexpected client application frame")
		}
	})
	registerS3TestDevice(client, rpc.identity())
	err := NewS4RevocationFeed(client, "s3-device").WatchWS(t.Context(), 0, func(S4RevocationBatch) error { return nil })
	if err == nil {
		t.Fatal("WS unexpectedly stayed open")
	}
}

func TestUnifiedSnapshotContract(t *testing.T) {
	groups, err := protocol.LoadS5Vectors()
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range groups["snapshot"] {
		rpc := makeTestBusinessRPC("D", 7)
		client := newTestS2Client(t, rpc, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RequestURI() != "/v1/s5/revocations/snapshot" {
				t.Error(r.URL.RequestURI())
			}
			w.Write(v.Body)
		})
		registerS3TestDevice(client, rpc.identity())
		cut, err := NewS4RevocationFeed(client, "s3-device").Snapshot(t.Context(), "")
		if (err == nil) != v.Valid {
			t.Fatalf("snapshot %d: %v", i, err)
		}
		if i == 0 && (cut.HeadCursor != 9007199254740995 || len(cut.Events) != 3 || cut.Events[2].Reason != v1.Reason_REASON_ACCOUNT_KEY_FROZEN) {
			t.Fatal("lost cursor or event scope")
		}
	}
}

func TestUnifiedOversizedPageResignsFromSameCursor(t *testing.T) {
	rpc := makeTestBusinessRPC("D", 7)
	var nonces sync.Map
	client := newTestS2Client(t, rpc, func(w http.ResponseWriter, r *http.Request) {
		checkS2RequestSignature(t, r, nil, rpc, &nonces)
		switch r.URL.RequestURI() {
		case "/v1/s5/revocations?afterCursor=40&limit=100":
			fmt.Fprint(w, strings.Repeat(" ", v1.S4PageMaxBytes+1))
		case "/v1/s5/revocations?afterCursor=40&limit=50":
			testWriteProto(t, w, &v1.S5ListRevocationsResponse{Batch: revocationBatch("42", "45")})
		default:
			t.Errorf("unexpected retry %s", r.URL.RequestURI())
		}
	})
	registerS3TestDevice(client, rpc.identity())
	page, err := NewS4RevocationFeed(client, "s3-device").List(t.Context(), 40)
	if err != nil || page.ScannedThrough != 42 || page.Head != 45 || len(page.Events) != 0 {
		t.Fatal(page, err)
	}
}
