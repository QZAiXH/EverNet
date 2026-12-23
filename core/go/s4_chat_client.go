package core

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const chatSourcesPath = "/v1/s4/chatAttachmentSources"

func (c *S2Client) CreateChatAttachmentSource(ctx context.Context, room, id string, cache bool) (*v1.CreateChatAttachmentSourceResponse, error) {
	out := new(v1.CreateChatAttachmentSourceResponse)
	if !validS3MatrixID(room, '!') || !validContentID(id) {
		return out, errInvalidS3Input
	}
	return out, c.signed(ctx, http.MethodPost, chatSourcesPath, &v1.CreateChatAttachmentSourceRequest{RoomId: room, ContentId: id, RequestOfflineCache: cache}, out)
}

func validContentID(id string) bool {
	raw, err := hex.DecodeString(id)
	return err == nil && len(raw) == 32 && hex.EncodeToString(raw) == id
}

func (c *S2Client) IssueChatAttachmentPermit(ctx context.Context, source, secret string) (*v1.IssueChatAttachmentPermitResponse, error) {
	out := new(v1.IssueChatAttachmentPermitResponse)
	if !validS2Ref(source) || secret == "" {
		return out, errInvalidS3Input
	}
	return out, c.signed(ctx, http.MethodPost, "/v1/s4/chatAttachmentPermits", &v1.IssueChatAttachmentPermitRequest{SourceId: source, SourceSecret: secret}, out)
}

func (c *S2Client) RevokeChatAttachmentSource(ctx context.Context, source string) error {
	if !validS2Ref(source) {
		return errInvalidS3Input
	}
	return c.signed(ctx, http.MethodDelete, chatSourcesPath+"/"+source, nil, new(v1.RevokeChatAttachmentSourceResponse))
}

func (c *S2Client) PutOfflineCache(ctx context.Context, id, ticket string, data []byte) error {
	if len(data) == 0 {
		return errInvalidS3Input
	}
	return c.offlineCache(ctx, id, ticket, data, 0, 0, nil, nil)
}

func (c *S2Client) GetOfflineCache(ctx context.Context, id, permit string, size int64, dst io.Writer) error {
	if size <= 0 || dst == nil {
		return errInvalidS3Input
	}
	return c.offlineCache(ctx, id, permit, nil, 0, size, dst, nil)
}

func (c *S2Client) offlineCache(ctx context.Context, id, credential string, data []byte, offset, size int64, dst io.Writer, rate *transferRate) error {
	if !validContentID(id) || credential == "" {
		return errInvalidS3Input
	}
	device, err := c.registeredDevice(ctx, "")
	if err != nil {
		return err
	}
	if session, ok := ctx.Value(s3SessionKey{}).(*s3Session); ok && (device.Mxid != session.mxid || device.DeviceId != session.deviceID) {
		return errS3StaleSession
	}
	method, header, wantStatus := http.MethodGet, v1.S4FilePermitHeader, http.StatusPartialContent
	if data != nil {
		method, header, wantStatus = http.MethodPut, v1.S4UploadTicketHeader, http.StatusNoContent
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := c.newRequest(ctx, method, "/v1/s4/offlineCache/"+id, data, "application/octet-stream", device)
	if err != nil {
		return err
	}
	req.Header.Set(header, credential)
	if data != nil {
		if rate != nil {
			req.Body = pacedBody{req.Body, ctx, rate}
		}
		req.Header.Set("Content-Type", "application/octet-stream")
	} else {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, size-1))
	}
	transport := c.plane.transport.Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return httpIOError(ctx, err, 0, HTTPNetwork)
	}
	defer resp.Body.Close()
	if resp.StatusCode != wantStatus {
		return &HTTPError{Kind: HTTPStatus, StatusCode: resp.StatusCode}
	}
	if data != nil {
		return nil
	}
	ranges := resp.Header.Values("Content-Range")
	if len(ranges) != 1 || ranges[0] != fmt.Sprintf("bytes %d-%d/%d", offset, size-1, size) || resp.ContentLength != size-offset {
		return errS4Content
	}
	if rate != nil {
		resp.Body = pacedBody{resp.Body, ctx, rate}
	}
	if _, err = io.CopyN(dst, resp.Body, size-offset); err != nil {
		return err
	}
	var extra [1]byte
	if n, err := resp.Body.Read(extra[:]); n != 0 || err != io.EOF {
		return errS4Content
	}
	return nil
}
