package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestProductionS4RevocationFeedRESTAndSSE(t *testing.T) {
	rpc := makeTestBusinessRPC("DEV-S4", 4)
	var seenQuery string
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		seenQuery = request.URL.RawQuery
		if request.URL.Path == "/v1/s4/fileContents/"+strings.Repeat("a", 64)+"/revocationSnapshot" {
			writer.Header().Set("Content-Type", "application/protojson")
			testWriteProto(t, writer, &v1.GetContentRevocationSnapshotResponse{Snapshot: &v1.S4ContentRevocationSnapshot{
				ContentId: strings.Repeat("a", 64), SnapshotCursor: "7", HeadCursor: "9",
				ActiveRevokedPermitIds: []string{"p"}, ActiveRevokedDeviceRefs: []string{},
			}})
			return
		}
		if request.URL.Path == "/v1/s4/fileRevocations" {
			writer.Header().Set("Content-Type", "application/protojson")
			testWriteProto(t, writer, &v1.ListFileRevocationsResponse{Batch: &v1.S4FileRevocationBatch{
				Events: []*v1.S4FileRevocationEvent{{Cursor: "8", ContentId: "content"}}, ScannedThroughCursor: "8", HeadCursor: "9",
			}})
			return
		}
		if request.URL.Path == "/v1/s4/fileRevocations/sse" {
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
	if err != nil || snapshot.SnapshotCursor != 7 || snapshot.HeadCursor != 9 || snapshot.ContentID != content {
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
		if request.URL.Path == "/v1/s4/fileRevocations/sse" {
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
		if request.URL.Path != "/v1/s4/fileRevocations/ws" || request.URL.RawQuery != "afterCursor=4" {
			t.Fatalf("unexpected WS request %s?%s", request.URL.Path, request.URL.RawQuery)
		}
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		data, _ := protojson.Marshal(&v1.WatchFileRevocationsWebSocketResponse{Outcome: &v1.WatchFileRevocationsWebSocketResponse_Batch{
			Batch: &v1.S4FileRevocationBatch{Events: []*v1.S4FileRevocationEvent{{Cursor: "5", ContentId: "c"}}, ScannedThroughCursor: "5", HeadCursor: "5"},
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
