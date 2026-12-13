package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestS3LargeDepartureListCompletesThroughSignedHTTP(t *testing.T) {
	const roomCount, memberCount = 25, 25
	const pending = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_PENDING
	const confirmed = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_CONFIRMED
	departures := make(map[string]*v1.SpaceDeparture, memberCount)
	ordered := make([]*v1.SpaceDeparture, 0, memberCount)
	for member := range memberCount {
		departure := &v1.SpaceDeparture{DepartureId: fmt.Sprintf("departure-%02d", member), SpaceId: "space",
			Mxid: fmt.Sprintf("@member-%02d:matrix", member), MembershipId: fmt.Sprintf("membership-%02d", member)}
		for room := range roomCount {
			departure.Rooms = append(departure.Rooms, &v1.SpaceDepartureRoom{
				MatrixRoomId: fmt.Sprintf("!%02d-%s:matrix", room, strings.Repeat("r", 40)),
				BindingId:    fmt.Sprintf("binding-%02d-%s", room, strings.Repeat("b", 32)), Status: pending,
			})
		}
		departures[departure.DepartureId] = departure
		ordered = append(ordered, departure)
	}
	data, err := protojson.Marshal(&v1.ListSpaceDeparturesResponse{Departures: ordered})
	if err != nil || len(data) <= maxHTTPBodyBytes {
		t.Fatal("fixture must exceed the S2 response limit", len(data), err)
	}
	var mu sync.Mutex
	var nonces sync.Map
	var revision atomic.Uint64
	var oversize atomic.Bool
	var confirmations int
	business := makeTestBusinessRPC("DEV-S3", 3)
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Error(err)
		}
		checkS2RequestSignature(t, request, body, business, &nonces)
		mu.Lock()
		defer mu.Unlock()
		switch request.URL.Path {
		case "/v1/s2/spaceDepartures":
			if oversize.Load() {
				_, _ = io.WriteString(writer, "{}"+strings.Repeat(" ", maxS3DepartureListBytes-1))
				return
			}
			reply := &v1.ListSpaceDeparturesResponse{}
			for _, departure := range ordered {
				for _, room := range departure.Rooms {
					if room.Status == pending {
						reply.Departures = append(reply.Departures, departure)
						break
					}
				}
			}
			testWriteProto(t, writer, reply)
		case "/v1/s2/spaces":
			_, _ = io.WriteString(writer, "{}"+strings.Repeat(" ", maxHTTPBodyBytes-1))
		default:
			id := strings.TrimSuffix(strings.TrimPrefix(request.URL.Path, "/v1/s2/spaces/space/departures/"), ":confirm")
			departure := departures[id]
			var proof v1.SpaceDepartureConfirmation
			if departure == nil || protojson.Unmarshal(body, &proof) != nil ||
				proof.MembershipId != departure.MembershipId || proof.Receipt != "proof-"+id {
				t.Error("invalid confirmation", id, &proof)
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, room := range departure.Rooms {
				if room.MatrixRoomId == proof.MatrixRoomId && room.BindingId == proof.BindingId && room.Status == pending {
					room.Status = confirmed
					confirmations++
				}
			}
			testWriteProto(t, writer, &v1.ConfirmSpaceDepartureResponse{Departure: departure})
		}
	}, func(_ context.Context, method string, params, result any) error {
		query := params.(map[string]any)
		mu.Lock()
		defer mu.Unlock()
		departure := departures[fmt.Sprint(query["departure_id"])]
		if method != "room.kick" || departure == nil || query["mxid"] != departure.Mxid {
			t.Error("unexpected departure RPC", method, query)
			return ErrHelperProtocol
		}
		return s3SessionTestReply(result, revision.Add(1), map[string]any{"org.evernet.departure_receipt": map[string]any{
			"departure_id": departure.DepartureId, "room_id": query["room_id"], "target_mxid": departure.Mxid,
			"binding_id": query["binding_id"], "membership_id": query["membership_id"], "state": "left",
			"receipt": "proof-" + departure.DepartureId,
		}})
	})
	var core S3Core
	generation := startS3TestSession(t, &core, client, identity)
	list := core.ListSpaceDepartures(t.Context(), generation)
	if !list.OK || len(*list.Value) != memberCount {
		t.Fatalf("production reader rejected %d bytes: %+v", len(data), list)
	}
	if _, err := client.ListSpaces(t.Context()); err == nil {
		t.Fatal("S2 accepted an oversized response")
	}
	for range roomCount*memberCount/16 + 2 {
		version, changed, ok := core.Watch(generation)
		if !ok {
			t.Fatal("session ended during compensation")
		}
		core.Refresh(version.SessionGeneration)
		waitS3Test(t, changed)
		mu.Lock()
		done := confirmations == memberCount*roomCount
		mu.Unlock()
		if done {
			break
		}
	}
	remaining := core.ListSpaceDepartures(t.Context(), generation)
	if !remaining.OK || len(*remaining.Value) != 0 {
		t.Fatal("not all rooms confirmed", remaining)
	}
	oversize.Store(true)
	_, err = client.ListSpaceDepartures(t.Context())
	var failure *HTTPError
	if !errors.As(err, &failure) || failure.Kind != HTTPInvalidResponse {
		t.Fatal("departure endpoint accepted a response over its byte limit", err)
	}
}

