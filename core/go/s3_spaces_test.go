package core

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type s3BoundRoomTest struct {
	core       S3Core
	generation uint64
	bound      *v1.S3SpaceRoom
	wire       s3RoomWire
	prepares   atomic.Int32
	creates    atomic.Int32
	binds      atomic.Int32
	reads      atomic.Int32
	revision   atomic.Uint64
}

func newS3BoundRoomTest(test *testing.T, list func(*s3BoundRoomTest, string, any) error) *s3BoundRoomTest {
	test.Helper()
	fixture := &s3BoundRoomTest{}
	client, identity := newS3SessionTestClient(test, func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/s2/spaces/owned/rooms:prepare":
			fixture.prepares.Add(1)
			testWriteProto(test, writer, &v1.PrepareSpaceRoomResponse{RoomCreationCredential: "credential",
				ExpiresAt: timestamppb.New(time.Now().Add(time.Minute))})
		case "/v1/s2/spaces/owned/rooms":
			fixture.binds.Add(1)
			testWriteProto(test, writer, &v1.BindSpaceRoomResponse{Room: fixture.bound})
		default:
			noS3Departures(test, writer, request)
		}
	}, func(_ context.Context, method string, params, result any) error {
		switch method {
		case "room.create":
			fixture.creates.Add(1)
			return s3SessionTestReply(result, fixture.revision.Add(1), map[string]any{"room_id": "!created:matrix", "creation_receipt": "proof"})
		case "rooms.list":
			fixture.reads.Add(1)
			cursor, _ := params.(map[string]any)["cursor"].(string)
			return list(fixture, cursor, result)
		case "message.list":
			return s3SessionTestReply(result, fixture.revision.Add(1), map[string]any{"items": []any{}})
		default:
			test.Error("unexpected helper call", method)
			return ErrHelperProtocol
		}
	})
	fixture.bound = &v1.S3SpaceRoom{MatrixRoomId: "!created:matrix", CreatorMxid: identity.MXID, BindingId: "binding", SendGeneration: "2"}
	fixture.wire = s3RoomWire{S3Room: S3Room{RoomID: fixture.bound.MatrixRoomId, SpaceID: "owned", Kind: "space_room",
		BindingID: "binding", Membership: "joined", JoinEventID: "$creator", Permissions: &S3RoomPermissions{CanInvite: true},
		Send: &S3RoomSendState{State: "ready", SendGeneration: "2"}}, SendGeneration: "2"}
	fixture.generation = startS3TestSession(test, &fixture.core, client, identity)
	return fixture
}

func TestS3CreateSpaceRoomWaitsForBoundJoin(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		started := time.Now()
		fixture := newS3BoundRoomTest(test, func(fixture *s3BoundRoomTest, cursor string, result any) error {
			page := map[string]any{"items": []s3RoomWire{}}
			if time.Since(started) >= 951*time.Millisecond {
				if cursor == "!before:matrix" {
					page["items"] = []s3RoomWire{fixture.wire}
				} else {
					page["next_cursor"] = "!before:matrix"
				}
			}
			return s3SessionTestReply(result, fixture.revision.Add(1), page)
		})
		done := make(chan S3Result[S3Room], 1)
		go func() {
			done <- fixture.core.CreateSpaceRoom(test.Context(), fixture.generation, "owned", "Controlled")
		}()
		synctest.Wait()
		select {
		case early := <-done:
			test.Fatalf("returned before sync after %d reads: %+v", fixture.reads.Load(), early)
		default:
		}
		ctx, cancel := context.WithTimeout(test.Context(), 50*time.Millisecond)
		defer cancel()
		chat := fixture.core.ListChatOperations(ctx, fixture.generation, "!independent:matrix", S3PageRequest{})
		if !chat.OK || fixture.reads.Load() != 1 {
			test.Fatal("independent chat blocked during visibility wait", chat, fixture.reads.Load())
		}
		got := <-done
		if !got.OK || got.Value.RoomID != fixture.bound.MatrixRoomId || got.Value.BindingID != fixture.bound.BindingId ||
			got.Value.JoinEventID != "$creator" || got.Value.Send.SendGeneration != "2" || got.Revision <= chat.Revision ||
			fixture.prepares.Load() != 1 || fixture.creates.Load() != 1 || fixture.binds.Load() != 1 {
			test.Fatal(got, fixture.prepares.Load(), fixture.creates.Load(), fixture.binds.Load(), fixture.reads.Load())
		}
	})
}

