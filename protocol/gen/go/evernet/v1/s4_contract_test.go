package v1_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/go-kratos/kratos/v3/middleware"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
)

const s4TestResourceRef = "priv:12345678-1234-4234-8234-123456789abc"

type s4TestFileService struct{ v1.S4FileServiceHTTPServer }
type s4TestRevocationService struct {
	v1.S4FileRevocationServiceHTTPServer
}

func TestS4SignedPagination(t *testing.T) {
	type pageResult struct {
		next  string
		items int
	}
	for _, scenario := range []struct {
		path   string
		method string
		read   func(context.Context, *khttp.Client, string) (pageResult, error)
	}{
		{"/v1/s4/spaces/space-a/files", http.MethodGet, func(ctx context.Context, client *khttp.Client, cursor string) (pageResult, error) {
			page, err := v1.NewS4FileServiceHTTPClient(client).ListSpaceFiles(ctx, &v1.ListSpaceFilesRequest{SpaceId: "space-a", Cursor: cursor})
			return pageResult{page.GetNextCursor(), len(page.GetFiles())}, err
		}},
		{"/v1/s4/directFiles", http.MethodGet, func(ctx context.Context, client *khttp.Client, cursor string) (pageResult, error) {
			page, err := v1.NewS4FileServiceHTTPClient(client).ListDirectFiles(ctx, &v1.ListDirectFilesRequest{Cursor: cursor})
			return pageResult{page.GetNextCursor(), len(page.GetFiles())}, err
		}},
		{"/v1/s4/privateFiles/" + s4TestResourceRef + "/grants", http.MethodGet, func(ctx context.Context, client *khttp.Client, cursor string) (pageResult, error) {
			page, err := v1.NewS4FileServiceHTTPClient(client).ListFileGrants(ctx, &v1.ListFileGrantsRequest{ResourceRef: s4TestResourceRef, Cursor: cursor})
			return pageResult{page.GetNextCursor(), len(page.GetGrants())}, err
		}},
		{"/v1/s4/seeders:discover", http.MethodPost, func(ctx context.Context, client *khttp.Client, cursor string) (pageResult, error) {
			page, err := v1.NewS4FileServiceHTTPClient(client).DiscoverFileSeeders(ctx,
				&v1.DiscoverFileSeedersRequest{ContentId: strings.Repeat("ab", 32), FilePermit: "fixture-permit", Cursor: cursor})
			return pageResult{page.GetNextCursor(), len(page.GetSeeders())}, err
		}},
		{"/v1/s4/fileRevocations", http.MethodGet, func(ctx context.Context, client *khttp.Client, cursor string) (pageResult, error) {
			page, err := v1.NewS4FileRevocationServiceHTTPClient(client).ListFileRevocations(ctx, &v1.ListFileRevocationsRequest{AfterCursor: cursor})
			return pageResult{page.GetBatch().GetScannedThroughCursor(), len(page.GetBatch().GetEvents())}, err
		}},
	} {
		for _, media := range []string{"application/json", "application/protojson"} {
			t.Run(scenario.path+"/"+media, func(t *testing.T) {
				var signedRequests, boundRequests int
				options := append(v1.S2HTTPJSONOptions(), khttp.Middleware(func(_ middleware.Handler) middleware.Handler {
					return func(_ context.Context, input any) (any, error) {
						calls := boundRequests
						boundRequests++
						wantCursor := []string{"0", "0", "123"}[calls]
						wantLimit := []uint32{50, 25, 50}[calls]
						page := input.(interface{ GetLimit() uint32 })
						if page.GetLimit() != wantLimit {
							t.Fatalf("request %d bound limit %d, want %d", calls, page.GetLimit(), wantLimit)
						}
						var cursor string
						if revocations, ok := input.(*v1.ListFileRevocationsRequest); ok {
							cursor = revocations.GetAfterCursor()
						} else {
							cursor = input.(interface{ GetCursor() string }).GetCursor()
						}
						if cursor != wantCursor {
							t.Fatalf("request %d skipped cursor %s, want %s", calls, cursor, wantCursor)
						}
						if discovery, ok := input.(*v1.DiscoverFileSeedersRequest); ok && discovery.GetFilePermit() != "fixture-permit" {
							t.Fatal("file Permit missing from signed body")
						}
						return s4PageReply(input, calls == 2), nil
					}
				}))
				server := khttp.NewServer(options...)
				v1.RegisterS4FileServiceHTTPServer(server, s4TestFileService{})
				v1.RegisterS4FileRevocationServiceHTTPServer(server, s4TestRevocationService{})
				key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, 32))
				testTransport := s2RoundTripper(func(request *http.Request) (*http.Response, error) {
					index := signedRequests
					signedRequests++
					if request.Method != scenario.method || request.URL.Path != scenario.path || index >= 3 {
						t.Fatalf("unexpected signed request %d: %s %s", index, request.Method, request.URL.RequestURI())
					}
					if request.Method == http.MethodPost && request.URL.RawQuery != "" {
						t.Fatal("discovery arguments leaked into the URL")
					}
					s4SignTestRequest(t, request, key, index)
					request.Header.Set("Accept", media)
					request.Header.Set("Content-Type", media)
					response := httptest.NewRecorder()
					if !s4VerifyTestRequest(t, request, key.Public().(ed25519.PublicKey), index) {
						t.Fatal("retry did not carry a fresh valid proof for its actual query and body")
					}
					server.ServeHTTP(response, request)
					if response.Code != 200 || response.Header().Get("Content-Type") != media {
						t.Fatalf("response %d %s: %s", response.Code, response.Header().Get("Content-Type"), response.Body)
					}
					if index < 2 {
						response.Body.WriteString(strings.Repeat(" ", v1.S4PageMaxBytes-response.Body.Len()+1-index))
					}
					return response.Result(), nil
				})
				clientOptions := append(v1.S4HTTPPageClientOptions(), khttp.WithEndpoint("https://control.example.test"),
					khttp.WithTransport(testTransport))
				client, err := khttp.NewClient(t.Context(), clientOptions...)
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				first, err := scenario.read(t.Context(), client, "0")
				if err != nil || first.items != 0 || first.next != "123" {
					t.Fatalf("filtered page = %+v, %v", first, err)
				}
				last, err := scenario.read(t.Context(), client, first.next)
				wantNext := ""
				if scenario.path == "/v1/s4/fileRevocations" {
					wantNext = "124"
				}
				if err != nil || last.items != 1 || last.next != wantNext || signedRequests != 3 || boundRequests != 3 {
					t.Fatalf("last page = %+v, %v; signed %d, bound %d", last, err, signedRequests, boundRequests)
				}
			})
		}
	}
}