func TestS3ControlledCreationRetriesOriginalBinding(t *testing.T) {
	const space, room, name = "owned", "!created:matrix", "Controlled"
	identity := makeTestBusinessRPC("DEV-S3", 3).identity()
	var creates, binds, prepares atomic.Int32
	var revision atomic.Uint64
	client, _ := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/s2/spaces/forbidden/rooms:prepare", "/v1/s2/spaces/forbidden:leave":
			writer.WriteHeader(http.StatusForbidden)
			testWriteProto(t, writer, &v1.ErrorResponse{Reason: "REASON_FORBIDDEN"})
		case "/v1/s2/spaces/owned/rooms:prepare":
			prepares.Add(1)
			testWriteProto(t, writer, &v1.PrepareSpaceRoomResponse{RoomCreationCredential: "owner-credential",
				ExpiresAt: timestamppb.New(time.Now().Add(time.Minute))})
		case "/v1/s2/spaces/owned/rooms":
			var binding v1.SpaceRoomBinding
			body, _ := io.ReadAll(request.Body)
			if err := protojson.Unmarshal(body, &binding); request.Method != http.MethodPost || err != nil ||
				binding.MatrixRoomId != room || binding.RoomCreationCredential != "owner-credential" || binding.CreationReceipt != "entry-proof" {
				t.Error("bad binding body", &binding, err)
			}
			if binds.Add(1) == 1 {
				_, _ = io.WriteString(writer, `{"room":`)
				return
			}
			testWriteProto(t, writer, &v1.BindSpaceRoomResponse{Room: &v1.S3SpaceRoom{MatrixRoomId: room, Name: name,
				CreatorMxid: identity.MXID, SendGeneration: "1", BindingId: "original-binding", Frozen: true}})
		default:
			noS3Departures(t, writer, request)
		}
	}, func(_ context.Context, method string, params, result any) error {
		query := params.(map[string]any)
		switch method {
		case "room.create":
			creates.Add(1)
			if len(query) != 4 || query["space_id"] != space || query["name"] != name || query["owner_credential"] != "owner-credential" {
				t.Error("unexpected controlled create parameters", query)
			}
			return s3SessionTestReply(result, revision.Add(1), map[string]any{"room_id": room, "creation_receipt": "entry-proof"})
		case "rooms.list":
			return s3SessionTestReply(result, revision.Add(1), map[string]any{"items": []map[string]any{{
				"room_id": room, "kind": "space_room", "space_id": space, "binding_id": "original-binding",
				"name": name, "membership": "joined", "join_event_id": "$creator", "frozen": true, "send_generation": "1",
				"send":        map[string]any{"state": "frozen", "send_generation": "1", "departure_ids": []string{"departure"}},
				"permissions": map[string]any{"can_invite": false, "can_kick": false, "can_leave": false},
			}}, "next_cursor": nil})
		default:
			t.Error("unexpected helper call", method)
			return ErrHelperProtocol
		}
	})
	var core S3Core
	session := startS3TestSession(t, &core, client, identity)
	if result := core.CreateSpaceRoom(t.Context(), session, "forbidden", name); result.OK || result.Reason != "REASON_FORBIDDEN" ||
		creates.Load() != 0 {
		t.Fatal(result)
	}
	if result := core.LeaveSpace(t.Context(), session, "forbidden", "owner-generation"); result.OK || result.Reason != "REASON_FORBIDDEN" {
		t.Fatal(result)
	}
	if result := core.RemoveSpaceMember(t.Context(), session, space, identity.MXID, "owner-generation"); result.OK || result.Reason != "REASON_FORBIDDEN" {
		t.Fatal(result)
	}
	if result := core.CreateSpaceRoom(t.Context(), session, space, name); result.OK {
		t.Fatal("uncertain binding returned a room", result)
	}
	bound := core.CreateSpaceRoom(t.Context(), session, space, name)
	if !bound.OK || bound.Value.RoomID != room || bound.Value.Kind != "space_room" || bound.Value.SpaceID != space ||
		bound.Value.BindingID != "original-binding" || bound.Value.JoinEventID != "$creator" || bound.Value.Permissions.CanLeave ||
		bound.Value.Permissions.CanInvite || bound.Value.Permissions.CanKick || bound.Value.Send.State != "frozen" ||
		bound.Value.Send.SendGeneration != "1" || !slices.Equal(*bound.Value.Send.DepartureIDs, []string{"departure"}) ||
		creates.Load() != 1 || prepares.Load() != 1 || binds.Load() != 2 {
		t.Fatal(bound, creates.Load(), prepares.Load(), binds.Load())
	}
}

