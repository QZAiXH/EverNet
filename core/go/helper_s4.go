package core

import (
	"context"
	"encoding/json"
)

// S4FileState is the JSON boundary used by the Rust SQLCipher file store.
// The Rust helper validates the fields for each method. Keeping the payload as
// JSON here preserves that validation while making the RPC methods explicit.
type S4FileState map[string]any

type S4EncryptionKeyBindingRequest struct {
	Aud       string `json:"aud"`
	DeviceRef string `json:"device_ref"`
	BoundAt   uint64 `json:"bound_at"`
}
type S4EncryptionKeyBinding struct {
	Aud               string `json:"aud,omitempty"`
	MXID              string `json:"mxid"`
	DeviceID          string `json:"device_id"`
	DeviceRef         string `json:"device_ref"`
	DevicePub         string `json:"device_pub"`
	DeviceAgePub      string `json:"device_age_pub"`
	BoundAt           uint64 `json:"bound_at"`
	MatrixSignature   string `json:"matrix_signature"`
	BusinessSignature string `json:"business_signature"`
}

func (h *Helper) GetS4EncryptionKey(ctx context.Context) (S4EncryptionKeyBinding, error) {
	var out S4EncryptionKeyBinding
	err := h.Call(ctx, "file.get_encryption_key", nil, &out)
	return out, err
}
func (h *Helper) SignS4EncryptionKeyBinding(ctx context.Context, request S4EncryptionKeyBindingRequest) (S4EncryptionKeyBinding, error) {
	var out S4EncryptionKeyBinding
	err := h.Call(ctx, "file.sign_encryption_key_binding", request, &out)
	return out, err
}
func (h *Helper) VerifyS4PeerDeviceBinding(ctx context.Context, binding S4EncryptionKeyBinding) (map[string]any, error) {
	var out map[string]any
	err := h.Call(ctx, "file.verify_peer_device_binding", binding, &out)
	return out, err
}
func (h *Helper) UnwrapS4KeyEnvelope(ctx context.Context, envelope S4FileState) (S4FileState, error) {
	return h.s4StateCall(ctx, "file.unwrap_key_envelope", envelope)
}
func (h *Helper) PutS4Transfer(ctx context.Context, value S4FileState) error {
	_, err := h.s4StateCall(ctx, "file.put_transfer", value)
	return err
}
func (h *Helper) GetS4Transfer(ctx context.Context, value S4FileState) (S4FileState, error) {
	return h.s4StateCall(ctx, "file.get_transfer", value)
}
func (h *Helper) ListS4Transfers(ctx context.Context) (S4FileState, error) {
	return h.s4StateCall(ctx, "file.list_transfers", S4FileState{})
}
func (h *Helper) DeleteS4Transfer(ctx context.Context, value S4FileState) error {
	_, err := h.s4StateCall(ctx, "file.delete_transfer", value)
	return err
}
func (h *Helper) PutS4Cache(ctx context.Context, value S4FileState) error {
	_, err := h.s4StateCall(ctx, "file.put_cache", value)
	return err
}
func (h *Helper) TouchS4Cache(ctx context.Context, value S4FileState) error {
	_, err := h.s4StateCall(ctx, "file.touch_cache", value)
	return err
}
func (h *Helper) ListS4Cache(ctx context.Context) (S4FileState, error) {
	return h.s4StateCall(ctx, "file.list_cache", S4FileState{})
}
func (h *Helper) DeleteS4Cache(ctx context.Context, value S4FileState) error {
	_, err := h.s4StateCall(ctx, "file.delete_cache", value)
	return err
}
func (h *Helper) PutS4Key(ctx context.Context, value S4FileState) error {
	_, err := h.s4StateCall(ctx, "file.put_key", value)
	return err
}
func (h *Helper) GetS4Key(ctx context.Context, value S4FileState) (S4FileState, error) {
	return h.s4StateCall(ctx, "file.get_key", value)
}
func (h *Helper) RevokeS4Key(ctx context.Context, value S4FileState) error {
	_, err := h.s4StateCall(ctx, "file.revoke_key", value)
	return err
}
func (h *Helper) PutS4RevocationState(ctx context.Context, value S4FileState) error {
	_, err := h.s4StateCall(ctx, "file.put_revocation_state", value)
	return err
}
func (h *Helper) GetS4RevocationState(ctx context.Context, value S4FileState) (S4FileState, error) {
	return h.s4StateCall(ctx, "file.get_revocation_state", value)
}
func (h *Helper) PutS4Policy(ctx context.Context, value S4FileState) error {
	_, err := h.s4StateCall(ctx, "file.put_policy", value)
	return err
}
func (h *Helper) GetS4Policy(ctx context.Context, value S4FileState) (S4FileState, error) {
	return h.s4StateCall(ctx, "file.get_policy", value)
}
func (h *Helper) s4StateCall(ctx context.Context, method string, value S4FileState) (S4FileState, error) {
	var out S4FileState
	if _, err := json.Marshal(value); err != nil {
		return nil, err
	}
	err := h.Call(ctx, method, value, &out)
	return out, err
}
