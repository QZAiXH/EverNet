package core

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func TestPermitProtocolVector(t *testing.T) {
	data, err := os.ReadFile("../../protocol/testdata/s2-permit-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		PublicKey string          `json:"public_key"`
		Claims    v1.PermitClaims `json:"payload"`
		Permit    string          `json:"permit"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	keys, err := newPermitKeys(&v1.GetPermitSigningKeysResponse{
		Issuer: fixture.Claims.Issuer,
		Keys:   []*v1.PermitSigningKey{{Kid: "test-key-1", Alg: "Ed25519", PublicKey: fixture.PublicKey}},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1800000000, 0)
	claims, err := keys.verify(fixture.Permit, fixture.Claims.Aud, fixture.Claims.ResourceRef, now)
	if err != nil || claims != fixture.Claims {
		t.Fatalf("contract Permit: %+v, %v", claims, err)
	}
	for _, test := range []struct {
		label, permit, audience, resource string
		now                               time.Time
	}{
		{"device", fixture.Permit, "provider-2", fixture.Claims.ResourceRef, now},
		{"service", fixture.Permit, fixture.Claims.Aud, "service-2", now},
		{"expiry", fixture.Permit, fixture.Claims.Aud, fixture.Claims.ResourceRef, time.Unix(fixture.Claims.Exp, 0)},
		{"signature", fixture.Permit[:len(fixture.Permit)-2] + "Ag", fixture.Claims.Aud, fixture.Claims.ResourceRef, now},
		{"invalid compact", strings.Replace(fixture.Permit, ".", "=.", 1), fixture.Claims.Aud, fixture.Claims.ResourceRef, now},
	} {
		t.Run(test.label, func(t *testing.T) {
			if _, err := keys.verify(test.permit, test.audience, test.resource, test.now); err == nil {
				t.Fatal("invalid Permit accepted")
			}
		})
	}
}

func TestPermitRejectsDuplicateAndUnknownFields(t *testing.T) {
	var header v1.PermitProtectedHeader
	for _, input := range []string{
		`{"typ":"evernet-permit-v1","alg":"Ed25519","kid":"test","k\u0069d":"duplicate"}`,
		`{"typ":"evernet-permit-v1","alg":"Ed25519","kid":"test","crit":["b64"]}`,
		`{"typ":"evernet-permit-v1","ALG":"Ed25519","kid":"test"}`,
		`{"typ":"evernet-permit-v1","alg":null,"kid":"test"}`,
		`{"typ":"evernet-permit-v1","alg":"Ed25519","kid":"test"}{}`,
	} {
		if decodePermitObject([]byte(input), &header, permitHeaderFields) == nil {
			t.Fatalf("invalid JSON object accepted: %s", input)
		}
	}
}
