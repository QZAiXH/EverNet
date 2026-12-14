package verifys3

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type matrixWrite struct {
	token, path, event, generation string
	body                           []byte
	native                         nativePayload
	admission                      object
	paused                         bool
	acceptedAt                     int
}

type matrixTap struct {
	origin        string
	globalOffline func() bool
	mu            sync.Mutex
	writes        []matrixWrite
	seen          map[string]map[string]bool
	received      map[string]map[string]map[string]object
	redactions    map[[3]string]bool
	invites       map[string]map[string]int
	keyRequests   map[string]map[string]bool
	holdBackup    map[string]bool
	heldBackup    map[string]int
	backupReads   map[[4]string]int
	admissions    map[[2]string][]object
	nativeViews   map[[2]string]object
	denySignature map[string]bool
	signatures    map[string][]int
	trustReadback map[[2]string][]int
	contexts      map[[3]string]int
	blocked       map[string]bool
	acked         map[string]bool
	drop          map[string]bool
	hold          map[string]bool
	held          map[string]int
	reconcile     map[string]bool
	reconciledHit map[string]int
	confirmedTxn  map[[3]string]object
	users         map[string]string
	registered    map[string]bool
	confirmed     map[string]bool
	offlineKeys   map[[2]string]bool
	recoveredKeys map[[2]string]bool
	sends         map[[2]string]bool
	sendPauses    map[[2]string]*nativeSendPause
	messageKeys   map[[2]string]bool
	faultHits     map[string]int
	faultScopes   map[[3]string]bool
	bad           int
}

type writeContextKey struct{}

var errDroppedMatrixReply = errors.New("isolated response loss after Matrix entry receipt")

