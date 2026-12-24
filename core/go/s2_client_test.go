package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const s2TestOrigin = "https://control.example.test"

type memoryHTTPListener struct {
	sockets chan net.Conn
	done    chan struct{}
	close   sync.Once
}

func (listener *memoryHTTPListener) Accept() (net.Conn, error) {
	select {
	case conn := <-listener.sockets:
		return conn, nil
	case <-listener.done:
		return nil, net.ErrClosed
	}
}

func (listener *memoryHTTPListener) Close() error {
	listener.close.Do(func() { close(listener.done) })
	return nil
}

func (listener *memoryHTTPListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func newTestS2Client(t *testing.T, rpc BusinessRPC, handler http.HandlerFunc) *S2Client {
	t.Helper()
	client, err := NewS2Client(s2TestOrigin, rpc, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := NewGateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := GateTLSFingerprint(certificate)
	if err != nil {
		t.Fatal(err)
	}
	clientTLS, err := pinnedGateTLS(fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	listener := &memoryHTTPListener{sockets: make(chan net.Conn), done: make(chan struct{})}
	server := &http.Server{Handler: handler}
	go func() {
		_ = server.Serve(tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS13}))
	}()
	client.plane.transport.ForceAttemptHTTP2 = false
	client.plane.transport.DialTLSContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		remote, local := net.Pipe()
		select {
		case listener.sockets <- local:
		case <-ctx.Done():
			local.Close()
			remote.Close()
			return nil, ctx.Err()
		case <-listener.done:
			local.Close()
			remote.Close()
			return nil, net.ErrClosed
		}
		conn := tls.Client(remote, clientTLS)
		if err := conn.HandshakeContext(ctx); err != nil {
			remote.Close()
			return nil, err
		}
		return conn, nil
	}
	t.Cleanup(func() {
		client.Close()
		listener.Close()
		server.Close()
	})
	return client
}

func testWriteProto(t *testing.T, writer io.Writer, message proto.Message) {
	t.Helper()
	data, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(message)
	if err != nil {
		t.Error(err)
		return
	}
	_, _ = writer.Write(data)
}

func checkS2RequestSignature(t *testing.T, request *http.Request, body []byte, rpc testBusinessRPC, nonces *sync.Map) {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(request.Header.Get("Authorization"), "EverNet-S2 "), ".")
	identity := rpc.identity()
	if len(parts) != 5 || parts[0] != s2Base64([]byte(identity.MXID)) || parts[1] != s2Base64([]byte(identity.DeviceID)) {
		t.Error("missing signed business identity")
		return
	}
	timestamp, err := strconv.ParseInt(parts[2], 10, 64)
	_, validNonce := decodeS2Bytes(parts[3], 32)
	_, duplicate := nonces.LoadOrStore(parts[3], struct{}{})
	if err != nil || time.Since(time.Unix(timestamp, 0)).Abs() > 30*time.Second || !validNonce || duplicate {
		t.Error("invalid or duplicated request nonce or timestamp")
	}
	wire := strings.Join([]string{"evernet.s2.control-request.v1", s2Base64([]byte(s2TestOrigin)), parts[0], parts[1],
		request.Method, s2Base64([]byte(request.RequestURI)), s2Digest(body), parts[2], parts[3], ""}, "\n")
	signature, ok := decodeS2Bytes(parts[4], ed25519.SignatureSize)
	if !ok || !ed25519.Verify(rpc.key.Public().(ed25519.PublicKey), []byte(wire), signature) {
		t.Error("signature does not match the exact HTTP request")
	}
}

