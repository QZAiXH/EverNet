package v1

import (
	"encoding/json"
	"google.golang.org/protobuf/encoding/protojson"
)

// Transitional decoder used by core/go until the unified feed cutover.
func DecodeWatchFileRevocationsWebSocketResponse(data []byte) (*WatchFileRevocationsWebSocketResponse, error) {
	if len(data) > S4PageMaxBytes {
		return nil, ErrS4PageTooLarge
	}
	var branches map[string]json.RawMessage
	if err := json.Unmarshal(data, &branches); err != nil {
		return nil, err
	}
	if len(branches) != 1 {
		return nil, ErrorReasonInvalidRequest("file revocation WebSocket frame requires one outcome")
	}
	var response WatchFileRevocationsWebSocketResponse
	if err := protojson.Unmarshal(data, &response); err != nil {
		return nil, err
	}
	if response.GetBatch() == nil && response.GetError() == nil {
		return nil, ErrorReasonInvalidRequest("file revocation WebSocket frame requires one outcome")
	}
	if batch := response.GetBatch(); batch != nil {
		if err := validateS4RevocationBatch(data, batch); err != nil {
			return nil, err
		}
	}
	return &response, nil
}
