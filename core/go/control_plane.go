package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const maxHTTPBodyBytes = 64 * 1024

// HTTPErrorKind identifies the failed step of a control-plane probe.
type HTTPErrorKind string

const (
	HTTPInvalidURL             HTTPErrorKind = "invalid_url"
	HTTPRedirect               HTTPErrorKind = "redirect_rejected"
	HTTPTimeout                HTTPErrorKind = "timeout"
	HTTPCanceled               HTTPErrorKind = "canceled"
	HTTPNetwork                HTTPErrorKind = "network_unreachable"
	HTTPStatus                 HTTPErrorKind = "http_error"
	HTTPInvalidResponse        HTTPErrorKind = "invalid_response"
	HTTPLoopbackRequired       HTTPErrorKind = "loopback_required"
	HTTPUnexpectedProtocol     HTTPErrorKind = "unexpected_protocol"
	HTTPInvalidBootstrapConfig HTTPErrorKind = "invalid_bootstrap_config"
)

const invalidDefaultHomeserverReason = "invalid_default_homeserver_url"

var errNonLoopbackAddress = errors.New("plain HTTP requires all addresses to be loopback")

// HTTPError exposes Kratos error fields to native callers. Reason and Message are server input.
type HTTPError struct {
	Kind       HTTPErrorKind
	StatusCode int
	Code       int    `json:"-"`
	Reason     string `json:"-"`
	Message    string `json:"-"`
	cause      error
}

func (e *HTTPError) Error() string { return "control plane: " + string(e.Kind) }
func (e *HTTPError) Unwrap() error { return e.cause }

// ControlPlaneClient probes the public HTTP health and bootstrap routes.
type ControlPlaneClient struct {
	baseURL   string
	transport *http.Transport
	timeout   time.Duration
}

// NewControlPlaneClient validates the endpoint and sets a per-probe timeout.
// A nonpositive timeout uses five seconds.
func NewControlPlaneClient(rawURL string, timeout time.Duration) (*ControlPlaneClient, error) {
	return newControlPlaneClient(rawURL, timeout, net.DefaultResolver.LookupNetIP, nil)
}

func newControlPlaneClient(rawURL string, timeout time.Duration,
	lookup func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) (*ControlPlaneClient, error) {
	endpoint, err := parseBootstrapURL(rawURL)
	if err != nil {
		return nil, &HTTPError{Kind: HTTPInvalidURL, cause: err}
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if dial == nil {
		dial = (&net.Dialer{Timeout: timeout}).DialContext
	}
	dialContext := func(ctx context.Context, network, addr string) (net.Conn, error) {
		// Transport may continue a dial after the caller cancels its request.
		// Bound DNS resolution and all loopback attempts with one deadline.
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if endpoint.Scheme == "http" {
			return dialLoopback(ctx, network, addr, lookup, dial)
		}
		return dial(ctx, network, addr)
	}
	return &ControlPlaneClient{
		baseURL: strings.TrimRight(endpoint.String(), "/"),
		timeout: timeout,
		transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialContext,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   timeout,
			ResponseHeaderTimeout: timeout,
			IdleConnTimeout:       min(30*time.Second, timeout),
		},
	}, nil
}

