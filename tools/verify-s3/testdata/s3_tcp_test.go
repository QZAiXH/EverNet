package verifys2

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type departureScope struct {
	device, grant, space string
}

type departureObserver struct {
	wanted *atomic.Pointer[departureScope]
	match  *atomic.Uint64
	http.ResponseWriter
	wire      bytes.Buffer
	stream    bool
	eventTime *atomic.Int64
	through   *atomic.Uint64
}

func (observer *departureObserver) Unwrap() http.ResponseWriter { return observer.ResponseWriter }

func (observer *departureObserver) Write(data []byte) (int, error) {
	observer.wire.Write(data)
	if observer.stream {
		for bytes.Contains(observer.wire.Bytes(), []byte("\n")) {
			line, _ := observer.wire.ReadString('\n')
			if payload, ok := strings.CutPrefix(line, "data:"); ok {
				var response v1.S5WatchRevocationsResponse
				if protojson.Unmarshal([]byte(payload), &response) == nil {
					observer.observe(response.Batch)
				}
			}
		}
	} else {
		var response v1.S5ListRevocationsResponse
		if protojson.Unmarshal(observer.wire.Bytes(), &response) == nil {
			observer.observe(response.Batch)
		}
	}
	return observer.ResponseWriter.Write(data)
}

func (observer *departureObserver) observe(batch *v1.S5RevocationBatch) {
	if batch == nil || batch.HeadCursor != batch.ScannedThroughCursor {
		return
	}
	cursor, err := strconv.ParseUint(batch.HeadCursor, 10, 64)
	if err != nil {
		return
	}
	observer.through.Store(cursor)
	scope := observer.wanted.Load()
	if scope == nil {
		return
	}
	for _, event := range batch.Events {
		if event.Domain == "network" && event.SourceKind == "space_service" &&
			event.DeviceRef == scope.device && event.GrantId == scope.grant && event.SpaceId == scope.space &&
			event.Reason == v1.Reason_REASON_SPACE_MEMBERSHIP_REVOKED {
			seq, err := strconv.ParseUint(event.Seq, 10, 64)
			if err == nil && seq > 0 && seq <= cursor {
				observer.match.Store(seq)
				observer.eventTime.CompareAndSwap(0, time.Now().UnixNano())
			}
		}
	}
}

