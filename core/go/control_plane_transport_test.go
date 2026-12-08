package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"testing"
	"time"
)

func TestControlPlaneTransportHasNoProxy(t *testing.T) {
	client, err := NewControlPlaneClient("https://example.com", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if client.transport.Proxy != nil {
		t.Fatal("control plane transport enables a proxy")
	}
}

func TestPlainHTTPRejectsAnyNonLoopbackResolutionBeforeDialing(t *testing.T) {
	for _, ips := range [][]netip.Addr{
		{netip.MustParseAddr("192.0.2.1")},
		{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("2001:db8::1")},
	} {
		client, err := newControlPlaneClient("http://localhost:8080", time.Second,
			func(_ context.Context, network, host string) ([]netip.Addr, error) {
				if network != "ip" || host != "localhost" {
					t.Errorf("resolved %s %s", network, host)
				}
				return ips, nil
			},
			func(context.Context, string, string) (net.Conn, error) {
				t.Error("dial happened before all addresses were checked")
				return nil, errors.New("unexpected dial")
			})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		_, err = client.Health(t.Context())
		var failure *HTTPError
		if !errors.As(err, &failure) || failure.Kind != HTTPLoopbackRequired {
			t.Fatalf("failure for %v = %v", ips, err)
		}
	}
}

func TestPlainHTTPDialsOnlyValidatedIPLiterals(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"ready":true,"protocolVersion":"0.1.0","serverTime":"2026-12-07T01:02:03Z"}`)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	client, err := newControlPlaneClient("http://localhost:"+port, time.Second,
		func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.IPv6Loopback(), netip.MustParseAddr("127.0.0.1")}, nil
		},
		func(ctx context.Context, network, addr string) (net.Conn, error) {
			calls = append(calls, addr)
			if addr == net.JoinHostPort("::1", port) {
				return nil, errors.New("fixture IPv6 refused")
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if health, err := client.Health(t.Context()); err != nil || !health.GetReady() {
		t.Fatalf("health = %v, %v", health, err)
	}
	if !reflect.DeepEqual(calls, []string{net.JoinHostPort("::1", port), net.JoinHostPort("127.0.0.1", port)}) {
		t.Fatalf("dial addresses = %v", calls)
	}
}

func TestControlPlaneTransportBoundsConnectionSetup(t *testing.T) {
	const timeout = 30 * time.Millisecond
	client, err := newControlPlaneClient("https://example.com", timeout, nil,
		func(ctx context.Context, _, _ string) (net.Conn, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > timeout {
				return nil, errors.New("dial missing its own deadline")
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = client.transport.DialContext(ctx, "tcp", "example.com:443")
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("dial = %v, outer context = %v", err, ctx.Err())
	}
	transport := client.transport
	if transport.TLSHandshakeTimeout != timeout || transport.ResponseHeaderTimeout != timeout || transport.IdleConnTimeout != timeout {
		t.Fatalf("transport timeouts = TLS %s, headers %s, idle %s", transport.TLSHandshakeTimeout, transport.ResponseHeaderTimeout, transport.IdleConnTimeout)
	}
}

func TestControlPlaneTransportTimesOutStalledTLSHandshake(t *testing.T) {
	const timeout = 30 * time.Millisecond
	clientSide, serverSide := net.Pipe()
	defer serverSide.Close()
	defer clientSide.Close()
	client, err := newControlPlaneClient("https://example.com", timeout, nil,
		func(context.Context, string, string) (net.Conn, error) { return clientSide, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, client.baseURL+"/v1/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.transport.RoundTrip(request)
	if response != nil {
		response.Body.Close()
	}
	var timeoutError net.Error
	if !errors.As(err, &timeoutError) || !timeoutError.Timeout() || ctx.Err() != nil {
		t.Fatalf("TLS handshake = %v, outer context = %v", err, ctx.Err())
	}
}
