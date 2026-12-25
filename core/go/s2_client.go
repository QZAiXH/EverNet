package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var errS2RegistrationChanged = errors.New("S2 device registration changed")

type S2Client struct {
	// AdmissionPaused is configured before first use. It never interrupts
	// existing flows or the revocation subscription.
	AdmissionPaused func() bool
	plane           *ControlPlaneClient
	rpc             BusinessRPC

	subscriptionMu   sync.Mutex
	subscription     *RevocationSync
	mu               sync.Mutex
	identity         businessIdentity
	registration     *v1.RegisterDeviceResponse
	blocked          string
	stopSubscription context.CancelFunc

	// The origin is immutable for the lifetime of this client.
	bindingSerial   chan struct{}
	boundDeviceRef  string
	loginGeneration uint64
}

func NewS2Client(origin string, rpc BusinessRPC, timeout time.Duration) (*S2Client, error) {
	endpoint, err := parseBootstrapURL(origin)
	if err != nil || endpoint.Scheme != "https" || (endpoint.Path != "" && endpoint.Path != "/") || rpc == nil {
		return nil, errors.New("S2 requires a control-plane HTTPS origin and Matrix business RPC")
	}
	plane, err := NewControlPlaneClient("https://"+endpoint.Host, timeout)
	if err != nil {
		return nil, err
	}
	return &S2Client{plane: plane, rpc: rpc, bindingSerial: make(chan struct{}, 1)}, nil
}

func (client *S2Client) Close() {
	client.subscriptionMu.Lock()
	defer client.subscriptionMu.Unlock()
	if client.subscription != nil {
		client.subscription.Close()
	}
	client.plane.Close()
}

func (client *S2Client) EnsureRegistered(ctx context.Context) (*v1.RegisterDeviceResponse, error) {
	return client.register(ctx, false)
}

func (client *S2Client) RegisterDevice(ctx context.Context) (*v1.RegisterDeviceResponse, error) {
	return client.register(ctx, true)
}

func (client *S2Client) register(ctx context.Context, refresh bool) (*v1.RegisterDeviceResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, client.plane.timeout)
	defer cancel()
	client.mu.Lock()
	defer client.mu.Unlock()
	identity, err := currentBusinessIdentity(ctx, client.rpc)
	if err != nil {
		return nil, err
	}
	if identity != client.identity {
		if client.stopSubscription != nil {
			client.stopSubscription()
		}
		client.boundDeviceRef = ""
		client.identity, client.registration, client.blocked = identity, nil, ""
	}
	if !refresh {
		if client.registration != nil {
			return proto.CloneOf(client.registration), nil
		}
		if client.blocked != "" {
			return nil, &HTTPError{Kind: HTTPStatus, Reason: client.blocked}
		}
	}
	registration, err := client.completeRegistration(ctx, identity)
	if err != nil {
		return nil, err
	}
	client.boundDeviceRef = ""
	if client.registration.GetDevice().GetDeviceRef() != registration.GetDevice().GetDeviceRef() && client.stopSubscription != nil {
		client.stopSubscription()
	}
	client.registration, client.blocked = registration, ""
	return proto.CloneOf(registration), nil
}

