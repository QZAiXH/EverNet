package v1

import (
	"mime"
	"net/http"
	"strings"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/protobuf/proto"
)

func S2HTTPJSONOptions() []khttp.ServerOption {
	return []khttp.ServerOption{
		khttp.RequestDecoder(decodeS2HTTPJSON),
		khttp.ResponseEncoder(encodeS2HTTPJSON),
	}
}

func decodeS2HTTPJSON(request *http.Request, value any) error {
	mediaType, _, _ := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if !strings.HasPrefix(request.URL.Path, "/v1/s2/") ||
		(mediaType != "application/json" && mediaType != "application/protojson") {
		return khttp.DefaultRequestDecoder(request, value)
	}
	protoRequest := request.Clone(request.Context())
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
	if !ok || !strings.HasPrefix(request.URL.Path, "/v1/s2/") {
		return khttp.DefaultResponseEncoder(writer, request, value)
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
