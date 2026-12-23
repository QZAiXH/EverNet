package core

import (
	"context"
	"errors"
	"net/http"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/proto"
)

func (client *S2Client) resetFileBindingForLogin() {
	client.mu.Lock()
	client.loginGeneration++
	client.boundDeviceRef = ""
	client.mu.Unlock()
}

// EnsureFileEncryptionKeyBound shares a successful binding across concurrent
// downloads and publications for this login and registered device.
func (client *S2Client) EnsureFileEncryptionKeyBound(ctx context.Context) error {
	select {
	case client.bindingSerial <- struct{}{}:
		defer func() { <-client.bindingSerial }()
	case <-ctx.Done():
		return ctx.Err()
	}
	device, err := client.registeredDevice(ctx, "")
	if err != nil {
		return err
	}
	client.mu.Lock()
	registration, generation, bound := client.registration, client.loginGeneration, client.boundDeviceRef
	client.mu.Unlock()
	if !proto.Equal(registration.GetDevice(), device) {
		return errS2RegistrationChanged
	}
	if bound == device.DeviceRef {
		return nil
	}

	if err := client.bindFileKey(ctx, device); err != nil {
		return err
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.registration != registration || client.loginGeneration != generation {
		return errS2RegistrationChanged
	}
	client.boundDeviceRef = device.DeviceRef
	return nil
}

func (client *S2Client) bindFileKey(ctx context.Context, device *v1.RegisteredDevice) error {
	// The server compares both signatures and bound_at on repeat binds.
	// Reuse only the timestamp and regenerate the proof with local keys.
	existing, err := client.GetDeviceFileEncryptionKey(ctx, device.DeviceRef)
	boundAt := time.Now().Unix()
	if err == nil {
		boundAt = existing.GetBinding().GetBoundAt()
		if existing.GetBinding().GetDeviceRef() != device.DeviceRef || boundAt <= 0 {
			return &HTTPError{Kind: HTTPInvalidResponse}
		}
	} else {
		var failure *HTTPError
		if !errors.As(err, &failure) || failure.StatusCode != http.StatusNotFound || failure.Reason != v1.Reason_REASON_NOT_FOUND.String() {
			return err
		}
	}
	req := S4EncryptionKeyBindingRequest{Aud: client.plane.baseURL, DeviceRef: device.DeviceRef, BoundAt: uint64(boundAt)}
	var proof S4EncryptionKeyBinding
	if err := client.rpc.Call(ctx, "file.sign_encryption_key_binding", req, &proof); err != nil {
		return err
	}
	_, keyOK := decodeS2Bytes(proof.DeviceAgePub, 32)
	_, matrixOK := decodeS2Bytes(proof.MatrixSignature, 64)
	_, businessOK := decodeS2Bytes(proof.BusinessSignature, 64)
	if proof.DeviceRef != device.DeviceRef || proof.DeviceID != device.DeviceId || proof.MXID != device.Mxid ||
		proof.DevicePub != device.DevicePub || proof.BoundAt != req.BoundAt || !keyOK || !matrixOK || !businessOK {
		return ErrHelperProtocol
	}
	binding := &v1.S4FileEncryptionKeyBinding{
		DeviceRef: proof.DeviceRef, Mxid: proof.MXID, DeviceId: proof.DeviceID, DevicePub: proof.DevicePub,
		DeviceAgePub: proof.DeviceAgePub, BoundAt: boundAt, MatrixSignature: proof.MatrixSignature, BusinessSignature: proof.BusinessSignature,
	}
	reply, err := client.BindFileEncryptionKey(ctx, binding)
	if err != nil {
		return err
	}
	if !proto.Equal(reply.Binding, binding) {
		return &HTTPError{Kind: HTTPInvalidResponse}
	}
	return nil
}
