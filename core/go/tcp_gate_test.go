package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type testBusinessRPC struct {
	id      string
	key     ed25519.PrivateKey
	onProof func()
	onSign  func()
}

func makeTestBusinessRPC(id string, seed byte) testBusinessRPC {
	return testBusinessRPC{id: id, key: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))}
}

func (rpc testBusinessRPC) identity() businessIdentity {
	return businessIdentity{MXID: "@a:example.test", DeviceID: rpc.id, DevicePub: s2Base64(rpc.key.Public().(ed25519.PublicKey))}
}

func (rpc testBusinessRPC) Call(_ context.Context, method string, params, result any) error {
	var response any
	switch method {
	case businessGetPublicKey:
		response = rpc.identity()
	case businessSignRegistration:
		if rpc.onProof != nil {
			rpc.onProof()
		}
		challenge := params.(registrationProofRequest)
		message := []byte("evernet.s2.registration.v1\n" + s2Base64([]byte(challenge.Audience)) + "\n" +
			s2Base64([]byte(challenge.ChallengeID)) + "\n" + challenge.Nonce + "\n" + strconv.FormatUint(challenge.ExpiresAt, 10) + "\n" +
			challenge.OperationDigest + "\n" + s2Base64([]byte(challenge.MXID)) + "\n" + s2Base64([]byte(challenge.DeviceID)) + "\n" + challenge.DevicePub + "\n")
		matrix := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
		response = registrationProof{s2Base64(ed25519.Sign(matrix, message)), s2Base64(ed25519.Sign(rpc.key, message))}
	case businessSign:
		if rpc.onSign != nil {
			rpc.onSign()
		}
		var message []byte
		switch request := params.(type) {
		case tcpProofRequest:
			message = tcpPoPMessage(request.Audience, request.ResourceRef, request.ChallengeNonce, request.PermitSHA256)
		case controlProofRequest:
			message = []byte("evernet.s2.control-request.v1\n" + s2Base64([]byte(request.Audience)) + "\n" +
				s2Base64([]byte(request.MXID)) + "\n" + s2Base64([]byte(request.DeviceID)) + "\n" + request.Method + "\n" +
				s2Base64([]byte(request.PathAndQuery)) + "\n" + request.BodySHA256 + "\n" + strconv.FormatInt(request.Timestamp, 10) + "\n" + request.Nonce + "\n")
		}
		response = map[string]string{"business_signature": s2Base64(ed25519.Sign(rpc.key, message))}
	default:
		return errors.New("unexpected business RPC method")
	}
	data, err := json.Marshal(response)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, result)
}

type testPermitIssuer struct {
	visitor    string
	protocol   string
	port       uint32
	extraPorts []uint32
	key        ed25519.PrivateKey
	keys       *PermitKeys
}

