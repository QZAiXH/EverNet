package v1_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gopkg.in/yaml.v3"
)

func TestS2RegistrationSignatureVector(t *testing.T) {
	b64 := base64.RawURLEncoding.EncodeToString
	text := func(value string) string { return b64([]byte(value)) }
	lines := func(fields ...string) []byte { return []byte(strings.Join(fields, "\n") + "\n") }
	matrix := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
	business := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))
	matrixPub := matrix.Public().(ed25519.PublicKey)
	businessPub := business.Public().(ed25519.PublicKey)
	mxid, deviceID := "@a:example.test", "DEV-A"
	devicePub := b64(businessPub)
	digest := sha256.Sum256(lines("evernet.s2.register-device.v1", text(mxid), text(deviceID), devicePub))
	challenge := &v1.RegistrationChallenge{
		Aud: "https://control.example.test", ChallengeId: "challenge-1",
		Nonce: b64(bytes.Repeat([]byte{3}, 32)), ExpiresAt: "1800000000",
		OperationDigest: b64(digest[:]), Mxid: mxid, DeviceId: deviceID, DevicePub: devicePub,
	}
	fields := []string{"evernet.s2.registration.v1", text(challenge.Aud), text(challenge.ChallengeId),
		challenge.Nonce, challenge.ExpiresAt, challenge.OperationDigest, text(challenge.Mxid),
		text(challenge.DeviceId), challenge.DevicePub}
	body := lines(fields...)
	matrixSig, businessSig := ed25519.Sign(matrix, body), ed25519.Sign(business, body)
	for _, vector := range []struct{ name, got, want string }{
		{"matrix public key", b64(matrixPub), "iojj3XQJ8ZX9UtstPLpdcspnCb8dlBIb83SIAbQPb1w"},
		{"business public key", devicePub, "gTl3Dqh9F19Wo1Rmw0x-zMuNipG07jeiXfYPW4_Js5Q"},
		{"operation digest", challenge.OperationDigest, "9DjbA3j1c3NTWQAqHAUzwlUl2swNC8Lo53dYuQNElRk"},
		{"matrix signature", b64(matrixSig), "pGKzZHt3ghqqFLRmXokECo0ZzozrhkUyq1-K3nP4kO32dK-Nl8kGrtXLxBBr8_8tNsAhzMjTam8NBLQ-o_ecCQ"},
		{"business signature", b64(businessSig), "x_iY-kN8s6GbCLAgmUXqi1AOHsYcyycz_UZqzAiVrAJ72-Fqu3O3VzaARiH0F5sY6loAr6ldSDKUSahoRnilDQ"},
	} {
		if vector.got != vector.want {
			t.Errorf("%s = %s, want %s", vector.name, vector.got, vector.want)
		}
	}
	for index := range fields {
		changed := append([]string(nil), fields...)
		changed[index] += "x"
		if ed25519.Verify(matrixPub, lines(changed...), matrixSig) || ed25519.Verify(businessPub, lines(changed...), businessSig) {
			t.Errorf("modified line %d verified", index+1)
		}
	}
}