func TestS3SpaceDepartureResumesAcrossSessionsAndConfirmsEachRoom(t *testing.T) {
	const space, otherSpace, membership, secondMembership = "space", "other-space", "member-v1", "member-other"
	const joined, invited, independent = "!joined:matrix", "!pending-invite:matrix", "!independent:matrix"
	const pending = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_PENDING
	const confirmed = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_CONFIRMED
	target := makeTestBusinessRPC("DEV-S3", 3).identity().MXID

	for _, owner := range []bool{false, true} {
		name := "self"
		if owner {
			name, target = "owner", "@departing:matrix"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var version atomic.Uint64
			var serverCommitted, matrixLeft bool
			var attempt int
			lost, done := make(chan struct{}), make(chan struct{})
			departure := &v1.SpaceDeparture{SpaceId: space, DepartureId: "departure", Mxid: target, MembershipId: membership,
				Rooms: []*v1.SpaceDepartureRoom{
					{MatrixRoomId: joined, BindingId: "first-binding", Status: pending},
					{MatrixRoomId: invited, BindingId: "second-binding", Status: pending},
				}}
			other := &v1.SpaceDeparture{SpaceId: otherSpace, DepartureId: "other-departure", Mxid: target, MembershipId: secondMembership}
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch request.URL.Path {
				case "/v1/s2/spaces/space:leave", "/v1/s2/spaces/space/members/" + s2Base64([]byte(target)):
					var input v1.SpaceMembershipTarget
					if owner {
						if request.Method != http.MethodDelete || request.URL.RawQuery != "membershipId="+membership {
							t.Error("wrong removal generation", request.RequestURI)
						}
					} else {
						body, _ := io.ReadAll(request.Body)
						if request.Method != http.MethodPost || protojson.Unmarshal(body, &input) != nil || input.MembershipId != membership {
							t.Error("wrong leave generation", request.RequestURI)
						}
					}
					serverCommitted = true
					writer.WriteHeader(http.StatusServiceUnavailable)
				case "/v1/s2/spaceDepartures":
					reply := &v1.ListSpaceDeparturesResponse{}
					if serverCommitted {
						reply.Departures = append(reply.Departures, other)
						if departure.Rooms[1].Status == pending {
							reply.Departures = append(reply.Departures, departure)
						}
					}
					testWriteProto(t, writer, reply)
				case "/v1/s2/spaces/space/departures/departure:confirm":
					var proof v1.SpaceDepartureConfirmation
					body, _ := io.ReadAll(request.Body)
					if err := protojson.Unmarshal(body, &proof); err != nil || proof.MembershipId != membership || proof.Receipt != "receipt"+proof.MatrixRoomId {
						t.Error("bad confirmation", &proof, err)
					}
					if proof.MatrixRoomId == joined && proof.BindingId == "first-binding" {
						attempt++
						if attempt == 1 {
							writer.WriteHeader(http.StatusServiceUnavailable)
							close(lost)
							return
						}
						departure.Rooms[0].Status = confirmed
					} else if proof.MatrixRoomId == invited && proof.BindingId == "second-binding" {
						if departure.Rooms[0].Status != confirmed {
							t.Error("second room didn't retain its own pending state")
						}
						if departure.Rooms[1].Status == pending {
							departure.Rooms[1].Status = confirmed
							close(done)
						}
					} else {
						t.Error("confirmed an unrelated room")
					}
					testWriteProto(t, writer, &v1.ConfirmSpaceDepartureResponse{Departure: proto.CloneOf(departure)})
				default:
					t.Error("departure required old membership data or an independent room", request.RequestURI)
					writer.WriteHeader(http.StatusNotFound)
				}
			}, func(_ context.Context, method string, params, result any) error {
				query := params.(map[string]any)
				mu.Lock()
				defer mu.Unlock()
				current := query["room_id"]
				if method == "room.invites" && !owner {
					return s3SessionTestReply(result, version.Add(1), map[string]any{"items": []map[string]any{{
						"room_id": invited, "invitee_mxid": target, "inviter_mxid": "@owner:matrix",
						"invite_event_id": "$still-pending",
					}}, "next_cursor": nil})
				}
				if method == "room.members" && current == invited && owner {
					return s3SessionTestReply(result, version.Add(1), map[string]any{"items": []map[string]any{{
						"mxid": target, "membership": "invited", "invite_event_id": "$still-pending",
					}}, "next_cursor": nil, "send_generation": "1"})
				}
				if current == independent || query["membership_id"] != membership || query["departure_id"] != "departure" ||
					(owner && query["mxid"] != target) {
					t.Error("compensation escaped its recorded scope", query)
					return ErrHelperProtocol
				}
				var state string
				switch current {
				case joined:
					if method != "room.leave" && method != "room.kick" {
						t.Error("joined room used wrong compensation method", method)
					}
					state = "left"
					if matrixLeft {
						state = "absent"
					}
					matrixLeft = true
				case invited:
					if departure.Rooms[0].Status != confirmed {
						return &HelperRPCError{Code: -32001}
					}
					if method == "room.leave" || method == "room.kick" {
						return &HelperRPCError{Code: -32016}
					}
					if (owner && method != "room.revoke_invite") || (!owner && method != "room.decline") ||
						query["invite_event_id"] != "$still-pending" {
						t.Error("pending invitation wasn't discarded with its event", method, query)
						return ErrHelperProtocol
					}
					state = "left"
				default:
					t.Error("unknown room", current)
					return ErrHelperProtocol
				}
				return s3SessionTestReply(result, version.Add(1), map[string]any{"org.evernet.departure_receipt": map[string]any{
					"departure_id": "departure", "room_id": current, "target_mxid": target, "binding_id": query["binding_id"],
					"membership_id": membership, "state": state, "receipt": "receipt" + current.(string),
				}})
			})
			var core S3Core
			first := startS3TestSession(t, &core, client, identity)
			var result S3Result[S3DepartureResult]
			if owner {
				result = core.RemoveSpaceMember(t.Context(), first, space, target, membership)
			} else {
				result = core.LeaveSpace(t.Context(), first, space, membership)
			}
			if !result.OK || result.Value.State != "pending_commit" || result.Value.MembershipID != membership {
				t.Fatal(result)
			}
			waitS3Test(t, lost)
			core.EndSession(first)
			second := startS3TestSession(t, &core, client, identity)
			waitS3Test(t, done)
			remaining := core.ListSpaceDepartures(t.Context(), second)
			if !remaining.OK || len(*remaining.Value) != 1 || (*remaining.Value)[0].SpaceID != otherSpace {
				t.Fatal(remaining)
			}
			duplicate := core.ConfirmSpaceDeparture(t.Context(), second, S3DepartureConfirmation{
				DepartureID: "departure", SpaceID: space, MatrixRoomID: invited, BindingID: "second-binding", MembershipID: membership,
			})
			if !duplicate.OK || duplicate.Value.Rooms[1].Status != "confirmed" {
				t.Fatal(duplicate)
			}
			stale := core.ConfirmSpaceDeparture(t.Context(), second, S3DepartureConfirmation{
				DepartureID: "departure", SpaceID: space, MatrixRoomID: joined, BindingID: "first-binding", MembershipID: "member-v2",
			})
			if stale.OK || stale.Reason != "REASON_NOT_FOUND" {
				t.Fatal(stale)
			}
			mu.Lock()
			defer mu.Unlock()
			if attempt != 2 || departure.Rooms[0].Status != confirmed || departure.Rooms[1].Status != confirmed {
				t.Fatal(attempt, departure)
			}
		})
	}
}

