package v1

type PermitProtectedHeader struct {
	Typ string `json:"typ"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type PermitClaims struct {
	// Required together for S5 permits. Omitted only in pre-S5 fixtures.
	GrantID          string         `json:"grant_id,omitempty"`
	VisitorDeviceRef string         `json:"visitor_device_ref,omitempty"`
	Access           *ServiceAccess `json:"access,omitempty"`
	PermitID         string         `json:"permit_id"`
	MXID             string         `json:"mxid"`
	DeviceID         string         `json:"device_id"`
	DevicePub        string         `json:"device_pub"`
	ResourceRef      string         `json:"resource_ref"`
	SourceID         string         `json:"source_id"`
	Issuer           string         `json:"issuer"`
	Aud              string         `json:"aud"`
	Exp              int64          `json:"exp"`
	HardExp          int64          `json:"hard_exp"`
	StateVersion     string         `json:"state_version"`
}