func s4PageReply(input any, last bool) proto.Message {
	next := "123"
	var files []*v1.S4FileListing
	var grants []*v1.S4FileGrant
	var seeders []*v1.S4Seeder
	var events []*v1.S4FileRevocationEvent
	if last {
		next = ""
		files = []*v1.S4FileListing{{Source: &v1.S4FileSource{SourceId: "source-a"}}}
		grants = []*v1.S4FileGrant{{GrantId: "grant-a"}}
		seeders = []*v1.S4Seeder{{SeederId: "seeder-a"}}
		events = []*v1.S4FileRevocationEvent{{Cursor: "124", Reason: v1.Reason_REASON_FILE_CLOSED}}
	}
	switch input.(type) {
	case *v1.ListSpaceFilesRequest:
		return &v1.ListSpaceFilesResponse{Files: files, NextCursor: next}
	case *v1.ListDirectFilesRequest:
		return &v1.ListDirectFilesResponse{Files: files, NextCursor: next}
	case *v1.ListFileGrantsRequest:
		return &v1.ListFileGrantsResponse{Grants: grants, NextCursor: next}
	case *v1.DiscoverFileSeedersRequest:
		return &v1.DiscoverFileSeedersResponse{Seeders: seeders, NextCursor: next}
	default:
		if last {
			next = "124"
		}
		return &v1.ListFileRevocationsResponse{Batch: &v1.S4FileRevocationBatch{Events: events, ScannedThroughCursor: next, HeadCursor: "124"}}
	}
}

func s4SignTestRequest(t *testing.T, request *http.Request, key ed25519.PrivateKey, counter int) {
	t.Helper()
	text, identity := s4TestRequestProof(t, request, counter)
	proof := base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, text))
	request.Header.Set("Authorization", "EverNet-S2 "+identity+"."+proof)
}

func s4VerifyTestRequest(t *testing.T, request *http.Request, key ed25519.PublicKey, counter int) bool {
	t.Helper()
	text, identity := s4TestRequestProof(t, request, counter)
	signature, ok := strings.CutPrefix(request.Header.Get("Authorization"), "EverNet-S2 "+identity+".")
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(signature)
	return ok && err == nil && ed25519.Verify(key, text, decoded)
}