func (client *S2Client) completeRegistration(ctx context.Context, identity businessIdentity) (*v1.RegisterDeviceResponse, error) {
	input := &v1.CreateRegistrationChallengeRequest{Mxid: identity.MXID, DeviceId: identity.DeviceID, DevicePub: identity.DevicePub}
	var reply v1.CreateRegistrationChallengeResponse
	if err := client.do(ctx, http.MethodPost, "/v1/s2/registrationChallenges", input, &reply, nil); err != nil {
		return nil, err
	}
	challenge := reply.GetChallenge()
	expires, validExpiry := parseS2Cursor(challenge.GetExpiresAt())
	_, validNonce := decodeS2Bytes(challenge.GetNonce(), 32)
	digest := s2Digest([]byte("evernet.s2.register-device.v1\n" + s2Base64([]byte(identity.MXID)) + "\n" +
		s2Base64([]byte(identity.DeviceID)) + "\n" + identity.DevicePub + "\n"))
	if challenge.GetAud() != client.plane.baseURL || challenge.GetChallengeId() == "" ||
		challenge.GetMxid() != identity.MXID || challenge.GetDeviceId() != identity.DeviceID ||
		challenge.GetDevicePub() != identity.DevicePub || challenge.GetOperationDigest() != digest ||
		!validExpiry || expires <= uint64(time.Now().Unix()) || !validNonce {
		return nil, &HTTPError{Kind: HTTPInvalidResponse}
	}
	params := registrationProofRequest{
		businessIdentity: identity, Audience: challenge.GetAud(), ChallengeID: challenge.GetChallengeId(),
		Nonce: challenge.GetNonce(), ExpiresAt: expires, OperationDigest: digest,
	}
	var proof registrationProof
	if err := client.rpc.Call(ctx, businessSignRegistration, params, &proof); err != nil {
		return nil, err
	}
	_, matrixOK := decodeS2Bytes(proof.MatrixSignature, ed25519.SignatureSize)
	_, businessOK := decodeS2Bytes(proof.BusinessSignature, ed25519.SignatureSize)
	if !matrixOK || !businessOK {
		return nil, ErrHelperProtocol
	}
	var result v1.RegisterDeviceResponse
	inputProof := &v1.RegisterDeviceRequest{
		ChallengeId: params.ChallengeID, MatrixSignature: proof.MatrixSignature, BusinessSignature: proof.BusinessSignature,
	}
	if err := client.do(ctx, http.MethodPost, "/v1/s2/devices", inputProof, &result, nil); err != nil {
		return nil, err
	}
	if device := result.GetDevice(); device != nil {
		if validS2Ref(device.GetDeviceRef()) && device.GetMxid() == identity.MXID &&
			device.GetDeviceId() == identity.DeviceID && device.GetDevicePub() == identity.DevicePub {
			return &result, nil
		}
	}
	if frozen := result.GetFrozen(); frozen != nil {
		_, previousOK := decodeS2Bytes(frozen.GetPreviousFingerprint(), 32)
		_, currentOK := decodeS2Bytes(frozen.GetCurrentFingerprint(), 32)
		if frozen.GetReason() == v1.Reason_REASON_ACCOUNT_KEY_FROZEN && previousOK && currentOK {
			return &result, nil
		}
	}
	return nil, &HTTPError{Kind: HTTPInvalidResponse}
}

func (client *S2Client) signed(ctx context.Context, method, path string, input, output proto.Message) error {
	ctx, cancel := context.WithTimeout(ctx, client.plane.timeout)
	defer cancel()
	device, err := client.registeredDevice(ctx, "")
	if err != nil {
		return err
	}
	if session, ok := ctx.Value(s3SessionKey{}).(*s3Session); ok &&
		(device.GetMxid() != session.mxid || device.GetDeviceId() != session.deviceID) {
		return errS3StaleSession
	}
	return client.do(ctx, method, path, input, output, device)
}

func (client *S2Client) registeredDevice(ctx context.Context, expectedRef string) (*v1.RegisteredDevice, error) {
	var result *v1.RegisterDeviceResponse
	if expectedRef == "" {
		var err error
		result, err = client.EnsureRegistered(ctx)
		if err != nil {
			return nil, err
		}
	} else {
		client.mu.Lock()
		result = client.registration
		blocked := client.blocked
		client.mu.Unlock()
		if blocked != "" {
			return nil, &HTTPError{Kind: HTTPStatus, Reason: blocked}
		}
	}
	if frozen := result.GetFrozen(); frozen != nil {
		return nil, &HTTPError{Kind: HTTPStatus, Reason: frozen.GetReason().String()}
	}
	device := result.GetDevice()
	if device == nil || (expectedRef != "" && device.GetDeviceRef() != expectedRef) {
		return nil, errS2RegistrationChanged
	}
	if expectedRef != "" {
		identity, err := currentBusinessIdentity(ctx, client.rpc)
		if err != nil {
			return nil, err
		}
		if identity.MXID != device.GetMxid() || identity.DeviceID != device.GetDeviceId() || identity.DevicePub != device.GetDevicePub() {
			return nil, errS2RegistrationChanged
		}
	}
	return device, nil
}

