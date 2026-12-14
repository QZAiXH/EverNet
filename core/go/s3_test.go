package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestS3SignedSpaceListLimits(t *testing.T) {
	const owner = "@a:example.test"
	rooms := new(v1.ListSpaceRoomsResponse)
	members := new(v1.ListSpaceMembersResponse)
	invites := new(v1.ListSpaceInvitesResponse)
	for index := 1; index <= 1120; index++ {
		rooms.Rooms = append(rooms.Rooms, &v1.S3SpaceRoom{
			MatrixRoomId: fmt.Sprintf("!room-%d:local", index), BindingId: fmt.Sprintf("binding-%d", index),
			CreatorMxid: owner, SendGeneration: "1", Frozen: true,
		})
		member := &v1.S3SpaceMember{
			Mxid: fmt.Sprintf("@member-%d:local", index), MembershipId: fmt.Sprintf("member-%d", index),
			Role: v1.S3SpaceMemberRole_S3_SPACE_MEMBER_ROLE_MEMBER,
		}
		if index == 1 {
			member.Mxid, member.Role = owner, v1.S3SpaceMemberRole_S3_SPACE_MEMBER_ROLE_OWNER
		}
		members.Members = append(members.Members, member)
		invites.Invites = append(invites.Invites, &v1.S3SpaceInvite{
			InviteId: fmt.Sprintf("invite-%d", index), MaxUses: 1, ExpiresAt: timestamppb.New(time.Unix(1900000000, 0)),
			Status: v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_ACTIVE,
		})
	}
	checkSignedSpaceList(t, "spaces/space/rooms", 8<<20, rooms, rooms.Rooms, func(client *S2Client) ([]*v1.S3SpaceRoom, error) {
		reply, err := client.ListSpaceRooms(t.Context(), "space")
		return reply.GetRooms(), err
	})
	checkSignedSpaceList(t, "spaces/space/members", 8<<20, members, members.Members, func(client *S2Client) ([]*v1.S3SpaceMember, error) {
		reply, err := client.ListSpaceMembers(t.Context(), "space")
		return reply.GetMembers(), err
	})
	checkSignedSpaceList(t, "spaces/space/invites", 8<<20, invites, invites.Invites, func(client *S2Client) ([]*v1.S3SpaceInvite, error) {
		reply, err := client.ListSpaceInvites(t.Context(), "space")
		return reply.GetInvites(), err
	})
	spaces := &v1.ListSpacesResponse{Spaces: []*v1.Space{{SpaceId: "space"}}}
	checkSignedSpaceList(t, "spaces", 64<<10, spaces, spaces.Spaces, func(client *S2Client) ([]*v1.Space, error) {
		reply, err := client.ListSpaces(t.Context())
		return reply.GetSpaces(), err
	})
	departures := &v1.ListSpaceDeparturesResponse{Departures: []*v1.SpaceDeparture{{DepartureId: "departure"}}}
	checkSignedSpaceList(t, "spaceDepartures", 4<<20, departures, departures.Departures, func(client *S2Client) ([]*v1.SpaceDeparture, error) {
		reply, err := client.ListSpaceDepartures(t.Context())
		return reply.GetDepartures(), err
	})
}