func TestS3DepartureRetriesOriginalUncommittedMembership(t *testing.T) {
	const space, membership, room, binding = "space", "member-v1", "!affected:matrix", "binding"
	const pending = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_PENDING
	const confirmed = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_CONFIRMED
	for _, restart := range []bool{false, true} {
		name := "leave-recovers-on-refresh"
		if restart {
			name = "owner-replays-remove-after-restart"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var revision atomic.Uint64
			var mayCommit atomic.Bool
			var attempts, matrixCalls int
			var intent, committed bool
			done := make(chan struct{})
			target := makeTestBusinessRPC("DEV-S3", 3).identity().MXID
			if restart {
				target = "@departing:matrix"
			}
			departure := &v1.SpaceDeparture{DepartureId: "departure", SpaceId: space, Mxid: target, MembershipId: membership,
				Rooms: []*v1.SpaceDepartureRoom{{MatrixRoomId: room, BindingId: binding, Status: pending}}}
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch request.URL.Path {
				case "/v1/s2/spaces/space:leave", "/v1/s2/spaces/space/members/" + s2Base64([]byte(target)):
					attempts++
					var input v1.SpaceMembershipTarget
					if restart {
						if request.Method != http.MethodDelete || request.URL.Query().Get("membershipId") != membership {
							t.Error("retry used a different removal request", request.RequestURI)
						}
					} else if body, _ := io.ReadAll(request.Body); request.Method != http.MethodPost ||
						protojson.Unmarshal(body, &input) != nil || input.MembershipId != membership {
						t.Error("retry used a different leave request", request.RequestURI, &input)
					}
					if !intent {
						intent = true
						writer.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if !mayCommit.Load() {
						writer.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					committed = true
					if restart {
						testWriteProto(t, writer, &v1.RemoveSpaceMemberResponse{Departure: departure})
					} else {
						testWriteProto(t, writer, &v1.LeaveSpaceResponse{Departure: departure})
					}
				case "/v1/s2/spaceDepartures":
					list := &v1.ListSpaceDeparturesResponse{}
					if committed && departure.Rooms[0].Status == pending {
						list.Departures = append(list.Departures, departure)
					}
					testWriteProto(t, writer, list)
				case "/v1/s2/spaces/space/departures/departure:confirm":
					if !committed || matrixCalls != 1 {
						t.Error("confirmed before commit and the single Matrix action")
					}
					if departure.Rooms[0].Status == pending {
						departure.Rooms[0].Status = confirmed
						close(done)
					}
					testWriteProto(t, writer, &v1.ConfirmSpaceDepartureResponse{Departure: departure})
				default:
					t.Error("unexpected recovery HTTP request", request.RequestURI)
					writer.WriteHeader(http.StatusNotFound)
				}
			}, func(_ context.Context, method string, params, result any) error {
				mu.Lock()
				defer mu.Unlock()
				query := params.(map[string]any)
				if !committed || query["membership_id"] != membership || query["departure_id"] != "departure" ||
					query["room_id"] != room || query["binding_id"] != binding ||
					(restart && (method != "room.kick" || query["mxid"] != target)) || (!restart && method != "room.leave") {
					t.Error("wrong Matrix compensation", method, query)
					return ErrHelperProtocol
				}
				matrixCalls++
				return s3SessionTestReply(result, revision.Add(1), map[string]any{"org.evernet.departure_receipt": map[string]any{
					"departure_id": "departure", "room_id": room, "target_mxid": target, "binding_id": binding,
					"membership_id": membership, "state": "left", "receipt": "proof",
				}})
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			depart := func(core *S3Core, generation uint64) S3Result[S3DepartureResult] {
				if restart {
					return core.RemoveSpaceMember(t.Context(), generation, space, target, membership)
				}
				return core.LeaveSpace(t.Context(), generation, space, membership)
			}
			first := depart(&core, generation)
			if !first.OK || first.Value.State != "pending_commit" || first.Value.MembershipID != membership {
				t.Fatal(first)
			}
			if restart {
				core.EndSession(generation)
				var recovered S3Core
				generation := startS3TestSession(t, &recovered, client, identity)
				list := recovered.ListSpaceDepartures(t.Context(), generation)
				if !list.OK || len(*list.Value) != 0 {
					t.Fatal("uncommitted intent appeared as a committed departure", list)
				}
				mayCommit.Store(true)
				if result := depart(&recovered, generation); !result.OK || result.Value.State != "revoked" {
					t.Fatal(result)
				}
			} else {
				mayCommit.Store(true)
				core.Refresh(generation)
			}
			waitS3Test(t, done)
			mu.Lock()
			defer mu.Unlock()
			if attempts < 2 || matrixCalls != 1 || departure.Rooms[0].Status != confirmed {
				t.Fatal(attempts, matrixCalls, departure)
			}
		})
	}
}

func TestS3DepartureReadCannotOutliveNewerState(t *testing.T) {
	for _, action := range []string{"confirm", "refresh", "list", "logout"} {
		t.Run(action, func(t *testing.T) {
			const room = "!pending:matrix"
			work := &v1.SpaceDeparture{SpaceId: "space", DepartureId: "departure", MembershipId: "member", Mxid: "@target:matrix",
				Rooms: []*v1.SpaceDepartureRoom{{MatrixRoomId: room, BindingId: "binding",
					Status: v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_PENDING}}}
			var revision atomic.Uint64
			var reads atomic.Int32
			var confirmed atomic.Bool
			reading, release := make(chan struct{}), make(chan struct{})
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/v1/s2/spaceDepartures":
					count := reads.Add(1)
					if count == 1 || confirmed.Load() || (count > 2 && (action == "list" || action == "logout")) {
						noS3Departures(t, writer, request)
						return
					}
					if count == 2 {
						close(reading)
						select {
						case <-release:
						case <-request.Context().Done():
							return
						}
					}
					testWriteProto(t, writer, &v1.ListSpaceDeparturesResponse{Departures: []*v1.SpaceDeparture{work}})
				case "/v1/s2/spaces/space/departures/departure:confirm":
					done := proto.CloneOf(work)
					done.Rooms[0].Status = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_CONFIRMED
					confirmed.Store(true)
					testWriteProto(t, writer, &v1.ConfirmSpaceDepartureResponse{Departure: done})
				default:
					t.Error("unexpected request", request.RequestURI)
				}
			}, func(_ context.Context, method string, _ any, result any) error {
				switch method {
				case "contact.card":
					return s3SessionTestReply(result, revision.Add(1), map[string]any{"card": "independent"})
				case "room.kick":
					return s3SessionTestReply(result, revision.Add(1), map[string]any{"org.evernet.departure_receipt": map[string]any{
						"departure_id": "departure", "room_id": room, "target_mxid": work.Mxid,
						"binding_id": "binding", "membership_id": "member", "state": "absent", "receipt": "proof",
					}})
				default:
					t.Error("unexpected RPC", method)
					return ErrHelperProtocol
				}
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			if version, changed, _ := core.Watch(generation); version.Revision == 0 {
				waitS3Test(t, changed)
			}
			late := make(chan S3Result[[]S3SpaceDeparture], 1)
			go func() { late <- core.ListSpaceDepartures(t.Context(), generation) }()
			waitS3Test(t, reading)
			if action == "logout" {
				core.EndSession(generation)
				next := startS3TestSession(t, &core, client, identity)
				close(release)
				old := <-late
				fresh := core.ListSpaceDepartures(t.Context(), next)
				if old.OK || old.Reason != "stale_session" || old.Value != nil || !fresh.OK || len(*fresh.Value) != 0 || next <= generation {
					t.Fatal("late HTTP reply crossed sessions", old, fresh)
				}
				return
			}
			newer := make(chan uint64, 1)
			go func() {
				switch action {
				case "confirm":
					result := core.ConfirmSpaceDeparture(t.Context(), generation, S3DepartureConfirmation{SpaceID: "space",
						DepartureID: "departure", MatrixRoomID: room, BindingID: "binding", MembershipID: "member"})
					if !result.OK || result.Value.Rooms[0].Status != "confirmed" {
						t.Error(result)
					}
					newer <- result.Revision
				case "refresh":
					_, changed, _ := core.Watch(generation)
					core.Refresh(generation)
					<-changed
					version, _, _ := core.Watch(generation)
					newer <- version.Revision
				case "list":
					result := core.ListSpaceDepartures(t.Context(), generation)
					if !result.OK || len(*result.Value) != 0 {
						t.Error(result)
					}
					newer <- result.Revision
				}
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
			defer cancel()
			card := core.GetContactCard(ctx, generation)
			if !card.OK || *card.Value != "independent" {
				t.Error("departure read blocked independent chat", card)
			}
			var current uint64
			select {
			case current = <-newer:
				close(release)
			case <-time.After(200 * time.Millisecond):
				close(release)
				current = <-newer
			}
			old := <-late
			if current == 0 || (action != "list" && !confirmed.Load()) ||
				(old.OK && len(*old.Value) != 0 && old.Revision >= current) {
				t.Fatal("stale pending room published over newer state", old, current)
			}
		})
	}
}

func TestS3SpaceSnapshotsCannotRegressAfterRemoval(t *testing.T) {
	for _, resource := range []string{"rooms", "members"} {
		t.Run(resource, func(t *testing.T) {
			const target = "@target:matrix"
			reading, release := make(chan struct{}), make(chan struct{})
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/v1/s2/spaces/space/" + resource:
					close(reading)
					<-release
					if resource == "rooms" {
						testWriteProto(t, writer, &v1.ListSpaceRoomsResponse{Rooms: []*v1.S3SpaceRoom{{
							MatrixRoomId: "!room:matrix", BindingId: "binding", CreatorMxid: "@owner:matrix", SendGeneration: "1",
						}}})
					} else {
						testWriteProto(t, writer, &v1.ListSpaceMembersResponse{Members: []*v1.S3SpaceMember{{
							Mxid: target, MembershipId: "member", Role: v1.S3SpaceMemberRole_S3_SPACE_MEMBER_ROLE_MEMBER,
						}}})
					}
				case "/v1/s2/spaces/space/members/" + s2Base64([]byte(target)):
					testWriteProto(t, writer, &v1.RemoveSpaceMemberResponse{Departure: &v1.SpaceDeparture{
						SpaceId: "space", DepartureId: "departure", MembershipId: "member", Mxid: target,
					}})
				default:
					noS3Departures(t, writer, request)
				}
			}, func(_ context.Context, method string, _, result any) error {
				if method != "contact.card" {
					t.Error("unexpected RPC", method)
				}
				return s3SessionTestReply(result, 1, map[string]any{"card": "independent"})
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			version := make(chan uint64, 1)
			go func() {
				if resource == "rooms" {
					result := core.ListSpaceRooms(t.Context(), generation, "space")
					if !result.OK || len(*result.Value) != 1 {
						t.Error(result)
					}
					version <- result.Revision
				} else {
					result := core.ListSpaceMembers(t.Context(), generation, "space")
					if !result.OK || len(*result.Value) != 1 {
						t.Error(result)
					}
					version <- result.Revision
				}
			}()
			waitS3Test(t, reading)
			removal := make(chan S3Result[S3DepartureResult], 1)
			go func() { removal <- core.RemoveSpaceMember(t.Context(), generation, "space", target, "member") }()
			ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
			defer cancel()
			card := core.GetContactCard(ctx, generation)
			close(release)
			removed, snapshot := <-removal, <-version
			if !card.OK || !removed.OK || removed.Value.State != "revoked" || snapshot >= removed.Revision {
				t.Fatal("blocked independent chat or published a pre-removal snapshot late", card, removed, snapshot)
			}
		})
	}
}

