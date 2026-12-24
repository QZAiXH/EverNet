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
	return c.putOfflineCache(ctx, id, ticket, data, nil)
}

func (c *S2Client) GetOfflineCache(ctx context.Context, id, permit string, size int64, dst io.Writer) error {
	return c.getOfflineCache(ctx, id, permit, 0, size, dst, nil)
}

func (c *S2Client) offlineRequest(ctx context.Context, method, id, credential string, data []byte) (*http.Request, error) {
	if !validContentID(id) || credential == "" {
		return nil, errInvalidS3Input
	}
	device, err := c.registeredDevice(ctx, "")
	if err != nil {
		return nil, err
	}
	if session, ok := ctx.Value(s3SessionKey{}).(*s3Session); ok && (device.Mxid != session.mxid || device.DeviceId != session.deviceID) {
		return nil, errS3StaleSession
	}
	return c.newRequest(ctx, method, "/v1/s4/offlineCache/"+id, data, "application/octet-stream", device)
}

func (c *S2Client) sendOfflineRequest(req *http.Request, wantStatus int) (*http.Response, error) {
	transport := c.plane.transport.Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, httpIOError(req.Context(), err, 0, HTTPNetwork)
	}
	if resp.StatusCode != wantStatus {
		resp.Body.Close()
		return nil, &HTTPError{Kind: HTTPStatus, StatusCode: resp.StatusCode}
	}
	return resp, nil
}

func (c *S2Client) putOfflineCache(ctx context.Context, id, ticket string, data []byte, rate *transferRate) error {
	if len(data) == 0 {
		return errInvalidS3Input
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := c.offlineRequest(ctx, http.MethodPut, id, ticket, data)
	if err != nil {
		return err
	}
	req.Header.Set(v1.S4UploadTicketHeader, ticket)
	req.Header.Set("Content-Type", "application/octet-stream")
	if rate != nil {
		req.Body = pacedBody{req.Body, ctx, rate}
	}
	resp, err := c.sendOfflineRequest(req, http.StatusNoContent)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (c *S2Client) getOfflineCache(ctx context.Context, id, permit string, offset, size int64, dst io.Writer, rate *transferRate) error {
	if offset < 0 || offset >= size || dst == nil {
		return errInvalidS3Input
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := c.offlineRequest(ctx, http.MethodGet, id, permit, nil)
	if err != nil {
		return err
	}
	req.Header.Set(v1.S4FilePermitHeader, permit)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, size-1))
	resp, err := c.sendOfflineRequest(req, http.StatusPartialContent)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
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