func TestS2PermitWireVector(t *testing.T) {
	data, err := os.ReadFile("../../../../testdata/s2-permit-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		PublicKey string          `json:"public_key"`
		Header    json.RawMessage `json:"protected_header"`
		Payload   json.RawMessage `json:"payload"`
		Permit    string          `json:"permit"`
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	decode := func(segment string) []byte {
		t.Helper()
		raw, err := base64.RawURLEncoding.Strict().DecodeString(segment)
		if err != nil {
			t.Fatal(err)
		}
		if base64.RawURLEncoding.EncodeToString(raw) != segment {
			t.Fatalf("noncanonical base64url segment %q", segment)
		}
		return raw
	}
	parts := strings.Split(vector.Permit, ".")
	if len(parts) != 3 {
		t.Fatalf("expected compact JWS, got %q", vector.Permit)
	}
	for index, want := range []json.RawMessage{vector.Header, vector.Payload} {
		var compact bytes.Buffer
		if err := json.Compact(&compact, want); err != nil {
			t.Fatal(err)
		}
		if got := decode(parts[index]); !bytes.Equal(got, compact.Bytes()) {
			t.Fatalf("segment %d = %s, want %s", index, got, compact.Bytes())
		}
	}
	var header v1.PermitProtectedHeader
	var claims v1.PermitClaims
	if err := json.Unmarshal(decode(parts[0]), &header); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(decode(parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	if header != (v1.PermitProtectedHeader{Typ: "evernet-permit-v1", Alg: "Ed25519", Kid: "test-key-1"}) {
		t.Fatalf("unexpected protected header: %+v", header)
	}
	if want := (v1.PermitClaims{
		PermitID: "permit-1", MXID: "@a:example.test", DeviceID: "DEV-A",
		DevicePub: "gTl3Dqh9F19Wo1Rmw0x-zMuNipG07jeiXfYPW4_Js5Q", ResourceRef: "service-1",
		SourceID: "source-1", Issuer: "https://control.example.test", Aud: "provider-device-1",
		Exp: 1800000060, HardExp: 1800003600, StateVersion: "9007199254740993",
	}); !reflect.DeepEqual(claims, want) {
		t.Fatalf("claims = %+v, want %+v", claims, want)
	}
	if _, err := strconv.ParseUint(claims.StateVersion, 10, 64); err != nil {
		t.Fatal(err)
	}
	if len(decode(claims.DevicePub)) != ed25519.PublicKeySize {
		t.Fatal("invalid visitor public key")
	}
	publicKey, signature := ed25519.PublicKey(decode(vector.PublicKey)), decode(parts[2])
	input := strings.Join(parts[:2], ".")
	if len(publicKey) != ed25519.PublicKeySize || !ed25519.Verify(publicKey, []byte(input), signature) {
		t.Fatal("fixed permit signature did not verify")
	}
	if ed25519.Verify(publicKey, []byte(input+"A"), signature) {
		t.Fatal("modified permit signature input verified")
	}
}

type s2ContractService struct {
	v1.S2ControlPlaneServiceHTTPServer
	v1.UnifiedRevocationServiceHTTPServer
}

func (s2ContractService) RegisterDevice(_ context.Context, req *v1.RegisterDeviceRequest) (*v1.RegisterDeviceResponse, error) {
	if req.GetChallengeId() != "challenge-1" || req.GetMatrixSignature() != "matrix" || req.GetBusinessSignature() != "business" {
		return nil, v1.ErrorReasonRegistrationProofInvalid("invalid test registration")
	}
	return &v1.RegisterDeviceResponse{Outcome: &v1.RegisterDeviceResponse_Frozen{Frozen: &v1.AccountKeyFrozen{
		Reason: v1.Reason_REASON_ACCOUNT_KEY_FROZEN, PreviousFingerprint: "previous", CurrentFingerprint: "current",
	}}}, nil
}

func (s2ContractService) CreateSpaceInvite(_ context.Context, req *v1.CreateSpaceInviteRequest) (*v1.CreateSpaceInviteResponse, error) {
	if req.GetSpaceId() != "space-1" || req.GetOptions().GetMaxUses() != 2 || req.GetOptions().GetTtlSeconds() != 60 {
		return nil, v1.ErrorReasonInvalidRequest("invalid test invite options")
	}
	return &v1.CreateSpaceInviteResponse{
		Code: "test-code", ExpiresAt: timestamppb.New(time.Unix(1800000060, 0)), MaxUses: 2,
	}, nil
}

const contractCursor = "9007199254740993"

func (s2ContractService) S5ListRevocations(_ context.Context, req *v1.S5ListRevocationsRequest) (*v1.S5ListRevocationsResponse, error) {
	if req.GetAfterCursor() != contractCursor {
		return nil, v1.ErrorReasonRevocationCursorInvalid("invalid test cursor").WithMetadata(map[string]string{"field": "afterCursor"})
	}
	return &v1.S5ListRevocationsResponse{Batch: contractBatch()}, nil
}

func (s2ContractService) S5WatchRevocations(req *v1.S5WatchRevocationsRequest, stream v1.UnifiedRevocationService_S5WatchRevocationsServer) error {
	if req.GetAfterCursor() != contractCursor {
		return v1.ErrorReasonRevocationCursorInvalid("invalid test cursor")
	}
	if err := stream.Send(&v1.S5WatchRevocationsResponse{Batch: contractBatch()}); err != nil {
		return err
	}
	return v1.ErrorReasonDeviceRevoked("test device revoked").WithMetadata(map[string]string{"deviceRef": "provider-device-1"})
}

func contractBatch() *v1.S5RevocationBatch {
	return &v1.S5RevocationBatch{ScannedThroughCursor: "9007199254740994", HeadCursor: "9007199254740995"}
}

type testAccountKey struct{}

const (
	firstDeviceID   = "DEV-A"
	specialDeviceID = "设备/ ?#%+é"
)

func (s2ContractService) RevokeDevice(ctx context.Context, req *v1.RevokeDeviceRequest) (*v1.RevokeDeviceResponse, error) {
	encoded := req.GetDeviceIdB64()
	deviceID, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(deviceID) == 0 || !utf8.Valid(deviceID) || base64.RawURLEncoding.EncodeToString(deviceID) != encoded {
		return nil, v1.ErrorReasonInvalidRequest("invalid target device ID")
	}
	account, _ := ctx.Value(testAccountKey{}).(string)
	registered := map[string]string{
		firstDeviceID:   "@caller:example.test",
		specialDeviceID: "@other:example.test",
	}
	if registered[string(deviceID)] != account {
		return nil, v1.ErrorReasonNotFound("test device not found in caller account")
	}
	return &v1.RevokeDeviceResponse{}, nil
}

func (s2ContractService) DiscoverService(_ context.Context, req *v1.DiscoverServiceRequest) (*v1.DiscoverServiceResponse, error) {
	if req.GetResourceRef() != "service-1" || req.GetGrantId() != "grant-1" {
		return nil, v1.ErrorReasonNotFound("test service not found")
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{4}, ed25519.SeedSize)).Public()
	spki, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return nil, err
	}
	fingerprint := sha256.Sum256(spki)
	return &v1.DiscoverServiceResponse{
		Service: &v1.Service{ResourceRef: req.GetResourceRef(), Name: "Example", ProviderDeviceRef: "provider-device-1"},
		Endpoints: &v1.ServiceEndpoints{Direct: &v1.DirectServiceEndpoint{
			GateAddress: "gate.example.test:443", TlsSpkiSha256: base64.RawURLEncoding.EncodeToString(fingerprint[:]),
		}},
	}, nil
}

func TestS2HTTPContract(t *testing.T) {
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	v1.RegisterControlPlaneServiceHTTPServer(server, controlPlane{})
	v1.RegisterS2ControlPlaneServiceHTTPServer(server, s2ContractService{})
	v1.RegisterUnifiedRevocationServiceHTTPServer(server, s2ContractService{})

	const batch = `{"events":[],"scannedThroughCursor":"9007199254740994","headCursor":"9007199254740995"}`
	for _, media := range []string{"application/json", "application/protojson"} {
		t.Run(media, func(t *testing.T) {
			for _, tt := range []struct {
				method, path, body, want string
				status                   int
			}{
				{http.MethodPost, "/v1/s2/devices", `{"challengeId":"challenge-1","matrixSignature":"matrix","businessSignature":"business"}`,
					`{"frozen":{"reason":"REASON_ACCOUNT_KEY_FROZEN","previousFingerprint":"previous","currentFingerprint":"current"}}`, 200},
				{http.MethodPost, "/v1/s2/spaces/space-1/invites", `{"maxUses":2,"ttlSeconds":60}`,
					`{"code":"test-code","expiresAt":"2027-01-15T08:01:00Z","maxUses":2}`, 200},
				{http.MethodGet, "/v1/s2/services/service-1:discover?grantId=grant-1", "",
					`{"service":{"resourceRef":"service-1","name":"Example","providerDeviceRef":"provider-device-1"},"endpoints":{"direct":{"gateAddress":"gate.example.test:443","tlsSpkiSha256":"0BbfPYM3NhfAa14dY1nKoG7rqLOvLHB3I08QnyGUUWw"}}}`, 200},
				{http.MethodGet, "/v1/s5/revocations?afterCursor=" + contractCursor, "", `{"batch":` + batch + `}`, 200},
				{http.MethodGet, "/v1/s5/revocations?afterCursor=invalid", "",
					`{"code":400,"reason":"REASON_REVOCATION_CURSOR_INVALID","message":"invalid afterCursor","metadata":{"field":"afterCursor"}}`, 400},
				{http.MethodGet, "/v1/bootstrap", "",
					`{"transport":"http","push":["ws","sse"],"capabilities":["health"],"defaultHomeserverUrl":"","serverDisplayName":"EverNet","accountRecoveryGuidance":"Contact your administrator"}`, 200},
			} {
				req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
				req.Header.Set("Content-Type", media)
				req.Header.Set("Accept", media)
				response := httptest.NewRecorder()
				server.ServeHTTP(response, req)
				if response.Code != tt.status || response.Header().Get("Content-Type") != media {
					t.Fatalf("%s returned %d %s: %s", tt.path, response.Code, response.Header().Get("Content-Type"), response.Body)
				}
				assertJSON(t, response.Body.String(), tt.want)
			}
		})
	}
	for _, accept := range []string{"text/event-stream", "text/event-stream, application/json"} {
		t.Run(accept, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/v1/s5/revocations/sse?afterCursor="+contractCursor, nil)
			request.Header.Set("Accept", accept)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			assertS2RevocationSSE(t, response.Code, response.Header(), response.Body.String())
		})
	}

	path := khttp.BuildPath("/v1/s5/revocations/ws", &v1.S5WatchRevocationsWebSocketRequest{AfterCursor: contractCursor}, khttp.WithQueryParams())
	if path != "/v1/s5/revocations/ws?afterCursor="+contractCursor {
		t.Fatalf("generated WebSocket subscription path = %s", path)
	}
}

