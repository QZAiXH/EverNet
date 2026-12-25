package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/transport"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	S4OfflineCachePath            = "/v1/s4/offlineCache/{content_id}"
	S4UploadTicketHeader          = "EverNet-Upload-Ticket"
	S4FilePermitHeader            = "EverNet-File-Permit"
	S4ContentRegistrationMaxBytes = 2047
	S4PageMaxBytes                = 64 * 1024
	S4DefaultPageLimit            = 50
	S4MaxPageLimit                = 100
)

var ErrS4PageTooLarge = errors.New("S4 page exceeds 64 KiB")

var s4PrivateRef = regexp.MustCompile(`^priv:[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
var s4ContentID = regexp.MustCompile(`^[a-f0-9]{64}$`)
var s4OpaqueID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var s4PathVariable = regexp.MustCompile(`\{([a-z_]+)\}`)

type s4PageRequest interface {
	proto.Message
	GetLimit() uint32
}

func s4PageLimit(request s4PageRequest) (uint32, error) {
	message := request.ProtoReflect()
	if !message.Has(message.Descriptor().Fields().ByName("limit")) {
		return S4DefaultPageLimit, nil
	}
	limit := request.GetLimit()
	if limit < 1 || limit > S4MaxPageLimit {
		return 0, ErrorReasonInvalidRequest("limit must be between 1 and %d", S4MaxPageLimit)
	}
	return limit, nil
}

// RetryS4Page rebuilds and signs a fresh request with the same cursor and
// progressively smaller limits. The callback uses ReadS4Page or the S4 HTTP
// response decoder and must advance cursors only after a successful read.
func RetryS4Page[Request s4PageRequest](ctx context.Context, input Request, read func(Request) error) error {
	limit, err := s4PageLimit(input)
	if err != nil {
		return err
	}
	request := proto.CloneOf(input)
	message := request.ProtoReflect()
	if !message.IsValid() {
		return ErrorReasonInvalidRequest("missing page request")
	}
	field := message.Descriptor().Fields().ByName("limit")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		message.Set(field, protoreflect.ValueOfUint32(limit))
		err := read(request)
		if !errors.Is(err, ErrS4PageTooLarge) || limit == 1 {
			return err
		}
		limit /= 2
	}
}

// ReadS4Page decodes either ProtoJSON media type after enforcing the byte cap.
func ReadS4Page(body io.Reader, response proto.Message) error {
	data, err := readBoundedBody(body, S4PageMaxBytes, ErrS4PageTooLarge)
	if err != nil {
		return err
	}
	return decodeS4Page(data, response)
}

func readBoundedBody(body io.Reader, limit int, tooLarge error) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, tooLarge
	}
	return data, nil
}

func (m *ListFileRevocationsResponse) UnmarshalJSON(data []byte) error {
	return decodeS4Page(data, m)
}

func decodeS4Page(data []byte, response proto.Message) error {
	if len(data) > S4PageMaxBytes {
		return ErrS4PageTooLarge
	}
	if err := unmarshalHTTPJSON.Unmarshal(data, response); err != nil {
		return err
	}
	if revocations, ok := response.(interface{ GetBatch() *S4FileRevocationBatch }); ok {
		return validateS4RevocationBatch(data, revocations.GetBatch())
	}
	return nil
}

func validateS4RevocationBatch(data []byte, batch *S4FileRevocationBatch) error {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(envelope["batch"], &fields); err != nil || !bytes.HasPrefix(fields["events"], []byte("[")) ||
		!validCursor(batch.GetScannedThroughCursor()) || !validCursor(batch.GetHeadCursor()) {
		return ErrorReasonInvalidRequest("file revocation batch requires events and both cursors")
	}
	return nil
}

// S4HTTPPageClientOptions install the bounded reader used by generated S4
// HTTP clients. Configure it on the signed Kratos client before creating the stub.
func S4HTTPPageClientOptions() []khttp.ClientOption {
	return []khttp.ClientOption{
		khttp.WithResponseDecoder(func(ctx context.Context, response *http.Response, value any) error {
			switch result := value.(type) {
			case *ListSpaceFilesResponse, *ListDirectFilesResponse, *ListFileGrantsResponse,
				*DiscoverFileSeedersResponse:
				return ReadS4Page(response.Body, result.(proto.Message))
			case *httpbody.HttpBody:
				limit, tooLarge := S4PageMaxBytes, ErrS4PageTooLarge
				if tr, ok := transport.FromClientContext(ctx); ok && tr.Operation() == OperationUnifiedRevocationServiceGetRevocationSnapshot {
					limit, tooLarge = S5SnapshotMaxBytes, ErrS5SnapshotTooLarge
				}
				data, err := readBoundedBody(response.Body, limit, tooLarge)
				if err != nil {
					return err
				}
				result.ContentType = response.Header.Get("Content-Type")
				result.Data = data
				return nil
			default:
				return khttp.DefaultResponseDecoder(ctx, response, value)
			}
		}),
		khttp.WithErrorDecoder(decodeS4HTTPError),
	}
}

func decodeS4HTTPError(ctx context.Context, response *http.Response) error {
	if response.StatusCode >= 200 && response.StatusCode <= 299 {
		return nil
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, S4PageMaxBytes+1))
	if err != nil || len(data) > S4PageMaxBytes {
		return kerrors.New(response.StatusCode, kerrors.UnknownReason, "invalid S4 HTTP error response")
	}
	bounded := *response
	bounded.Body = io.NopCloser(bytes.NewReader(data))
	return khttp.DefaultErrorDecoder(ctx, &bounded)
}

func bindS4URL(ctx khttp.Context, input proto.Message) error {
	for name, values := range ctx.Vars() {
		if len(values) != 1 || !validS4PathValue(name, values[0]) {
			return ErrorReasonInvalidRequest("invalid %s in path", name)
		}
	}
	query, err := url.ParseQuery(ctx.Request().URL.RawQuery)
	if err != nil {
		return ErrorReasonInvalidRequest("invalid S4 query")
	}
	var allowed []string
	switch input.(type) {
	case *ListSpaceFilesRequest, *ListDirectFilesRequest, *ListFileGrantsRequest:
		allowed = []string{"cursor", "limit"}
	}
	for name, values := range query {
		if !slices.Contains(allowed, name) || len(values) != 1 || values[0] == "" {
			return ErrorReasonInvalidRequest("unexpected or invalid S4 query parameter")
		}
	}
	if len(query) == 0 {
		return nil
	}
	return ctx.BindQuery(input)
}

func validateS4HTTPInput(input proto.Message) error {
	if !input.ProtoReflect().IsValid() {
		return ErrorReasonInvalidRequest("missing S4 request")
	}
	if page, ok := input.(s4PageRequest); ok {
		_, err := s4PageLimit(page)
		return err
	}
	return nil
}

func buildS4HTTPPath(pattern string, input proto.Message) (string, error) {
	if err := validateS4HTTPInput(input); err != nil {
		return "", err
	}
	message := input.ProtoReflect()
	for _, variable := range s4PathVariable.FindAllStringSubmatch(pattern, -1) {
		field := message.Descriptor().Fields().ByName(protoreflect.Name(variable[1]))
		if field == nil || !validS4PathValue(variable[1], message.Get(field).String()) {
			return "", ErrorReasonInvalidRequest("invalid %s in path", variable[1])
		}
		pattern = strings.Replace(pattern, variable[0], "{"+field.JSONName()+"}", 1)
	}
	switch input.(type) {
	case *ListSpaceFilesRequest, *ListDirectFilesRequest, *ListFileGrantsRequest:
		return khttp.BuildPath(pattern, input, khttp.WithQueryParams()), nil
	default:
		return khttp.BuildPath(pattern, input), nil
	}
}

func validS4PathValue(name, value string) bool {
	switch name {
	case "resource_ref":
		return s4PrivateRef.MatchString(value)
	case "content_id":
		return s4ContentID.MatchString(value)
	default:
		return s4OpaqueID.MatchString(value)
	}
}
