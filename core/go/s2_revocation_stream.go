package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type s2RevocationFeed struct {
	client    *S2Client
	deviceRef string
}

func decodeS2Response(data []byte, result proto.Message) error {
	_, revocations := result.(interface{ GetBatch() *v1.RevocationBatch })
	if err := protojson.Unmarshal(data, result); err != nil {
		if revocations {
			return errInvalidRevocationBatch
		}
		return err
	}
	if !revocations {
		return nil
	}
	var envelope struct {
		Batch struct {
			Events json.RawMessage `json:"events"`
		} `json:"batch"`
	}
	if json.Unmarshal(data, &envelope) != nil || !bytes.HasPrefix(envelope.Batch.Events, []byte("[")) {
		return errInvalidRevocationBatch
	}
	return nil
}

func revocationQuery(cursor uint64) url.Values {
	return url.Values{"afterCursor": {strconv.FormatUint(cursor, 10)}}
}

func (feed s2RevocationFeed) pull(ctx context.Context, cursor uint64) (*v1.RevocationBatch, error) {
	device, err := feed.client.registeredDevice(ctx, feed.deviceRef)
	if err != nil {
		return nil, err
	}
	query := revocationQuery(cursor)
	query.Set("limit", "128")
	var result v1.ListRevocationsResponse
	err = feed.client.do(ctx, http.MethodGet, s2Query("/v1/s2/revocations", query), nil, &result, device)
	return result.GetBatch(), err
}

func (feed s2RevocationFeed) watch(ctx context.Context, cursor uint64, apply func(*v1.RevocationBatch) error) error {
	device, err := feed.client.registeredDevice(ctx, feed.deviceRef)
	if err != nil {
		return err
	}
	path := s2Query("/v1/s2/revocations/sse", revocationQuery(cursor))
	response, err := feed.client.roundTrip(ctx, http.MethodGet, path, nil, "text/event-stream, application/protojson", device)
	if err != nil {
		feed.client.recordDeviceError(device, err)
		return err
	}
	defer response.Body.Close()
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "text/event-stream" {
		return &HTTPError{Kind: HTTPInvalidResponse, StatusCode: response.StatusCode}
	}
	err = readRevocationEvents(response.Body, apply)
	feed.client.recordDeviceError(device, err)
	return err
}

func readRevocationEvents(body io.Reader, apply func(*v1.RevocationBatch) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), maxHTTPBodyBytes+1)
	kind := ""
	var data strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if data.Len() != 0 {
				if err := applyRevocationEvent(kind, data.String(), apply); err != nil {
					return err
				}
			}
			kind = ""
			data.Reset()
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			kind = value
		case "data":
			if data.Len()+len(value)+1 > maxHTTPBodyBytes {
				return &HTTPError{Kind: HTTPInvalidResponse}
			}
			data.WriteString(value)
			data.WriteByte('\n')
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.EOF
}

func applyRevocationEvent(kind, data string, apply func(*v1.RevocationBatch) error) error {
	switch kind {
	case "", "message":
		var message v1.WatchRevocationsResponse
		if err := decodeS2Response([]byte(data), &message); err != nil {
			return err
		}
		return apply(message.GetBatch())
	case "error":
		var failure v1.ErrorResponse
		if err := protojson.Unmarshal([]byte(data), &failure); err != nil || failure.GetReason() == "" {
			return &HTTPError{Kind: HTTPInvalidResponse}
		}
		return &HTTPError{Kind: HTTPStatus, StatusCode: int(failure.GetCode()), Reason: failure.GetReason(), Message: failure.GetMessage()}
	default:
		return errors.New("unexpected S2 revocation event")
	}
}