func s4TestRequestProof(t *testing.T, request *http.Request, counter int) ([]byte, string) {
	t.Helper()
	var body []byte
	if request.Body != nil {
		var err error
		body, err = io.ReadAll(request.Body)
		if err != nil {
			t.Fatal(err)
		}
		request.Body.Close()
		request.Body = io.NopCloser(bytes.NewReader(body))
	}
	encode := base64.RawURLEncoding.EncodeToString
	mxid, deviceID := encode([]byte("@a:example.test")), encode([]byte("DEV-A"))
	stamp := strconv.FormatInt(1800000000, 10)
	nonce := encode(bytes.Repeat([]byte{byte(counter + 1)}, 32))
	digest := sha256.Sum256(body)
	signingText := strings.Join([]string{"evernet.s2.control-request.v1", encode([]byte("https://control.example.test")),
		mxid, deviceID, request.Method, encode([]byte(request.URL.RequestURI())), encode(digest[:]), stamp, nonce, ""}, "\n")
	return []byte(signingText), strings.Join([]string{mxid, deviceID, stamp, nonce}, ".")
}

func TestS4HTTPRouteAndBodyBindings(t *testing.T) {
	var calls int
	options := append(v1.S2HTTPJSONOptions(), khttp.Middleware(func(_ middleware.Handler) middleware.Handler {
		return func(_ context.Context, input any) (any, error) {
			calls++
			switch request := input.(type) {
			case *v1.ApproveFileGrantRequest:
				if request.GetGrantId() != "grant-a" || request.GetApproval().GetHardExp() != 1800003600 ||
					request.GetApproval().GetKeyEnvelope() != "sealed" || request.GetApproval().GetVisitorDeviceAgePub() != "visitor-key" {
					t.Fatalf("approval path or body bound incorrectly: %v", request)
				}
				return &v1.ApproveFileGrantResponse{Grant: &v1.S4FileGrant{HardExp: 1800003600, Status: v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_APPROVED}}, nil
			case *v1.RegisterFileContentRequest:
				return &v1.RegisterFileContentResponse{Content: request.GetContent()}, nil
			default:
				t.Fatalf("unexpected handler call: %T", input)
				return nil, nil
			}
		}
	}))
	server := khttp.NewServer(options...)
	v1.RegisterS4FileServiceHTTPServer(server, s4TestFileService{})
	approval := `{"visitorDeviceAgePub":"visitor-key","keyEnvelope":"sealed","hardExp":"1800003600"}`
	content := `{"content":{"ciphertextSize":"2048"}}`
	for _, scenario := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPost, "/v1/s4/fileGrants/grant-a:approve", approval, 200},
		{http.MethodPost, "/v1/s4/fileGrants/grant-a:approve?grantId=other", approval, 400},
		{http.MethodPost, "/v1/s4/fileContents", content + strings.Repeat(" ", v1.S4ContentRegistrationMaxBytes-len(content)), 200},
		{http.MethodPost, "/v1/s4/fileContents", content + strings.Repeat(" ", v1.S4ContentRegistrationMaxBytes-len(content)+1), 400},
		{http.MethodGet, "/v1/s4/directFiles?limit=0", "", 400},
		{http.MethodGet, "/v1/s4/directFiles?limit=101", "", 400},
		{http.MethodGet, "/v1/s4/directFiles?limit=1&limit=2", "", 400},
	} {
		for _, media := range []string{"application/json", "application/protojson"} {
			request := httptest.NewRequest(scenario.method, scenario.path, strings.NewReader(scenario.body))
			request.Header.Set("Accept", media)
			request.Header.Set("Content-Type", media)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			if response.Code != scenario.status {
				t.Fatalf("%s %s with %s: %d %s", scenario.method, scenario.path, media, response.Code, response.Body)
			}
			if scenario.status == 200 && (response.Header().Get("Content-Type") != media ||
				(strings.Contains(scenario.path, "approve") && (!strings.Contains(response.Body.String(), `"hardExp":"1800003600"`) ||
					!strings.Contains(response.Body.String(), `"S4_FILE_GRANT_STATUS_APPROVED"`)))) {
				t.Fatalf("wrong ProtoJSON response for %s: %s", scenario.path, response.Body)
			}
		}
	}
	if calls != 4 {
		t.Fatalf("invalid input reached an S4 handler: %d total calls", calls)
	}
}

