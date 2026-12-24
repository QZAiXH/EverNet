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
		{"POST /seeders", `{"contentId":"` + id + `","proof":{"challengeId":"challenge"},"endpoints":{"overlayAddress":"10.0.0.2:443"}}`, &v1.RegisterSeederResponse{Seeder: seed}, func(c *S2Client) (proto.Message, error) {
			return c.RegisterSeeder(ctx, &v1.RegisterSeederRequest{ContentId: id, Proof: proof, Endpoints: &v1.S4SeederEndpoints{OverlayAddress: "10.0.0.2:443"}})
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

func TestS4SeederEndpoints(t *testing.T) {
	client := s4HTTP(t, func(w http.ResponseWriter, r *http.Request) { testWriteProto(t, w, &v1.RegisterSeederResponse{}) })
	pin := s2Digest([]byte("pin"))
	check := func(direct, spki, overlay string, valid bool) {
		t.Helper()
		ep := &v1.S4SeederEndpoints{DirectAddress: direct, DirectSpkiSha256: spki, OverlayAddress: overlay}
		_, err := client.RegisterSeeder(t.Context(), &v1.RegisterSeederRequest{ContentId: strings.Repeat("a", 64), Proof: &v1.S4SeederProof{}, Endpoints: ep})
		if valid && err != nil || !valid && !errors.Is(err, errInvalidS3Input) {
			t.Errorf("direct %q overlay %q: %v", direct, overlay, err)
		}
	}
	const overlay = "10.0.0.2:4000"
	for _, address := range []string{"127.0.0.1:1", "[::1]:65535", "seed.example:443"} {
		check(address, pin, "", true)
		check(address, pin, overlay, true)
	}
	check("", "", overlay, true)
	check("", "", "", false)
	check("seed:443", "bad", overlay, false)
	for _, address := range []string{"https://seed:443", "seed", "seed:0", "seed:65536", ":123", "seed/path:443", "seed:443/path", "user@seed:443", "a b:443", "a\\b:443", "a?b:443", "a#b:443", strings.Repeat("a", 511) + ":1"} {
		check(address, pin, overlay, false)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := DialS4FileGateDirect(ctx, address, pin, "", nil, nil, false); !errors.Is(err, errInvalidS3Input) {
			t.Errorf("dial %q: %v", address, err)
		}
	}
	for _, address := range []string{"https://10.0.0.2:4", "easytier://10.0.0.2:4", "seed:443", "[::1]:4", "127.0.0.1:4", "0.0.0.0:4", "224.1.1.1:4", "10.0.0.2:0"} {
		check("seed:443", pin, address, false)
	}
}
