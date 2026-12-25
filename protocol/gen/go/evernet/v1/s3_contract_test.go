package v1_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/go-kratos/kratos/v3/middleware"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gopkg.in/yaml.v3"
)

const s3SpacePath = "/v1/s2/spaces/space-1"

func TestS3SpaceServiceIsIndependent(t *testing.T) {
	for name, count := range map[string]int{
		"evernet.v1.ControlPlaneService":      2,
		"evernet.v1.S2ControlPlaneService":    19,
		"evernet.v1.UnifiedRevocationService": 4,
		"evernet.v1.S3SpaceService":           12,
	} {
		service, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(name))
		if err != nil {
			t.Fatal(err)
		}
		if got := service.(protoreflect.ServiceDescriptor).Methods().Len(); got != count {
			t.Errorf("%s method count = %d, want %d", name, got, count)
		}
	}
}

type s3ContractService struct {
	v1.S3SpaceServiceHTTPServer
}

var (
	s3CreatedAt = timestamppb.New(time.Unix(1800000000, 0))
	s3Room      = &v1.S3SpaceRoom{
		MatrixRoomId: "!example:matrix.test", Name: "Example", CreatorMxid: "@owner:matrix.test",
		BindingId: "binding-1", SendGeneration: "9007199254740993", Frozen: true,
	}
	s3Departure = &v1.SpaceDeparture{
		DepartureId: "departure-1", SpaceId: "space-1", Mxid: "@member:matrix.test", MembershipId: "membership-1",
		Rooms: []*v1.SpaceDepartureRoom{
			{MatrixRoomId: s3Room.MatrixRoomId, BindingId: s3Room.BindingId, Status: v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_PENDING},
			{MatrixRoomId: "!done:matrix.test", BindingId: "binding-2", Status: v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_CONFIRMED},
		},
	}
)

func (s3ContractService) CreateS3SpaceInvite(_ context.Context, request *v1.CreateS3SpaceInviteRequest) (*v1.CreateS3SpaceInviteResponse, error) {
	maxUses, ttl, err := request.GetOptions().Limits()
	if err != nil {
		return nil, err
	}
	return &v1.CreateS3SpaceInviteResponse{
		InviteId: "space-invite-1", Code: "new-code", CreatedAt: s3CreatedAt, MaxUses: maxUses,
		ExpiresAt: timestamppb.New(s3CreatedAt.AsTime().Add(time.Duration(ttl) * time.Second)),
	}, nil
}

func (s3ContractService) ListSpaceInvites(context.Context, *v1.ListSpaceInvitesRequest) (*v1.ListSpaceInvitesResponse, error) {
	return &v1.ListSpaceInvitesResponse{Invites: []*v1.S3SpaceInvite{
		{InviteId: "legacy-invite-1", ExpiresAt: s3CreatedAt, MaxUses: 1, UsedCount: 1, Status: v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_EXHAUSTED},
		{InviteId: "space-invite-1", CreatedAt: s3CreatedAt, ExpiresAt: s3CreatedAt, MaxUses: 1, Status: v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_REVOKED},
	}}, nil
}

func (s3ContractService) RevokeSpaceInvite(context.Context, *v1.RevokeSpaceInviteRequest) (*v1.RevokeSpaceInviteResponse, error) {
	return &v1.RevokeSpaceInviteResponse{}, nil
}

func (s3ContractService) ListSpaceMembers(context.Context, *v1.ListSpaceMembersRequest) (*v1.ListSpaceMembersResponse, error) {
	return &v1.ListSpaceMembersResponse{Members: []*v1.S3SpaceMember{
		{Mxid: s3Departure.Mxid, MembershipId: s3Departure.MembershipId, Role: v1.S3SpaceMemberRole_S3_SPACE_MEMBER_ROLE_MEMBER},
	}}, nil
}

