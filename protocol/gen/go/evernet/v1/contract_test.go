package v1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gopkg.in/yaml.v3"
)

type controlPlane struct{}

func (controlPlane) GetHealth(ctx context.Context, _ *v1.GetHealthRequest) (*v1.GetHealthResponse, error) {
	request, _ := khttp.RequestFromServerContext(ctx)
	if request.Header.Get("X-Test-Health") == "unavailable" {
		return nil, v1.ErrorReasonUnavailable("control plane unavailable").WithMetadata(map[string]string{"component": "control-plane"})
	}
	return &v1.GetHealthResponse{
		Ready: true, ProtocolVersion: "0.2.0",
		ComponentVersions: map[string]string{"control-plane": "0.1.2"},
		ServerTime:        timestamppb.New(time.Date(2026, 12, 7, 1, 2, 3, 0, time.UTC)),
	}, nil
}

func (controlPlane) GetBootstrap(ctx context.Context, _ *v1.GetBootstrapRequest) (*v1.GetBootstrapResponse, error) {
	request, _ := khttp.RequestFromServerContext(ctx)
	response := &v1.GetBootstrapResponse{
		Transport: "http", Push: []string{"ws", "sse"}, Capabilities: []string{"health"},
		ServerDisplayName: "EverNet", AccountRecoveryGuidance: "Contact your administrator",
	}
	if request.Header.Get("X-Test-Bootstrap") == "configured" {
		response.DefaultHomeserverUrl = "https://matrix.example"
	}
	return response, nil
}

func TestHealthContractHTTPOnly(t *testing.T) {
	server := khttp.NewServer()
	v1.RegisterControlPlaneServiceHTTPServer(server, controlPlane{})
	t.Run("removed capabilities", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("removed route returned %d, want 404", response.Code)
		}
	})
	tests := []struct {
		name, path, scenario, wantJSON string
		wantStatus                     int
	}{
		{"health", "/v1/health", "", `{"ready":true,"protocolVersion":"0.2.0","componentVersions":{"control-plane":"0.1.2"},"serverTime":"2026-12-07T01:02:03Z"}`, 200},
		{"bootstrap without default", "/v1/bootstrap", "", `{"transport":"http","push":["ws","sse"],"capabilities":["health"],"defaultHomeserverUrl":"","serverDisplayName":"EverNet","accountRecoveryGuidance":"Contact your administrator"}`, 200},
		{"bootstrap with default", "/v1/bootstrap", "configured", `{"transport":"http","push":["ws","sse"],"capabilities":["health"],"defaultHomeserverUrl":"https://matrix.example","serverDisplayName":"EverNet","accountRecoveryGuidance":"Contact your administrator"}`, 200},
		{"structured error", "/v1/health", "unavailable", `{"code":503,"reason":"REASON_UNAVAILABLE","message":"control plane unavailable","metadata":{"component":"control-plane"}}`, 503},
	}
	for _, tt := range tests {
		for _, mediaType := range []string{"application/json", "application/protojson"} {
			t.Run(tt.name+"/"+strings.TrimPrefix(mediaType, "application/"), func(t *testing.T) {
				request := httptest.NewRequest(http.MethodGet, tt.path, nil)
				request.Header.Set("Accept", mediaType)
				request.Header.Set("X-Test-Health", tt.scenario)
				request.Header.Set("X-Test-Bootstrap", tt.scenario)
				response := httptest.NewRecorder()
				server.ServeHTTP(response, request)
				if response.Code != tt.wantStatus || !strings.HasPrefix(response.Header().Get("Content-Type"), mediaType) {
					t.Fatalf("status=%d content-type=%q body=%s", response.Code, response.Header().Get("Content-Type"), response.Body)
				}
				var actual, expected map[string]any
				if err := json.Unmarshal(response.Body.Bytes(), &actual); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(tt.wantJSON), &expected); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(actual, expected) {
					t.Fatalf("got %s, want %s", response.Body, tt.wantJSON)
				}
			})
		}
	}
	requests := make(chan string, 4)
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Get("Accept")
		r.Header.Set("X-Test-Bootstrap", "configured")
		server.ServeHTTP(w, r)
	}))
	defer loopback.Close()
	client, err := khttp.NewClient(context.Background(), khttp.WithEndpoint(loopback.URL))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	generated := v1.NewControlPlaneServiceHTTPClient(client)
	for _, tt := range []struct {
		mediaType string
		options   []khttp.CallOption
	}{
		{mediaType: "application/protojson"},
		{mediaType: "application/json", options: []khttp.CallOption{khttp.Accept("application/json")}},
	} {
		t.Run("generated client/"+strings.TrimPrefix(tt.mediaType, "application/"), func(t *testing.T) {
			health, err := generated.GetHealth(t.Context(), &v1.GetHealthRequest{}, tt.options...)
			if err != nil {
				t.Fatal(err)
			}
			if !health.GetReady() || health.GetProtocolVersion() != "0.2.0" || health.GetServerTime().AsTime().Format(time.RFC3339) != "2026-12-07T01:02:03Z" {
				t.Fatalf("unexpected decoded health response: %v", health)
			}
			bootstrap, err := generated.GetBootstrap(t.Context(), &v1.GetBootstrapRequest{}, tt.options...)
			if err != nil || bootstrap.GetTransport() != "http" || !reflect.DeepEqual(bootstrap.GetPush(), []string{"ws", "sse"}) ||
				!reflect.DeepEqual(bootstrap.GetCapabilities(), []string{"health"}) || bootstrap.GetDefaultHomeserverUrl() != "https://matrix.example" ||
				bootstrap.GetServerDisplayName() != "EverNet" || bootstrap.GetAccountRecoveryGuidance() != "Contact your administrator" {
				t.Fatalf("unexpected decoded bootstrap response: %v, %v", bootstrap, err)
			}
			for range 2 {
				if accept := <-requests; accept != tt.mediaType {
					t.Errorf("sent Accept %q, want %q", accept, tt.mediaType)
				}
			}
		})
	}
	if err := v1.ErrorReasonUnavailable("retry later"); !v1.IsReasonUnavailable(err) {
		t.Fatalf("generated reason did not recognize %v", err)
	}
}

