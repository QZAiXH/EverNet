package core_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

const (
	healthJSON         = `{"ready":true,"protocolVersion":"0.2.0","componentVersions":{"control-plane":"0.1.2","untrustedKey":"1.2.3","gateway":"/private/token"},"serverTime":"2026-12-07T01:02:03Z"}`
	bootstrapJSON      = `{"transport":"http","push":["ws","sse"],"capabilities":["health"],"defaultHomeserverUrl":"https://matrix.example","serverDisplayName":"EverNet","accountRecoveryGuidance":"Contact support"}`
	missingDefaultJSON = `{"transport":"http","push":["ws","sse"],"defaultHomeserverUrl":""}`
	invalidDefaultJSON = `{"transport":"http","push":["ws","sse"],"defaultHomeserverUrl":"https://user:secret-token@matrix.example"}`
	unavailableJSON    = `{"code":503,"reason":"REASON_UNAVAILABLE","message":"retry later","metadata":{"private":"secret-token"}}`
)

func TestControlPlaneDecodesFrozenHTTPContract(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Accept") != "application/json" {
			t.Errorf("unexpected request: %s %q", r.Method, r.Header.Get("Accept"))
		}
		switch r.URL.EscapedPath() {
		case "/api%20v1/v1/health":
			fmt.Fprintln(w, healthJSON)
		case "/api%20v1/v1/bootstrap":
			fmt.Fprintln(w, bootstrapJSON)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := core.NewControlPlaneClient(server.URL+"/api%20v1/", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	health, err := client.Health(t.Context())
	if err != nil || !health.GetReady() || health.GetProtocolVersion() != "0.2.0" || health.GetComponentVersions()["control-plane"] != "0.1.2" ||
		health.GetServerTime().AsTime().Format(time.RFC3339) != "2026-12-07T01:02:03Z" {
		t.Fatalf("health = %v, %v", health, err)
	}
	bootstrap, err := client.Bootstrap(t.Context())
	if err != nil || bootstrap.GetTransport() != "http" || strings.Join(bootstrap.GetPush(), ",") != "ws,sse" ||
		strings.Join(bootstrap.GetCapabilities(), ",") != "health" || bootstrap.GetDefaultHomeserverUrl() != "https://matrix.example" ||
		bootstrap.GetServerDisplayName() != "EverNet" || bootstrap.GetAccountRecoveryGuidance() != "Contact support" {
		t.Fatalf("bootstrap = %v, %v", bootstrap, err)
	}
}

func TestControlPlaneClassifiesHTTPFailures(t *testing.T) {
	var redirected atomic.Int32
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   core.HTTPErrorKind
	}{
		{"unavailable", 503, unavailableJSON, core.HTTPStatus},
		{"redirect", 302, "", core.HTTPRedirect},
		{"invalid_json", 200, `{"ready":`, core.HTTPInvalidResponse},
		{"missing_health_shape", 200, bootstrapJSON, core.HTTPInvalidResponse},
		{"oversized", 200, strings.Repeat(" ", 128*1024), core.HTTPInvalidResponse},
		{"non_json_error_status", 502, `<html>secret-token</html>`, core.HTTPStatus},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					redirected.Add(1)
				}
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(tt.status)
				fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			client, err := core.NewControlPlaneClient(server.URL, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			_, err = client.Health(t.Context())
			var failure *core.HTTPError
			if !errors.As(err, &failure) || failure.Kind != tt.want || failure.StatusCode != tt.status {
				t.Fatalf("failure = %#v (%v), want kind %s status %d", failure, err, tt.want, tt.status)
			}
			if tt.name == "unavailable" && (failure.Code != 503 || failure.Reason != "REASON_UNAVAILABLE" || failure.Message != "retry later") {
				t.Fatalf("structured error = %#v", failure)
			}
			if strings.Contains(err.Error(), "secret-token") || redirected.Load() != 0 {
				t.Fatal("redirect was followed or failure exposed untrusted text")
			}
		})
	}
	t.Run("invalid_default_homeserver", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/bootstrap" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, invalidDefaultJSON)
		}))
		defer server.Close()
		client, err := core.NewControlPlaneClient(server.URL, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		_, err = client.Bootstrap(t.Context())
		var failure *core.HTTPError
		if !errors.As(err, &failure) || failure.Kind != core.HTTPInvalidBootstrapConfig ||
			failure.StatusCode != http.StatusOK || failure.Reason != "invalid_default_homeserver_url" {
			t.Fatalf("invalid default failure = %#v (%v)", failure, err)
		}
		if strings.Contains(err.Error(), "secret-token") {
			t.Fatal("error exposed the invalid default URL")
		}
	})
}

func TestControlPlaneRespectsTimeoutAndCancellationDuringBodyRead(t *testing.T) {
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	client, err := core.NewControlPlaneClient(server.URL, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.Health(t.Context())
	var failure *core.HTTPError
	if !errors.As(err, &failure) || failure.Kind != core.HTTPTimeout || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout = %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed-out request never reached the response body")
	}
	// Use a longer default deadline so the explicit cancellation decides the result.
	cancelClient, err := core.NewControlPlaneClient(server.URL, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelClient.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := cancelClient.Health(ctx); result <- err }()
	select {
	case <-started:
		cancel()
	case <-time.After(time.Second):
		t.Fatal("request never reached server")
	}
	select {
	case err := <-result:
		if !errors.As(err, &failure) || failure.Kind != core.HTTPCanceled || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("response body read did not return after cancellation")
	}
}

func TestControlPlaneRejectsInvalidURL(t *testing.T) {
	var failure *core.HTTPError
	if _, err := core.NewControlPlaneClient("http://not-loopback.example", 0); !errors.As(err, &failure) ||
		failure.Kind != core.HTTPInvalidURL || !errors.Is(err, core.ErrInvalidBootstrapURL) {
		t.Fatalf("invalid URL = %v", err)
	}
}

func TestControlPlaneRejectsUpgradeAndClosesConnection(t *testing.T) {
	closed := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			closed <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
			closed <- err
			return
		}
		if err := rw.Flush(); err != nil {
			closed <- err
			return
		}
		_, err = rw.ReadByte() // The server leaves the upgraded connection open until the client closes it.
		closed <- err
	}))
	defer server.Close()
	client, err := core.NewControlPlaneClient(server.URL, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := client.Health(ctx); result <- err }()
	select {
	case err := <-result:
		var failure *core.HTTPError
		if !errors.As(err, &failure) || failure.Kind != core.HTTPUnexpectedProtocol || failure.StatusCode != 101 {
			t.Fatalf("upgrade failure = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probe blocked on upgraded response body")
	}
	select {
	case err := <-closed:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("upgraded connection was not closed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upgraded connection was not closed")
	}
}