func TestS2ClientRegistrationSignedRequestsSSEAndFrozenAccount(t *testing.T) {
	rpc := makeTestBusinessRPC("DEV-A", 2)
	identity := rpc.identity()
	var challenges, registrations atomic.Int32
	var frozen atomic.Bool
	var nonces sync.Map
	expires := time.Now().Unix() + 120
	nonce := s2Base64(bytes.Repeat([]byte{3}, 32))
	digest := "9DjbA3j1c3NTWQAqHAUzwlUl2swNC8Lo53dYuQNElRk"
	matrixPublic, _ := decodeS2Bytes("iojj3XQJ8ZX9UtstPLpdcspnCb8dlBIb83SIAbQPb1w", 32)
	previousPin, currentPin := s2Digest([]byte("previous")), s2Digest([]byte("current"))
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/protojson")
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Error(err)
		}
		switch request.URL.Path {
		case "/v1/s2/registrationChallenges":
			if request.Header.Get("Authorization") != "" {
				t.Error("registration challenge leaked authorization")
			}
			var input v1.CreateRegistrationChallengeRequest
			if protojson.Unmarshal(body, &input) != nil || input.GetDevicePub() != identity.DevicePub ||
				input.GetMxid() != identity.MXID || input.GetDeviceId() != identity.DeviceID {
				t.Error("registration challenge has wrong identity")
			}
			id := fmt.Sprintf("challenge-%d", challenges.Add(1))
			testWriteProto(t, writer, &v1.CreateRegistrationChallengeResponse{Challenge: &v1.RegistrationChallenge{
				ChallengeId: id, Aud: s2TestOrigin, Nonce: nonce, OperationDigest: digest, ExpiresAt: strconv.FormatInt(expires, 10),
				Mxid: identity.MXID, DeviceId: identity.DeviceID, DevicePub: identity.DevicePub,
			}})
		case "/v1/s2/devices":
			var input v1.RegisterDeviceRequest
			if protojson.Unmarshal(body, &input) != nil || request.Header.Get("Authorization") != "" {
				t.Error("registration submit has invalid encoding")
			}
			id := fmt.Sprintf("challenge-%d", registrations.Add(1))
			if input.GetChallengeId() != id {
				t.Error("wrong challenge consumed")
			}
			wire := strings.Join([]string{"evernet.s2.registration.v1", s2Base64([]byte(s2TestOrigin)), s2Base64([]byte(id)), nonce,
				strconv.FormatInt(expires, 10), digest, s2Base64([]byte(identity.MXID)), s2Base64([]byte(identity.DeviceID)), identity.DevicePub, ""}, "\n")
			matrix, matrixOK := decodeS2Bytes(input.GetMatrixSignature(), 64)
			business, businessOK := decodeS2Bytes(input.GetBusinessSignature(), 64)
			if !matrixOK || !businessOK || !ed25519.Verify(matrixPublic, []byte(wire), matrix) ||
				!ed25519.Verify(rpc.key.Public().(ed25519.PublicKey), []byte(wire), business) {
				t.Error("invalid registration double signature")
			}
			if frozen.Load() {
				testWriteProto(t, writer, &v1.RegisterDeviceResponse{Outcome: &v1.RegisterDeviceResponse_Frozen{
					Frozen: &v1.AccountKeyFrozen{Reason: v1.Reason_REASON_ACCOUNT_KEY_FROZEN, PreviousFingerprint: previousPin, CurrentFingerprint: currentPin},
				}})
				return
			}
			testWriteProto(t, writer, &v1.RegisterDeviceResponse{Outcome: &v1.RegisterDeviceResponse_Device{
				Device: &v1.RegisteredDevice{DeviceRef: "provider", Mxid: identity.MXID, DeviceId: identity.DeviceID, DevicePub: identity.DevicePub},
			}})
		case "/v1/s2/permits":
			checkS2RequestSignature(t, request, body, rpc, &nonces)
			if !bytes.Contains(body, []byte(`"grantId"`)) {
				t.Error("Permit request has wrong body")
			}
			testWriteProto(t, writer, &v1.IssuePermitResponse{Permit: "fixture"})
		case "/v1/s2/grants":
			checkS2RequestSignature(t, request, body, rpc, &nonces)
			if request.URL.Query().Get("resourceRef") != "ref+a b" {
				t.Error("signed query lost escaping")
			}
			writer.WriteHeader(http.StatusConflict)
			testWriteProto(t, writer, &v1.ErrorResponse{Code: 409, Reason: v1.Reason_REASON_ACCOUNT_KEY_FROZEN.String()})
		case "/v1/s5/revocations":
			checkS2RequestSignature(t, request, body, rpc, &nonces)
			if request.URL.Query().Get("afterCursor") != "0" {
				t.Error("unexpected pull cursor")
			}
			testWriteProto(t, writer, &v1.S5ListRevocationsResponse{Batch: revocationBatch("4", "4")})
		case "/v1/s5/revocations/sse":
			checkS2RequestSignature(t, request, body, rpc, &nonces)
			if request.URL.Query().Get("afterCursor") != "4" || !strings.Contains(request.Header.Get("Accept"), "text/event-stream") {
				t.Error("wrong SSE request")
			}
			writer.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			fmt.Fprint(writer, ": comment\r\nevent: message\r\ndata: ")
			testWriteProto(t, writer, &v1.S5WatchRevocationsResponse{Batch: revocationBatch("5", "5", &v1.S5RevocationEvent{Domain: "network", SourceKind: "direct_share", SourceId: "source", Reason: v1.Reason_REASON_PERMIT_REVOKED, Seq: "5", PermitId: "revoked"})})
			fmt.Fprint(writer, "\r\n\r\nevent: error\ndata: ")
			testWriteProto(t, writer, &v1.ErrorResponse{Code: 400, Reason: v1.Reason_REASON_REVOCATION_CURSOR_INVALID.String()})
			fmt.Fprint(writer, "\n\n")
		default:
			t.Errorf("unexpected HTTP request %s", request.RequestURI)
			writer.WriteHeader(http.StatusNotFound)
		}
	})
	if permit, err := client.IssuePermit(t.Context(), "grant"); err != nil || permit != "fixture" {
		t.Fatalf("automatic registration and signed Permit request: %q, %v", permit, err)
	}
	feed := NewS4RevocationFeed(client, "provider")
	if batch, err := feed.List(t.Context(), 0); err != nil || batch.Head != 4 {
		t.Fatalf("revocation pull: %v, %v", batch, err)
	}
	var pushed S4RevocationBatch
	err := feed.WatchSSE(t.Context(), 4, func(batch S4RevocationBatch) error { pushed = batch; return nil })
	var failure *HTTPError
	if !errors.As(err, &failure) || failure.Reason != v1.Reason_REASON_REVOCATION_CURSOR_INVALID.String() ||
		pushed.ScannedThrough != 5 || len(pushed.Events) != 1 {
		t.Fatalf("SSE batch or terminal error: %v, %v", pushed, err)
	}
	frozen.Store(true)
	if _, err := client.ListGrants(t.Context(), "ref+a b"); !errors.As(err, &failure) ||
		failure.Reason != v1.Reason_REASON_ACCOUNT_KEY_FROZEN.String() {
		t.Fatalf("sensitive request after master-key change: %v", err)
	}
	if _, err := client.IssuePermit(t.Context(), "grant"); err == nil || registrations.Load() != 1 {
		t.Fatal("a frozen registration was retried implicitly")
	}
	result, err := client.RegisterDevice(t.Context())
	if err != nil || result.GetDevice() != nil || result.GetFrozen().GetPreviousFingerprint() != previousPin ||
		result.GetFrozen().GetCurrentFingerprint() != currentPin || registrations.Load() != 2 {
		t.Fatalf("frozen registration outcome: %v, %v", result, err)
	}
}