func TestS4PaginationStopsOnSingleOversizedItem(t *testing.T) {
	request := &v1.ListDirectFilesRequest{Cursor: "position", Limit: proto.Uint32(3)}
	var limits []uint32
	err := v1.RetryS4Page(t.Context(), request, func(retry *v1.ListDirectFilesRequest) error {
		limits = append(limits, retry.GetLimit())
		if retry.GetCursor() != "position" {
			t.Fatal("oversized response advanced the cursor")
		}
		return v1.ReadS4Page(strings.NewReader(strings.Repeat(" ", v1.S4PageMaxBytes+1)), new(v1.ListDirectFilesResponse))
	})
	if !errors.Is(err, v1.ErrS4PageTooLarge) || !reflect.DeepEqual(limits, []uint32{3, 1}) || request.GetLimit() != 3 {
		t.Fatalf("retry limits %v, original input %v, error %v", limits, request, err)
	}
}

func TestS4ProtoJSON64BitIntegers(t *testing.T) {
	const wire = `{"manifest":{"plaintextSize":"9007199254740993","ciphertextSize":"18446744073709551615","publishedAt":"9007199254740993"}}`
	server := khttp.NewServer(append(v1.S2HTTPJSONOptions(), khttp.Middleware(func(_ middleware.Handler) middleware.Handler {
		return func(_ context.Context, input any) (any, error) {
			manifest := input.(*v1.PublishPrivateFileRequest).GetManifest()
			if manifest.GetPlaintextSize() != 9007199254740993 || manifest.GetCiphertextSize() != 18446744073709551615 ||
				manifest.GetPublishedAt() != 9007199254740993 {
				t.Fatalf("inexact decoded S4 manifest %v", manifest)
			}
			return &v1.PublishPrivateFileResponse{Manifest: manifest}, nil
		}
	}))...)
	v1.RegisterS4FileServiceHTTPServer(server, s4TestFileService{})
	for _, media := range []string{"application/json", "application/protojson"} {
		t.Run(media, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/s4/privateFiles", strings.NewReader(wire))
			request.Header.Set("Content-Type", media)
			request.Header.Set("Accept", media)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			if response.Code != http.StatusOK || response.Header().Get("Content-Type") != media {
				t.Fatalf("unexpected response %d %v", response.Code, response.Header())
			}
			for _, field := range []string{`"plaintextSize":"9007199254740993"`, `"ciphertextSize":"18446744073709551615"`, `"publishedAt":"9007199254740993"`} {
				if !strings.Contains(response.Body.String(), field) {
					t.Errorf("missing %s in %s", field, response.Body)
				}
			}
		})
	}
}