func (s3ContractService) ListSpaceRooms(context.Context, *v1.ListSpaceRoomsRequest) (*v1.ListSpaceRoomsResponse, error) {
	return &v1.ListSpaceRoomsResponse{Rooms: []*v1.S3SpaceRoom{s3Room}}, nil
}

func (s3ContractService) PrepareSpaceRoom(context.Context, *v1.PrepareSpaceRoomRequest) (*v1.PrepareSpaceRoomResponse, error) {
	return &v1.PrepareSpaceRoomResponse{RoomCreationCredential: "one-time", ExpiresAt: s3CreatedAt}, nil
}

func (s3ContractService) BindSpaceRoom(context.Context, *v1.BindSpaceRoomRequest) (*v1.BindSpaceRoomResponse, error) {
	return &v1.BindSpaceRoomResponse{Room: s3Room}, nil
}

func (s3ContractService) UnbindSpaceRoom(context.Context, *v1.UnbindSpaceRoomRequest) (*v1.UnbindSpaceRoomResponse, error) {
	return &v1.UnbindSpaceRoomResponse{}, nil
}

func (s3ContractService) LeaveSpace(context.Context, *v1.LeaveSpaceRequest) (*v1.LeaveSpaceResponse, error) {
	return &v1.LeaveSpaceResponse{Departure: s3Departure}, nil
}

func (s3ContractService) RemoveSpaceMember(context.Context, *v1.RemoveSpaceMemberRequest) (*v1.RemoveSpaceMemberResponse, error) {
	return &v1.RemoveSpaceMemberResponse{Departure: s3Departure}, nil
}

func (s3ContractService) ListSpaceDepartures(context.Context, *v1.ListSpaceDeparturesRequest) (*v1.ListSpaceDeparturesResponse, error) {
	return &v1.ListSpaceDeparturesResponse{Departures: []*v1.SpaceDeparture{s3Departure}}, nil
}

func (s3ContractService) ConfirmSpaceDeparture(context.Context, *v1.ConfirmSpaceDepartureRequest) (*v1.ConfirmSpaceDepartureResponse, error) {
	departure := proto.CloneOf(s3Departure)
	departure.Rooms[0].Status = v1.SpaceDepartureRoomStatus_SPACE_DEPARTURE_ROOM_STATUS_CONFIRMED
	return &v1.ConfirmSpaceDepartureResponse{Departure: departure}, nil
}

type s3HTTPCase struct {
	method, path, body, permission string
	input                          proto.Message
	invoke                         func(context.Context, v1.S3SpaceServiceHTTPClient, proto.Message) (proto.Message, error)
}

func s3Call[Input, Output proto.Message](call func(v1.S3SpaceServiceHTTPClient, context.Context, Input, ...khttp.CallOption) (Output, error)) func(context.Context, v1.S3SpaceServiceHTTPClient, proto.Message) (proto.Message, error) {
	return func(ctx context.Context, client v1.S3SpaceServiceHTTPClient, input proto.Message) (proto.Message, error) {
		return call(client, ctx, input.(Input))
	}
}