func TestS2PreparedServiceClosures(t *testing.T) {
	rpc := makeTestBusinessRPC("PROVIDER", 2)
	var signs, sends atomic.Int32
	var logoutConfirmed atomic.Bool
	var nonces sync.Map
	rpc.onSign = func() {
		if logoutConfirmed.Load() {
			t.Error("service closure needed the business key after logout")
		}
		signs.Add(1)
	}
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		sends.Add(1)
		if !logoutConfirmed.Load() {
			t.Error("service closure reached the control plane before logout")
		}
		if request.Method != http.MethodDelete {
			t.Errorf("service closure used %s", request.Method)
		}
		checkS2RequestSignature(t, request, nil, rpc, &nonces)
		switch request.URL.Path {
		case "/v1/s2/services/first":
			writer.WriteHeader(http.StatusConflict)
			testWriteProto(t, writer, &v1.ErrorResponse{Code: 409, Reason: v1.Reason_REASON_ACCOUNT_KEY_FROZEN.String()})
		case "/v1/s2/services/second":
			testWriteProto(t, writer, &v1.CloseServiceResponse{})
		default:
			t.Errorf("unexpected closure path %s", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	})
	identity := rpc.identity()
	client.registration = &v1.RegisterDeviceResponse{Outcome: &v1.RegisterDeviceResponse_Device{
		Device: &v1.RegisteredDevice{DeviceRef: "provider", Mxid: identity.MXID, DeviceId: identity.DeviceID, DevicePub: identity.DevicePub},
	}}

	ctx, discard := context.WithCancel(t.Context())
	doNotSend, err := client.PrepareServiceClosures(ctx, "provider", []string{"abandoned"})
	discard()
	if err != nil {
		t.Fatal(err)
	}
	if err := doNotSend(); !errors.Is(err, context.Canceled) || sends.Load() != 0 {
		t.Fatalf("canceled logout closure: sends %d, error %v", sends.Load(), err)
	}
	if _, err := client.PrepareServiceClosures(t.Context(), "other-device", []string{"first"}); !errors.Is(err, errS2RegistrationChanged) {
		t.Fatalf("mismatched registered device: %v", err)
	}

	send, err := client.PrepareServiceClosures(t.Context(), "provider", []string{"first", "second", "invalid/path"})
	if !errors.Is(err, errInvalidS2Reference) || signs.Load() != 3 || sends.Load() != 0 {
		t.Fatalf("prepared closures: signs %d, sends %d, error %v", signs.Load(), sends.Load(), err)
	}
	logoutConfirmed.Store(true)
	var failure *HTTPError
	if err := send(); !errors.As(err, &failure) || failure.Reason != v1.Reason_REASON_ACCOUNT_KEY_FROZEN.String() || sends.Load() != 2 {
		t.Fatalf("sent closures: sends %d, error %v", sends.Load(), err)
	}
	if err := send(); err == nil || sends.Load() != 2 {
		t.Fatalf("reused closures: sends %d, error %v", sends.Load(), err)
	}
}