func TestS3DepartureConfirmationSurvivesRotatingAndEmptyPages(t *testing.T) {
	const room = "!selected:matrix"
	const pending = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_PENDING
	const confirmed = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_CONFIRMED
	work := &v1.SpaceDeparture{SpaceId: "space", DepartureId: "departure", MembershipId: "member", Mxid: "@target:matrix",
		Rooms: []*v1.SpaceDepartureRoom{{MatrixRoomId: room, BindingId: "binding", Status: pending}}}
	var reads, matrix, posts atomic.Int32
	var nonces sync.Map
	business := makeTestBusinessRPC("DEV-S3", 3)
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Error(err)
		}
		checkS2RequestSignature(t, request, body, business, &nonces)
		switch request.URL.Path {
		case "/v1/s2/spaceDepartures":
			list := &v1.ListSpaceDeparturesResponse{}
			switch reads.Add(1) {
			case 2:
				list.Departures = []*v1.SpaceDeparture{work}
			case 3:
				next := proto.CloneOf(work)
				next.Rooms = nil
				for index := range 16 {
					next.Rooms = append(next.Rooms, &v1.SpaceDepartureRoom{MatrixRoomId: fmt.Sprintf("!other-%d:matrix", index),
						BindingId: fmt.Sprintf("other-%d", index), Status: pending})
				}
				list.Departures = []*v1.SpaceDeparture{next}
			}
			testWriteProto(t, writer, list)
		case "/v1/s2/spaces/space/departures/departure:confirm":
			var proof v1.SpaceDepartureConfirmation
			if protojson.Unmarshal(body, &proof) != nil || proof.MatrixRoomId != room || proof.BindingId != "binding" ||
				proof.MembershipId != "member" || proof.Receipt != "original" {
				t.Error("wrong proof", &proof)
			}
			attempt := posts.Add(1)
			done := proto.CloneOf(work)
			for index := range 63 {
				done.Rooms = append(done.Rooms, &v1.SpaceDepartureRoom{MatrixRoomId: fmt.Sprintf("!extra-%d:matrix", index),
					BindingId: fmt.Sprintf("extra-%d", index), Status: pending})
			}
			done.Rooms[0].Status = confirmed
			done.Rooms[0], done.Rooms[63] = done.Rooms[63], done.Rooms[0]
			if attempt == 2 {
				done.Rooms[63].MatrixRoomId = "!different:matrix"
			}
			testWriteProto(t, writer, &v1.ConfirmSpaceDepartureResponse{Departure: done})
			if attempt == 1 {
				_, _ = io.WriteString(writer, strings.Repeat(" ", maxHTTPBodyBytes))
			}
		default:
			t.Error(request.RequestURI)
		}
	}, func(_ context.Context, method string, params, result any) error {
		query := params.(map[string]any)
		if method != "room.kick" || query["room_id"] != room || query["mxid"] != work.Mxid || query["membership_id"] != "member" {
			t.Error("wrong compensation", method, query)
			return ErrHelperProtocol
		}
		return s3SessionTestReply(result, uint64(matrix.Add(1)), map[string]any{"org.evernet.departure_receipt": map[string]any{
			"departure_id": "departure", "room_id": room, "target_mxid": work.Mxid,
			"binding_id": "binding", "membership_id": "member", "state": "absent", "receipt": "original",
		}})
	})
	var core S3Core
	generation := startS3TestSession(t, &core, client, identity)
	if version, changed, _ := core.Watch(generation); version.Revision == 0 {
		waitS3Test(t, changed)
	}
	for _, count := range []int{1, 16, 0} {
		page := core.ListSpaceDepartures(t.Context(), generation)
		if !page.OK || (count > 0 && (len(*page.Value) != 1 || len((*page.Value)[0].Rooms) != count)) {
			t.Fatal("wrong departure page", count, page)
		}
	}
	input := S3DepartureConfirmation{SpaceID: "space", DepartureID: "departure", MatrixRoomID: room, BindingID: "binding", MembershipID: "member"}
	wrong := input
	wrong.MembershipID = "other"
	if stale := core.ConfirmSpaceDeparture(t.Context(), generation, wrong); stale.OK || stale.Reason != "REASON_NOT_FOUND" || matrix.Load() != 0 {
		t.Fatal("applied a different membership", stale)
	}
	first := core.ConfirmSpaceDeparture(t.Context(), generation, input)
	if first.OK || first.Reason != "REASON_UNAVAILABLE" || posts.Load() != 1 {
		t.Fatal("rotated room lost or oversized confirmation accepted", first, posts.Load())
	}
	for _, want := range []int32{2, 3, 3} {
		_, changed, _ := core.Watch(generation)
		core.Refresh(generation)
		waitS3Test(t, changed)
		if posts.Load() != want || matrix.Load() != 1 {
			t.Fatal("retried without checking the selected room's confirmation", posts.Load(), matrix.Load())
		}
	}
	retry := core.ConfirmSpaceDeparture(t.Context(), generation, input)
	if !retry.OK || len(retry.Value.Rooms) != 64 || retry.Value.Rooms[63].MatrixRoomID != room ||
		retry.Value.Rooms[63].Status != "confirmed" || retry.Value.Rooms[0].Status != "pending" || matrix.Load() != 1 {
		t.Fatal("wrong confirmation after retry", retry, matrix.Load())
	}
	core.EndSession(generation)
	next := startS3TestSession(t, &core, client, identity)
	if result := core.ConfirmSpaceDeparture(t.Context(), next, input); result.OK || result.Reason != "REASON_NOT_FOUND" ||
		matrix.Load() != 1 || posts.Load() != 4 {
		t.Fatal("new session reused a cached selection or receipt", result)
	}
}