func newMatrixTap(t *testing.T, upstream string, globalOffline func() bool) (*matrixTap, *http.Server) {
	t.Helper()
	target, err := url.Parse(upstream)
	require(t, "parse Matrix entry address", err)
	tap := &matrixTap{
		seen: make(map[string]map[string]bool), blocked: make(map[string]bool), acked: make(map[string]bool),
		received:      make(map[string]map[string]map[string]object),
		redactions:    make(map[[3]string]bool),
		invites:       make(map[string]map[string]int),
		keyRequests:   make(map[string]map[string]bool),
		holdBackup:    make(map[string]bool),
		heldBackup:    make(map[string]int),
		backupReads:   make(map[[4]string]int),
		admissions:    make(map[[2]string][]object),
		denySignature: make(map[string]bool),
		signatures:    make(map[string][]int),
		trustReadback: make(map[[2]string][]int),
		contexts:      make(map[[3]string]int),
		drop:          make(map[string]bool), hold: make(map[string]bool), held: make(map[string]int),
		reconcile: make(map[string]bool), reconciledHit: make(map[string]int),
		confirmedTxn: make(map[[3]string]object),
		users:        make(map[string]string), sends: make(map[[2]string]bool), messageKeys: make(map[[2]string]bool), globalOffline: globalOffline,
		registered: make(map[string]bool), confirmed: make(map[string]bool),
		offlineKeys: make(map[[2]string]bool), recoveredKeys: make(map[[2]string]bool),
		faultHits: make(map[string]int), faultScopes: make(map[[3]string]bool),
	}
	if globalOffline != nil {
		tap.nativeViews = make(map[[2]string]object)
		tap.sendPauses = make(map[[2]string]*nativeSendPause)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	direct := proxy.Director
	proxy.Director = func(request *http.Request) {
		direct(request)
		request.Header.Set("Accept-Encoding", "identity")
	}
	transport := &http.Transport{ResponseHeaderTimeout: 70 * time.Second}
	t.Cleanup(transport.CloseIdleConnections)
	proxy.Transport, proxy.ModifyResponse = transport, tap.response
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	proxy.ErrorHandler = func(writer http.ResponseWriter, request *http.Request, err error) {
		tap.recordAdmission(request, nil)
		if errors.Is(err, errDroppedMatrixReply) {
			panic(http.ErrAbortHandler)
		}
		matrixUnavailable(writer, http.StatusBadGateway)
	}
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		token := strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
		path := request.URL.Path
		departure := false
		if request.Method == http.MethodPost && (strings.HasSuffix(path, "/leave") || strings.HasSuffix(path, "/kick")) {
			body, err := io.ReadAll(io.LimitReader(request.Body, 16<<10))
			_ = request.Body.Close()
			if err != nil || len(body) == 16<<10 {
				matrixUnavailable(writer, http.StatusBadRequest)
				return
			}
			var payload object
			departure = json.Unmarshal(body, &payload) == nil && text(payload["org.evernet.departure_id"]) != ""
			request.Body = io.NopCloser(bytes.NewReader(body))
		}
		tap.mu.Lock()
		if strings.Contains(path, "/presence/") || strings.Contains(path, "/typing/") ||
			strings.Contains(path, "/receipt/m.read/") ||
			strings.HasSuffix(path, "/sync") && !slices.Equal(request.URL.Query()["set_presence"], []string{"offline"}) {
			tap.bad++
		}
		offline := tap.blocked[token] || (tap.globalOffline != nil && tap.globalOffline())
		held := departure && tap.hold[path]
		if held {
			tap.held[path]++
		}
		reconcileID := filepath.Base(path)
		heldReconcile := request.Method == http.MethodGet && strings.Contains(path, "/transactions/") && tap.reconcile[reconcileID]
		if heldReconcile {
			tap.reconciledHit[reconcileID]++
		}
		heldBackup := request.Method == http.MethodGet && path == "/_matrix/client/v3/room_keys/keys" && tap.holdBackup[token]
		if heldBackup {
			tap.heldBackup[token]++
		}
		send := request.Method == http.MethodPut && (strings.Contains(path, "/send/m.room.encrypted/") || strings.Contains(path, "/redact/"))
		toDevice := request.Method == http.MethodPut && strings.Contains(path, "/sendToDevice/m.room.encrypted/")
		segments := strings.Split(path, "/")
		var sendScope [2]string
		paused := false
		if send && len(segments) == 9 {
			sendScope = [2]string{tap.users[token], segments[5]}
			paused = tap.sends[sendScope]
		}
		var pause *nativeSendPause
		pausedKeys := toDevice && tap.messageKeys[[2]string{tap.users[token], request.URL.Query().Get("evernet_room_id")}]
		denySignature := request.Method == http.MethodPost && strings.HasSuffix(path, "/keys/signatures/upload") && tap.denySignature[token]
		switch {
		case offline:
			tap.faultHits["offline"]++
			if path == "/health" {
				tap.faultHits["offline-health"]++
				for scope := range tap.messageKeys {
					tap.offlineKeys[scope] = true
				}
			}
		case denySignature:
			tap.faultHits["signature"]++
		case held:
			tap.faultHits["pause-departures"]++
			if len(segments) == 7 {
				tap.faultScopes[[3]string{"pause-departures", "", segments[5]}] = true
			}
		case paused:
			tap.faultHits["pause-send"]++
			tap.faultScopes[[3]string{"pause-send", tap.users[token], segments[5]}] = true
			if path == "/_matrix/client/v3/rooms/"+segments[5]+"/send/m.room.encrypted/"+pausedSendTxn {
				pause = tap.sendPauses[sendScope]
			}
		case pausedKeys:
			tap.faultHits["pause-message-keys"]++
			tap.faultScopes[[3]string{"pause-message-keys", tap.users[token], request.URL.Query().Get("evernet_room_id")}] = true
		}
		tap.mu.Unlock()
		if denySignature {
			matrixUnavailable(writer, http.StatusForbidden)
			return
		}
		if offline || held || heldReconcile || heldBackup {
			tap.recordAdmission(request, nil)
			matrixUnavailable(writer, http.StatusServiceUnavailable)
			return
		}
		if request.Method == http.MethodPost && strings.HasSuffix(path, "/read_markers") {
			body, err := io.ReadAll(io.LimitReader(request.Body, 4096))
			_ = request.Body.Close()
			if err != nil || len(body) == 4096 || !privateMarkerJSON(body) {
				tap.mu.Lock()
				tap.bad++
				tap.mu.Unlock()
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
		}
		if send || toDevice {
			body, err := io.ReadAll(io.LimitReader(request.Body, 1<<20))
			_ = request.Body.Close()
			if err != nil || len(body) == 1<<20 {
				http.Error(writer, "", http.StatusBadRequest)
				return
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
			write := matrixWrite{token: token, path: request.URL.RequestURI(), body: body, paused: paused || pausedKeys,
				generation: request.Header.Get("EverNet-Room-Generation")}
			if tap.nativeViews != nil {
				write.captureNativePayload(toDevice)
			}
			room := request.URL.Query().Get("evernet_room_id")
			if send && len(segments) == 9 {
				room = segments[5]
			}
			tap.mu.Lock()
			write.admission = tap.nativeViews[[2]string{token, room}]
			index := len(tap.writes)
			tap.writes = append(tap.writes, write)
			if pause != nil && pause == tap.sendPauses[sendScope] && !pause.hit &&
				write.generation != "" && write.native.session != (nativeDigest{}) {
				pause.hit = true
				close(pause.done)
			}
			tap.mu.Unlock()
			if write.paused {
				matrixUnavailable(writer, http.StatusServiceUnavailable)
				return
			}
			request = request.WithContext(context.WithValue(request.Context(), writeContextKey{}, index))
		}
		proxy.ServeHTTP(writer, request)
	})
	return tap, &http.Server{Handler: handler, ErrorLog: proxy.ErrorLog, ReadHeaderTimeout: 5 * time.Second}
}

func startTap(t *testing.T, upstream string, globalOffline func() bool) *matrixTap {
	t.Helper()
	tap, config := newMatrixTap(t, upstream, globalOffline)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require(t, "listen for isolated Matrix wire capture", err)
	server := &httptest.Server{Listener: listener, Config: config}
	server.Start()
	t.Cleanup(server.Close)
	tap.origin = server.URL
	return tap
}

func privateMarkerJSON(body []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool, 2)
	for decoder.More() {
		key, err := decoder.Token()
		name, _ := key.(string)
		if err != nil || seen[name] || (name != "m.read.private" && name != "m.fully_read") {
			return false
		}
		var event string
		if err := decoder.Decode(&event); err != nil || !strings.HasPrefix(event, "$") || len(event) < 2 {
			return false
		}
		seen[name] = true
	}
	last, err := decoder.Token()
	if err != nil || last != json.Delim('}') || len(seen) == 0 {
		return false
	}
	_, err = decoder.Token()
	return errors.Is(err, io.EOF)
}