func assertS2RevocationSSE(t *testing.T, status int, headers http.Header, body string) {
	t.Helper()
	const batch = `{"events":[],"scannedThroughCursor":"9007199254740994","headCursor":"9007199254740995"}`
	frames := strings.Split(strings.TrimSpace(body), "\n\n")
	if status != 200 || headers.Get("Content-Type") != "text/event-stream" || len(frames) != 2 {
		t.Fatalf("invalid SSE response: %d %s", status, body)
	}
	message, ok := strings.CutPrefix(frames[0], "event: message\ndata: ")
	if !ok {
		t.Fatalf("invalid SSE message: %s", frames[0])
	}
	assertJSON(t, message, `{"batch":`+batch+`}`)
	failure, ok := strings.CutPrefix(frames[1], "event: error\ndata: ")
	if !ok {
		t.Fatalf("invalid SSE error: %s", frames[1])
	}
	assertJSON(t, failure, `{"code":403,"reason":"REASON_DEVICE_REVOKED","message":"test device revoked","metadata":{"deviceRef":"provider-device-1"}}`)
}

func TestS2RevocationSSERoundTrip(t *testing.T) {
	const clientTarget = "/v1/s5/revocations/sse?afterCursor=" + contractCursor
	const clientAccept = "text/event-stream, application/protojson"
	rawTarget := "/v1/s5/revocations/sse?afterCursor=%39" + contractCursor[1:]
	server := khttp.NewServer()
	server.Use(v1.OperationUnifiedRevocationServiceS5WatchRevocations, func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, request any) (any, error) {
			raw, _ := khttp.RequestFromServerContext(ctx)
			if raw.RequestURI != raw.Header.Get("Authorization") || raw.Header.Get("Accept") != raw.Header.Get("X-Test-Accept") {
				return nil, v1.ErrorReasonDeviceAuthRequired("request target or headers changed before authentication")
			}
			return next(ctx, request)
		}
	})
	v1.RegisterUnifiedRevocationServiceHTTPServer(server, s2ContractService{})
	loopback := httptest.NewServer(server)
	defer loopback.Close()

	accepts := []string{"text/event-stream", "text/event-stream, application/json", "text/event-stream, application/xml"}
	for _, accept := range accepts {
		t.Run(accept, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, loopback.URL+rawTarget, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept", accept)
			req.Header.Set("X-Test-Accept", accept)
			req.Header.Set("Authorization", rawTarget)
			response, err := loopback.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			assertS2RevocationSSE(t, response.StatusCode, response.Header, string(body))
		})
	}

	client, err := khttp.NewClient(t.Context(), khttp.WithEndpoint(loopback.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, accept := range accepts {
		t.Run("generated client/"+accept, func(t *testing.T) {
			headers := http.Header{}
			headers.Set("Authorization", clientTarget)
			headers.Set("X-Test-Accept", clientAccept)
			stream, err := v1.NewUnifiedRevocationServiceHTTPClient(client).S5WatchRevocations(t.Context(),
				&v1.S5WatchRevocationsRequest{AfterCursor: contractCursor}, khttp.Header(&headers), khttp.Accept(accept))
			if err != nil {
				t.Fatal(err)
			}
			defer stream.CloseSend()
			message, err := stream.Recv()
			if err != nil {
				t.Fatal(err)
			}
			if got := message.GetBatch(); got == nil || len(got.GetEvents()) != 0 ||
				got.GetScannedThroughCursor() != contractBatch().GetScannedThroughCursor() || got.GetHeadCursor() != contractBatch().GetHeadCursor() {
				t.Fatalf("unexpected SSE batch: %v", message)
			}
			_, err = stream.Recv()
			if !v1.IsReasonDeviceRevoked(err) {
				t.Fatalf("SSE terminal error = %v", err)
			}
			if terminal := kerrors.FromError(err); terminal.Message != "test device revoked" ||
				terminal.Metadata["deviceRef"] != "provider-device-1" {
				t.Fatalf("unexpected SSE terminal error: %v", terminal)
			}
		})
	}
}

func TestS2DeviceRevocationHTTPContract(t *testing.T) {
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	server.Use(v1.OperationS2ControlPlaneServiceRevokeDevice, func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, request any) (any, error) {
			raw, _ := khttp.RequestFromServerContext(ctx)
			var account string
			switch raw.Header.Get("Authorization") {
			case "test-device-signature":
				account = "@caller:example.test"
			case "other-device-signature":
				account = "@other:example.test"
			default:
				return nil, v1.ErrorReasonDeviceAuthRequired("missing device signature")
			}
			return next(context.WithValue(ctx, testAccountKey{}, account), request)
		}
	})
	v1.RegisterS2ControlPlaneServiceHTTPServer(server, s2ContractService{})

	for _, tt := range []struct {
		name, deviceID, signature, body string
		status                          int
	}{
		{"from device list", firstDeviceID, "test-device-signature", `{}`, 200},
		{"special characters", specialDeviceID, "other-device-signature", `{}`, 200},
		{"unsigned", firstDeviceID, "", `{"code":401,"reason":"REASON_DEVICE_AUTH_REQUIRED","message":"missing device signature"}`, 401},
		{"account isolation", specialDeviceID, "test-device-signature", `{"code":404,"reason":"REASON_NOT_FOUND","message":"test device not found in caller account"}`, 404},
		{"missing active registration", "RETIRED", "test-device-signature", `{"code":404,"reason":"REASON_NOT_FOUND","message":"test device not found in caller account"}`, 404},
	} {
		t.Run(tt.name, func(t *testing.T) {
			encoded := base64.RawURLEncoding.EncodeToString([]byte(tt.deviceID))
			path := "/v1/s2/devices/" + encoded
			query := "?deviceIdB64=" + base64.RawURLEncoding.EncodeToString([]byte(firstDeviceID)) + "&mxid=%40other%3Aexample.test"
			request := httptest.NewRequest(http.MethodDelete, path+query, nil)
			request.Header.Set("Authorization", tt.signature)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			if response.Code != tt.status {
				t.Fatalf("DELETE %s returned %d, want %d: %s", path, response.Code, tt.status, response.Body.String())
			}
			assertJSON(t, response.Body.String(), tt.body)
		})
	}

	t.Run("generated client", func(t *testing.T) {
		encoded := base64.RawURLEncoding.EncodeToString([]byte(specialDeviceID))
		requestTargets := make(chan string, 1)
		loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestTargets <- r.RequestURI
			server.ServeHTTP(w, r)
		}))
		defer loopback.Close()
		client, err := khttp.NewClient(t.Context(), khttp.WithEndpoint(loopback.URL))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		headers := http.Header{"Authorization": {"other-device-signature"}}
		_, err = v1.NewS2ControlPlaneServiceHTTPClient(client).RevokeDevice(t.Context(),
			&v1.RevokeDeviceRequest{DeviceIdB64: encoded}, khttp.Header(&headers))
		if err != nil {
			t.Fatal(err)
		}
		if target := <-requestTargets; target != "/v1/s2/devices/"+encoded {
			t.Fatalf("device revocation request target = %s", target)
		}
	})
}

