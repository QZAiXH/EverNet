package core

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/protobuf/encoding/protojson"
)

type s4SignedReaderTransport func(*http.Request) (*http.Response, error)

func (transport s4SignedReaderTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestS4ProductionSignedReaderPagination(t *testing.T) {
	const resource = "priv:12345678-1234-4234-8234-123456789abc"
	const startCursor = "9007199254740993"
	const nextCursor = "9007199254740994"
	for _, scenario := range []struct {
		method, path, emptyPage string
		read                    func(context.Context, *khttp.Client, string) (string, error)
	}{
		{http.MethodGet, "/v1/s4/spaces/space-a/files", `{"files":[],"nextCursor":"` + nextCursor + `"}`,
			func(ctx context.Context, client *khttp.Client, cursor string) (string, error) {
				page, err := v1.NewS4FileServiceHTTPClient(client).ListSpaceFiles(ctx, &v1.ListSpaceFilesRequest{SpaceId: "space-a", Cursor: cursor})
				return page.GetNextCursor(), err
			}},
		{http.MethodGet, "/v1/s4/directFiles", `{"files":[],"nextCursor":"` + nextCursor + `"}`,
			func(ctx context.Context, client *khttp.Client, cursor string) (string, error) {
				page, err := v1.NewS4FileServiceHTTPClient(client).ListDirectFiles(ctx, &v1.ListDirectFilesRequest{Cursor: cursor})
				return page.GetNextCursor(), err
			}},
		{http.MethodGet, "/v1/s4/privateFiles/" + resource + "/grants", `{"grants":[],"nextCursor":"` + nextCursor + `"}`,
			func(ctx context.Context, client *khttp.Client, cursor string) (string, error) {
				page, err := v1.NewS4FileServiceHTTPClient(client).ListFileGrants(ctx, &v1.ListFileGrantsRequest{ResourceRef: resource, Cursor: cursor})
				return page.GetNextCursor(), err
			}},
		{http.MethodPost, "/v1/s4/seeders:discover", `{"seeders":[],"nextCursor":"` + nextCursor + `"}`,
			func(ctx context.Context, client *khttp.Client, cursor string) (string, error) {
				page, err := v1.NewS4FileServiceHTTPClient(client).DiscoverFileSeeders(ctx,
					&v1.DiscoverFileSeedersRequest{ContentId: strings.Repeat("ab", 32), FilePermit: "fixture-permit", Cursor: cursor})
				return page.GetNextCursor(), err
			}},
		{http.MethodGet, "/v1/s4/fileRevocations", `{"batch":{"events":[],"scannedThroughCursor":"` + nextCursor + `","headCursor":"9007199254740995"}}`,
			func(ctx context.Context, client *khttp.Client, cursor string) (string, error) {
				page, err := v1.NewS4FileRevocationServiceHTTPClient(client).ListFileRevocations(ctx, &v1.ListFileRevocationsRequest{AfterCursor: cursor})
				return page.GetBatch().GetScannedThroughCursor(), err
			}},
	} {
		t.Run(scenario.path, func(t *testing.T) {
			type attempt struct{ cursor, limit string }
			want := []attempt{{startCursor, "50"}, {startCursor, "25"}, {nextCursor, "50"}}
			received := make(chan attempt, len(want)+1)
			rpc := makeTestBusinessRPC("DEV-A", 2)
			identity := rpc.identity()
			device := &v1.RegisteredDevice{Mxid: identity.MXID, DeviceId: identity.DeviceID, DevicePub: identity.DevicePub}
			var nonces sync.Map
			signed := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
				body, err := io.ReadAll(request.Body)
				if err != nil || request.Method != scenario.method || request.URL.Path != scenario.path {
					t.Errorf("unexpected request %s %s: %v", request.Method, request.URL, err)
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				checkS2RequestSignature(t, request, body, rpc, &nonces)
				query := request.URL.Query()
				cursor, limit := query.Get("cursor"), query.Get("limit")
				if request.Method == http.MethodPost {
					var discovery v1.DiscoverFileSeedersRequest
					if err := protojson.Unmarshal(body, &discovery); err != nil || len(query) != 0 || discovery.GetFilePermit() != "fixture-permit" {
						t.Errorf("invalid signed discovery body %s: %v", body, err)
					}
					cursor, limit = discovery.GetCursor(), strconv.FormatUint(uint64(discovery.GetLimit()), 10)
				} else if scenario.path == "/v1/s4/fileRevocations" {
					cursor = query.Get("afterCursor")
				}
				select {
				case received <- attempt{cursor, limit}:
				default:
					t.Error("extra signed attempt")
				}
				writer.Header().Set("Content-Type", "application/protojson")
				switch {
				case cursor == startCursor && limit == "50":
					_, _ = io.WriteString(writer, scenario.emptyPage+strings.Repeat(" ", v1.S4PageMaxBytes+1-len(scenario.emptyPage)))
				case cursor == startCursor && limit == "25":
					_, _ = io.WriteString(writer, scenario.emptyPage)
				default:
					_, _ = io.WriteString(writer, `{"invalid":`)
				}
			})
			transport := s4SignedReaderTransport(func(request *http.Request) (*http.Response, error) {
				var body []byte
				if request.Body != nil {
					defer request.Body.Close()
					var err error
					body, err = io.ReadAll(request.Body)
					if err != nil {
						return nil, err
					}
				}
				return signed.roundTrip(request.Context(), request.Method, request.URL.RequestURI(), body, request.Header.Get("Accept"), device)
			})
			client, err := khttp.NewClient(t.Context(), append(v1.S4HTTPPageClientOptions(),
				khttp.WithEndpoint(s2TestOrigin), khttp.WithTransport(transport))...)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			cursor, err := scenario.read(t.Context(), client, startCursor)
			if err != nil || cursor != nextCursor {
				t.Fatalf("signed empty page advanced to %q: %v", cursor, err)
			}
			if cursor, err := scenario.read(t.Context(), client, cursor); err == nil || errors.Is(err, v1.ErrS4PageTooLarge) || cursor != "" {
				t.Fatalf("malformed page advanced to %q or became a size retry: %v", cursor, err)
			}
			var actual []attempt
			for len(received) != 0 {
				actual = append(actual, <-received)
			}
			if !reflect.DeepEqual(actual, want) {
				t.Fatalf("signed attempts %v, want %v", actual, want)
			}
		})
	}
}