func TestS3PrivateMarkerCapture(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"private", `{"m.read.private":"$one","m.fully_read":"$two"}`, true},
		{"public", `{"m.read.private":"$one","m.read":"$two"}`, false},
		{"duplicate", `{"m.read.private":"$one","m.read.private":"$two"}`, false},
		{"escaped_duplicate", `{"m.read.private":"$one","m\u002eread.private":"$two"}`, false},
		{"trailing", `{"m.read.private":"$one"}{}`, false},
		{"malformed", `{"m.read.private":`, false},
		{"invalid_type", `{"m.read.private":null}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, privateMarkerJSON([]byte(tc.body)) == tc.want, "privacy capture classified the raw marker incorrectly")
		})
	}
}

func matrixUnavailable(writer http.ResponseWriter, status int) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_, _ = io.WriteString(writer, `{"errcode":"M_UNKNOWN","error":"Isolated Matrix transport interrupted"}`)
}

func (tap *matrixTap) response(resp *http.Response) error {
	if resp.StatusCode != http.StatusOK {
		tap.recordAdmission(resp.Request, nil)
		return nil
	}
	request := resp.Request
	path := request.URL.Path
	token := strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
	segments := strings.Split(path, "/")
	if request.Method == http.MethodGet && strings.HasPrefix(path, "/_matrix/client/v3/room_keys/keys") {
		if room, session, ok := backupTarget(request.URL); ok {
			tap.mu.Lock()
			tap.backupReads[[4]string{token, request.URL.Query().Get("version"), room, session}]++
			tap.mu.Unlock()
		}
	}
	if request.Method == http.MethodGet && len(segments) == 8 && segments[4] == "rooms" && segments[6] == "context" {
		tap.mu.Lock()
		tap.contexts[[3]string{token, segments[5], segments[7]}]++
		tap.mu.Unlock()
	}
	index, captured := request.Context().Value(writeContextKey{}).(int)
	signature := request.Method == http.MethodPost && strings.HasSuffix(path, "/keys/signatures/upload")
	keyQuery := request.Method == http.MethodPost && strings.HasSuffix(path, "/keys/query")
	syncOrPage := strings.HasSuffix(path, "/sync") || strings.HasSuffix(path, "/messages")
	account := request.Method == http.MethodPost && (strings.HasSuffix(path, "/register") || strings.HasSuffix(path, "/login"))
	transaction := request.Method == http.MethodGet && len(segments) == 8 && segments[4] == "rooms" && segments[6] == "transactions"
	if !captured && !syncOrPage && !account && !signature && !keyQuery && !transaction && !strings.HasSuffix(path, "/admission") {
		return nil
	}
	wire, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	_ = resp.Body.Close()
	if err != nil || len(wire) == 16<<20 {
		return errors.New("cannot capture the bounded Matrix response")
	}
	resp.Body = io.NopCloser(bytes.NewReader(wire))
	var result object
	if err := json.Unmarshal(wire, &result); err != nil {
		return errors.New("cannot decode the Matrix response")
	}
	tap.recordAdmission(request, result)
	tap.mu.Lock()
	defer tap.mu.Unlock()
	if transaction && result["state"] == "sent" && tap.reconciledHit[segments[7]] != 0 {
		tap.confirmedTxn[[3]string{token, segments[5], segments[7]}] = result
	}
	if syncOrPage {
		if tap.seen[token] == nil {
			tap.seen[token] = make(map[string]bool)
		}
		collectEvents(result, tap.seen[token])
		if strings.HasSuffix(path, "/sync") && text(result["next_batch"]) != "" {
			for room, view := range fields(fields(result["rooms"])["join"]) {
				tap.rememberCiphertexts(token, room, array(fields(fields(view)["timeline"])["events"]))
			}
			if tap.invites[token] == nil {
				tap.invites[token] = make(map[string]int)
			}
			for room := range fields(fields(result["rooms"])["invite"]) {
				tap.invites[token][room]++
			}
			for _, raw := range array(fields(result["to_device"])["events"]) {
				item := fields(raw)
				if id := text(fields(item["content"])["request_id"]); item["type"] == "m.room_key_request" && id != "" {
					if tap.keyRequests[token] == nil {
						tap.keyRequests[token] = make(map[string]bool)
					}
					tap.keyRequests[token][id] = true
				}
			}
		} else if strings.HasSuffix(path, "/messages") {
			if len(segments) == 7 && segments[4] == "rooms" {
				tap.rememberCiphertexts(token, segments[5], array(result["chunk"]))
			}
		}
	}
	if account {
		if token, mxid := text(result["access_token"]), text(result["user_id"]); token != "" && mxid != "" {
			tap.users[token] = mxid
			if strings.HasSuffix(path, "/register") {
				tap.registered[mxid] = true
			}
		}
	}
	if signature && len(fields(result["failures"])) == 0 {
		tap.signatures[token] = append(tap.signatures[token], len(tap.writes))
	}
	if keyQuery && len(fields(result["failures"])) == 0 {
		actor := tap.users[token]
		for peer, root := range fields(result["master_keys"]) {
			if actor != "" && actor != peer && len(fields(fields(fields(root)["signatures"])[actor])) > 0 {
				scope := [2]string{token, peer}
				tap.trustReadback[scope] = append(tap.trustReadback[scope], len(tap.writes))
			}
		}
	}
	if captured {
		tap.writes[index].acceptedAt = len(tap.writes)
		if strings.Contains(path, "/sendToDevice/m.room.encrypted/") {
			scope := [2]string{tap.users[token], request.URL.Query().Get("evernet_room_id")}
			if !tap.messageKeys[scope] && tap.faultScopes[[3]string{"pause-message-keys", scope[0], scope[1]}] {
				tap.recoveredKeys[scope] = true
			}
		}
		event := text(result["event_id"])
		tap.writes[index].event = event
		id := filepath.Base(path)
		if event != "" && tap.drop[id] {
			tap.acked[id] = true
			delete(tap.drop, id)
			return errDroppedMatrixReply
		}
	}
	return nil
}

func (tap *matrixTap) recordAdmission(request *http.Request, result object) {
	if request.Method != http.MethodGet || !strings.HasSuffix(request.URL.Path, "/admission") {
		return
	}
	parts := strings.Split(request.URL.Path, "/")
	if len(parts) != 7 || parts[4] != "rooms" {
		return
	}
	scope := [2]string{strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "), parts[5]}
	tap.mu.Lock()
	defer tap.mu.Unlock()
	if tap.nativeViews != nil {
		tap.nativeViews[scope] = result
	}
	if _, watched := tap.admissions[scope]; watched {
		tap.admissions[scope] = append(tap.admissions[scope], result)
	}
}

func (tap *matrixTap) watchAdmission(actor *device, room string) {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	scope := [2]string{actor.token, room}
	tap.admissions[scope] = nil
}

func (tap *matrixTap) requireAdmission(t *testing.T, actor *device, room string, stage, generation string, frozen bool) object {
	t.Helper()
	scope := [2]string{actor.token, room}
	var last object
	eventually(t, actor.test.ctx, stage+" lacked a successful admission for the selected device and room", 20*time.Second, func() bool {
		tap.mu.Lock()
		defer tap.mu.Unlock()
		for _, view := range tap.admissions[scope] {
			check(t, view != nil && view["room_id"] == room, stage+" had an admission transport or HTTP failure")
			last = view
		}
		if last == nil || last["generation"] != generation || last["frozen"] != frozen || fields(last["joined"])[actor.mxid] == nil {
			return false
		}
		delete(tap.admissions, scope)
		return true
	})
	t.Logf("role=%s stage=%s admission HTTP=200 generation=%s frozen=%t", actor.profile, stage, generation, frozen)
	return last
}

func (tap *matrixTap) rememberCiphertexts(token, room string, events []any) {
	for _, raw := range events {
		item := fields(raw)
		id := text(item["event_id"])
		if id != "" && item["type"] == "m.room.redaction" {
			tap.redactions[[3]string{token, room, id}] = true
		}
		if id == "" || item["type"] != "m.room.encrypted" || fields(item["content"])["ciphertext"] == nil {
			continue
		}
		if tap.received[token] == nil {
			tap.received[token] = make(map[string]map[string]object)
		}
		if tap.received[token][room] == nil {
			tap.received[token][room] = make(map[string]object)
		}
		tap.received[token][room][id] = item
	}
}

func (tap *matrixTap) receivedCiphertexts(recipient *device, room string) []cryptoEvent {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	var received []cryptoEvent
	for _, message := range tap.received[recipient.token][room] {
		received = append(received, cryptoEvent{Room: room, Event: message})
	}
	return received
}

func TestS3ReceivedCiphertextScope(t *testing.T) {
	tap := &matrixTap{received: make(map[string]map[string]map[string]object), redactions: make(map[[3]string]bool)}
	recipient := &device{token: "first"}
	message := object{"type": "m.room.encrypted", "event_id": "$outer", "content": object{
		"ciphertext": "test", "m.relates_to": object{"event_id": "$reference"},
	}}
	tap.rememberCiphertexts(recipient.token, "!other", []any{message})
	tap.rememberCiphertexts("second", "!room", []any{message})
	tap.rememberCiphertexts(recipient.token, "!room", []any{
		object{"type": "m.room.redaction", "event_id": "$redact", "redacts": "$outer"},
		object{"type": "m.room.encrypted", "event_id": "$outer", "content": object{}},
	})
	check(t, len(tap.receivedCiphertexts(recipient, "!room")) == 0 &&
		tap.redactions[[3]string{recipient.token, "!room", "$redact"}], "metadata, other device or another room counted as receipt")
	tap.rememberCiphertexts(recipient.token, "!room", []any{message, message})
	received := tap.receivedCiphertexts(recipient, "!room")
	check(t, len(received) == 1 && received[0].id() == "$outer", "ciphertext evidence did not isolate the enclosing event")
}

func collectEvents(value any, ids map[string]bool) {
	switch value := value.(type) {
	case map[string]any:
		if event := text(value["event_id"]); strings.HasPrefix(event, "$") {
			ids[event] = true
		}
		for _, item := range value {
			collectEvents(item, ids)
		}
	case []any:
		for _, item := range value {
			collectEvents(item, ids)
		}
	}
}

func (tap *matrixTap) checkpoint() int {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return len(tap.writes)
}

func (tap *matrixTap) hits(fault string) int {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return tap.faultHits[fault]
}

func (tap *matrixTap) nativeScopeCounts() (oldQueues, departures int, rotations map[string]nativeRotation) {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	rotations = make(map[string]nativeRotation)
	for scope := range tap.faultScopes {
		switch scope[0] {
		case "pause-departures":
			departures++
		case "pause-send":
			if tap.faultScopes[[3]string{"pause-message-keys", scope[1], scope[2]}] {
				oldQueues++
				if proof := tap.nativeQueueRotation(scope[1], scope[2]); proof.kind != "" {
					if _, duplicate := rotations[proof.kind]; duplicate {
						proof.failure = "duplicate_queue_scope"
					}
					rotations[proof.kind] = proof
				}
			}
		}
	}
	return oldQueues, departures, rotations
}

func (tap *matrixTap) signatureWrites(token string) []int {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return slices.Clone(tap.signatures[token])
}

func (tap *matrixTap) signatureReadbacks(token, peer string) []int {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return slices.Clone(tap.trustReadback[[2]string{token, peer}])
}

func (tap *matrixTap) contextsRead(actor *device, room, event string) int {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return tap.contexts[[3]string{actor.token, room, event}]
}

func (tap *matrixTap) after(checkpoint int) []matrixWrite {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return slices.Clone(tap.writes[checkpoint:])
}

func (tap *matrixTap) assertPrivateWire(t *testing.T) {
	t.Helper()
	tap.mu.Lock()
	defer tap.mu.Unlock()
	if tap.bad != 0 {
		t.Errorf("Helper wire contained %d forbidden public privacy requests", tap.bad)
	}
}

func assertNoRoomWrites(t *testing.T, tap *matrixTap, checkpoint int, actor *device, room, stage string) {
	t.Helper()
	for _, write := range tap.after(checkpoint) {
		route, err := url.ParseRequestURI(write.path)
		require(t, "parse captured Matrix write route", err)
		selectedRoom := strings.HasPrefix(route.Path, "/_matrix/client/v3/rooms/"+room+"/") ||
			route.Query().Get("evernet_room_id") == room
		check(t, write.token != actor.token || !selectedRoom, stage+" emitted room ciphertext, redaction or keys")
	}
}

func (tap *matrixTap) offline(token string, value bool) {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	tap.blocked[token] = value
}

func (tap *matrixTap) dropReply(id string) {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	tap.drop[id] = true
}

func (tap *matrixTap) replyWasDropped(id string) bool {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return tap.acked[id]
}

func (tap *matrixTap) holdReconciliation(id string, hold bool) {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	tap.reconcile[id] = hold
}

func (tap *matrixTap) reconciliationHeld(id string) bool {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return tap.reconciledHit[id] > 0
}

func (tap *matrixTap) confirmedTransaction(actor *device, room, id, event, generation string) bool {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	row := tap.confirmedTxn[[3]string{actor.token, room, id}]
	return row["txn_id"] == id && row["room_id"] == room && row["mxid"] == actor.mxid && row["device_id"] == actor.id &&
		row["event_id"] == event && row["generation"] == generation && row["method"] == http.MethodPut
}

func (tap *matrixTap) holdBackupList(dev *device, hold bool) int {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	tap.holdBackup[dev.token] = hold
	return tap.heldBackup[dev.token]
}

func (tap *matrixTap) holdMembership(room string, value bool) {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	for _, method := range []string{"kick", "leave"} {
		path := "/_matrix/client/v3/rooms/" + room + "/" + method
		tap.hold[path] = value
		if value {
			delete(tap.held, path)
		}
	}
}

func (tap *matrixTap) membershipHeld(room string) bool {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return tap.held["/_matrix/client/v3/rooms/"+room+"/kick"]+tap.held["/_matrix/client/v3/rooms/"+room+"/leave"] > 0
}

func (tap *matrixTap) assertNotReceived(t *testing.T, recipient *device, ids map[string]bool) {
	t.Helper()
	tap.mu.Lock()
	defer tap.mu.Unlock()
	for id := range ids {
		check(t, !tap.seen[recipient.token][id], "device received an event outside its actual JOIN interval")
	}
}

func backupTarget(address *url.URL) (string, string, bool) {
	const prefix = "/_matrix/client/v3/room_keys/keys"
	path := address.EscapedPath()
	if path == prefix {
		return "", "", true
	}
	suffix, found := strings.CutPrefix(path, prefix+"/")
	parts := strings.Split(suffix, "/")
	if !found || len(parts) != 2 {
		return "", "", false
	}
	room, roomErr := url.PathUnescape(parts[0])
	session, sessionErr := url.PathUnescape(parts[1])
	return room, session, roomErr == nil && sessionErr == nil && room != "" && session != ""
}

func TestS3BackupSessionPath(t *testing.T) {
	address, err := url.Parse(matrixPath("room_keys", "keys", "!test:local", "one/two+three"))
	require(t, "parse backup path", err)
	room, session, ok := backupTarget(address)
	check(t, ok && room == "!test:local" && session == "one/two+three", "escaped session lost its path boundary")
	address.RawPath = ""
	_, _, ok = backupTarget(address)
	check(t, !ok, "unescaped slashes accepted inside a backup session")
}

func (tap *matrixTap) successfulBackupReads(dev *device, version, room, session string) int {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return tap.backupReads[[4]string{dev.token, version, room, session}]
}

func (tap *matrixTap) awaitEvent(t *testing.T, recipient *device, room, id string) {
	t.Helper()
	eventually(t, recipient.test.ctx, "selected device did not synchronize the real ciphertext", 35*time.Second, func() bool {
		tap.mu.Lock()
		defer tap.mu.Unlock()
		return tap.received[recipient.token][room][id] != nil
	})
}

func (tap *matrixTap) awaitRedaction(t *testing.T, recipient *device, room, id string) {
	t.Helper()
	eventually(t, recipient.test.ctx, "selected device did not synchronize the actual redaction", 35*time.Second, func() bool {
		tap.mu.Lock()
		defer tap.mu.Unlock()
		return tap.redactions[[3]string{recipient.token, room, id}]
	})
}

func (tap *matrixTap) inviteCount(recipient *device, room string) int {
	tap.mu.Lock()
	defer tap.mu.Unlock()
	return tap.invites[recipient.token][room]
}

func (tap *matrixTap) awaitInvite(t *testing.T, recipient *device, room string, before int) {
	t.Helper()
	eventually(t, recipient.test.ctx, "selected device did not synchronize a pending invitation", 35*time.Second, func() bool {
		return tap.inviteCount(recipient, room) > before
	})
}

func (tap *matrixTap) awaitKeyRequest(t *testing.T, recipient *device, id string) {
	t.Helper()
	eventually(t, recipient.test.ctx, "same-account room key request never reached the real sender device", 25*time.Second, func() bool {
		tap.mu.Lock()
		defer tap.mu.Unlock()
		return tap.keyRequests[recipient.token][id]
	})
}

type suite struct {
	ctx      context.Context
	tap      *matrixTap
	live     *stack
	env      map[string]string
	root     string
	seeds    [][]byte
	profiles []string
}

func startSuite(t *testing.T, ctx context.Context, live *stack) *suite {
	t.Helper()
	run := "evernet-s1-" + randomHex(16)
	root := filepath.Join(t.TempDir(), run+"-s3")
	require(t, "create private Keychain directory", os.Mkdir(root, 0700))
	password := randomHex(32)
	test := &suite{ctx: ctx, tap: startTap(t, live.matrix, nil), live: live, root: root,
		env: map[string]string{"EVERNET_VERIFY_ROOT": root, "EVERNET_VERIFY_RUN": run, "EVERNET_VERIFY_KEYCHAIN_PASSWORD": password}}
	t.Cleanup(func() { removeFixtureRoot(t, root) })
	test.remember([]byte(password))
	for _, mode := range []string{"keychain-preflight", "keychain-reopen"} {
		test.probe(t, mode, nil, nil)
	}
	t.Cleanup(func() {
		test.tap.assertPrivateWire(t)
		if len(test.profiles) != 0 {
			test.probe(t, "cleanup", object{"profiles": test.profiles}, nil)
			t.Logf("scenario=%s removed isolated Keychain entries for %d Helper profiles", safeTestName(t.Name()), len(test.profiles))
		}
	})
	return test
}

func (test *suite) remember(sample []byte) {
	test.seeds = append(test.seeds, sample,
		[]byte(hex.EncodeToString(sample)), []byte(strings.ToUpper(hex.EncodeToString(sample))),
		[]byte(base64.StdEncoding.EncodeToString(sample)), []byte(base64.RawStdEncoding.EncodeToString(sample)),
		[]byte(base64.URLEncoding.EncodeToString(sample)), []byte(base64.RawURLEncoding.EncodeToString(sample)))
}

func (test *suite) probe(t *testing.T, mode string, input, result any) {
	t.Helper()
	parent, duration := test.ctx, 100*time.Second
	if mode == "cleanup" {
		parent, duration = context.WithoutCancel(parent), 25*time.Second
	}
	ctx, cancel := context.WithTimeout(parent, duration)
	defer cancel()
	command := childCommand(ctx, *helper, mode)
	command.Env = overlayEnv(test.env)
	if input != nil {
		wire, err := json.Marshal(input)
		require(t, "encode private probe input", err)
		command.Stdin = bytes.NewReader(wire)
	}
	output, err := command.Output()
	require(t, "isolated Helper "+mode+" failed", err)
	if result != nil {
		require(t, "decode isolated probe result", json.Unmarshal(output, result))
	}
}

type device struct {
	test                      *suite
	profile, user, password   string
	mxid, id, token           string
	session, helperGeneration uint64
	process                   *core.Helper
	control                   *core.S2Client
	chat                      core.S3Core
	stderr                    bytes.Buffer
}

func (test *suite) newDevice(t *testing.T, profile string, sameUser *device) *device {
	t.Helper()
	check(t, !slices.Contains(test.profiles, profile), "a fixture reused the same SQLCipher profile for two devices")
	test.profiles = append(test.profiles, profile)
	dev := &device{test: test, profile: profile, user: "s3user" + randomHex(8), password: randomHex(28)}
	mode := "auth.register"
	if sameUser != nil {
		dev.user, dev.password, mode = sameUser.user, sameUser.password, "auth.login"
	}
	test.remember([]byte(dev.password))
	dev.start(t, mode)
	return dev
}

func (dev *device) start(t *testing.T, mode string) {
	t.Helper()
	for name, value := range dev.test.env {
		t.Setenv(name, value)
	}
	t.Setenv("EVERNET_PROFILE_ID", dev.profile)
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify."+dev.test.env["EVERNET_VERIFY_RUN"]+"."+dev.profile)
	t.Setenv("EVERNET_DATA_DIR", filepath.Join(dev.test.root, dev.profile))
	proc, err := core.StartHelper(dev.test.ctx, *helper, core.HelperOptions{
		RequestTimeout: 25 * time.Second, ShutdownTimeout: 10 * time.Second, FixtureStderr: &dev.stderr,
	})
	require(t, "start isolated Matrix Helper", err)
	dev.process = proc
	t.Cleanup(func() {
		if dev.process == proc {
			dev.stop(t, false)
		}
		if !proc.Reaped() {
			_ = proc.Close()
		}
		if !proc.Reaped() {
			t.Errorf("role=%s isolated Helper was not reaped", dev.profile)
		}
	})
	caps, err := proc.Capabilities(dev.test.ctx)
	require(t, "check Matrix Helper capabilities", err)
	check(t, caps.SQLCipherVersion != "" && slices.Contains(caps.MessagingMethods, "room.timeline"),
		"test requires the SQLCipher S3 Matrix Helper")
	var account struct {
		MXID       string `json:"mxid"`
		Device     string `json:"deviceId"`
		Generation uint64 `json:"sessionGeneration"`
	}
	var input any
	if mode != "auth.restore_session" {
		input = object{"homeserverUrl": dev.test.tap.origin, "username": dev.user, "password": dev.password}
	}
	require(t, mode, proc.Call(dev.test.ctx, mode, input, &account))
	check(t, account.MXID != "" && account.Device != "" && account.Generation != 0, "Helper did not establish a Matrix session")
	if dev.mxid != "" {
		check(t, dev.mxid == account.MXID && dev.id == account.Device, "Helper restart changed the Matrix device")
	}
	dev.mxid, dev.id, dev.helperGeneration = account.MXID, account.Device, account.Generation
	var credentials struct {
		Tokens []string `json:"accessTokens"`
		Raw    [][]int  `json:"keychainSamples"`
	}
	dev.test.probe(t, "credentials", object{"profiles": []string{dev.profile}}, &credentials)
	check(t, len(credentials.Tokens) == 1 && credentials.Tokens[0] != "", "isolated profile did not retain a login token")
	dev.token = credentials.Tokens[0]
	for _, sample := range credentials.Raw {
		wire := make([]byte, len(sample))
		for index, value := range sample {
			wire[index] = byte(value)
		}
		dev.test.remember(wire)
	}
	dev.control, err = core.NewS2Client(dev.test.live.control, proc, 22*time.Second)
	require(t, "start signed control-plane client", err)
	last := dev.session
	dev.session, err = dev.chat.StartSession(dev.test.ctx, dev.control, core.S3SessionIdentity{
		HelperGeneration: dev.helperGeneration, MXID: dev.mxid, DeviceID: dev.id,
		HomeserverURL: dev.test.tap.origin, ManagedHomeserverURL: dev.test.tap.origin,
	})
	require(t, "start Go chat session", err)
	check(t, dev.session > last, "Go chat session reused an earlier generation")
	generation := dev.session
	proc.OnNotification(func(note core.HelperNotification) { dev.chat.ObserveHelperNotification(generation, note) })
}

func (dev *device) stop(t *testing.T, crash bool) {
	t.Helper()
	if dev.process == nil {
		return
	}
	dev.chat.EndSession(dev.session)
	if dev.control != nil {
		dev.control.Close()
	}
	if crash && !dev.process.Reaped() {
		process, err := os.FindProcess(dev.process.PID())
		require(t, "locate isolated Helper process", err)
		if err := process.Kill(); !errors.Is(err, os.ErrProcessDone) {
			require(t, "crash isolated Helper process", err)
		}
	}
	err := dev.process.Close()
	if !crash {
		require(t, "shut down isolated Helper", err)
	} else if err != nil && !errors.Is(err, core.ErrHelperExited) {
		require(t, "reap crashed Helper", err)
	}
	dev.process = nil
	dev.scan(t, crash)
}

func (dev *device) scan(t *testing.T, crash bool) {
	t.Helper()
	files, databases, wal := 0, 0, 0
	root := filepath.Join(dev.test.root, dev.profile)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		name := entry.Name()
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if len(raw) > 0 {
			files++
			if strings.HasSuffix(name, ".sqlite3") {
				databases++
				check(t, len(raw) >= 4096 && !bytes.HasPrefix(raw, []byte("SQLite format 3\x00")),
					"raw database is unpopulated or has a plaintext SQLite header")
			}
			if strings.HasSuffix(name, ".sqlite3-wal") {
				wal++
			}
			dev.assertNoPlaintext(t, raw)
		}
		return nil
	})
	require(t, "scan raw SQLCipher files", err)
	check(t, databases == 5, "raw scan did not read all five nonempty SQLCipher databases")
	dev.assertNoPlaintext(t, dev.stderr.Bytes())
	t.Logf("scenario=%s role=%s raw scan after stop crash=%t inspected nonempty databases=%d WAL=%d other=%d plaintext_hits=0",
		safeTestName(t.Name()), dev.profile, crash, databases, wal, files-databases-wal)
}

func (dev *device) assertNoPlaintext(t *testing.T, raw []byte) {
	t.Helper()
	for _, sample := range dev.test.seeds {
		check(t, len(sample) != 0 && !bytes.Contains(raw, sample), "plaintext found in isolated disk or Helper diagnostics")
	}
}

func value[V any](t *testing.T, step string, result core.S3Result[V]) V {
	t.Helper()
	if !result.OK || result.Value == nil || result.SessionGeneration == 0 || result.Revision == 0 {
		t.Fatalf("%s failed (reason=%s generation=%d revision=%d)", step,
			safeReason(result.Reason), result.SessionGeneration, result.Revision)
	}
	return *result.Value
}

func safeReason(reason string) string {
	switch {
	case reason == "":
		return "absent"
	case reason == "stale_session" || v1.Reason_value[reason] > 0:
		return reason
	default:
		return "unknown"
	}
}

func rejected[V any](t *testing.T, step string, generation uint64, result core.S3Result[V], reason string) {
	t.Helper()
	if result.OK || result.Value != nil || result.SessionGeneration != generation ||
		result.Reason != reason || (reason != "stale_session" && result.Revision == 0) {
		t.Fatalf("%s rejection differs: ok=%t value=%t reason=%s generation=%d revision=%d",
			step, result.OK, result.Value != nil, safeReason(result.Reason), result.SessionGeneration, result.Revision)
	}
}

func failedOperation(result core.S3Result[core.S3Operation], generation uint64, before core.S3Operation, reason string, pending []string) bool {
	return result.OK && result.SessionGeneration == generation && result.Revision > 0 && result.Value != nil &&
		result.Value.OperationID == before.OperationID && result.Value.RoomID == before.RoomID &&
		reflect.DeepEqual(result.Value.Action, before.Action) &&
		result.Value.State == "failed" && result.Value.Reason == reason && result.Value.EventID == "" &&
		slices.Equal(result.Value.PendingMembers, pending)
}

func operationEvidence(result core.S3Result[core.S3Operation], id string) string {
	operation := result.Value
	if operation == nil {
		return fmt.Sprintf(" ok=%t value=false reason=%s generation=%d revision=%d", result.OK,
			safeReason(result.Reason), result.SessionGeneration, result.Revision)
	}
	state := operation.State
	switch state {
	case "sending", "failed", "sent", "reconciling", "cancelled":
	default:
		state = "unknown"
	}
	return fmt.Sprintf(" ok=%t state=%s reason=%s generation=%d revision=%d same_id=%t event=%t pending_members=%d",
		result.OK, state, safeReason(operation.Reason), result.SessionGeneration, result.Revision,
		operation.OperationID == id, operation.EventID != "", len(operation.PendingMembers))
}

func (dev *device) call(t *testing.T, method string, params object) object {
	t.Helper()
	if params == nil {
		params = object{}
	}
	params["session_generation"] = dev.helperGeneration
	var output object
	require(t, method, dev.process.Call(dev.test.ctx, method, params, &output))
	return output
}

func verify(t *testing.T, source, target *device) {
	t.Helper()
	ctx := source.test.ctx
	card := value(t, "read contact card", target.chat.GetContactCard(ctx, target.session))
	peer := value(t, "inspect contact card", source.chat.InspectContactCard(ctx, source.session, card))
	check(t, peer.MXID == target.mxid, "contact card identified another account")
	value(t, "verify and read back contact", source.chat.VerifyContact(ctx, source.session, peer))
}
