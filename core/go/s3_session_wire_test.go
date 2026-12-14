package core

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"reflect"
	"testing"
)

func s3WireSuccess[Value any](value Value) S3Result[Value] {
	return S3Result[Value]{S3Version: S3Version{SessionGeneration: 3, Revision: 7}, OK: true, Value: &value}
}

func TestS3ResultMyGoJSON(test *testing.T) {
	emptyPage := map[string]any{"items": []any{}, "next_cursor": nil}
	for _, sample := range []struct {
		name   string
		result any
		value  any
	}{
		{"departures", s3WireSuccess([]S3SpaceDeparture{}), []any{}},
		{"invites", s3WireSuccess([]S3SpaceInvite{}), []any{}},
		{"members", s3WireSuccess([]S3SpaceMember{}), []any{}},
		{"rooms", s3WireSuccess([]S3SpaceRoom{}), []any{}},
		{"pending_users", s3WireSuccess([]string{}), []any{}},
		{"nil_slice", s3WireSuccess([]S3SpaceDeparture(nil)), []any{}},
		{"void", s3WireSuccess[any](nil), nil},
		{"empty_string", s3WireSuccess(""), ""},
		{"empty_object", s3WireSuccess(struct{}{}), map[string]any{}},
		{"false", s3WireSuccess(false), false},
		{"zero", s3WireSuccess(0), float64(0)},
		{"room_page", s3WireSuccess(S3Page[S3Room]{Items: []S3Room{}}), emptyPage},
		{"member_page", s3WireSuccess(S3Page[S3RoomMember]{Items: []S3RoomMember{}}), emptyPage},
		{"invite_page", s3WireSuccess(S3Page[S3RoomInvite]{Items: []S3RoomInvite{}}), emptyPage},
		{"timeline_page", s3WireSuccess(S3Page[S3TimelineItem]{Items: []S3TimelineItem{}}), emptyPage},
		{"operation_page", s3WireSuccess(S3Page[S3Operation]{Items: []S3Operation{}}), emptyPage},
		{"nonempty", s3WireSuccess([]S3SpaceDeparture{{DepartureID: "d1", Rooms: []S3DepartureRoom{}}}),
			[]any{map[string]any{"space_id": "", "departure_id": "d1", "mxid": "", "membership_id": "", "rooms": []any{}}}},
	} {
		test.Run(sample.name, func(test *testing.T) {
			checkS3MyGoJSON(test, sample.result, map[string]any{
				"session_generation": float64(3), "revision": float64(7), "ok": true, "value": sample.value,
			})
		})
	}
	test.Run("failure", func(test *testing.T) {
		result := S3Result[[]S3SpaceDeparture]{S3Version: S3Version{SessionGeneration: 3}, Reason: "stale_session"}
		checkS3MyGoJSON(test, result, map[string]any{
			"session_generation": float64(3), "revision": float64(0), "ok": false, "reason": "stale_session",
		})
	})
}

func TestS3RoomSendStateMyGoJSON(test *testing.T) {
	emptyIDs := []string{}
	departureIDs := []string{"d1"}
	pendingMembers := []S3PendingMember{{MXID: "@member:example.test", Reason: "unverified"}}
	for _, sample := range []struct {
		name   string
		send   S3RoomSendState
		frozen bool
		want   map[string]any
	}{
		{"frozen_projection", S3RoomSendState{State: "ready"}, true,
			map[string]any{"state": "frozen", "departure_ids": []any{}}},
		{"frozen_empty", S3RoomSendState{State: "frozen", DepartureIDs: &emptyIDs}, false,
			map[string]any{"state": "frozen", "departure_ids": []any{}}},
		{"frozen_nonempty", S3RoomSendState{State: "frozen", DepartureIDs: &departureIDs}, false,
			map[string]any{"state": "frozen", "departure_ids": []any{"d1"}}},
		{"ready", S3RoomSendState{State: "ready"}, false, map[string]any{"state": "ready"}},
		{"syncing_members", S3RoomSendState{State: "syncing_members"}, false, map[string]any{"state": "syncing_members"}},
		{"rotating_keys", S3RoomSendState{State: "rotating_keys"}, false, map[string]any{"state": "rotating_keys"}},
		{"pending_verification", S3RoomSendState{State: "pending_verification", PendingMembers: pendingMembers}, false,
			map[string]any{"state": "pending_verification", "pending_members": []any{
				map[string]any{"mxid": "@member:example.test", "reason": "unverified"},
			}}},
	} {
		test.Run(sample.name, func(test *testing.T) {
			const generation = "2"
			send := sample.send
			send.SendGeneration = generation
			session := &s3Session{}
			room, err := session.projectRoom(test.Context(), s3RoomWire{
				S3Room: S3Room{
					RoomID: "!room:example.test", Membership: "joined", JoinEventID: "$join", Kind: "space_room",
					SpaceID: "space", BindingID: "binding", Permissions: &S3RoomPermissions{}, Send: &send,
				},
				Frozen: sample.frozen, SendGeneration: generation,
			})
			if err != nil {
				test.Fatal(err)
			}
			sample.want["send_generation"] = generation
			checkS3MyGoJSON(test, room.Send, sample.want)
		})
	}
}

func checkS3MyGoJSON(test *testing.T, result any, want map[string]any) {
	test.Helper()
	options := jsonv2.JoinOptions(json.FormatDurationAsNano(true), jsontext.EscapeForJS(true))
	wire, err := jsonv2.Marshal(result, options)
	if err != nil {
		test.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(wire, &got); err != nil {
		test.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		test.Errorf("MyGo result = %s, want %#v", wire, want)
	}
}