func (client *S2Client) recordDeviceError(device *v1.RegisteredDevice, failure error) {
	if device == nil {
		return
	}
	var httpFailure *HTTPError
	if !errors.As(failure, &httpFailure) || !s2DeviceInvalid(httpFailure.Reason) {
		return
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if current := client.registration.GetDevice(); current.GetDeviceRef() == device.GetDeviceRef() &&
		current.GetDevicePub() == device.GetDevicePub() {
		client.registration, client.blocked = nil, httpFailure.Reason
		if client.stopSubscription != nil {
			client.stopSubscription()
		}
	}
}

func s2DeviceInvalid(reason string) bool {
	switch reason {
	case v1.Reason_REASON_ACCOUNT_KEY_FROZEN.String(), v1.Reason_REASON_DEVICE_REVOKED.String():
		return true
	}
	return false
}

func (client *S2Client) do(ctx context.Context, method, path string, input, output proto.Message, device *v1.RegisteredDevice) error {
	ctx, cancel := context.WithTimeout(ctx, client.plane.timeout)
	defer cancel()
	var body []byte
	if input != nil {
		var err error
		body, err = protojson.Marshal(input)
		if err != nil {
			return err
		}
	}
	request, err := client.newRequest(ctx, method, path, body, "application/protojson", device)
	if err != nil {
		return err
	}
	return client.doRequest(request, output, device)
}

func (client *S2Client) doRequest(request *http.Request, output proto.Message, device *v1.RegisteredDevice) error {
	response, err := client.sendRequest(request)
	if err != nil {
		client.recordDeviceError(device, err)
		return err
	}
	defer response.Body.Close()
	limit := maxHTTPBodyBytes
	switch output.(type) {
	case *v1.ListSpaceRoomsResponse, *v1.ListSpaceMembersResponse, *v1.ListSpaceInvitesResponse:
		limit = maxS3SpaceListBytes
	case *v1.ListSpaceDeparturesResponse:
		limit = maxS3DepartureListBytes
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil {
		return httpIOError(request.Context(), err, response.StatusCode, HTTPInvalidResponse)
	}
	if len(data) > limit {
		return &HTTPError{Kind: HTTPInvalidResponse, StatusCode: response.StatusCode}
	}
	if err := protojson.Unmarshal(data, output); err != nil {
		return &HTTPError{Kind: HTTPInvalidResponse, StatusCode: response.StatusCode, cause: err}
	}
	return nil
}

func (client *S2Client) roundTrip(ctx context.Context, method, path string, body []byte, accept string, device *v1.RegisteredDevice) (*http.Response, error) {
	request, err := client.newRequest(ctx, method, path, body, accept, device)
	if err != nil {
		return nil, err
	}
	return client.sendRequest(request)
}

func (client *S2Client) newRequest(ctx context.Context, method, path string, body []byte, accept string, device *v1.RegisteredDevice) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, client.plane.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, &HTTPError{Kind: HTTPInvalidURL}
	}
	request.Header.Set("Accept", accept)
	if body != nil {
		request.Header.Set("Content-Type", "application/protojson")
	}
	if device != nil {
		nonce := s2Nonce()
		proof := controlProofRequest{
			Purpose: "control_request", Audience: client.plane.baseURL, MXID: device.GetMxid(), DeviceID: device.GetDeviceId(),
			Method: request.Method, PathAndQuery: request.URL.RequestURI(), BodySHA256: s2Digest(body),
			Timestamp: time.Now().Unix(), Nonce: s2Base64(nonce[:]),
		}
		signature, err := signBusiness(ctx, client.rpc, proof)
		if err != nil {
			return nil, err
		}
		request.Header.Set("Authorization", "EverNet-S2 "+strings.Join([]string{
			s2Base64([]byte(proof.MXID)), s2Base64([]byte(proof.DeviceID)),
			strconv.FormatInt(proof.Timestamp, 10), proof.Nonce, signature,
		}, "."))
	}
	return request, nil
}

func (client *S2Client) sendRequest(request *http.Request) (*http.Response, error) {
	response, err := client.plane.transport.RoundTrip(request)
	if err != nil {
		return nil, httpIOError(request.Context(), err, 0, HTTPNetwork)
	}
	if response.StatusCode == http.StatusOK {
		return response, nil
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return nil, &HTTPError{Kind: HTTPRedirect, StatusCode: response.StatusCode}
	}
	failure := &HTTPError{Kind: HTTPStatus, StatusCode: response.StatusCode}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPBodyBytes+1))
	var wire v1.ErrorResponse
	if err == nil && len(data) <= maxHTTPBodyBytes && json.Unmarshal(data, &wire) == nil {
		failure.Code, failure.Reason, failure.Message = int(wire.GetCode()), wire.GetReason(), wire.GetMessage()
	}
	return nil, failure
}

func validS2Ref(ref string) bool {
	return ref != "" && strings.IndexFunc(ref, func(char rune) bool {
		return !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '_' || char == '-')
	}) == -1
}

func s2Query(path string, params url.Values) string {
	if len(params) != 0 {
		return path + "?" + params.Encode()
	}
	return path
}
