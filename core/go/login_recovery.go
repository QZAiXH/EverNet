package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

var ErrLoginRecoveryInvalid = errors.New("登录恢复口令无效，请核对账号和口令或联系管理员重新获取")

// ResetLoginPassword sends credentials once to the configured public endpoint.
// Only the server can order account-wide revocation and Matrix sign-out.
func (c *ControlPlaneClient) ResetLoginPassword(ctx context.Context, mxid, token, password string, signOutOtherDevices bool) error {
	local, server, ok := strings.Cut(mxid, ":")
	if !ok || len(local) < 2 || local[0] != '@' || server == "" || strings.ContainsAny(mxid, " \t\r\n") || strings.TrimSpace(token) == "" || strings.TrimSpace(password) == "" {
		return ErrLoginRecoveryInvalid
	}
	input := &v1.ResetLoginPasswordRequest{Mxid: mxid, RecoveryToken: token, NewPassword: password}
	if signOutOtherDevices {
		input.SignOutOtherDevices = &signOutOtherDevices
	}
	body, err := protojson.Marshal(input)
	if err != nil {
		return ErrLoginRecoveryInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/s5/login:resetPassword", bytes.NewReader(body))
	if err != nil {
		return &HTTPError{Kind: HTTPInvalidURL}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.transport.RoundTrip(req)
	if err != nil {
		return &HTTPError{Kind: HTTPNetwork}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes+1))
	if err != nil || len(data) > maxHTTPBodyBytes {
		return &HTTPError{Kind: HTTPInvalidResponse}
	}
	if resp.StatusCode != http.StatusOK {
		// Only accept reset-specific status/reason pairs. Never propagate
		// the server's message, metadata, or unrecognized reason.
		failure := &HTTPError{Kind: HTTPStatus, StatusCode: resp.StatusCode}
		var wire v1.ErrorResponse
		if json.Unmarshal(data, &wire) != nil || (wire.Code != 0 && int(wire.Code) != resp.StatusCode) {
			return failure
		}
		switch resp.StatusCode {
		case http.StatusBadRequest:
			if wire.Reason == v1.Reason_REASON_LOGIN_RECOVERY_INVALID.String() {
				return ErrLoginRecoveryInvalid
			}
			if wire.Reason == v1.Reason_REASON_INVALID_REQUEST.String() {
				failure.Reason = wire.Reason
			}
		case http.StatusTooManyRequests:
			if wire.Reason == v1.Reason_REASON_RATE_LIMITED.String() {
				failure.Reason = wire.Reason
			}
		case http.StatusServiceUnavailable:
			if wire.Reason == v1.Reason_REASON_UNAVAILABLE.String() {
				failure.Reason = wire.Reason
			}
		}
		return failure
	}
	if protojson.Unmarshal(data, &v1.ResetLoginPasswordResponse{}) != nil {
		return &HTTPError{Kind: HTTPInvalidResponse}
	}
	return nil
}
