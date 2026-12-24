package core

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

type s3RevocationPush struct {
	event   *v1.S5RevocationEvent
	invalid bool
}

func TestS3SignedRevocationGate(t *testing.T) {
	testS3SignedRevocationGate(t, 1200*time.Millisecond, false)
}

func TestS3SignedRevocationGateTCP30Seconds(t *testing.T) {
	testS3SignedRevocationGate(t, revocationGrace, true)
}

func testS3SignedRevocationGate(t *testing.T, grace time.Duration, realTCP bool) {
	t.Helper()
	var listener, target net.Listener
	if realTCP {
		target, listener = startTestEcho(t), testListenLoopback(t)
		if grace != 30*time.Second {
			t.Fatal("the production freshness limit must be 30 seconds")
		}
	}
	rpc := makeTestBusinessRPC("DEV-A", 2)
	identity := rpc.identity()
	var nonces sync.Map
	var head, outage atomic.Bool
	pulls, pushes := make(chan string, 32), make(chan chan s3RevocationPush, 8)
	client := newTestS2Client(t, rpc, func(writer http.ResponseWriter, request *http.Request) {
		checkS2RequestSignature(t, request, nil, rpc, &nonces)
		cursor := request.URL.Query().Get("afterCursor")
		switch request.URL.Path {
		case "/v1/s5/revocations/snapshot":
			pulls <- "snapshot"
			if outage.Load() {
				writer.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			testWriteProto(t, writer, &v1.GetRevocationSnapshotResponse{SnapshotCursor: "1", Batch: revocationBatch("1", "1", &v1.S5RevocationEvent{Seq: "1", Domain: "network", SourceKind: "space_service", SourceId: "space-source", PermitId: "revoked", Reason: v1.Reason_REASON_PERMIT_REVOKED})})
		case "/v1/s5/revocations":
			select {
			case pulls <- cursor:
			default:
			}
			if outage.Load() {
				writer.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			current := "0"
			if head.Load() {
				current = "1"
			}
			testWriteProto(t, writer, &v1.S5ListRevocationsResponse{Batch: revocationBatch(current, current)})
		case "/v1/s5/revocations/sse":
			if outage.Load() {
				writer.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.WriteHeader(http.StatusOK)
			writer.(http.Flusher).Flush()
			commands := make(chan s3RevocationPush, 2)
			select {
			case pushes <- commands:
			case <-request.Context().Done():
				return
			}
			for {
				select {
				case command := <-commands:
					if command.invalid {
						_, _ = fmt.Fprint(writer, "event: error\ndata: {\"code\":400,\"reason\":\"REASON_REVOCATION_CURSOR_INVALID\"}\n\n")
						writer.(http.Flusher).Flush()
						return
					}
					if command.event == nil {
						return
					}
					batch := revocationBatch("1", "1", command.event)
					data, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(&v1.S5WatchRevocationsResponse{Batch: batch})
					if err != nil {
						t.Error(err)
						return
					}
					_, _ = fmt.Fprintf(writer, "data: %s\n\n", data)
					writer.(http.Flusher).Flush()
				case <-request.Context().Done():
					return
				}
			}
		default:
			t.Error("unexpected revocation path", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
		}
	})
	registerS3TestDevice(client, identity)
	client.registration.GetDevice().DeviceRef = "provider"
	syncContext, cancel := context.WithCancel(t.Context())
	var state *RevocationSync
	if realTCP {
		var err error
		state, err = client.StartRevocationSync(syncContext, "provider")
		if err != nil {
			cancel()
			t.Fatal(err)
		}
	} else {
		state = startRevocationSync(syncContext, NewS4RevocationFeed(client, "provider"), "provider", grace)
	}
	t.Cleanup(func() { cancel(); _ = state.Close() })
	issuer := makeTestPermitIssuer(t)
	localTarget := "127.0.0.1:44999"
	if realTCP {
		localTarget = target.Addr().String()
		issuer.port = uint32(target.Addr().(*net.TCPAddr).Port)
	}
	gate, err := NewTCPGate(state, issuer.keys, "service", localTarget)
	if err != nil {
		t.Fatal(err)
	}
	open := func() net.Conn { return pipeGate(t, gate) }
	if realTCP {
		cert, err := NewGateCertificate()
		if err != nil {
			t.Fatal(err)
		}
		fingerprint, err := GateTLSFingerprint(cert)
		if err != nil {
			t.Fatal(err)
		}
		config, err := pinnedGateTLS(fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			if err := gate.ServeDirect(t.Context(), listener, cert); err != nil {
				t.Error(err)
			}
		}()
		open = func() net.Conn {
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", listener.Addr().String(), config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { conn.Close() })
			_ = conn.SetDeadline(time.Now().Add(grace + 4*time.Second))
			return conn
		}
	}
	getPush := func() chan s3RevocationPush {
		t.Helper()
		select {
		case stream := <-pushes:
			return stream
		case <-time.After(3 * time.Second):
			t.Fatal("no SSE connection")
			return nil
		}
	}
	expectPull := func(want string, within time.Duration) {
		t.Helper()
		deadline := time.After(within)
		for {
			select {
			case cursor := <-pulls:
				if cursor == want {
					return
				}
			case <-deadline:
				t.Fatalf("no REST pull from %s after push stopped", want)
			}
		}
	}
	expectPull("0", time.Second)
	stream := getPush()
	immediate := min(grace/3, time.Second)
	now := time.Now().Unix()
	permit := issuer.issue(t, identity, "revoked", "space-source", "provider", "service", "0", now+60, now+70)
	independent := issuer.issue(t, identity, "independent", "direct-source", "provider", "service", "0", now+60, now+70)
	victim, unaffected := open(), open()
	expectGateOK(t, victim, rpc, permit)
	expectGateOK(t, unaffected, rpc, independent)
	head.Store(true)
	state.mu.Lock()
	applied := state.changed
	state.mu.Unlock()
	committed := time.Now()
	stream <- s3RevocationPush{event: &v1.S5RevocationEvent{Domain: "network", SourceKind: "space_service", SourceId: "space-source", SpaceId: "space", DeviceRef: "visitor", Seq: "1", PermitId: "revoked",
		Reason: v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED}}
	select {
	case <-applied:
	case <-time.After(immediate):
		t.Fatal("online revocation was not applied")
	}
	applyTime := time.Now()
	expectDisconnected(t, victim, immediate)
	t.Logf("committed %s, applied %s, disconnected %s",
		committed.Format(time.RFC3339Nano), applyTime.Format(time.RFC3339Nano), time.Now().Format(time.RFC3339Nano))
	if err := proveToGate(t.Context(), open(), rpc, permit, "provider", "service", nil); err == nil {
		t.Fatal("revoked space Permit admitted using a fresh proof")
	}
	expectEcho(t, unaffected)

	stream <- s3RevocationPush{}
	expectPull("1", immediate)
	stream = getPush()
	expectEcho(t, unaffected)
	state.mu.Lock()
	proofDeadline := state.proofUntil
	state.mu.Unlock()
	var hard net.Conn
	if realTCP {
		hardAt := time.Now().Unix() + 3
		hardPermit := issuer.issue(t, identity, "short-hard", "direct-short", "provider", "service", "1", hardAt, hardAt)
		hard = open()
		expectGateOK(t, hard, rpc, hardPermit)
	}
	outage.Store(true)
	stream <- s3RevocationPush{}
	expectPull("1", immediate)
	if hard != nil {
		expectDisconnected(t, hard, 4*time.Second)
		expectEcho(t, unaffected)
	}
	expectDisconnected(t, unaffected, time.Until(proofDeadline)+300*time.Millisecond)
	if time.Now().After(proofDeadline.Add(300 * time.Millisecond)) {
		t.Fatal("connection outlived the last proof", proofDeadline)
	}
	if err := proveToGate(t.Context(), open(), rpc, independent, "provider", "service", nil); err == nil {
		t.Fatal("new connection admitted after proof expired")
	}

	outage.Store(false)
	stream = getPush()
	rebuilt := open()
	expectGateOK(t, rebuilt, rpc, independent)
	outage.Store(true)
	stream <- s3RevocationPush{invalid: true}
	expectDisconnected(t, rebuilt, immediate)
	expectPull("snapshot", time.Second)
	outage.Store(false)
	_ = getPush()
	expectGateOK(t, open(), rpc, independent)
	if err := proveToGate(t.Context(), open(), rpc, permit, "provider", "service", nil); err == nil {
		t.Fatal("cursor reset resurrected a previously revoked Permit")
	}
}