func TestS3PendingReceiptsSurviveCachePressure(t *testing.T) {
	client := &S2Client{rpc: s3TestRPC(func(_ context.Context, method string, _, _ any) error {
		t.Error("started another Matrix action without room for its proof", method)
		return ErrHelperProtocol
	})}
	session := &s3Session{client: client, ctx: t.Context(), serial: make(chan struct{}, 1),
		receipts: make(map[S3DepartureConfirmation]s3DepartureReceipt)}
	for index := range 256 {
		key := S3DepartureConfirmation{DepartureID: fmt.Sprintf("pending-%d", index)}
		session.receipts[key] = s3DepartureReceipt{Receipt: "unconfirmed"}
	}
	_, err := session.confirmDepartureRoom(t.Context(), S3DepartureConfirmation{DepartureID: "new"}, "@target:matrix")
	if !s3IsUnavailable(err) || len(session.receipts) != 256 {
		t.Fatal("started another Matrix action without room for its proof", err, len(session.receipts))
	}
}

func TestS3OversizedDepartureRecoversByOriginalMembership(t *testing.T) {
	for _, action := range []string{"leave", "remove"} {
		t.Run(action, func(t *testing.T) {
			business := makeTestBusinessRPC("DEV-S3", 3)
			target := business.identity().MXID
			if action == "remove" {
				target = "@target:matrix"
			}
			departure := &v1.SpaceDeparture{SpaceId: "space", DepartureId: "departure", MembershipId: "original", Mxid: target}
			for index := range 512 {
				departure.Rooms = append(departure.Rooms, &v1.SpaceDepartureRoom{
					MatrixRoomId: fmt.Sprintf("!%03d-%s:matrix", index, strings.Repeat("r", 80)),
					BindingId:    fmt.Sprintf("binding-%d", index), Status: v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_CONFIRMED,
				})
			}
			var calls atomic.Int32
			var nonces sync.Map
			replayed := make(chan struct{})
			client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
				body, err := io.ReadAll(request.Body)
				if err != nil {
					t.Error(err)
				}
				checkS2RequestSignature(t, request, body, business, &nonces)
				if request.URL.Path == "/v1/s2/spaceDepartures" {
					noS3Departures(t, writer, request)
					return
				}
				reply := proto.CloneOf(departure)
				attempt := calls.Add(1)
				if attempt > 1 {
					reply.Rooms = reply.Rooms[:64]
				}
				var response proto.Message
				if action == "remove" {
					if request.Method != http.MethodDelete || request.RequestURI != "/v1/s2/spaces/space/members/"+s2Base64([]byte(target))+"?membershipId=original" {
						t.Error("changed removal", request.RequestURI)
					}
					response = &v1.RemoveSpaceMemberResponse{Departure: reply}
				} else {
					var membership v1.SpaceMembershipTarget
					if request.Method != http.MethodPost || request.URL.Path != "/v1/s2/spaces/space:leave" ||
						protojson.Unmarshal(body, &membership) != nil || membership.MembershipId != "original" {
						t.Error("changed self departure", request.RequestURI, &membership)
					}
					response = &v1.LeaveSpaceResponse{Departure: reply}
				}
				data, err := protojson.Marshal(response)
				if err != nil || (len(data) > maxHTTPBodyBytes) != (attempt == 1) {
					t.Error("invalid single departure fixture", len(data), err)
				}
				_, _ = writer.Write(data)
				if attempt == 2 {
					close(replayed)
				}
			}, func(_ context.Context, method string, _, _ any) error {
				t.Error("repeated an already confirmed Matrix action", method)
				return ErrHelperProtocol
			})
			var core S3Core
			generation := startS3TestSession(t, &core, client, identity)
			submit := func() S3Result[S3DepartureResult] {
				if action == "remove" {
					return core.RemoveSpaceMember(t.Context(), generation, "space", target, "original")
				}
				return core.LeaveSpace(t.Context(), generation, "space", "original")
			}
			first := submit()
			if !first.OK || first.Value.State != "pending_commit" || first.Value.MembershipID != "original" || first.Value.Departure != nil {
				t.Fatal("oversized response treated as confirmed", first)
			}
			waitS3Test(t, replayed)
			result := submit()
			if !result.OK || result.Value.State != "revoked" || result.Value.Departure.DepartureID != "departure" ||
				len(result.Value.Departure.Rooms) != 64 || result.Revision <= first.Revision || calls.Load() != 3 {
				t.Fatal("bounded replay failed", result, calls.Load())
			}
		})
	}
}