func TestS4OpenAPIContract(t *testing.T) {
	encoded, err := os.ReadFile("../../../../gen/openapi/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Paths      map[string]map[string]any `yaml:"paths"`
		Components struct {
			Schemes map[string]map[string]any `yaml:"securitySchemes"`
			Schemas map[string]map[string]any `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(encoded, &document); err != nil {
		t.Fatal(err)
	}
	operations := make(map[string]bool)
	services := v1.File_evernet_v1_s4_file_proto.Services()
	if services.Len() != 2 {
		t.Fatalf("expected two independent S4 services, got %d", services.Len())
	}
	for serviceIndex := range services.Len() {
		service := services.Get(serviceIndex)
		for methodIndex := range service.Methods().Len() {
			method := service.Methods().Get(methodIndex)
			id := string(service.Name()) + "_" + string(method.Name())
			operations[id] = true
			if method.Name() == "WatchFileRevocationsWebSocket" {
				continue
			}
			rule := proto.GetExtension(method.Options(), annotations.E_Http).(*annotations.HttpRule)
			if !strings.HasPrefix(rule.GetGet()+rule.GetPost()+rule.GetDelete(), "/v1/s4/") {
				t.Fatalf("non-S4 binding %s: %v", method.FullName(), rule)
			}
		}
	}
	operations["S4FileService_UploadOfflineCache"] = true
	operations["S4FileService_DownloadOfflineCache"] = true
	for path, methods := range document.Paths {
		if !strings.HasPrefix(path, "/v1/s4/") {
			continue
		}
		for verb, value := range methods {
			operation := value.(map[string]any)
			id, _ := operation["operationId"].(string)
			if !operations[id] {
				t.Fatalf("unexpected %s %s (%s)", verb, path, id)
			}
			delete(operations, id)
			security := operation["security"].([]any)
			if len(security) != 1 || security[0].(map[string]any)["S2DeviceSignature"] == nil {
				t.Fatalf("%s %s lacks a mandatory device signature", verb, path)
			}
			responses := operation["responses"].(map[string]any)
			checkS4Media(t, responses["default"], "application/json", "application/protojson")
			if path == v1.S4OfflineCachePath {
				wantScheme, wantDigest := "S4FilePermit", "B64(SHA-256(empty))"
				if verb == "put" {
					wantScheme, wantDigest = "S4UploadTicket", "B64(ciphertext_sha256)"
					checkS4Media(t, operation["requestBody"], "application/octet-stream")
				} else {
					checkS4Media(t, responses["206"], "application/octet-stream")
				}
				if security[0].(map[string]any)[wantScheme] == nil || operation["x-evernet-s2-body-digest"] != wantDigest {
					t.Fatalf("offline cache %s has incompatible digest or security", verb)
				}
				header := "Range"
				if verb == "put" {
					header = "Content-Length"
				}
				parameters := operation["parameters"].([]any)
				pathParameter := parameters[0].(map[string]any)
				if pathParameter["name"] != "content_id" || pathParameter["in"] != "path" || pathParameter["required"] != true {
					t.Fatalf("incorrect offline cache path parameter: %v", pathParameter)
				}
				parameter := parameters[1].(map[string]any)
				if parameter["name"] != header || parameter["in"] != "header" || parameter["required"] != true {
					t.Fatalf("expected required header %q for %s: %v", header, verb, parameter)
				}
				continue
			}
			switch path {
			case v1.S4RevocationsWebSocketPath:
				if responses["101"].(map[string]any)["x-message-schema"] == nil {
					t.Fatal("missing S4 WebSocket frame schema")
				}
			case "/v1/s4/fileRevocations/sse":
				checkS4Media(t, responses["200"], "text/event-stream")
			default:
				checkS4Media(t, responses["200"], "application/json", "application/protojson")
				if verb == "post" {
					checkS4Media(t, operation["requestBody"], "application/json", "application/protojson")
				}
			}
			switch id {
			case "S4FileService_ListSpaceFiles", "S4FileService_ListDirectFiles",
				"S4FileService_ListFileGrants", "S4FileRevocationService_ListFileRevocations":
				var limit map[string]any
				for _, value := range operation["parameters"].([]any) {
					parameter := value.(map[string]any)
					if parameter["name"] == "limit" && parameter["in"] == "query" {
						limit, _ = parameter["schema"].(map[string]any)
						if parameter["required"] == true {
							t.Errorf("%s must allow omitted limit", id)
						}
					}
				}
				checkS4OpenAPIPageLimit(t, id, limit)
			case "S4FileService_DiscoverFileSeeders":
				properties := document.Components.Schemas["DiscoverFileSeedersRequest"]["properties"].(map[string]any)
				checkS4OpenAPIPageLimit(t, id, properties["limit"].(map[string]any))
			}
		}
	}
	if len(operations) != 0 {
		t.Fatalf("missing S4 operations: %v", operations)
	}
	if document.Components.Schemes["S4UploadTicket"]["name"] != v1.S4UploadTicketHeader ||
		document.Components.Schemes["S4FilePermit"]["name"] != v1.S4FilePermitHeader {
		t.Fatal("offline cache security headers changed")
	}
}

func checkS4OpenAPIPageLimit(t *testing.T, operation string, limit map[string]any) {
	t.Helper()
	for key, want := range map[string]int{"minimum": 1, "maximum": v1.S4MaxPageLimit, "default": v1.S4DefaultPageLimit} {
		if value := limit[key]; value != want && value != float64(want) {
			t.Errorf("%s limit %s = %v, want %d", operation, key, value, want)
		}
	}
	if limit["type"] != "integer" || limit["format"] != "uint32" {
		t.Errorf("%s limit must be uint32: %v", operation, limit)
	}
}

func checkS4Media(t *testing.T, container any, types ...string) {
	t.Helper()
	content := container.(map[string]any)["content"].(map[string]any)
	for _, media := range types {
		if content[media] == nil {
			t.Fatalf("missing %s in %v", media, content)
		}
	}
}

func TestS4PartialSeedingProtoJSON(t *testing.T) {
	for _, tc := range []struct {
		name        string
		message     proto.Message
		input, want string
	}{
		{"random challenge", &v1.CreateSeederChallengeRequest{}, `{}`, `{}`},
		{"first block", &v1.CreateSeederChallengeRequest{}, `{"claimed_block_index":"0"}`, `{"claimedBlockIndex":"0"}`},
		{"later block", &v1.CreateSeederChallengeRequest{}, `{"claimed_block_index":"42"}`, `{"claimedBlockIndex":"42"}`},
		{"full seeder", &v1.S4Seeder{}, `{"partial":false}`, `{}`},
		{"partial seeder", &v1.S4Seeder{}, `{"partial":true}`, `{"partial":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := protojson.Unmarshal([]byte(tc.input), tc.message); err != nil {
				t.Fatal(err)
			}
			got, err := protojson.Marshal(tc.message)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}
