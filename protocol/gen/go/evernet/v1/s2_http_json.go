package v1

import (
	"mime"
	"net/http"
	"strings"

	"github.com/go-kratos/kratos/v3/transport"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/protobuf/proto"
)

func S2HTTPJSONOptions() []khttp.ServerOption {
	return []khttp.ServerOption{
		khttp.RequestDecoder(decodeS2HTTPJSON),
		khttp.ResponseEncoder(encodeS2HTTPJSON),
		khttp.ErrorEncoder(encodeLegacyHTTPError),
	}
}

func decodeS2HTTPJSON(request *http.Request, value any) error {
	mediaType, _, _ := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if strings.HasPrefix(request.URL.Path, "/v1/s4/") && mediaType != "application/json" && mediaType != "application/protojson" {
		return ErrorReasonInvalidRequest("expected application/json or application/protojson")
	}
	if !hasDeviceJSONPrefix(request.URL.Path) ||
		(mediaType != "application/json" && mediaType != "application/protojson") {
		return khttp.DefaultRequestDecoder(request, value)
	}
	protoRequest := request.Clone(request.Context())
	if request.Method == http.MethodPost && request.URL.Path == "/v1/s4/fileContents" {
		protoRequest.Body = http.MaxBytesReader(nil, request.Body, S4ContentRegistrationMaxBytes)
	}
	protoRequest.Header.Set("Content-Type", "application/protojson")
	err := khttp.DefaultRequestDecoder(protoRequest, value)
	request.Body = protoRequest.Body
	if err != nil {
		return ErrorReasonInvalidRequest("invalid JSON request body")
	}
	return nil
}

func encodeS2HTTPJSON(writer http.ResponseWriter, request *http.Request, value any) error {
	message, ok := value.(proto.Message)
	if !ok || !hasDeviceJSONPrefix(request.URL.Path) {
		return khttp.DefaultResponseEncoder(writer, request, value)
	}
	if legacy, ok := message.(*ListRevocationsResponse); ok {
		if batch := projectLegacyBatch(legacy.GetBatch()); batch != legacy.GetBatch() {
			message = &ListRevocationsResponse{Batch: batch}
		}
	}
	mediaType := "application/json"
	if codec, _ := khttp.CodecForRequest(request, "Accept"); codec.Name() == "protojson" {
		mediaType = "application/protojson"
	}
	data, err := marshalHTTPJSON.Marshal(message)
	if err != nil {
		return err
	}
	writer.Header().Set("Content-Type", mediaType)
	_, err = writer.Write(data)
	return err
}

func hasDeviceJSONPrefix(path string) bool {
	return strings.HasPrefix(path, "/v1/s2/") || strings.HasPrefix(path, "/v1/s4/")
}

func encodeLegacyHTTPError(writer http.ResponseWriter, request *http.Request, err error) {
	if strings.HasPrefix(request.URL.Path, "/v1/s2/") {
		operation, _ := transport.FromServerContext(request.Context())
		isS3 := operation != nil && strings.HasPrefix(operation.Operation(), "/evernet.v1.S3SpaceService/")
		err = legacyHTTPError(err, isS3)
	}
	khttp.DefaultErrorEncoder(writer, request, err)
}