func TestS2ClientRefusesForeignRegistrationAudienceBeforeSigning(t *testing.T) {
	var signed atomic.Bool
	rpc := makeTestBusinessRPC("DEV-A", 2)
	rpc.onProof = func() { signed.Store(true) }
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/s2/registrationChallenges" {
			t.Errorf("unexpected request %s", request.RequestURI)
		}
		testWriteProto(t, writer, &v1.CreateRegistrationChallengeResponse{Challenge: &v1.RegistrationChallenge{
			ChallengeId: "challenge", Aud: "https://different.example.test", Mxid: rpc.identity().MXID,
			DeviceId: rpc.id, DevicePub: rpc.identity().DevicePub, ExpiresAt: strconv.FormatInt(time.Now().Unix()+120, 10),
			Nonce: s2Digest([]byte("nonce")), OperationDigest: "9DjbA3j1c3NTWQAqHAUzwlUl2swNC8Lo53dYuQNElRk",
		}})
	})
	if _, err := client.EnsureRegistered(t.Context()); err == nil || signed.Load() {
		t.Fatal("foreign control-plane challenge reached the signer")
	}
}

func TestS2RevocationRejectsMissingEventList(t *testing.T) {
	for _, data := range []string{
		`{"batch":{"scannedThroughCursor":"1","headCursor":"1"}}`,
		`{"batch":{"events":null,"scannedThroughCursor":"1","headCursor":"1"}}`,
	} {
		stream := strings.NewReader("event: message\ndata: " + data + "\n\n")
		err := readS4RevocationSSE(stream, 0, func(S4RevocationBatch) error {
			t.Error("incomplete batch advanced the revocation cursor")
			return nil
		})
		if !errors.Is(err, errInvalidRevocationBatch) {
			t.Fatalf("unexpected stream result: %v", err)
		}
	}
}

func TestRegistrationSharesOneRevocationSubscription(t *testing.T) {
	rpc := makeTestBusinessRPC("D", 7)
	client := newTestS2Client(t, rpc, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/s5/revocations" {
			testWriteProto(t, w, &v1.S5ListRevocationsResponse{Batch: revocationBatch("0", "0")})
			return
		}
		<-r.Context().Done()
	})
	registerS3TestDevice(client, rpc.identity())
	a, err := client.StartRevocationSync(t.Context(), "s3-device")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := client.StartRevocationSync(t.Context(), "s3-device")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if a != b {
		t.Fatal("second subscriber started an independent watermark")
	}
	if err := a.awaitProof(t.Context()); err != nil {
		t.Fatal(err)
	}
	client.recordDeviceError(client.registration.GetDevice(), &HTTPError{Kind: HTTPStatus, Reason: v1.Reason_REASON_ACCOUNT_KEY_FROZEN.String()})
	select {
	case <-a.Done():
	case <-time.After(time.Second):
		t.Fatal("freeze left signed stream active")
	}
}

