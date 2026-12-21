package core

import (
	"context"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"net/http"
	"testing"
)

func TestS4ClientRejectsMalformedInputsBeforeSigning(t *testing.T) {
	c := new(S2Client)
	if _, err := c.CreateSeederChallenge(context.Background(), "short"); err == nil {
		t.Fatal("short content id accepted")
	}
	if _, err := c.GetDeviceFileEncryptionKey(context.Background(), "bad/ref"); err == nil {
		t.Fatal("invalid device ref accepted")
	}
	if err := c.UnregisterSeeder(context.Background(), "bad/ref"); err == nil {
		t.Fatal("invalid seeder id accepted")
	}
}

func TestS4ClientPaths(t *testing.T) {
	_ = http.MethodPost
	_ = &v1.S4FileContent{}
}
