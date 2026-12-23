package core

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func testFileBinding(t *testing.T, id businessIdentity, params, result any) error {
	req := params.(S4EncryptionKeyBindingRequest)
	if req.Aud != s2TestOrigin || req.DeviceRef == "" || req.BoundAt == 0 {
		t.Error("invalid binding request")
	}
	return s3TestReply(result, S4EncryptionKeyBinding{
		MXID: id.MXID, DeviceID: id.DeviceID, DevicePub: id.DevicePub, DeviceRef: req.DeviceRef,
		DeviceAgePub: s2Digest([]byte("age")), BoundAt: req.BoundAt,
		MatrixSignature: s2Base64(make([]byte, 64)), BusinessSignature: s2Base64(make([]byte, 64)),
	})
}

func readFileBinding(t *testing.T, r *http.Request) *v1.S4FileEncryptionKeyBinding {
	body, err := io.ReadAll(r.Body)
	var req v1.BindFileEncryptionKeyRequest
	if err != nil || protojson.Unmarshal(body, &req) != nil || req.GetBinding().GetMatrixSignature() == "" || req.GetBinding().GetBusinessSignature() == "" {
		t.Error("missing dual signature")
	}
	return req.Binding
}

func TestEnsureFileEncryptionKeyBound(t *testing.T) {
	var attempts, signatures atomic.Int32
	business := makeTestBusinessRPC("DEV-S3", 3)
	client := newTestS2Client(t, s3TestRPC(func(ctx context.Context, method string, params, result any) error {
		if method == "file.sign_encryption_key_binding" {
			signatures.Add(1)
			return testFileBinding(t, business.identity(), params, result)
		}
		return business.Call(ctx, method, params, result)
	}), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/s4/deviceFileEncryptionKeys/s3-device":
			testWriteProto(t, w, &v1.GetDeviceFileEncryptionKeyResponse{Binding: &v1.S4FileEncryptionKeyBinding{DeviceRef: "s3-device", BoundAt: 1700000000}})
		case "/v1/s4/deviceFileEncryptionKeys/second":
			http.Error(w, `{"reason":"REASON_NOT_FOUND"}`, 404)
		case "/v1/s4/deviceFileEncryptionKeys":
			b := readFileBinding(t, r)
			if b.GetDeviceRef() == "s3-device" && b.GetBoundAt() != 1700000000 {
				t.Error("immutable timestamp changed")
			}
			if attempts.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			if b.GetDeviceId() != business.id {
				t.Error("wrong device")
			}
			testWriteProto(t, w, &v1.BindFileEncryptionKeyResponse{Binding: b})
		default:
			noS3Departures(t, w, r)
		}
	})
	registerS3TestDevice(client, business.identity())
	if err := client.EnsureFileEncryptionKeyBound(t.Context()); err == nil {
		t.Fatal("ignored bind failure")
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			if err := client.EnsureFileEncryptionKeyBound(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if attempts.Load() != 2 || signatures.Load() != 2 {
		t.Fatal("retry was not cached")
	}
	business = makeTestBusinessRPC("DEV-B", 5)
	registerS3TestDevice(client, business.identity())
	client.registration.GetDevice().DeviceRef = "second"
	if err := client.EnsureFileEncryptionKeyBound(t.Context()); err != nil || attempts.Load() != 3 {
		t.Fatal("device change", err)
	}
	var core S3Core
	startS3TestSession(t, &core, client, business.identity())
	if err := client.EnsureFileEncryptionKeyBound(t.Context()); err != nil || attempts.Load() != 4 {
		t.Fatal("new login", err)
	}
}