func TestS3DeparturePageBoundsAndRotation(t *testing.T) {
	const pending = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_PENDING
	var reads, attempts atomic.Int32
	client, identity := newS3SessionTestClient(t, func(writer http.ResponseWriter, request *http.Request) {
		list := &v1.ListSpaceDeparturesResponse{}
		page := reads.Add(1)
		count := 16
		switch page {
		case 1, 2:
		case 3:
			count = 1024
		case 4:
			count = 1025
		default:
			t.Error("unbounded list requests", request.RequestURI)
		}
		for index := range count {
			list.Departures = append(list.Departures, &v1.SpaceDeparture{SpaceId: "space", DepartureId: fmt.Sprintf("dep-%d-%d", page, index),
				MembershipId: fmt.Sprintf("member-%d-%d", page, index), Mxid: fmt.Sprintf("@target-%d-%d:matrix", page, index),
				Rooms: []*v1.SpaceDepartureRoom{{MatrixRoomId: "!room:matrix", BindingId: "binding", Status: pending}}})
		}
		testWriteProto(t, writer, list)
	}, func(_ context.Context, method string, params, _ any) error {
		index := attempts.Add(1) - 1
		if method != "room.kick" || params.(map[string]any)["departure_id"] != fmt.Sprintf("dep-%d-%d", index/16+1, index%16) {
			t.Error("skipped or repeated rotating work", method, params)
		}
		return &HelperRPCError{Code: -32001}
	})
	var core S3Core
	generation := startS3TestSession(t, &core, client, identity)
	if version, changed, _ := core.Watch(generation); version.Revision == 0 {
		waitS3Test(t, changed)
	}
	_, changed, _ := core.Watch(generation)
	core.Refresh(generation)
	waitS3Test(t, changed)
	full := core.ListSpaceDepartures(t.Context(), generation)
	excess := core.ListSpaceDepartures(t.Context(), generation)
	if attempts.Load() != 32 || !full.OK || len(*full.Value) != 1024 || excess.OK || excess.Reason != "REASON_UNAVAILABLE" {
		t.Fatal("incorrect room limit or rotation", attempts.Load(), full, excess)
	}
}

func waitS3Test(t *testing.T, ready <-chan struct{}) {
	t.Helper()
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the S3 test step")
	}
}