type s2RoundTripper func(*http.Request) (*http.Response, error)

func (transport s2RoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestS2GeneratedClientPathBindings(t *testing.T) {
	ctx := t.Context()
	deviceID := base64.RawURLEncoding.EncodeToString([]byte(specialDeviceID))
	maxUses, ttlSeconds := uint32(2), uint32(60)
	type bindingTest struct {
		name, method, target, body string
		call                       func(v1.S2ControlPlaneServiceHTTPClient) error
	}
	tests := []bindingTest{
		{
			name: "approve grant", method: http.MethodPost, target: "/v1/s2/grants/grant-1:approve",
			body: `{"access":{"protocol":"TCP","ports":[443]},"hardExp":"2027-01-15T08:00:00Z"}`,
			call: func(client v1.S2ControlPlaneServiceHTTPClient) error {
				_, err := client.ApproveGrant(ctx, &v1.ApproveGrantRequest{
					GrantId: "grant-1", Approval: &v1.GrantApproval{Access: &v1.ServiceAccess{Protocol: "TCP", Ports: []uint32{443}}, HardExp: timestamppb.New(time.Unix(1800000000, 0))},
				})
				return err
			},
		},
		{
			name: "close service", method: http.MethodDelete, target: "/v1/s2/services/service-1",
			call: func(client v1.S2ControlPlaneServiceHTTPClient) error {
				_, err := client.CloseService(ctx, &v1.CloseServiceRequest{ResourceRef: "service-1"})
				return err
			},
		},
		{
			name: "create source", method: http.MethodPost, target: "/v1/s2/services/service-1/sources",
			body: `{"visitorDeviceRef":"visitor-1"}`,
			call: func(client v1.S2ControlPlaneServiceHTTPClient) error {
				_, err := client.CreateSource(ctx, &v1.CreateSourceRequest{
					ResourceRef: "service-1",
					Scope:       &v1.SourceScope{Scope: &v1.SourceScope_VisitorDeviceRef{VisitorDeviceRef: "visitor-1"}},
				})
				return err
			},
		},
		{
			name: "create space invite", method: http.MethodPost, target: "/v1/s2/spaces/space-1/invites",
			body: `{"maxUses":2,"ttlSeconds":60}`,
			call: func(client v1.S2ControlPlaneServiceHTTPClient) error {
				_, err := client.CreateSpaceInvite(ctx, &v1.CreateSpaceInviteRequest{
					SpaceId: "space-1", Options: &v1.SpaceInviteOptions{MaxUses: &maxUses, TtlSeconds: &ttlSeconds},
				})
				return err
			},
		},
		{
			name: "discover service", method: http.MethodGet, target: "/v1/s2/services/service-1:discover?grantId=grant-1",
			call: func(client v1.S2ControlPlaneServiceHTTPClient) error {
				_, err := client.DiscoverService(ctx, &v1.DiscoverServiceRequest{ResourceRef: "service-1", GrantId: "grant-1"})
				return err
			},
		},
		{
			name: "join space", method: http.MethodPost, target: "/v1/s2/spaces:join",
			body: `{"code":"test-code"}`,
			call: func(client v1.S2ControlPlaneServiceHTTPClient) error {
				_, err := client.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: "test-code"})
				return err
			},
		},
		{
			name: "revoke device", method: http.MethodDelete, target: "/v1/s2/devices/" + deviceID,
			call: func(client v1.S2ControlPlaneServiceHTTPClient) error {
				_, err := client.RevokeDevice(ctx, &v1.RevokeDeviceRequest{DeviceIdB64: deviceID})
				return err
			},
		},
		{
			name: "revoke grant", method: http.MethodDelete, target: "/v1/s2/grants/grant-1",
			call: func(client v1.S2ControlPlaneServiceHTTPClient) error {
				_, err := client.RevokeGrant(ctx, &v1.RevokeGrantRequest{GrantId: "grant-1"})
				return err
			},
		},
		{
			name: "revoke source", method: http.MethodDelete, target: "/v1/s2/sources/source-1",
			call: func(client v1.S2ControlPlaneServiceHTTPClient) error {
				_, err := client.RevokeSource(ctx, &v1.RevokeSourceRequest{SourceId: "source-1"})
				return err
			},
		},
	}
	for _, invite := range []struct {
		name, body string
		options    *v1.SpaceInviteOptions
	}{
		{"default invite options", `{}`, nil},
		{"minimum invite options", `{"maxUses":1,"ttlSeconds":1}`, &v1.SpaceInviteOptions{
			MaxUses: proto.Uint32(1), TtlSeconds: proto.Uint32(1),
		}},
		{"maximum invite options", `{"maxUses":100,"ttlSeconds":3600}`, &v1.SpaceInviteOptions{
			MaxUses: proto.Uint32(100), TtlSeconds: proto.Uint32(3600),
		}},
		{"explicit zero invite options", `{"maxUses":0,"ttlSeconds":0}`, &v1.SpaceInviteOptions{
			MaxUses: proto.Uint32(0), TtlSeconds: proto.Uint32(0),
		}},
		{"invite options above maximum", `{"maxUses":101,"ttlSeconds":3601}`, &v1.SpaceInviteOptions{
			MaxUses: proto.Uint32(101), TtlSeconds: proto.Uint32(3601),
		}},
	} {
		tests = append(tests, bindingTest{
			name: invite.name, method: http.MethodPost, target: "/v1/s2/spaces/space-1/invites", body: invite.body,
			call: func(client v1.S2ControlPlaneServiceHTTPClient) error {
				_, err := client.CreateSpaceInvite(ctx, &v1.CreateSpaceInviteRequest{SpaceId: "space-1", Options: invite.options})
				return err
			},
		})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requestCount := 0
			transport := s2RoundTripper(func(request *http.Request) (*http.Response, error) {
				requestCount++
				if target := request.URL.RequestURI(); request.Method != test.method || target != test.target {
					t.Errorf("request = %s %s, want %s %s", request.Method, target, test.method, test.target)
				}
				if test.body == "" {
					if request.Body != nil {
						request.Body.Close()
						t.Fatal("unexpected request body")
					}
				} else {
					if request.Body == nil {
						t.Fatal("missing request body")
					}
					defer request.Body.Close()
					body, err := io.ReadAll(request.Body)
					if err != nil {
						t.Fatal(err)
					}
					assertJSON(t, string(body), test.body)
				}
				response := httptest.NewRecorder()
				response.Header().Set("Content-Type", "application/protojson")
				_, _ = response.WriteString("{}")
				return response.Result(), nil
			})
			client, err := khttp.NewClient(t.Context(), khttp.WithEndpoint("https://control.example.test"), khttp.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if err := test.call(v1.NewS2ControlPlaneServiceHTTPClient(client)); err != nil {
				t.Fatal(err)
			}
			if requestCount != 1 {
				t.Fatalf("sent %d requests, want 1", requestCount)
			}
		})
	}
}