func TestS3CreateSpaceRoomStopsWaiting(test *testing.T) {
	for _, scenario := range []string{"cancel", "session-ended", "absent"} {
		test.Run(scenario, func(test *testing.T) {
			synctest.Test(test, func(test *testing.T) {
				fixture := newS3BoundRoomTest(test, func(fixture *s3BoundRoomTest, _ string, result any) error {
					return s3SessionTestReply(result, fixture.revision.Add(1), map[string]any{"items": []any{}})
				})
				ctx, cancel := context.WithCancel(test.Context())
				defer cancel()
				started := time.Now()
				done := make(chan S3Result[S3Room], 1)
				go func() {
					done <- fixture.core.CreateSpaceRoom(ctx, fixture.generation, "owned", "Controlled")
				}()
				synctest.Wait()
				if fixture.reads.Load() != 1 {
					test.Fatal("expected one initial read", fixture.reads.Load())
				}
				reason, reads, elapsed := "REASON_UNAVAILABLE", int32(1), time.Duration(0)
				switch scenario {
				case "cancel":
					cancel()
				case "session-ended":
					fixture.core.EndSession(fixture.generation)
					reason = "stale_session"
				case "absent":
					reason, reads, elapsed = "REASON_NOT_FOUND", 13, 3*time.Second
				}
				got := <-done
				if got.OK || got.Value != nil || got.Reason != reason || fixture.reads.Load() != reads ||
					time.Since(started) != elapsed || fixture.prepares.Load() != 1 || fixture.creates.Load() != 1 || fixture.binds.Load() != 1 {
					test.Fatal(got, fixture.reads.Load(), time.Since(started))
				}
			})
		})
	}
}

func TestS3CreateSpaceRoomRejectsInvalidReadback(test *testing.T) {
	for _, scenario := range []string{"owner", "helper-not-found", "forbidden", "stale-session", "stale-revision",
		"binding", "space", "kind", "membership", "join-event", "send-generation", "frozen"} {
		test.Run(scenario, func(test *testing.T) {
			synctest.Test(test, func(test *testing.T) {
				fixture := newS3BoundRoomTest(test, func(fixture *s3BoundRoomTest, _ string, result any) error {
					if fixture.reads.Load() == 1 {
						return s3SessionTestReply(result, fixture.revision.Add(1), map[string]any{"items": []any{}})
					}
					wire := fixture.wire
					switch scenario {
					case "helper-not-found":
						return &HelperRPCError{Code: -32019}
					case "forbidden":
						return &HelperRPCError{Code: -32016}
					case "stale-session":
						return s3TestReply(result, map[string]any{"items": []s3RoomWire{wire},
							"session_generation": 2, "revision": fixture.revision.Add(1)})
					case "stale-revision":
						return s3SessionTestReply(result, fixture.revision.Load(), map[string]any{"items": []s3RoomWire{wire}})
					case "binding":
						wire.BindingID = "another"
					case "space":
						wire.SpaceID = "other"
					case "kind":
						wire.Kind = "temporary_group"
					case "membership":
						wire.Membership = "left"
					case "join-event":
						wire.JoinEventID = ""
					case "send-generation":
						wire.SendGeneration, wire.Send.SendGeneration = "1", "1"
					}
					return s3SessionTestReply(result, fixture.revision.Add(1), map[string]any{"items": []s3RoomWire{wire}})
				})
				reason, reads := "REASON_UNAVAILABLE", int32(2)
				switch scenario {
				case "owner":
					fixture.bound.CreatorMxid, reads = "@other:matrix", 0
				case "frozen":
					fixture.bound.Frozen = true
				case "helper-not-found":
					reason = "REASON_NOT_FOUND"
				case "forbidden":
					reason = "REASON_FORBIDDEN"
				}
				got := fixture.core.CreateSpaceRoom(test.Context(), fixture.generation, "owned", "Controlled")
				if got.OK || got.Value != nil || got.Reason != reason || fixture.reads.Load() != reads ||
					fixture.prepares.Load() != 1 || fixture.creates.Load() != 1 || fixture.binds.Load() != 1 {
					test.Fatal(got, fixture.reads.Load())
				}
			})
		})
	}
}