func s3HTTPCases() []s3HTTPCase {
	b64 := func(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }
	return []s3HTTPCase{
		{http.MethodPost, s3SpacePath + "/invites:create", `{"maxUses":2,"ttlSeconds":604800}`, "Space owner",
			&v1.CreateS3SpaceInviteRequest{SpaceId: "space-1", Options: &v1.S3SpaceInviteOptions{MaxUses: proto.Uint32(2), TtlSeconds: proto.Uint32(604800)}},
			s3Call(v1.S3SpaceServiceHTTPClient.CreateS3SpaceInvite)},
		{http.MethodGet, s3SpacePath + "/invites", "", "Space owner",
			&v1.ListSpaceInvitesRequest{SpaceId: "space-1"}, s3Call(v1.S3SpaceServiceHTTPClient.ListSpaceInvites)},
		{http.MethodDelete, s3SpacePath + "/invites/space-invite-1", "", "Space owner",
			&v1.RevokeSpaceInviteRequest{SpaceId: "space-1", InviteId: "space-invite-1"}, s3Call(v1.S3SpaceServiceHTTPClient.RevokeSpaceInvite)},
		{http.MethodGet, s3SpacePath + "/members", "", "Space member",
			&v1.ListSpaceMembersRequest{SpaceId: "space-1"}, s3Call(v1.S3SpaceServiceHTTPClient.ListSpaceMembers)},
		{http.MethodGet, s3SpacePath + "/rooms", "", "Space member",
			&v1.ListSpaceRoomsRequest{SpaceId: "space-1"}, s3Call(v1.S3SpaceServiceHTTPClient.ListSpaceRooms)},
		{http.MethodPost, s3SpacePath + "/rooms:prepare", "", "Space owner",
			&v1.PrepareSpaceRoomRequest{SpaceId: "space-1"}, s3Call(v1.S3SpaceServiceHTTPClient.PrepareSpaceRoom)},
		{http.MethodPost, s3SpacePath + "/rooms", `{"matrixRoomId":"!example:matrix.test","roomCreationCredential":"one-time","creationReceipt":"entry-proof"}`, "Space owner",
			&v1.BindSpaceRoomRequest{SpaceId: "space-1", Binding: &v1.SpaceRoomBinding{
				MatrixRoomId: s3Room.MatrixRoomId, RoomCreationCredential: "one-time", CreationReceipt: "entry-proof",
			}}, s3Call(v1.S3SpaceServiceHTTPClient.BindSpaceRoom)},
		{http.MethodDelete, s3SpacePath + "/rooms/" + b64(s3Room.MatrixRoomId) + "?bindingId=binding-1", "", "Space owner",
			&v1.UnbindSpaceRoomRequest{SpaceId: "space-1", RoomIdB64: b64(s3Room.MatrixRoomId), BindingId: "binding-1"},
			s3Call(v1.S3SpaceServiceHTTPClient.UnbindSpaceRoom)},
		{http.MethodPost, s3SpacePath + ":leave", `{"membershipId":"membership-1"}`, "Departing member",
			&v1.LeaveSpaceRequest{SpaceId: "space-1", Membership: &v1.SpaceMembershipTarget{MembershipId: "membership-1"}},
			s3Call(v1.S3SpaceServiceHTTPClient.LeaveSpace)},
		{http.MethodDelete, s3SpacePath + "/members/" + b64(s3Departure.Mxid) + "?membershipId=membership-1", "", "Space owner",
			&v1.RemoveSpaceMemberRequest{SpaceId: "space-1", MxidB64: b64(s3Departure.Mxid), MembershipId: "membership-1"},
			s3Call(v1.S3SpaceServiceHTTPClient.RemoveSpaceMember)},
		{http.MethodGet, "/v1/s2/spaceDepartures", "", "Departing account or space owner",
			&v1.ListSpaceDeparturesRequest{}, s3Call(v1.S3SpaceServiceHTTPClient.ListSpaceDepartures)},
		{http.MethodPost, s3SpacePath + "/departures/departure-1:confirm", `{"matrixRoomId":"!example:matrix.test","bindingId":"binding-1","membershipId":"membership-1","receipt":"verified-exit"}`, "Departing account or space owner",
			&v1.ConfirmSpaceDepartureRequest{SpaceId: "space-1", DepartureId: "departure-1", Confirmation: &v1.SpaceDepartureConfirmation{
				MatrixRoomId: s3Room.MatrixRoomId, BindingId: "binding-1", MembershipId: "membership-1", Receipt: "verified-exit",
			}}, s3Call(v1.S3SpaceServiceHTTPClient.ConfirmSpaceDeparture)},
	}
}

