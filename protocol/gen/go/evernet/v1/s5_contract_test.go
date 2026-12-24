package v1_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QZAiXH/EverNet/protocol"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/protobuf/encoding/protojson"
	"gopkg.in/yaml.v3"
)

func vectors(t *testing.T, group string) []protocol.S5Vector {
	t.Helper()
	cases, err := protocol.LoadS5Vectors()
	if err != nil || len(cases[group]) == 0 {
		t.Fatalf("vectors %s: %v", group, err)
	}
	return cases[group]
}

type publishFixture struct {
	v1.S2ControlPlaneServiceHTTPServer
}

func (publishFixture) PublishService(context.Context, *v1.PublishServiceRequest) (*v1.PublishServiceResponse, error) {
	return &v1.PublishServiceResponse{}, nil
}

func TestS5PublishAccess(t *testing.T) {
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	v1.RegisterS2ControlPlaneServiceHTTPServer(server, publishFixture{})
	for i, v := range vectors(t, "publish") {
		req := httptest.NewRequest("POST", "/v1/s2/services", strings.NewReader(string(v.Body)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if (rec.Code == 200) != v.Valid || (rec.Code != 200 && rec.Code != 400) {
			t.Errorf("publish %d: %d", i, rec.Code)
		}
	}
}

func TestS5ServiceAccessCannotExpand(t *testing.T) {
	source := &v1.Source{SourceId: "s", MeshLabel: "game-1", Access: &v1.ServiceAccess{Protocol: "TCP+UDP", Ports: []uint32{443, 7777}}}
	grant := &v1.Grant{SourceId: "s", GrantId: "g", VisitorDeviceRef: "d", Access: &v1.ServiceAccess{Protocol: "UDP", Ports: []uint32{7777}}}
	permit := v1.PermitClaims{SourceID: "s", GrantID: "g", VisitorDeviceRef: "d", Access: grant.Access}
	if !source.Access.Includes(grant.Access) || !permit.Access.Allows("UDP", 7777) {
		t.Fatal("approved UDP port rejected")
	}
	if permit.Access.Allows("TCP", 7777) || permit.Access.Allows("UDP", 443) || permit.Access.Allows("TCP+UDP", 7777) || grant.Access.Includes(source.Access) {
		t.Fatal("expanded approval")
	}
	data, err := json.Marshal(permit)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, string(payload["access"]), `{"protocol":"UDP","ports":[7777]}`)
	if string(payload["grant_id"]) != `"g"` || string(payload["visitor_device_ref"]) != `"d"` {
		t.Fatal("missing grant identity")
	}
}

type resetFixture struct{ signOut bool }

func (r *resetFixture) ResetLoginPassword(_ context.Context, in *v1.ResetLoginPasswordRequest) (*v1.ResetLoginPasswordResponse, error) {
	r.signOut = in.GetSignOutOtherDevices()
	return &v1.ResetLoginPasswordResponse{}, nil
}

func TestS5LoginReset(t *testing.T) {
	server := khttp.NewServer(v1.S2HTTPJSONOptions()...)
	fixture := new(resetFixture)
	v1.RegisterLoginRecoveryServiceHTTPServer(server, fixture)
	for i, v := range vectors(t, "reset") {
		req := httptest.NewRequest("POST", "/v1/s5/login:resetPassword", strings.NewReader(string(v.Body)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if (rec.Code == 200) != v.Valid || (v.Valid && fixture.signOut != (i == 1)) || strings.Contains(rec.Body.String(), "fixture") {
			t.Errorf("reset %d: %d", i, rec.Code)
		}
	}
}

func TestS5DiagnosticContract(t *testing.T) {
	for i, v := range vectors(t, "upload") {
		var headers struct {
			ContentType   string
			ContentLength int64
		}
		if err := json.Unmarshal(v.Body, &headers); err != nil {
			t.Fatal(err)
		}
		if (v1.ValidateDiagnosticHeaders(headers.ContentType, headers.ContentLength) == nil) != v.Valid {
			t.Errorf("upload %d", i)
		}
	}
	for i, v := range vectors(t, "receipt") {
		var receipt v1.UploadDiagnosticBundleResponse
		err := protojson.Unmarshal(v.Body, &receipt)
		if (err != nil) != v.DecodeInvalid {
			t.Errorf("receipt %d: decode error %v, expected rejection %t", i, err, v.DecodeInvalid)
		}
		if err != nil {
			continue
		}
		if (receipt.Validate() == nil) != v.Valid {
			t.Errorf("receipt %d", i)
		}
	}
}

func TestS5SnapshotVectors(t *testing.T) {
	for i, v := range vectors(t, "snapshot") {
		var snapshot v1.GetRevocationSnapshotResponse
		if (json.Unmarshal(v.Body, &snapshot) == nil) != v.Valid {
			t.Errorf("snapshot %d", i)
		}
	}
}

func TestS5SnapshotClient(t *testing.T) {
	for i, v := range vectors(t, "snapshot") {
		client, err := khttp.NewClient(t.Context(), khttp.WithEndpoint("https://control.example.test"), khttp.WithTransport(s2RoundTripper(func(r *http.Request) (*http.Response, error) {
			if r.URL.RequestURI() != "/v1/s5/revocations/snapshot" {
				t.Fatal(r.URL.RequestURI())
			}
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/protojson")
			rec.Body.Write(v.Body)
			return rec.Result(), nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		_, err = v1.NewUnifiedRevocationServiceHTTPClient(client).GetRevocationSnapshot(t.Context(), &v1.GetRevocationSnapshotRequest{})
		client.Close()
		if (err == nil) != v.Valid {
			t.Errorf("snapshot %d: %v", i, err)
		}
	}
}

func TestS5OpenAPISecurity(t *testing.T) {
	data, err := os.ReadFile("../../../openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Security    []map[string][]string
			RequestBody struct{ Content map[string]any } `yaml:"requestBody"`
			Parameters  []struct {
				Name     string
				Required bool
			}
		}
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	upload := doc.Paths[v1.DiagnosticUploadPath]["post"]
	if len(upload.Security) != 1 || upload.Security[0]["S2DeviceSignature"] == nil || len(upload.RequestBody.Content) != 1 || upload.RequestBody.Content["application/zip"] == nil || len(upload.Parameters) != 1 || upload.Parameters[0].Name != "Content-Length" || !upload.Parameters[0].Required {
		t.Fatal("missing signed binary upload contract")
	}
	reset := doc.Paths["/v1/s5/login:resetPassword"]["post"]
	if len(reset.Security) != 0 || len(reset.Parameters) != 0 || reset.RequestBody.Content["application/json"] == nil {
		t.Fatal("expected public body-only reset")
	}
}

func TestS5PageClientRejectsCursorRegression(t *testing.T) {
	client, err := khttp.NewClient(t.Context(), khttp.WithEndpoint("https://control.example.test"), khttp.WithTransport(s2RoundTripper(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		rec.Body.WriteString(`{"batch":{"events":[],"scannedThroughCursor":"7","headCursor":"9"}}`)
		return rec.Result(), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	page, err := v1.NewUnifiedRevocationServiceHTTPClient(client).S5ListRevocations(t.Context(), &v1.S5ListRevocationsRequest{AfterCursor: "8"})
	if err == nil || page != nil {
		t.Fatal("accepted cursor regression")
	}
}

func TestS5ConfiguredSnapshotSize(t *testing.T) {
	const head = "1000"
	var events []string
	for seq := 1; seq <= 1000; seq++ {
		events = append(events, fmt.Sprintf(`{"seq":"%d","domain":"chat","sourceKind":"room","sourceId":"r%d","reason":"REASON_SOURCE_REVOKED"}`, seq, seq))
	}
	body := `{"snapshotCursor":"` + head + `","batch":{"scannedThroughCursor":"` + head + `","headCursor":"` + head + `","events":[` + strings.Join(events, ",") + `]}}`
	if len(body) <= v1.S4PageMaxBytes {
		t.Fatal("fixture must exceed the page cap")
	}
	options := append(v1.S4HTTPPageClientOptions(), khttp.WithEndpoint("https://control.example.test"), khttp.WithTransport(s2RoundTripper(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/protojson")
		rec.Body.WriteString(body)
		return rec.Result(), nil
	})))
	client, err := khttp.NewClient(t.Context(), options...)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	api := v1.NewUnifiedRevocationServiceHTTPClient(client)
	snapshot, err := api.GetRevocationSnapshot(t.Context(), &v1.GetRevocationSnapshotRequest{})
	if err != nil || len(snapshot.GetBatch().GetEvents()) != 1000 {
		t.Fatalf("complete snapshot: %v", err)
	}
	body = strings.Repeat(" ", v1.S5SnapshotMaxBytes+1)
	if _, err := api.GetRevocationSnapshot(t.Context(), &v1.GetRevocationSnapshotRequest{}); !errors.Is(err, v1.ErrS5SnapshotTooLarge) {
		t.Fatalf("oversized snapshot: %v", err)
	}
}

type failingCloseStream struct {
	khttp.ClientStream
	data     []byte
	closeErr error
}

func (s failingCloseStream) Recv(m any) error {
	m.(*httpbody.HttpBody).Data = s.data
	return nil
}
func (s failingCloseStream) CloseSend() error { return s.closeErr }

func TestS5StreamReportsDecodeAndCloseErrors(t *testing.T) {
	closeErr := errors.New("close failed")
	for _, data := range [][]byte{[]byte("{}"), make([]byte, v1.S4PageMaxBytes+1)} {
		client := &v1.UnifiedRevocationService_S5WatchRevocationsHTTPClient{
			ClientStream: failingCloseStream{data: data, closeErr: closeErr},
		}
		frame, err := client.Recv()
		if frame != nil || !errors.Is(err, closeErr) || err.Error() == closeErr.Error() {
			t.Errorf("expected both errors, got %v", err)
		}
		if len(data) > v1.S4PageMaxBytes && !errors.Is(err, v1.ErrS4PageTooLarge) {
			t.Errorf("lost size error: %v", err)
		}
	}
}