func dialLoopback(ctx context.Context, network, address string,
	lookup func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	var addresses []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addresses = []netip.Addr{ip}
	} else {
		addresses, err = lookup(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
	}
	for _, ip := range addresses {
		if !ip.IsLoopback() {
			return nil, errNonLoopbackAddress
		}
	}
	if len(addresses) == 0 {
		return nil, errors.New("no addresses for control plane")
	}
	// Dial only the checked numeric addresses. Passing the host to dial would resolve it again.
	for _, ip := range addresses {
		var conn net.Conn
		conn, err = dial(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, err
}

// Close releases idle connections owned by the client.
func (c *ControlPlaneClient) Close() { c.transport.CloseIdleConnections() }

func (c *ControlPlaneClient) Health(ctx context.Context) (*v1.GetHealthResponse, error) {
	var result v1.GetHealthResponse
	if err := c.get(ctx, "/v1/health", &result); err != nil {
		return nil, err
	}
	if result.GetProtocolVersion() == "" || result.GetServerTime().CheckValid() != nil {
		return nil, &HTTPError{Kind: HTTPInvalidResponse, StatusCode: http.StatusOK}
	}
	return &result, nil
}

func (c *ControlPlaneClient) Bootstrap(ctx context.Context) (*v1.GetBootstrapResponse, error) {
	return c.bootstrap(ctx, false)
}

func (c *ControlPlaneClient) bootstrap(ctx context.Context, hasCustomHomeserver bool) (*v1.GetBootstrapResponse, error) {
	var result v1.GetBootstrapResponse
	if err := c.get(ctx, "/v1/bootstrap", &result); err != nil {
		return nil, err
	}
	if reason := capabilitiesMismatch(&result); reason != "" {
		return nil, &HTTPError{Kind: HTTPInvalidBootstrapConfig, StatusCode: http.StatusOK, Reason: reason}
	}
	if endpoint := result.GetDefaultHomeserverUrl(); !hasCustomHomeserver && endpoint != "" && ValidateBootstrapURL(endpoint) != nil {
		return nil, &HTTPError{Kind: HTTPInvalidBootstrapConfig, StatusCode: http.StatusOK, Reason: invalidDefaultHomeserverReason}
	}
	return &result, nil
}

func capabilitiesMismatch(response *v1.GetBootstrapResponse) string {
	if response.GetTransport() != "http" {
		return "unsupported_transport"
	}
	for _, values := range [][]string{response.GetPush(), response.GetCapabilities()} {
		for _, value := range values {
			if strings.EqualFold(strings.TrimSpace(value), "grpc") {
				return "grpc_advertised"
			}
		}
	}
	ws, sse := false, false
	for _, mode := range response.GetPush() {
		switch mode {
		case "ws":
			ws = true
		case "sse":
			sse = true
		default:
			return "unsupported_push_mode"
		}
	}
	if !ws || !sse {
		return "required_push_modes_missing"
	}
	return ""
}

func (c *ControlPlaneClient) get(ctx context.Context, path string, outcome json.Unmarshaler) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return &HTTPError{Kind: HTTPInvalidURL, cause: ErrInvalidBootstrapURL}
	}
	request.Header.Set("Accept", "application/json")
	// RoundTrip performs a single transaction and does not follow redirects.
	response, err := c.transport.RoundTrip(request)
	if err != nil {
		return httpIOError(ctx, err, 0, HTTPNetwork)
	}
	defer response.Body.Close()
	status := response.StatusCode
	if status >= 100 && status < 200 {
		return &HTTPError{Kind: HTTPUnexpectedProtocol, StatusCode: status}
	}
	if status >= 300 && status < 400 {
		return &HTTPError{Kind: HTTPRedirect, StatusCode: status}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxHTTPBodyBytes+1))
	if err != nil {
		return httpIOError(ctx, err, status, HTTPInvalidResponse)
	}
	if len(body) > maxHTTPBodyBytes {
		return &HTTPError{Kind: HTTPInvalidResponse, StatusCode: status}
	}
	if status != http.StatusOK {
		failure := &HTTPError{Kind: HTTPStatus, StatusCode: status}
		var wire struct {
			Code    int    `json:"code"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &wire) == nil {
			failure.Code, failure.Reason, failure.Message = wire.Code, wire.Reason, wire.Message
		}
		return failure
	}
	if err := outcome.UnmarshalJSON(body); err != nil {
		return &HTTPError{Kind: HTTPInvalidResponse, StatusCode: status}
	}
	return nil
}

func httpIOError(ctx context.Context, err error, status int, fallback HTTPErrorKind) error {
	failure := &HTTPError{Kind: fallback, StatusCode: status}
	var network net.Error
	switch {
	case errors.Is(err, errNonLoopbackAddress):
		failure.Kind, failure.cause = HTTPLoopbackRequired, errNonLoopbackAddress
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, context.Canceled):
		failure.Kind, failure.cause = HTTPCanceled, context.Canceled
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &network) && network.Timeout():
		failure.Kind, failure.cause = HTTPTimeout, context.DeadlineExceeded
	}
	return failure
}