func TestS3GeneratedHTTPBindings(t *testing.T) {
	for _, scenario := range s3HTTPCases() {
		for _, media := range []string{"application/json", "application/protojson"} {
			t.Run(scenario.method+" "+scenario.path+" "+media, func(t *testing.T) {
				calls := 0
				var responseMessage proto.Message
				options := append(v1.S2HTTPJSONOptions(), khttp.Middleware(func(next middleware.Handler) middleware.Handler {
					return func(ctx context.Context, request any) (any, error) {
						if got := request.(proto.Message); !proto.Equal(got, scenario.input) {
							t.Fatalf("bound request = %s, want %s", got, scenario.input)
						}
						reply, err := next(ctx, request)
						if err == nil {
							responseMessage = reply.(proto.Message)
						}
						return reply, err
					}
				}))
				server := khttp.NewServer(options...)
				v1.RegisterControlPlaneServiceHTTPServer(server, controlPlane{})
				v1.RegisterS2ControlPlaneServiceHTTPServer(server, s2ContractService{})
				v1.RegisterUnifiedRevocationServiceHTTPServer(server, s2ContractService{})
				v1.RegisterS3SpaceServiceHTTPServer(server, s3ContractService{})
				transport := s2RoundTripper(func(request *http.Request) (*http.Response, error) {
					calls++
					if request.Method != scenario.method || request.URL.RequestURI() != scenario.path {
						t.Fatalf("got %s %s, want %s %s", request.Method, request.URL.RequestURI(), scenario.method, scenario.path)
					}
					if request.Body != nil {
						body, err := io.ReadAll(request.Body)
						request.Body.Close()
						if err != nil {
							t.Fatal(err)
						}
						assertJSON(t, string(body), scenario.body)
						request.Body = io.NopCloser(strings.NewReader(string(body)))
					} else if scenario.body != "" {
						t.Fatal("missing request body")
					}
					request.Header.Set("Content-Type", media)
					request.Header.Set("Accept", media)
					response := httptest.NewRecorder()
					server.ServeHTTP(response, request)
					if response.Code != 200 || response.Header().Get("Content-Type") != media {
						t.Fatalf("got %d %s: %s", response.Code, response.Header().Get("Content-Type"), response.Body)
					}
					return response.Result(), nil
				})
				client, err := khttp.NewClient(t.Context(), khttp.WithEndpoint("https://control.example.test"),
					khttp.WithRequestEncoder(encodeS3TestRequest), khttp.WithTransport(transport))
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				got, err := scenario.invoke(t.Context(), v1.NewS3SpaceServiceHTTPClient(client), scenario.input)
				if err != nil || calls != 1 {
					t.Fatalf("call count %d, err %v", calls, err)
				}
				if !proto.Equal(got, responseMessage) {
					t.Fatalf("decoded reply = %s, want %s", got, responseMessage)
				}
			})
		}
	}
}

func encodeS3TestRequest(_ context.Context, _ string, input any) ([]byte, error) {
	return protojson.Marshal(input.(proto.Message))
}