func assertJSON(t *testing.T, got, want string) {
	t.Helper()
	var actual, expected any
	if err := json.Unmarshal([]byte(got), &actual); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestS2OpenAPIContract(t *testing.T) {
	type schemaRef struct {
		Ref string `yaml:"$ref"`
	}
	type mediaSchema struct {
		Schema       schemaRef
		Message      schemaRef `yaml:"x-message-schema"`
		ErrorMessage schemaRef `yaml:"x-error-schema"`
	}
	type response struct {
		Content map[string]mediaSchema
		Message schemaRef `yaml:"x-message-schema"`
	}
	type parameter struct {
		Name, In string
		Required bool
		Schema   struct{ Type string }
	}
	type operation struct {
		Responses  map[string]response
		Security   []map[string][]string
		Parameters []parameter
		Client     any `yaml:"x-client-message-schema"`
	}
	var document struct {
		Paths      map[string]map[string]operation
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct{ Type string }
				OneOf      []struct{ Required []string } `yaml:"oneOf"`
			}
			SecuritySchemes map[string]struct{ In, Name string } `yaml:"securitySchemes"`
		}
	}
	data, err := os.ReadFile("../../../openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	for path := range document.Paths {
		if strings.HasPrefix(path, "/v1/s2/revocations") || strings.HasPrefix(path, "/v1/s4/fileRevocations") || strings.HasSuffix(path, "/revocationSnapshot") {
			t.Errorf("obsolete path %s", path)
		}
	}
	if len(document.Paths["/v1/s5/revocations/snapshot"]["get"].Security) != 1 {
		t.Error("missing signed snapshot")
	}
	const schemas = "#/components/schemas/"
	sse := document.Paths["/v1/s5/revocations/sse"]["get"]
	ws := document.Paths["/v1/s5/revocations/ws"]["get"]
	deviceRevoke := document.Paths["/v1/s2/devices/{deviceIdB64}"]["delete"]
	media := sse.Responses["200"].Content["text/event-stream"]
	if media.Message.Ref != schemas+"S5WatchRevocationsResponse" || media.ErrorMessage.Ref != schemas+"ErrorResponse" {
		t.Fatalf("SSE media contract: %+v", media)
	}
	if upgrade := ws.Responses["101"]; len(ws.Responses) != 2 || upgrade.Message.Ref != schemas+"S5WatchRevocationsWebSocketResponse" || len(upgrade.Content) != 0 {
		t.Fatalf("WebSocket contract: %+v", ws.Responses)
	}
	if ws.Client != nil || len(ws.Parameters) != 1 ||
		ws.Parameters[0].Name != "afterCursor" || ws.Parameters[0].In != "query" ||
		!ws.Parameters[0].Required || ws.Parameters[0].Schema.Type != "string" {
		t.Fatalf("WebSocket subscription must be a single required query cursor: %+v", ws)
	}
	if len(deviceRevoke.Parameters) != 1 || deviceRevoke.Parameters[0].Name != "deviceIdB64" ||
		deviceRevoke.Parameters[0].In != "path" || !deviceRevoke.Parameters[0].Required ||
		deviceRevoke.Parameters[0].Schema.Type != "string" ||
		deviceRevoke.Responses["200"].Content["application/json"].Schema.Ref != schemas+"RevokeDeviceResponse" {
		t.Fatalf("device revocation target and response: %+v", deviceRevoke)
	}
	scheme := document.Components.SecuritySchemes["S2DeviceSignature"]
	if scheme.In != "header" || scheme.Name != "Authorization" {
		t.Fatalf("S2 signature scheme contract: %+v", scheme)
	}
	for _, signed := range []operation{sse, ws, deviceRevoke} {
		if len(signed.Security) != 1 || !reflect.DeepEqual(signed.Security[0], map[string][]string{"S2DeviceSignature": {}}) ||
			signed.Responses["default"].Content["application/json"].Schema.Ref != schemas+"ErrorResponse" {
			t.Fatalf("device auth and HTTP error contract: %+v", signed)
		}
	}
	outcomes := document.Components.Schemas["S5WatchRevocationsWebSocketResponse"].OneOf
	if len(outcomes) != 2 || !reflect.DeepEqual(outcomes[0].Required, []string{"batch"}) ||
		!reflect.DeepEqual(outcomes[1].Required, []string{"error"}) {
		t.Fatalf("WebSocket frame outcomes: %+v", outcomes)
	}
	properties := document.Components.Schemas["S5RevocationBatch"].Properties
	for _, field := range []string{"scannedThroughCursor", "headCursor"} {
		if properties[field].Type != "string" {
			t.Errorf("%s must be a decimal string", field)
		}
	}
	if len(document.Components.Schemas["RegisterDeviceResponse"].OneOf) != 2 ||
		document.Components.Schemas["AccountKeyFrozen"].Properties["reason"].Type != "string" {
		t.Fatal("missing frozen registration response contract")
	}
}