type restartRevocationRPC struct {
	testBusinessRPC
	strictS4RevocationRPC
	revoked bool
}

func (h *restartRevocationRPC) Call(ctx context.Context, method string, in, out any) error {
	if method == "file.revoke_key" {
		if h.putCalls > 0 || in.(S4FileState)["source_id"] != "clip" {
			return ErrHelperProtocol
		}
		h.revoked = true
		return nil
	}
	return h.testBusinessRPC.Call(ctx, method, in, out)
}
func TestRestartRevokesBeforeOpeningChat(t *testing.T) {
	rpc := &restartRevocationRPC{testBusinessRPC: makeTestBusinessRPC("D", 7)}
	client := newTestS2Client(t, rpc, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/s5/revocations" {
			testWriteProto(t, w, &v1.S5ListRevocationsResponse{Batch: revocationBatch("1", "1", &v1.S5RevocationEvent{Seq: "1", Domain: "chat", SourceKind: "attachment", SourceId: "clip", Reason: v1.Reason_REASON_SOURCE_REVOKED})})
			return
		}
		<-r.Context().Done()
	})
	registerS3TestDevice(client, rpc.identity())
	state, err := client.StartRevocationSync(t.Context(), "s3-device")
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if err = state.awaitProof(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !rpc.revoked || rpc.putCalls != 1 {
		t.Fatal("checkpoint committed before dormant key tombstone")
	}
}

type unboundKeyRPC struct {
	restartRevocationRPC
	row        S4FileState
	reconciled bool
}

func (h *unboundKeyRPC) Call(ctx context.Context, method string, in, out any) error {
	if h.putCalls != 0 {
		return ErrHelperProtocol
	}
	switch method {
	case "file.get_key":
		return s3TestReply(out, h.row)
	case "file.put_key":
		row := in.(S4FileState)
		if row["backfill"] != true || row["access"].(S4FileState)["permit_id"] != "current" {
			return ErrHelperProtocol
		}
		h.reconciled = true
		return nil
	case "file.revoke_key":
		if !h.reconciled {
			return s3TestReply(out, S4FileState{"missing_access": "chat:clip"})
		}
		h.revoked = in.(S4FileState)["permit_id"] == "current"
		return nil
	}
	return ErrHelperProtocol
}

func TestRestartReconcilesMissingAccessBeforeCheckpoint(t *testing.T) {
	for _, permit := range []string{"old", "current", "missing-index"} {
		t.Run(permit, func(t *testing.T) {
			dir := t.TempDir()
			_, key, obj := encryptedChatObject(t, []byte("clip"))
			rpc := &unboundKeyRPC{row: S4FileState{"age_key": s2Base64(key), "content_id": obj.ContentID}}
			if permit != "missing-index" {
				chat := S4Chat{cfg: S4ChatConfig{CacheDir: dir}}
				index := chatIndex{Attachment: chatAttachment{Source: "clip", Content: obj.ContentID}, Access: privateAccess{PermitID: "current"}}
				if err := chat.storeIndex(index, key); err != nil {
					t.Fatal(err)
				}
			}
			s := NewS4RevocationSynchronizer(S4RevocationConfig{Store: NewHelperS4RevocationStore(rpc), CacheDir: dir})
			defer s.Close()
			event := S4RevocationEvent{Cursor: 1, Domain: "chat", SourceKind: "attachment", SourceID: "clip", PermitID: permit, Reason: v1.Reason_REASON_PERMIT_REVOKED}
			err := s.ApplyBatch(S4RevocationBatch{Head: 1, ScannedThrough: 1, Events: []S4RevocationEvent{event}})
			if permit == "missing-index" {
				if err == nil || rpc.putCalls != 0 || rpc.revoked {
					t.Fatal("unresolved key crossed checkpoint", err)
				}
				return
			}
			if err != nil || !rpc.reconciled || rpc.revoked != (permit == "current") || rpc.putCalls != 1 {
				t.Fatal("access scope lost before checkpoint", err)
			}
		})
	}
}