func TestS3InviteOptionPresenceAndBounds(t *testing.T) {
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	v1.RegisterS2ControlPlaneServiceHTTPServer(server, s2ContractService{})
	v1.RegisterS3SpaceServiceHTTPServer(server, s3ContractService{})
	for _, scenario := range []struct {
		body    string
		maxUses uint32
		ttl     time.Duration
	}{
		{``, 1, 604800 * time.Second},
		{`{}`, 1, 604800 * time.Second},
		{`{"maxUses":1,"ttlSeconds":600}`, 1, 600 * time.Second},
		{`{"maxUses":100,"ttlSeconds":2592000}`, 100, 2592000 * time.Second},
		{`{"maxUses":0}`, 0, 0},
		{`{"maxUses":101}`, 0, 0},
		{`{"ttlSeconds":0}`, 0, 0},
		{`{"ttlSeconds":599}`, 0, 0},
		{`{"ttlSeconds":2592001}`, 0, 0},
	} {
		request := httptest.NewRequest(http.MethodPost, s3SpacePath+"/invites:create", strings.NewReader(scenario.body))
		if scenario.body != "" {
			request.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		if scenario.maxUses == 0 {
			if response.Code != 400 || !strings.Contains(response.Body.String(), `"reason":"REASON_INVALID_REQUEST"`) {
				t.Fatalf("invalid options %s got %d %s", scenario.body, response.Code, response.Body)
			}
			continue
		}
		want := fmt.Sprintf(`{"inviteId":"space-invite-1","code":"new-code","maxUses":%d,"createdAt":"%s","expiresAt":"%s"}`,
			scenario.maxUses, s3CreatedAt.AsTime().Format(time.RFC3339), s3CreatedAt.AsTime().Add(scenario.ttl).Format(time.RFC3339))
		if response.Code != 200 {
			t.Fatalf("options %s got %d %s", scenario.body, response.Code, response.Body)
		}
		assertJSON(t, response.Body.String(), want)
	}
}

func TestS3GeneratedClientOmitsInviteOptions(t *testing.T) {
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	v1.RegisterS3SpaceServiceHTTPServer(server, s3ContractService{})
	endpoint := httptest.NewTestServer(t, server)
	transport := endpoint.Client().Transport
	client, err := khttp.NewClient(t.Context(), khttp.WithEndpoint(endpoint.URL), khttp.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	reply, err := v1.NewS3SpaceServiceHTTPClient(client).CreateS3SpaceInvite(t.Context(), &v1.CreateS3SpaceInviteRequest{SpaceId: "space-1"})
	if err != nil || reply.GetMaxUses() != 1 || reply.GetExpiresAt().AsTime().Sub(reply.GetCreatedAt().AsTime()) != 7*24*time.Hour {
		t.Fatalf("default invite = %v, err %v", reply, err)
	}
}

func TestS3RequiredRoomAndDepartureBindings(t *testing.T) {
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	v1.RegisterS3SpaceServiceHTTPServer(server, s3ContractService{})
	room := base64.RawURLEncoding.EncodeToString([]byte(s3Room.MatrixRoomId))
	member := base64.RawURLEncoding.EncodeToString([]byte(s3Departure.Mxid))
	for _, scenario := range []struct{ method, path, body string }{
		{http.MethodDelete, s3SpacePath + "/rooms/" + room, ""},
		{http.MethodDelete, s3SpacePath + "/rooms/" + room + "?bindingId=binding-1&bindingId=binding-2", ""},
		{http.MethodDelete, s3SpacePath + "/rooms/" + room + "=?bindingId=binding-1", ""},
		{http.MethodDelete, s3SpacePath + "/members/" + member + "?membershipId=", ""},
		{http.MethodDelete, s3SpacePath + "/members/" + member + "?membership_id=membership-1", ""},
		{http.MethodPost, s3SpacePath + "/rooms", `{"matrixRoomId":"!example:matrix.test","roomCreationCredential":"one-time"}`},
		{http.MethodPost, s3SpacePath + ":leave", `{}`},
		{http.MethodPost, s3SpacePath + ":leave?membership.membershipId=membership-1", `{}`},
		{http.MethodPost, s3SpacePath + "/departures/departure-1:confirm", `{"matrixRoomId":"!example:matrix.test","bindingId":"binding-1","membershipId":"membership-1"}`},
		{http.MethodGet, "/v1/s2/spaceDepartures?mxid=@other:matrix.test", ""},
	} {
		request := httptest.NewRequest(scenario.method, scenario.path, strings.NewReader(scenario.body))
		request.Header.Set("Content-Type", "application/protojson")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		if response.Code != 400 || !strings.Contains(response.Body.String(), `"reason":"REASON_INVALID_REQUEST"`) {
			t.Errorf("%s %s got %d %s", scenario.method, scenario.path, response.Code, response.Body)
		}
	}
}

func TestS3OpenAPIContract(t *testing.T) {
	data, err := os.ReadFile("../../../../gen/openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	type operation struct {
		Description string
		Security    []map[string][]string
		Parameters  []struct {
			Name, In string
			Required bool
		}
		Responses map[string]struct{ Content map[string]any }
		Body      struct{ Content map[string]any } `yaml:"requestBody"`
	}
	var document struct {
		Paths      map[string]map[string]operation
		Components struct {
			Schemas map[string]struct {
				Properties map[string]map[string]any
				Required   []string
			}
		}
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	roomID := base64.RawURLEncoding.EncodeToString([]byte(s3Room.MatrixRoomId))
	mxid := base64.RawURLEncoding.EncodeToString([]byte(s3Departure.Mxid))
	paths := strings.NewReplacer("space-1", "{spaceId}", "space-invite-1", "{inviteId}", "departure-1", "{departureId}", roomID, "{roomIdB64}", mxid, "{mxidB64}")
	for _, scenario := range s3HTTPCases() {
		path, query, _ := strings.Cut(scenario.path, "?")
		name := paths.Replace(path)
		operation := document.Paths[name][strings.ToLower(scenario.method)]
		if !strings.HasPrefix(operation.Description, scenario.permission) ||
			len(operation.Security) != 1 || len(operation.Security[0]) != 1 {
			t.Fatalf("missing permission for %s %s: %+v", scenario.method, name, operation)
		}
		if _, signed := operation.Security[0]["S2DeviceSignature"]; !signed {
			t.Errorf("%s %s lacks S2 signature requirement", scenario.method, name)
		}
		var gotQuery []string
		for _, parameter := range operation.Parameters {
			if !parameter.Required {
				t.Errorf("%s parameter %s is optional", name, parameter.Name)
			}
			if parameter.In == "query" {
				gotQuery = append(gotQuery, parameter.Name)
			}
		}
		queryName, _, _ := strings.Cut(query, "=")
		if strings.Join(gotQuery, ",") != queryName {
			t.Errorf("%s query parameters = %v, want %q", name, gotQuery, queryName)
		}
		for _, media := range []string{"application/json", "application/protojson"} {
			if (operation.Body.Content[media] != nil) != (scenario.body != "") ||
				operation.Responses["200"].Content[media] == nil || operation.Responses["default"].Content[media] == nil {
				t.Errorf("%s %s missing or unexpected %s mapping", scenario.method, name, media)
			}
		}
	}
	schemas := document.Components.Schemas
	for _, bounds := range []struct {
		schema, field string
		min, max, def float64
	}{
		{"SpaceInviteOptions", "maxUses", 1, 100, 0},
		{"SpaceInviteOptions", "ttlSeconds", 1, 3600, 0},
		{"S3SpaceInviteOptions", "maxUses", 1, 100, 1},
		{"S3SpaceInviteOptions", "ttlSeconds", 600, 2592000, 604800},
	} {
		property := schemas[bounds.schema].Properties[bounds.field]
		if property["minimum"] != bounds.min || property["maximum"] != bounds.max ||
			(bounds.def != 0 && property["default"] != bounds.def) {
			t.Errorf("%s.%s: %+v", bounds.schema, bounds.field, property)
		}
	}
	for name, count := range map[string]int{"CreateSpaceInviteResponse": 3, "CreateS3SpaceInviteResponse": 5, "S3SpaceInvite": 6} {
		if fields := schemas[name].Properties; len(fields) != count || fields["codeHash"] != nil || (name == "S3SpaceInvite" && fields["code"] != nil) {
			t.Errorf("unexpected invite fields in %s: %v", name, fields)
		}
	}
	if schemas["SpaceMembershipTarget"].Properties["membershipId"] == nil {
		t.Error("missing self-departure membership ID")
	}
	for _, name := range []string{"inviteEventId", "joinEventId", "sharedPeriodEventId", "beforeInvite", "whileWaiting"} {
		if strings.Contains(string(data), name) {
			t.Errorf("Matrix background field %s is exposed through control-plane HTTP", name)
		}
	}
}