func s3Signed(t *testing.T, ctx context.Context, origin string, signer *deviceSigner, method, path string, body []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, origin+path, bytes.NewReader(body))
	require(t, "construct signed request", err)
	now, nonce := time.Now().Unix(), encode(randomBytes(32))
	signature, err := signer.sign(map[string]any{
		"purpose": "control_request", "aud": origin, "method": method, "path_and_query": path,
		"body_sha256": digest(body), "timestamp": now, "nonce": nonce,
	})
	require(t, "sign request", err)
	req.Header.Set("Authorization", "EverNet-S2 "+strings.Join([]string{
		text(signer.MXID), text(signer.ID), strconv.FormatInt(now, 10), nonce, signature,
	}, "."))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func s3HTTP(t *testing.T, req *http.Request) []byte {
	t.Helper()
	reply, err := http.DefaultClient.Do(req)
	require(t, "send control request", err)
	defer reply.Body.Close()
	if reply.StatusCode != 200 {
		t.Fatalf("%s returned %d", req.URL.Path, reply.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(reply.Body, 65537))
	require(t, "read control reply", err)
	if len(data) > 65536 {
		t.Fatal("response exceeded the fixture limit")
	}
	return data
}

func checkDepartureFrames(t *testing.T, ctx context.Context, origin string, signer *deviceSigner) {
	t.Helper()
	request := func(suffix string) *http.Request {
		return s3Signed(t, ctx, origin, signer, http.MethodGet, "/v1/s5/revocations"+suffix+"?afterCursor=0", nil)
	}
	pull := new(v1.S5ListRevocationsResponse)
	require(t, "decode REST type", protojson.Unmarshal(s3HTTP(t, request("")), pull))
	batch := pull.GetBatch()
	if len(batch.GetEvents()) == 0 || batch.GetScannedThroughCursor() != batch.GetHeadCursor() {
		t.Fatal("REST did not reach the committed departure")
	}
	sse := request("/sse")
	sse.Header.Set("Accept", "text/event-stream, application/protojson")
	stream, err := http.DefaultClient.Do(sse)
	require(t, "subscribe to SSE", err)
	defer stream.Body.Close()
	scanner := bufio.NewScanner(stream.Body)
	var frame v1.S5WatchRevocationsResponse
	for scanner.Scan() {
		if data, found := strings.CutPrefix(scanner.Text(), "data:"); found {
			require(t, "decode SSE type", protojson.Unmarshal([]byte(data), &frame))
			break
		}
	}
	if !proto.Equal(batch, frame.Batch) {
		t.Fatal("SSE and REST disagree")
	}
	ws := request("/ws")
	conn, response, err := websocket.DefaultDialer.DialContext(ctx, "wss"+strings.TrimPrefix(ws.URL.String(), "https"), ws.Header)
	if response != nil {
		_ = response.Body.Close()
	}
	require(t, "subscribe to WebSocket", err)
	defer conn.Close()
	require(t, "bound WS read", conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	read := func() *v1.S5WatchRevocationsWebSocketResponse {
		_, raw, readErr := conn.ReadMessage()
		require(t, "read WS frame", readErr)
		result, decodeErr := v1.DecodeS5WatchRevocationsWebSocketResponse(raw)
		require(t, "decode WS type", decodeErr)
		return result
	}
	if !proto.Equal(batch, read().GetBatch()) {
		t.Fatal("WS and REST disagree")
	}
	require(t, "request error frame", conn.WriteMessage(websocket.TextMessage, []byte("{}")))
	if read().GetError().GetReason() != v1.Reason_REASON_INVALID_REQUEST.String() {
		t.Fatal("decoder did not recognize stream error")
	}
}

func TestS3DepartureTCP(t *testing.T) {
	if !*enabled {
		t.Skip("requires the isolated verify-s2 stack")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	t.Cleanup(cancel)
	listener := listenTCP(t)
	origin := "https://" + listener.Addr().String()
	stack, matrix := startStack(t, ctx, *serverDir, *image, origin)
	target, err := url.Parse(stack.endpoint(t, ctx, "control-plane", "8080"))
	require(t, "control endpoint", err)
	upstream := httputil.NewSingleHostReverseProxy(target)
	upstream.FlushInterval = -1
	push, disconnect := context.WithCancel(ctx)
	t.Cleanup(disconnect)
	var offline, invalidate atomic.Bool
	var lastPull, pushed, pulled atomic.Int64
	var pushCursor, pullCursor, pushMatch, pullMatch atomic.Uint64
	var wanted atomic.Pointer[departureScope]
	relay := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/s5/revocations/sse":
			if push.Err() != nil {
				writer.WriteHeader(503)
				return
			}
			stream, stop := context.WithCancel(request.Context())
			defer stop()
			unsubscribe := context.AfterFunc(push, stop)
			defer unsubscribe()
			request = request.WithContext(stream)
			writer = &departureObserver{ResponseWriter: writer, stream: true, eventTime: &pushed, through: &pushCursor, wanted: &wanted, match: &pushMatch}
		case "/v1/s5/revocations":
			if offline.Load() {
				writer.WriteHeader(503)
				return
			}
			if request.URL.Query().Get("limit") == "100" {
				if invalidate.Load() {
					writer.Header().Set("Content-Type", "application/json")
					writer.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(writer, `{"code":400,"reason":"REASON_REVOCATION_CURSOR_INVALID","message":"invalid cursor"}`)
					return
				}
				observer := &departureObserver{ResponseWriter: writer, eventTime: &pulled, through: &pullCursor, wanted: &wanted, match: &pullMatch}
				writer = observer
				defer func() {
					var reply v1.S5ListRevocationsResponse
					if protojson.Unmarshal(observer.wire.Bytes(), &reply) == nil && reply.Batch != nil &&
						reply.Batch.ScannedThroughCursor == reply.Batch.HeadCursor {
						lastPull.Store(time.Now().UnixNano())
					}
				}()
			}
		}
		upstream.ServeHTTP(writer, request)
	}))
	t.Cleanup(relay.Close)
	serveControlTLS(t, listener, relay.URL)
	provider := matrix.register(t, ctx, "s3provider", "PROVIDER")
	visitor := matrix.register(t, ctx, "s3visitor", "VISITOR")
	roots := make(map[string]string)
	for _, account := range []*device{provider, visitor} {
		matrix.uploadDevice(t, ctx, account)
		roots[account.MXID] = matrix.crossSign(t, ctx, account)
	}
	owner := &deviceSigner{device: *provider}
	guest := &deviceSigner{device: *visitor}
	test := &scenario{t: t, ctx: ctx, provider: newClient(t, origin, owner), a: newClient(t, origin, guest), aSigner: guest}
	ref := register(t, ctx, test.provider).GetDevice().GetDeviceRef()
	test.aRef = register(t, ctx, test.a).GetDevice().GetDeviceRef()
	test.path, test.resource = startDataPath(t, ctx, "direct", "", test.provider, ref, func(endpoints *v1.ServiceEndpoints, port uint32) string {
		test.access = &v1.ServiceAccess{Protocol: "TCP", Ports: []uint32{port}}
		reply, publishErr := test.provider.PublishService(ctx, &v1.PublishServiceRequest{Access: test.access, Name: "S3 TCP", Endpoints: endpoints})
		require(t, "publish service", publishErr)
		return reply.GetService().GetResourceRef()
	})
	direct := test.request(test.a, test.source(deviceScope(test.aRef)))
	test.approve(direct, deadlineAfter(3*time.Minute))
	// Hold the Permit fixed and observe provider-side closure independently of visitor sync.
	dial, release := test.path.gateDialer(t, ctx)
	defer release()
	challenge := func(token string) net.Conn {
		t.Helper()
		conn, err := dial(ctx)
		require(t, "dial direct Gate", err)
		t.Cleanup(func() { _ = conn.Close() })
		require(t, "bound Gate proof", conn.SetDeadline(time.Now().Add(tcpWait)))
		test.path.sendGateProof(t, conn, guest, token, test.resource)
		return conn
	}
	open := func(grant string) (net.Conn, string) {
		t.Helper()
		token, err := test.a.IssuePermit(ctx, grant)
		require(t, "issue TCP Permit", err)
		conn := challenge(token)
		var status [1]byte
		_, err = io.ReadFull(conn, status[:])
		require(t, "read Gate admission", err)
		if status[0] != 1 {
			t.Fatal("Gate rejected valid Permit")
		}
		require(t, "TCP echo", echo(conn))
		return conn, token
	}
	deny := func(token string) {
		t.Helper()
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			t.Fatal("malformed Permit")
		}
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		require(t, "decode prior Permit", err)
		var claims v1.PermitClaims
		require(t, "read prior Permit lifetime", json.Unmarshal(raw, &claims))
		before := test.path.target.accepted.Load()
		conn := challenge(token)
		expectClose(t, conn, time.Now().Add(tcpWait))
		if time.Now().Unix() >= claims.Exp {
			t.Fatal("prior Permit expired before denial")
		}
		if test.path.target.accepted.Load() != before {
			t.Fatal("denied Permit reached target")
		}
	}
	alive, independent := open(direct)
	var prior []string
	var revokedGrant string
	for _, mode := range []string{"push", "pull"} {
		space, createErr := test.provider.CreateSpace(ctx, &v1.CreateSpaceRequest{Name: mode})
		require(t, "create space", createErr)
		id := space.GetSpace().GetSpaceId()
		invite, inviteErr := test.provider.CreateSpaceInvite(ctx, id, &v1.SpaceInviteOptions{})
		require(t, "create invite", inviteErr)
		_, joinErr := test.a.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: invite.Code})
		require(t, "join space", joinErr)
		grant := test.request(test.a, test.source(&v1.SourceScope{Scope: &v1.SourceScope_SpaceId{SpaceId: id}}))
		revokedGrant = grant
		test.approve(grant, deadlineAfter(2*time.Minute))
		flow, original := open(grant)
		gateFlow := test.path.observed.latest.Load()
		if gateFlow == nil || gateFlow.closed.Load() != 0 {
			t.Fatal("missing active Gate flow")
		}
		verifyOrdinaryTCP(t, ctx, matrix, origin, id, owner, guest, roots, func() {
			require(t, "space flow after ordinary exit", echo(flow))
			require(t, "independent flow after ordinary exit", echo(alive))
		})
		wanted.Store(&departureScope{device: test.aRef, grant: grant, space: id})
		path := "/v1/s2/spaces/" + id
		var members struct {
			Members []struct{ Mxid, MembershipID string }
		}
		require(t, "list memberships", json.Unmarshal(s3HTTP(t, s3Signed(t, ctx, origin, guest, http.MethodGet, path+"/members", nil)), &members))
		var generation string
		for _, member := range members.Members {
			if member.Mxid == guest.MXID {
				generation = member.MembershipID
			}
		}
		if generation == "" {
			t.Fatal("membership generation missing")
		}
		if mode == "pull" {
			pulled.Store(0)
			pullMatch.Store(0)
			disconnect()
		} else {
			offline.Store(true)
		}
		before := time.Now()
		body, marshalErr := json.Marshal(map[string]string{"membershipId": generation})
		require(t, "encode leave", marshalErr)
		s3HTTP(t, s3Signed(t, ctx, origin, guest, http.MethodPost, path+":leave", body))
		ack := time.Now()
		closed := expectClose(t, flow, before.Add(revocationBudget))
		_ = flow.Close()
		delivered := time.Unix(0, pulled.Load())
		if mode == "push" {
			offline.Store(false)
			delivered = time.Unix(0, pushed.Load())
			if pushCursor.Load() == 0 {
				t.Fatal("SSE did not deliver a committed departure")
			}
			checkDepartureFrames(t, ctx, origin, owner)
		} else {
			eventually(t, ctx, time.Second, "REST recovery", func() error {
				if lastPull.Load() < before.UnixNano() || pullCursor.Load() <= pushCursor.Load() {
					return errors.New("REST did not advance past the first departure")
				}
				return nil
			})
		}
		if delivered.Before(before) || delivered.After(closed) {
			t.Fatalf("%s did not deliver the matching revocation before closure", mode)
		}
		gateClose := time.Unix(0, gateFlow.closed.Load())
		cursor, scanned := pullMatch.Load(), pullCursor.Load()
		if mode == "push" {
			cursor, scanned = pushMatch.Load(), pushCursor.Load()
		}
		if cursor == 0 || cursor > scanned || gateClose.Before(delivered) || gateClose.After(closed) {
			t.Fatal("Gate closure outside matching delivery and peer disconnect")
		}
		t.Logf("%s commit start=%s ack=%s batch=%s Gate close=%s peer close=%s cursor=%d scanned=%d head=%d",
			mode, before.Format(time.RFC3339Nano), ack.Format(time.RFC3339Nano), delivered.Format(time.RFC3339Nano),
			gateClose.Format(time.RFC3339Nano), closed.Format(time.RFC3339Nano), cursor, scanned, scanned)
		deny(original)
		prior = append(prior, original)
		require(t, "independent TCP flow", echo(alive))
		_, issueErr := test.a.IssuePermit(ctx, grant)
		reason(t, "old Grant cannot renew", issueErr, v1.Reason_REASON_GRANT_REVOKED)
		t.Logf("%s commit acknowledged=%s batch forwarded=%s Gate applied by peer close=%s", mode,
			ack.Format(time.RFC3339Nano), delivered.Format(time.RFC3339Nano), closed.Format(time.RFC3339Nano))
	}
	short := test.request(test.a, test.source(deviceScope(test.aRef)))
	hardExp := deadlineAfter(12 * time.Second)
	test.approve(short, hardExp)
	shortFlow, _ := open(short)
	defer shortFlow.Close()
	offline.Store(true)
	require(t, "independent flow at last proof", echo(alive))
	expired := expectClose(t, shortFlow, hardExp.Add(time.Second))
	if expired.Before(hardExp.Add(-time.Second)) {
		t.Fatal("short flow disconnected before hard_exp")
	}
	last := time.Unix(0, lastPull.Load())
	require(t, "long-lived flow after earlier hard_exp", echo(alive))
	closed := expectClose(t, alive, last.Add(30*time.Second))
	if closed.Sub(last) < 29*time.Second {
		t.Fatalf("premature proof expiry: %s", closed.Sub(last))
	}
	deny(independent)
	recoverGate := func() net.Conn {
		t.Helper()
		resume := time.Now()
		offline.Store(false)
		invalidate.Store(false)
		eventually(t, ctx, revocationBudget, "fresh REST catch-up", func() error {
			if lastPull.Load() <= resume.UnixNano() || pullCursor.Load() < pullMatch.Load() {
				return errors.New("missing REST proof")
			}
			return nil
		})
		conn, _ := open(direct)
		return conn
	}
	recovered := recoverGate()
	for _, token := range prior {
		deny(token)
		require(t, "independent flow after prior Permit rejection", echo(recovered))
	}
	t.Logf("recovery REST watermark=%d denied prior Permits=%d using fresh challenges independent stream echo=true", pullCursor.Load(), len(prior))
	_, issueErr := test.a.IssuePermit(ctx, revokedGrant)
	reason(t, "recovery did not resurrect departure", issueErr, v1.Reason_REASON_GRANT_REVOKED)
	invalidate.Store(true)
	expectClose(t, recovered, time.Now().Add(revocationBudget))
	_ = recovered.Close()
	rotated := recoverGate()
	defer rotated.Close()
	matrix.crossSign(t, ctx, visitor)
	expectClose(t, rotated, time.Now().Add(revocationBudget))
	_, issueErr = test.a.IssuePermit(ctx, direct)
	reason(t, "REST refreshed a silent visitor", issueErr, v1.Reason_REASON_ACCOUNT_KEY_FROZEN)
	t.Logf("last REST proof=%s hard_exp flow closed=%s all flows closed=%s invalid cursor and silent rotation disconnected",
		last.Format(time.RFC3339Nano), expired.Format(time.RFC3339Nano), closed.Format(time.RFC3339Nano))
}