func makeTestPermitIssuer(t *testing.T) testPermitIssuer {
	t.Helper()
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{3}, ed25519.SeedSize))
	keys, err := newPermitKeys(&v1.GetPermitSigningKeysResponse{
		Issuer: "test-control", Keys: []*v1.PermitSigningKey{{Kid: "key", Alg: "Ed25519", PublicKey: s2Base64(key.Public().(ed25519.PublicKey))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return testPermitIssuer{visitor: "visitor", protocol: "TCP", port: 44999, key: key, keys: keys}
}

func (issuer testPermitIssuer) issue(t *testing.T, identity businessIdentity, id, source, audience, resource, version string, exp, hardExp int64) string {
	t.Helper()
	header, err := json.Marshal(v1.PermitProtectedHeader{Typ: permitType, Alg: "Ed25519", Kid: "key"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(v1.PermitClaims{
		GrantID: "grant", VisitorDeviceRef: issuer.visitor, Access: &v1.ServiceAccess{Protocol: issuer.protocol, Ports: append([]uint32{issuer.port}, issuer.extraPorts...)}, PermitID: id, SourceID: source, MXID: identity.MXID, DeviceID: identity.DeviceID, DevicePub: identity.DevicePub,
		Issuer: issuer.keys.issuer, Aud: audience, ResourceRef: resource, StateVersion: version, Exp: exp, HardExp: hardExp,
	})
	if err != nil {
		t.Fatal(err)
	}
	unsigned := s2Base64(header) + "." + s2Base64(payload)
	return unsigned + "." + s2Base64(ed25519.Sign(issuer.key, []byte(unsigned)))
}

type testRevocationReply struct {
	batch *v1.S5RevocationBatch
	err   error
}

type testRevocationFeed struct {
	pulling  chan uint64
	watching chan uint64
	pulls    chan testRevocationReply
	pushes   chan testRevocationReply
}

func (feed *testRevocationFeed) Snapshot(ctx context.Context, _ string) (RevocationSnapshot, error) {
	b, err := feed.List(ctx, 0)
	return RevocationSnapshot{SnapshotCursor: b.ScannedThrough, HeadCursor: b.Head, Events: b.Events}, err
}
func (feed *testRevocationFeed) WatchWS(context.Context, uint64, func(RevocationBatch) error) error {
	return io.EOF
}
func (feed *testRevocationFeed) List(ctx context.Context, cursor uint64) (RevocationBatch, error) {
	feed.pulling <- cursor
	select {
	case reply := <-feed.pulls:
		if reply.err != nil {
			return RevocationBatch{}, reply.err
		}
		return convertRevocationBatch(reply.batch, cursor)
	case <-ctx.Done():
		return RevocationBatch{}, ctx.Err()
	}
}

func (feed *testRevocationFeed) WatchSSE(ctx context.Context, cursor uint64, apply func(RevocationBatch) error) error {
	feed.watching <- cursor
	for {
		select {
		case reply := <-feed.pushes:
			if reply.err != nil {
				return reply.err
			}
			batch, err := convertRevocationBatch(reply.batch, cursor)
			if err != nil {
				return err
			}
			cursor = batch.ScannedThrough
			if err := apply(batch); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func startRevocationSync(ctx context.Context, feed RevocationFeed, ref string, grace time.Duration) *RevocationSync {
	s := NewRevocationSync(RevocationSyncConfig{Feed: feed, StaleAfter: grace})
	s.start(ctx, ref)
	return s
}
func startTestRevocations(t *testing.T, grace time.Duration) (*RevocationSync, *testRevocationFeed) {
	t.Helper()
	feed := &testRevocationFeed{
		pulling: make(chan uint64, 32), watching: make(chan uint64, 32),
		pulls: make(chan testRevocationReply, 8), pushes: make(chan testRevocationReply, 8),
	}
	state := startRevocationSync(t.Context(), feed, "provider", grace)
	t.Cleanup(func() { state.Close() })
	return state, feed
}

func revocationBatch(scanned, head string, events ...*v1.S5RevocationEvent) *v1.S5RevocationBatch {
	return &v1.S5RevocationBatch{ScannedThroughCursor: scanned, HeadCursor: head, Events: events}
}

func expectCursor(t *testing.T, events <-chan uint64, expected uint64) {
	t.Helper()
	select {
	case actual := <-events:
		if actual != expected {
			t.Fatalf("cursor = %d, want %d", actual, expected)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no request for cursor %d", expected)
	}
}

func pipeGate(t *testing.T, gate *TCPGate, overlayKey ...[]byte) net.Conn {
	t.Helper()
	remote, server := net.Pipe()
	if err := remote.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { remote.Close() })
	go func() {
		defer server.Close()
		var key []byte
		if len(overlayKey) > 0 {
			key = overlayKey[0]
		}
		gate.handle(t.Context(), server, nil, key, func(context.Context, string, string) (net.Conn, error) {
			target, peer := net.Pipe()
			go func() {
				defer peer.Close()
				_, _ = io.Copy(peer, peer)
			}()
			return target, nil
		})
	}()
	return remote
}

func expectGateOK(t *testing.T, conn net.Conn, signer testBusinessRPC, compact string) {
	t.Helper()
	if err := proveToGate(t.Context(), conn, signer, compact, "provider", "service", nil); err != nil {
		t.Fatal("Gate refused authorised connection", err)
	}
	expectEcho(t, conn)
}

func expectEcho(t *testing.T, conn net.Conn) {
	t.Helper()
	data := []byte{0, 255, 42, 0}
	if _, err := conn.Write(data); err != nil {
		t.Fatal("write to authenticated stream", err)
	}
	echo := make([]byte, len(data))
	if _, err := io.ReadFull(conn, echo); err != nil || !bytes.Equal(echo, data) {
		t.Fatalf("raw stream: %x, %v", echo, err)
	}
}

func expectDisconnected(t *testing.T, conn net.Conn, within time.Duration) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(within)); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	var buffer [1]byte
	_, err := conn.Read(buffer[:])
	if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("connection did not disconnect: %v", err)
	}
}

func gateTestSetup(t *testing.T, grace time.Duration) (*TCPGate, *testRevocationFeed, testPermitIssuer, testBusinessRPC) {
	t.Helper()
	state, feed := startTestRevocations(t, grace)
	issuer := makeTestPermitIssuer(t)
	gate, err := NewTCPGate(state, issuer.keys, "service", "127.0.0.1:44999")
	if err != nil {
		t.Fatal(err)
	}
	return gate, feed, issuer, makeTestBusinessRPC("DEV-A", 2)
}

func TestTCPGateDeviceIsolationPoPAndIndependentSources(t *testing.T) {
	gate, feed, issuer, visitor := gateTestSetup(t, 5*time.Second)
	now := time.Now().Unix()
	permit := issuer.issue(t, visitor.identity(), "permit1", "source1", "provider", "service", "0", now+20, now+40)
	other := issuer.issue(t, visitor.identity(), "permit2", "source2", "provider", "service", "0", now+20, now+40)
	expectCursor(t, feed.pulling, 0)
	if err := proveToGate(t.Context(), pipeGate(t, gate), visitor, permit, "provider", "service", nil); err == nil {
		t.Fatal("cold Gate opened before first trusted batch")
	}
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)

	for _, scope := range []struct {
		protocol string
		port     uint32
	}{{"UDP", issuer.port}, {"TCP", issuer.port + 1}} {
		denied := issuer
		denied.protocol, denied.port = scope.protocol, scope.port
		token := denied.issue(t, visitor.identity(), "wrong-scope", "source1", "provider", "service", "0", now+20, now+40)
		if err := proveToGate(t.Context(), pipeGate(t, gate), visitor, token, "provider", "service", nil); err == nil {
			t.Fatalf("TCP accepted %+v", scope)
		}
	}
	visitorB := makeTestBusinessRPC("DEV-B", 4)
	if err := proveToGate(t.Context(), pipeGate(t, gate), visitorB, permit, "provider", "service", nil); err == nil {
		t.Fatal("the other device used A's Permit")
	}
	first := pipeGate(t, gate)
	var nonce [32]byte
	if _, err := io.ReadFull(first, nonce[:]); err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(visitor.key, tcpPoPMessage("provider", "service", s2Base64(nonce[:]), s2Digest([]byte(permit))))
	if err := writeGateProof(first, permit, signature); err != nil {
		t.Fatal(err)
	}
	var ack [1]byte
	if _, err := io.ReadFull(first, ack[:]); err != nil || ack[0] != gateAllowed {
		t.Fatalf("A connection rejected: %v", err)
	}
	expectEcho(t, first)
	second := pipeGate(t, gate)
	expectGateOK(t, second, visitor, other)
	replay := pipeGate(t, gate)
	var fresh [32]byte
	if _, err := io.ReadFull(replay, fresh[:]); err != nil || fresh == nonce {
		t.Fatalf("fresh challenge: %v", err)
	}
	if err := writeGateProof(replay, permit, signature); err != nil {
		t.Fatal(err)
	}
	expectDisconnected(t, replay, time.Second)

	feed.pushes <- testRevocationReply{batch: revocationBatch("1", "1", &v1.S5RevocationEvent{Domain: "network", SourceKind: "direct_share", SourceId: "source1", Reason: v1.Reason_REASON_PERMIT_REVOKED, Seq: "1", PermitId: "permit1"})}
	expectDisconnected(t, first, time.Second)
	invalidated := pipeGate(t, gate)
	if err := proveToGate(t.Context(), invalidated, visitor, permit, "provider", "service", nil); err == nil {
		t.Fatal("invalidated Permit with a fresh proof accepted")
	}
	expectEcho(t, second)
	expectGateOK(t, pipeGate(t, gate), visitor, other)
	select {
	case cursor := <-feed.pulling:
		t.Fatalf("already covered Permit unexpectedly pulled at %d", cursor)
	default:
	}
}

func TestTCPGateHardExpiryIsAbsolute(t *testing.T) {
	gate, feed, issuer, visitor := gateTestSetup(t, 10*time.Second)
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	exp := time.Now().Unix() + 2
	hard := exp + 2
	permit := issuer.issue(t, visitor.identity(), "permit", "source", "provider", "service", "0", exp, hard)
	first := pipeGate(t, gate)
	expectGateOK(t, first, visitor, permit)
	time.Sleep(time.Until(time.Unix(exp, 0)))
	first.SetDeadline(time.Now().Add(time.Second))
	expectEcho(t, first)
	if err := proveToGate(t.Context(), pipeGate(t, gate), visitor, permit, "provider", "service", nil); err == nil {
		t.Fatal("expired short-term Permit admitted a new connection")
	}
	renewed := issuer.issue(t, visitor.identity(), "renewed", "source", "provider", "service", "0", hard, hard)
	reconnect := pipeGate(t, gate)
	expectGateOK(t, reconnect, visitor, renewed)
	expectDisconnected(t, first, 3*time.Second)
	expectDisconnected(t, reconnect, time.Second)
	if err := proveToGate(t.Context(), pipeGate(t, gate), visitor, renewed, "provider", "service", nil); err == nil {
		t.Fatal("reconnect extended hard_exp")
	}
}

func TestTCPGateRevocationProofExpiresAndRebuilds(t *testing.T) {
	const grace = 400 * time.Millisecond
	gate, feed, issuer, visitor := gateTestSetup(t, grace)
	now := time.Now().Unix()
	permit := issuer.issue(t, visitor.identity(), "permit", "source", "provider", "service", "1", now+20, now+40)
	feed.pulls <- testRevocationReply{batch: revocationBatch("1", "1")}
	expectCursor(t, feed.pulling, 0)
	expectCursor(t, feed.watching, 1)
	initial := pipeGate(t, gate)
	expectGateOK(t, initial, visitor, permit)

	feed.pushes <- testRevocationReply{err: io.EOF}
	expectCursor(t, feed.pulling, 1)
	feed.pulls <- testRevocationReply{batch: revocationBatch("2", "3")}
	expectCursor(t, feed.pulling, 2)
	if err := proveToGate(t.Context(), pipeGate(t, gate), visitor, permit, "provider", "service", nil); err == nil {
		t.Fatal("Gate serving a covered Permit while behind committed head")
	}
	expectDisconnected(t, initial, 2*grace)

	expectCursor(t, feed.pulling, 2)
	feed.pulls <- testRevocationReply{batch: revocationBatch("3", "3")}
	expectCursor(t, feed.watching, 3)
	active := pipeGate(t, gate)
	expectGateOK(t, active, visitor, permit)
	feed.pushes <- testRevocationReply{err: &HTTPError{Reason: v1.Reason_REASON_REVOCATION_CURSOR_INVALID.String()}}
	expectCursor(t, feed.pulling, 0)
	expectDisconnected(t, active, grace/2)
	if err := proveToGate(t.Context(), pipeGate(t, gate), visitor, permit, "provider", "service", nil); err == nil {
		t.Fatal("Gate used the invalidated cursor while rebuilding")
	}
}

func TestTCPGateNewPermitPullsToCommittedWaterline(t *testing.T) {
	gate, feed, issuer, visitor := gateTestSetup(t, 5*time.Second)
	feed.pulls <- testRevocationReply{batch: revocationBatch("1", "1")}
	expectCursor(t, feed.pulling, 0)
	expectCursor(t, feed.watching, 1)
	now := time.Now().Unix()
	permit := issuer.issue(t, visitor.identity(), "permit", "source", "provider", "service", "2", now+20, now+40)
	conn := pipeGate(t, gate)
	result := make(chan error, 1)
	go func() { result <- proveToGate(t.Context(), conn, visitor, permit, "provider", "service", nil) }()
	expectCursor(t, feed.pulling, 1)
	feed.pulls <- testRevocationReply{batch: revocationBatch("2", "3")}
	expectCursor(t, feed.pulling, 2)
	if err := <-result; err == nil {
		t.Fatal("Gate admitted a Permit when only its version was covered")
	}
	feed.pulls <- testRevocationReply{batch: revocationBatch("3", "3")}
	expectCursor(t, feed.watching, 3)
	expectGateOK(t, pipeGate(t, gate), visitor, permit)
}

func TestTCPGateSilentRevocationStreamClosesConnections(t *testing.T) {
	gate, feed, issuer, visitor := gateTestSetup(t, 400*time.Millisecond)
	now := time.Now().Unix()
	permit := issuer.issue(t, visitor.identity(), "permit", "source", "provider", "service", "0", now+20, now+40)
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	conn := pipeGate(t, gate)
	expectGateOK(t, conn, visitor, permit)
	expectDisconnected(t, conn, time.Second)
	if err := proveToGate(t.Context(), pipeGate(t, gate), visitor, permit, "provider", "service", nil); err == nil {
		t.Fatal("Gate accepted a connection after the last proof expired")
	}
}

func TestTCPGateLateRevocationFrameDoesNotRenewProof(t *testing.T) {
	const grace = 800 * time.Millisecond
	gate, feed, issuer, visitor := gateTestSetup(t, grace)
	now := time.Now().Unix()
	permit := issuer.issue(t, visitor.identity(), "permit", "source", "provider", "service", "0", now+20, now+40)
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	conn := pipeGate(t, gate)
	expectGateOK(t, conn, visitor, permit)

	state := gate.state.(*RevocationSync)
	state.mu.Lock()
	deadline, changed := state.proofUntil, state.changed
	state.mu.Unlock()
	time.Sleep(grace / 4)
	feed.pushes <- testRevocationReply{batch: revocationBatch("1", "1")}
	select {
	case <-changed:
	case <-time.After(grace / 4):
		t.Fatal("delayed revocation frame was not applied")
	}
	state.mu.Lock()
	scanned, renewed := state.cursor, state.proofUntil
	state.mu.Unlock()
	if scanned != 1 || !renewed.Equal(deadline) {
		t.Fatalf("push scanned through %d and changed proof deadline from %v to %v", scanned, deadline, renewed)
	}
	expectCursor(t, feed.pulling, 0)
	expectCursor(t, feed.pulling, 1)
	expectDisconnected(t, conn, time.Until(deadline)+grace/8)
	if err := proveToGate(t.Context(), pipeGate(t, gate), visitor, permit, "provider", "service", nil); err == nil {
		t.Fatal("Gate accepted a connection using the delayed frame")
	}
	feed.pulls <- testRevocationReply{batch: revocationBatch("1", "1")}
	expectCursor(t, feed.watching, 1)
	expectGateOK(t, pipeGate(t, gate), visitor, permit)
}

func TestTCPGateSlowRevocationPullUsesRequestTime(t *testing.T) {
	const grace = 800 * time.Millisecond
	state, feed := startTestRevocations(t, grace)
	expectCursor(t, feed.pulling, 0)
	latestRequestStart := time.Now()
	time.Sleep(grace / 4)
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	state.mu.Lock()
	deadline := state.proofUntil
	state.mu.Unlock()
	if !deadline.After(time.Now()) || deadline.After(latestRequestStart.Add(grace)) {
		t.Fatalf("slow pull proof deadline %v exceeds its request budget", deadline)
	}
}

func TestTCPGateInvalidBatchAtomicallyClosesAdmission(t *testing.T) {
	gate, feed, issuer, visitor := gateTestSetup(t, 10*time.Second)
	now := time.Now().Unix()
	permit := issuer.issue(t, visitor.identity(), "permit", "source", "provider", "service", "0", now+20, now+40)
	feed.pulls <- testRevocationReply{batch: revocationBatch("1", "1")}
	expectCursor(t, feed.watching, 1)
	conn := pipeGate(t, gate)
	expectGateOK(t, conn, visitor, permit)
	if err := gate.state.(*RevocationSync).ApplyBatch(RevocationBatch{ScannedThrough: 2, Head: 2, Events: []RevocationEvent{{Cursor: 2, PermitID: "unrelated"}, {Cursor: 1, PermitID: "out-of-order"}}}); !errors.Is(err, errInvalidSyncBatch) {
		t.Fatalf("invalid event order: %v", err)
	}
	if err := proveToGate(t.Context(), pipeGate(t, gate), visitor, permit, "provider", "service", nil); err == nil {
		t.Fatal("Gate admitted a connection after detecting the invalid batch")
	}
	expectDisconnected(t, conn, time.Second)
}

func TestTCPGateFrozenProviderImmediatelyClosesConnections(t *testing.T) {
	gate, feed, issuer, visitor := gateTestSetup(t, 10*time.Second)
	now := time.Now().Unix()
	permit := issuer.issue(t, visitor.identity(), "permit", "source", "provider", "service", "0", now+20, now+40)
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	conn := pipeGate(t, gate)
	expectGateOK(t, conn, visitor, permit)
	feed.pushes <- testRevocationReply{err: &HTTPError{Reason: v1.Reason_REASON_ACCOUNT_KEY_FROZEN.String()}}
	expectDisconnected(t, conn, time.Second)
	if err := proveToGate(t.Context(), pipeGate(t, gate), visitor, permit, "provider", "service", nil); err == nil {
		t.Fatal("frozen Provider continued to accept connections")
	}
}

func TestTCPGateEasyTierProofMustBindBothNonces(t *testing.T) {
	gate, feed, issuer, signer := gateTestSetup(t, 5*time.Second)
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	now := time.Now().Unix()
	permit := issuer.issue(t, signer.identity(), "permit", "source", "provider", "service", "0", now+20, now+40)
	key := s2Nonce()
	genuine := pipeGate(t, gate, key[:])
	if err := proveToGate(t.Context(), genuine, signer, permit, "provider", "service", key[:]); err != nil {
		t.Fatal(err)
	}
	expectEcho(t, genuine)
	for _, proof := range [][]byte{make([]byte, 32), gateOverlayProof(key[:], [32]byte{7}, [32]byte{8}, "provider", "service")} {
		left, right := net.Pipe()
		left.SetDeadline(time.Now().Add(time.Second))
		right.SetDeadline(time.Now().Add(time.Second))
		go func() {
			defer right.Close()
			nonce := [32]byte{7}
			_, _ = right.Write(nonce[:])
			var visitorNonce [32]byte
			if _, err := io.ReadFull(right, visitorNonce[:]); err != nil {
				return
			}
			_, _ = right.Write(proof)
		}()
		signer.onSign = func() { t.Error("untrusted Gate reached the PoP signer") }
		err := proveToGate(t.Context(), left, signer, permit, "provider", "service", key[:])
		left.Close()
		if err == nil {
			t.Fatal("forged or replayed EasyTier acknowledgement accepted")
		}
	}
}

func TestGatePinnedTLSOnlyAcceptsDiscoveredPublicKey(t *testing.T) {
	certificate, err := NewGateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := GateTLSFingerprint(certificate)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		pin string
		ok  bool
	}{{fingerprint, true}, {s2Digest([]byte("wrong key")), false}} {
		config, err := pinnedGateTLS(test.pin)
		if err != nil {
			t.Fatal(err)
		}
		left, right := net.Pipe()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		left.SetDeadline(time.Now().Add(time.Second))
		right.SetDeadline(time.Now().Add(time.Second))
		go func() {
			defer right.Close()
			_ = tls.Server(right, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS13}).HandshakeContext(ctx)
		}()
		client := tls.Client(left, config)
		err = client.HandshakeContext(ctx)
		left.Close()
		cancel()
		if (err == nil) != test.ok || (test.ok && client.ConnectionState().Version != tls.VersionTLS13) {
			t.Fatalf("unexpected pinned TLS handshake: %v", err)
		}
	}
}

func testListenLoopback(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("loopback listener unavailable: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return listener
}

func startTestEcho(t *testing.T) net.Listener {
	t.Helper()
	listener := testListenLoopback(t)
	serveTestEcho(t, listener)
	return listener
}

func serveTestEcho(t *testing.T, listener net.Listener) {
	go func() {
		_ = serveTCP(t.Context(), listener, func() { listener.Close() }, func(_ context.Context, conn net.Conn) {
			_, _ = io.Copy(conn, conn)
		})
	}()

}

func TestS2VisitorProxyDirectLoopback(t *testing.T) {
	target, listener := startTestEcho(t), testListenLoopback(t)
	gate, feed, issuer, rpc := gateTestSetup(t, 10*time.Second)
	gate.target = target.Addr().String()
	issuer.port = uint32(target.Addr().(*net.TCPAddr).Port)
	certificate, err := NewGateCertificate()
	if err != nil {
		t.Fatal(err)
	}
	pin, err := GateTLSFingerprint(certificate)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if err := gate.ServeDirect(t.Context(), listener, certificate); err != nil {
			t.Error(err)
		}
	}()
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	now := time.Now().Unix()
	compact := issuer.issue(t, rpc.identity(), "permit", "source", "provider", "service", "0", now+10, now+20)
	var wrongPin atomic.Bool
	client := testVisitorClient(t, rpc, issuer, compact, func() *v1.ServiceEndpoints {
		fingerprint := pin
		if wrongPin.Load() {
			fingerprint = s2Digest([]byte("unrelated key"))
		}
		return &v1.ServiceEndpoints{Direct: &v1.DirectServiceEndpoint{GateAddress: listener.Addr().String(), TlsSpkiSha256: fingerprint}}
	})
	for _, valid := range []bool{false, true} {
		wrongPin.Store(!valid)
		proxy, err := client.OpenVisitorProxy(t.Context(), "service", "grant", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { proxy.Close() })
		if proxy.HardExp().Unix() != now+20 || !loopbackEndpoint(proxy.Address()) {
			t.Fatalf("unexpected Visitor proxy endpoint: %s %v", proxy.Address(), proxy.HardExp())
		}
		conn, err := net.DialTimeout("tcp", proxy.Address(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if valid {
			expectEcho(t, conn)
			feed.pushes <- testRevocationReply{batch: revocationBatch("1", "1", &v1.S5RevocationEvent{Domain: "network", SourceKind: "direct_share", SourceId: "source", Reason: v1.Reason_REASON_PERMIT_REVOKED, Seq: "1", PermitId: "permit"})}
			expectDisconnected(t, conn, time.Second)
			if err := client.subscription.ApplyBatch(RevocationBatch{ScannedThrough: 1, Head: 1, Events: []RevocationEvent{{Cursor: 1, Domain: "network", SourceKind: "direct_share", SourceID: "source", GrantID: "grant", VisitorDeviceRef: "visitor", Reason: v1.Reason_REASON_GRANT_REVOKED}}}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-proxy.done:
			case <-time.After(time.Second):
				t.Fatal("revoked listener still open")
			}
		} else {
			expectDisconnected(t, conn, 3*time.Second)
		}
	}
}

func testVisitorClient(t *testing.T, rpc testBusinessRPC, issuer testPermitIssuer, compact string, endpoints func() *v1.ServiceEndpoints) *S2Client {
	return testVisitorPermits(t, rpc, issuer, func() string { return compact }, endpoints)
}

func testVisitorPermits(t *testing.T, rpc testBusinessRPC, issuer testPermitIssuer, compact func() string, endpoints func() *v1.ServiceEndpoints) *S2Client {
	t.Helper()
	client := newTestS2Client(t, rpc, visitorHandler(t, issuer, compact, endpoints))
	client.identity = rpc.identity()
	client.registration = &v1.RegisterDeviceResponse{Outcome: &v1.RegisterDeviceResponse_Device{
		Device: &v1.RegisteredDevice{DeviceRef: "visitor", Mxid: rpc.identity().MXID, DeviceId: rpc.id, DevicePub: rpc.identity().DevicePub},
	}}

	return client
}

func visitorHandler(t *testing.T, issuer testPermitIssuer, compact func() string, endpoints func() *v1.ServiceEndpoints) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/s5/revocations":
			testWriteProto(t, writer, &v1.S5ListRevocationsResponse{Batch: revocationBatch("0", "0")})
		case "/v1/s5/revocations/sse":
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.(http.Flusher).Flush()
			<-request.Context().Done()
		case "/v1/s2/services/service:discover":
			testWriteProto(t, writer, &v1.DiscoverServiceResponse{
				Service:   &v1.Service{ProviderDeviceRef: "provider", ResourceRef: "service"},
				Endpoints: endpoints(),
			})
		case "/v1/s2/permitSigningKeys":
			testWriteProto(t, writer, &v1.GetPermitSigningKeysResponse{
				Issuer: issuer.keys.issuer, Keys: []*v1.PermitSigningKey{{Kid: "key", Alg: "Ed25519", PublicKey: s2Base64(issuer.keys.keys["key"])}},
			})
		case "/v1/s2/permits":
			testWriteProto(t, writer, &v1.IssuePermitResponse{Permit: compact()})
		default:
			t.Errorf("unexpected request %s", request.RequestURI)
			writer.WriteHeader(http.StatusNotFound)
		}
	}
}

func TestS2VisitorProxyApprovedPort(t *testing.T) {
	target := startTestEcho(t)
	port := uint32(target.Addr().(*net.TCPAddr).Port)
	_, issuer, endpoints := directGate(t, &v1.ServiceAccess{Protocol: "TCP+UDP", Ports: []uint32{25565, port}})
	issuer.protocol, issuer.port, issuer.extraPorts = "TCP", port, nil
	rpc := makeTestBusinessRPC("DEV-A", 2)
	until := time.Now().Unix() + 60
	permit := issuer.issue(t, rpc.identity(), "permit", "source", "provider", "service", "0", until, until)
	client := testVisitorClient(t, rpc, issuer, permit, endpoints)
	if denied, err := client.DialVisitorService(t.Context(), "service", "grant", "UDP", uint16(port), nil); err == nil {
		denied.Close()
		t.Fatal("TCP-only grant admitted UDP")
	}
	proxy, err := client.OpenVisitorProxyForPort(t.Context(), "service", "grant", nil, uint16(port))
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	conn, err := net.DialTimeout("tcp", proxy.Address(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	expectEcho(t, conn)
}
