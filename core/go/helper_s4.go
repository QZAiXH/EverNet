package core

import (
	"context"
	"encoding/json"
	"maps"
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

// Stay below the 256 KiB helper frame even with base64 expansion.
// The local representation carries more fields than the 16 MiB wire snapshot.
const revocationPartBytes = 128 << 10
const maxUnifiedSnapshotBytes = 512 * revocationPartBytes

func (h *Helper) PutS4RevocationState(ctx context.Context, value S4FileState) error {
	data, err := json.Marshal(value["snapshot"])
	if err != nil || len(data) > maxUnifiedSnapshotBytes {
		return errInvalidS4RevocationState
	}
	if len(data) > maxS4RevocationSnapshotBytes {
		value = maps.Clone(value)
		count := (len(data) + revocationPartBytes - 1) / revocationPartBytes
		version := s2Digest(data)
		for i := range count {
			start := i * revocationPartBytes
			value["snapshot"] = S4FileState{"part": i, "count": count, "version": version, "data": s2Base64(data[start:min(start+revocationPartBytes, len(data))])}
			if _, err = h.s4StateCall(ctx, "file.put_revocation_state", value); err != nil {
				return err
			}
		}
		return nil
	}
	_, err = h.s4StateCall(ctx, "file.put_revocation_state", value)
	return err
}
func (h *Helper) GetS4RevocationState(ctx context.Context, value S4FileState) (S4FileState, error) {
	state, err := h.s4StateCall(ctx, "file.get_revocation_state", value)
	if err != nil {
		return nil, err
	}
	first, _ := state["snapshot"].(map[string]any)
	if _, ok := first["part"]; !ok {
		return state, nil
	}
	count, _ := first["count"].(float64)
	version, _ := first["version"].(string)
	if count < 1 || count > 512 || float64(int(count)) != count {
		return nil, errInvalidS4RevocationState
	}
	var data []byte
	for i := range int(count) {
		part := first
		if i > 0 {
			row, err := h.s4StateCall(ctx, "file.get_revocation_state", S4FileState{"stream": value["stream"], "part": i})
			if err != nil {
				return nil, err
			}
			if !sameS4Cursors(state, row) {
				return nil, errInvalidS4RevocationState
			}
			part, _ = row["snapshot"].(map[string]any)
		}
		text, _ := part["data"].(string)
		block, ok := decodeS2Bytes(text, -1)
		if !ok || len(block) > revocationPartBytes || part["version"] != version || part["part"] != float64(i) || part["count"] != count {
			return nil, errInvalidS4RevocationState
		}
		data = append(data, block...)
	}
	var snapshot map[string]any
	if s2Digest(data) != version || json.Unmarshal(data, &snapshot) != nil {
		return nil, errInvalidS4RevocationState
	}
	state["snapshot"] = snapshot
	return state, nil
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