func checkSignedSpaceList[Item proto.Message](t *testing.T, path string, limit int,
	response proto.Message, want []Item, read func(*S2Client) ([]Item, error),
) {
	t.Helper()
	wire, err := (protojson.MarshalOptions{EmitDefaultValues: true}).Marshal(response)
	if err != nil || len(wire) > limit || (limit == 8<<20 && len(wire) <= 64<<10) {
		t.Fatalf("invalid %s fixture size %d: %v", path, len(wire), err)
	}
	padded := bytes.Repeat([]byte(" "), limit+1)
	copy(padded, wire)
	for _, size := range []int{len(wire), limit, limit + 1} {
		t.Run(fmt.Sprintf("%s/%d", path, size), func(t *testing.T) {
			rpc := makeTestBusinessRPC("DEV-S3", 3)
			var nonces sync.Map
			client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
				checkS2RequestSignature(t, request, nil, rpc, &nonces)
				if request.Method != http.MethodGet || request.RequestURI != "/v1/s2/"+path {
					t.Error("unexpected list request", request.Method, request.RequestURI)
				}
				writer.Header().Set("Content-Type", "application/protojson")
				writer.Header().Set("Content-Length", fmt.Sprint(size))
				_, _ = writer.Write(padded[:size])
			})
			registerS3TestDevice(client, rpc.identity())
			got, err := read(client)
			if size > limit {
				var failure *HTTPError
				if !errors.As(err, &failure) || failure.Kind != HTTPInvalidResponse || len(got) != 0 {
					t.Fatalf("oversized response returned %d items: %v", len(got), err)
				}
				return
			}
			if err != nil || len(got) != len(want) {
				t.Fatalf("read %d/%d items from %d bytes: %v", len(got), len(want), size, err)
			}
			for index, item := range got {
				if !proto.Equal(item, want[index]) {
					t.Fatalf("item %d: got %v, want %v", index, item, want[index])
				}
			}
		})
	}
}

func TestS3SignedSpaceRoutes(t *testing.T) {
	rpc := makeTestBusinessRPC("DEV-S3", 2)
	var nonces sync.Map
	calls := make(chan string, 8)
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Error(err)
		}
		checkS2RequestSignature(t, request, body, rpc, &nonces)
		writer.Header().Set("Content-Type", "application/json")
		calls <- request.Method + " " + request.RequestURI
		switch request.URL.Path {
		case "/v1/s2/spaces/space/invites:create":
			var options v1.S3SpaceInviteOptions
			if err := protojson.Unmarshal(body, &options); err != nil || options.GetTtlSeconds() != 900 || options.MaxUses != nil {
				t.Error("creation options must be the body with omission preserved")
			}
			testWriteProto(t, writer, &v1.CreateS3SpaceInviteResponse{InviteId: "new", Code: "new-code",
				CreatedAt: timestamppb.Now(), ExpiresAt: timestamppb.New(time.Now().Add(15 * time.Minute)), MaxUses: 1})
		case "/v1/s2/spaces/space/invites":
			testWriteProto(t, writer, &v1.ListSpaceInvitesResponse{Invites: []*v1.S3SpaceInvite{{
				InviteId: "old", ExpiresAt: timestamppb.Now(), MaxUses: 1, Status: v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_REVOKED,
			}}})
		case "/v1/s2/spaces:join":
			var input v1.JoinSpaceRequest
			if err := protojson.Unmarshal(body, &input); err != nil || (input.GetCode() != "new-code" && input.GetCode() != "old-code") {
				t.Error("space invitations must use the original code endpoint")
			}
			testWriteProto(t, writer, &v1.JoinSpaceResponse{})
		case "/v1/s2/spaces/space/invites/old", "/v1/s2/spaces/space/rooms/IWdyb3VwOm1hdHJpeA":
			_, _ = writer.Write([]byte(`{}`))
		default:
			t.Error("unexpected S3 URL", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	})
	registerS3TestDevice(client, rpc.identity())
	zero, ttl := uint32(0), uint32(900)
	if _, err := client.CreateS3SpaceInvite(t.Context(), "space", &v1.S3SpaceInviteOptions{MaxUses: &zero}); err == nil {
		t.Fatal("explicit zero was accepted")
	}
	invite, err := client.CreateS3SpaceInvite(t.Context(), "space", &v1.S3SpaceInviteOptions{TtlSeconds: &ttl})
	if err != nil || invite.GetInviteId() != "new" {
		t.Fatal(invite, err)
	}
	list, err := client.ListSpaceInvites(t.Context(), "space")
	if err != nil || len(list.GetInvites()) != 1 || list.GetInvites()[0].GetCreatedAt() != nil {
		t.Fatal(list, err)
	}
	if err := client.RevokeSpaceInvite(t.Context(), "space", "old"); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"old-code", "evernet://space-invite?v=1&code=" + invite.GetCode()} {
		if _, err := client.JoinSpace(t.Context(), &v1.JoinSpaceRequest{Code: code}); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.UnbindSpaceRoom(t.Context(), "space", "!group:matrix", "binding"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"POST /v1/s2/spaces/space/invites:create", "GET /v1/s2/spaces/space/invites",
		"DELETE /v1/s2/spaces/space/invites/old", "POST /v1/s2/spaces:join", "POST /v1/s2/spaces:join",
		"DELETE /v1/s2/spaces/space/rooms/IWdyb3VwOm1hdHJpeA?bindingId=binding",
	} {
		select {
		case got := <-calls:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		default:
			t.Fatalf("missing %q", want)
		}
	}
}