func TestOpenAPIControlPlaneResponses(t *testing.T) {
	type media struct {
		Schema struct {
			Ref string `yaml:"$ref"`
		}
	}
	var document struct {
		Info  struct{ Version string }
		Paths map[string]struct {
			Get struct {
				Responses map[string]struct {
					Content map[string]media
				}
			}
		}
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct{ Type string }
			}
		}
	}
	data, err := os.ReadFile("../../../openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if document.Info.Version != "0.2.0" {
		t.Errorf("OpenAPI version = %q, want 0.2.0", document.Info.Version)
	}
	if _, exists := document.Paths["/v1/capabilities"]; exists {
		t.Error("OpenAPI still includes the removed capabilities route")
	}
	for path, statuses := range map[string]map[string]string{
		"/v1/health":    {"200": "GetHealthResponse", "503": "ErrorResponse", "default": "ErrorResponse"},
		"/v1/bootstrap": {"200": "GetBootstrapResponse", "default": "ErrorResponse"},
	} {
		for status, schema := range statuses {
			for _, mediaType := range []string{"application/json", "application/protojson"} {
				got := document.Paths[path].Get.Responses[status].Content[mediaType].Schema.Ref
				if want := "#/components/schemas/" + schema; got != want {
					t.Errorf("GET %s %s %s schema = %q, want %q", path, status, mediaType, got, want)
				}
			}
		}
	}
	for property, want := range map[string]string{"code": "integer", "reason": "string", "message": "string", "metadata": "object"} {
		if got := document.Components.Schemas["ErrorResponse"].Properties[property].Type; got != want {
			t.Errorf("ErrorResponse.%s type = %q, want %q", property, got, want)
		}
	}
	for property, want := range map[string]string{
		"transport": "string", "push": "array", "capabilities": "array",
		"defaultHomeserverUrl": "string", "serverDisplayName": "string", "accountRecoveryGuidance": "string",
	} {
		if got := document.Components.Schemas["GetBootstrapResponse"].Properties[property].Type; got != want {
			t.Errorf("GetBootstrapResponse.%s type = %q, want %q", property, got, want)
		}
	}
}
