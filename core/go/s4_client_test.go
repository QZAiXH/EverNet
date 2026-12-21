package core

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/proto"
)

func TestS4ClientRejectsMalformedInputsBeforeSigning(t *testing.T) {
	c := new(S2Client)
	if _, err := c.CreateSeederChallenge(context.Background(), "short", nil); err == nil {
		t.Fatal("short content id accepted")
	}
	if _, err := c.GetDeviceFileEncryptionKey(context.Background(), "bad/ref"); err == nil {
		t.Fatal("invalid device ref accepted")
	}
	if err := c.UnregisterSeeder(context.Background(), "bad/ref"); err == nil {
		t.Fatal("invalid seeder id accepted")
	}
}

func s4HTTP(t *testing.T, handler http.HandlerFunc) *S2Client {
	rpc := makeTestBusinessRPC("DEV-S4", 4)
	var nonces sync.Map
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "EverNet-S2 ") {
			t.Error("unsigned")
		}
		checkS2RequestSignature(t, r, body, rpc, &nonces)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		w.Header().Set("Content-Type", "application/protojson")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	c, err := NewS2Client(s2TestOrigin, rpc, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.plane.transport.ForceAttemptHTTP2 = false
	c.plane.transport.DialTLSContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := tls.Dialer{Config: server.Client().Transport.(*http.Transport).TLSClientConfig}
		return d.DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	t.Cleanup(c.plane.transport.CloseIdleConnections)
	registerS3TestDevice(c, rpc.identity())
	return c
}

func TestS4ClientContracts(t *testing.T) {
	id := strings.Repeat("a", 64)
	ctx := t.Context()
	zero := uint64(0)
	binding := &v1.S4FileEncryptionKeyBinding{DeviceRef: "dev", DeviceAgePub: "key"}
	content := &v1.S4FileContent{ContentId: id, PiecesRoot: "root", CiphertextSize: 3}
	proof := &v1.S4SeederProof{ChallengeId: "challenge"}
	seed := &v1.S4Seeder{SeederId: "seed", Partial: true}
	challenge := &v1.CreateSeederChallengeResponse{ChallengeId: "challenge", BlockIndex: 2}
	for _, tc := range []struct {
		path, body string
		want       proto.Message
		call       func(*S2Client) (proto.Message, error)
	}{
		{"POST /deviceFileEncryptionKeys", `{"binding":{"deviceRef":"dev","deviceAgePub":"key"}}`, &v1.BindFileEncryptionKeyResponse{Binding: binding}, func(c *S2Client) (proto.Message, error) { return c.BindFileEncryptionKey(ctx, binding) }},
		{"GET /deviceFileEncryptionKeys/dev", "", &v1.GetDeviceFileEncryptionKeyResponse{Binding: binding}, func(c *S2Client) (proto.Message, error) { return c.GetDeviceFileEncryptionKey(ctx, "dev") }},
		{"POST /fileContents", `{"content":{"contentId":"` + id + `","piecesRoot":"root","ciphertextSize":"3"}}`, &v1.RegisterFileContentResponse{Content: content}, func(c *S2Client) (proto.Message, error) { return c.RegisterFileContent(ctx, content) }},
		{"POST /seederChallenges", `{"contentId":"` + id + `"}`, challenge, func(c *S2Client) (proto.Message, error) { return c.CreateSeederChallenge(ctx, id, nil) }},
		{"POST /seederChallenges", `{"contentId":"` + id + `","claimedBlockIndex":"0"}`, challenge, func(c *S2Client) (proto.Message, error) { return c.CreateSeederChallenge(ctx, id, &zero) }},
		{"POST /seeders", `{"contentId":"` + id + `","proof":{"challengeId":"challenge"},"endpoints":{}}`, &v1.RegisterSeederResponse{Seeder: seed}, func(c *S2Client) (proto.Message, error) {
			return c.RegisterSeeder(ctx, &v1.RegisterSeederRequest{ContentId: id, Proof: proof, Endpoints: &v1.S4SeederEndpoints{}})
		}},
		{"POST /seeders/seed:renew", `{"seederId":"seed","proof":{"challengeId":"challenge"}}`, &v1.RenewSeederResponse{LeaseExp: 123}, func(c *S2Client) (proto.Message, error) { return c.RenewSeeder(ctx, "seed", proof) }},
		{"DELETE /seeders/seed", "", &v1.UnregisterSeederResponse{}, func(c *S2Client) (proto.Message, error) {
			return &v1.UnregisterSeederResponse{}, c.UnregisterSeeder(ctx, "seed")
		}},
		{"POST /seeders:discover", `{"contentId":"` + id + `","filePermit":"permit"}`, &v1.DiscoverFileSeedersResponse{Seeders: []*v1.S4Seeder{seed}}, func(c *S2Client) (proto.Message, error) {
			return c.DiscoverFileSeeders(ctx, &v1.DiscoverFileSeedersRequest{ContentId: id, FilePermit: "permit"})
		}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			reason := v1.Reason_REASON_DEVICE_REVOKED.String()
			calls := 0
			c := s4HTTP(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method+" "+strings.TrimPrefix(r.RequestURI, "/v1/s4") != tc.path {
					t.Error(r.RequestURI)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				var got, want any
				if tc.body == "" && len(body) != 0 || tc.body != "" && (json.Unmarshal(body, &got) != nil || json.Unmarshal([]byte(tc.body), &want) != nil || !reflect.DeepEqual(got, want)) {
					t.Errorf("body %s", body)
				}
				calls++
				if calls == 1 {
					testWriteProto(t, w, tc.want)
					return
				}
				w.WriteHeader(409)
				testWriteProto(t, w, &v1.ErrorResponse{Code: 409, Reason: reason})
			})
			got, err := tc.call(c)
			if err != nil || !proto.Equal(got, tc.want) {
				t.Fatalf("%v %v", got, err)
			}
			_, err = tc.call(c)
			var failure *HTTPError
			if !errors.As(err, &failure) || failure.StatusCode != 409 || failure.Reason != reason || c.registration != nil || c.blocked != reason {
				t.Fatalf("device error %v", err)
			}
		})
	}
}