func registerS3TestDevice(client *S2Client, identity businessIdentity) {
	client.identity = identity
	client.registration = &v1.RegisterDeviceResponse{Outcome: &v1.RegisterDeviceResponse_Device{
		Device: &v1.RegisteredDevice{DeviceRef: "s3-device", Mxid: identity.MXID, DeviceId: identity.DeviceID, DevicePub: identity.DevicePub},
	}}
}

type s3TestRPC func(context.Context, string, any, any) error

func (rpc s3TestRPC) Call(ctx context.Context, method string, params, result any) error {
	return rpc(ctx, method, params, result)
}

func s3TestReply(result any, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, result)
}

func TestS3QueueProjectionDistinguishesExpiredSenderJoin(t *testing.T) {
	body := "original"
	for _, test := range []struct {
		state, lastError, wantState, wantReason string
	}{
		{"sending", "sender_join_expired", "failed", "REASON_INVALID_REQUEST"},
		{"sending", "admission_required", "failed", "REASON_FORBIDDEN"},
		{"sending", "verification_required", "failed", "REASON_FORBIDDEN"},
		{"sending", "send_failed", "failed", "REASON_UNAVAILABLE"},
		{"reconciling", "reconciliation_pending", "reconciling", ""},
		{"cancelled", "", "cancelled", ""},
	} {
		t.Run(test.state+"/"+test.lastError, func(t *testing.T) {
			operation := s3OperationWire{
				OperationID: "op", TransactionID: "op", RoomID: "!test:matrix",
				State: test.state, LastError: test.lastError,
				Action: &S3ChatAction{Kind: "edit", TargetEventID: "$original", Text: &body},
			}
			got, err := operation.project()
			if err != nil || got == nil || got.State != test.wantState || got.Reason != test.wantReason ||
				got.OperationID != operation.OperationID || got.Action != *operation.Action || got.EventID != "" {
				t.Fatalf("projected %+v, err %v, want %s %s", got, err, test.wantState, test.wantReason)
			}
		})
	}
}

func TestS3QueueProjectionsDoNotRecoverMissingAction(t *testing.T) {
	for kind, action := range map[string]string{
		"original": `{"kind":"text","text":"secret"}`,
		"edit":     `{"kind":"edit","target_event_id":"$original","text":"secret"}`,
	} {
		t.Run(kind, func(t *testing.T) {
			const prefix = `{"operation_id":"op","txn_id":"op","room_id":"!test:matrix","state":"sent","event_id":"$event",`
			var operation s3OperationWire
			if err := json.Unmarshal([]byte(prefix+`"action":`+action+`}`), &operation); err != nil {
				t.Fatal(err)
			}
			if visible, err := operation.project(); err != nil || visible == nil || visible.Action.Text == nil || *visible.Action.Text != "secret" {
				t.Fatal(visible, err)
			}
			for _, marker := range []string{`"cleared":true`, `"redacted":true`} {
				var missing s3OperationWire
				if err := json.Unmarshal([]byte(prefix+marker+`}`), &missing); err != nil {
					t.Fatal(err)
				}
				if visible, err := missing.project(); err != nil || visible != nil {
					t.Fatalf("missing action was projected: %+v %v", visible, err)
				}
			}
		})
	}
}
