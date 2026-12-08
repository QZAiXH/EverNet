package v1

import "google.golang.org/protobuf/encoding/protojson"

var (
	marshalHTTPJSON   = protojson.MarshalOptions{EmitDefaultValues: true}
	unmarshalHTTPJSON = protojson.UnmarshalOptions{DiscardUnknown: true}
)

// MarshalJSON uses protobuf's JSON mapping with Kratos's application/json codec.
func (m *GetHealthResponse) MarshalJSON() ([]byte, error) {
	return marshalHTTPJSON.Marshal(m)
}

// UnmarshalJSON decodes the protobuf JSON mapping, including the UTC timestamp.
func (m *GetHealthResponse) UnmarshalJSON(data []byte) error {
	return unmarshalHTTPJSON.Unmarshal(data, m)
}

// MarshalJSON keeps empty lists as arrays for HTTP clients.
func (m *GetCapabilitiesResponse) MarshalJSON() ([]byte, error) {
	return marshalHTTPJSON.Marshal(m)
}

// UnmarshalJSON decodes the protobuf JSON mapping for capabilities.
func (m *GetCapabilitiesResponse) UnmarshalJSON(data []byte) error {
	return unmarshalHTTPJSON.Unmarshal(data, m)
}
