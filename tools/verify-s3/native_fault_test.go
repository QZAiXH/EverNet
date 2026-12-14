package verifys3

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

var (
	nativeAccount = regexp.MustCompile(`^@s3[abc][a-f0-9]{32}:[a-zA-Z0-9.-]+(?::[0-9]+)?$`)
	containerID   = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func validConfirmation(args []string) bool {
	if len(args) != 3 || !nativeAccount.MatchString(args[0]) || args[1] == args[2] {
		return false
	}
	for _, encoded := range args[1:] {
		raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
		if err != nil || len(raw) != 32 || len(encoded) != 43 {
			return false
		}
	}
	return true
}

func (live *stack) confirmNativeAccount(ctx context.Context, args []string) bool {
	if !validConfirmation(args) || !containerID.MatchString(live.container) ||
		!composeName.MatchString(live.project) || !strings.HasPrefix(live.project, "evernet-s3-") {
		return false
	}
	tap := live.native
	tap.mu.Lock()
	allowed := tap.registered[args[0]] && !tap.confirmed[args[0]]
	tap.mu.Unlock()
	if !allowed {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	const format = `{{.Id}} {{.Image}} {{index .Config.Labels "com.docker.compose.project"}} {{index .Config.Labels "com.docker.compose.service"}} {{.State.Running}}`
	identity, err := live.docker(ctx, "container", "inspect", "--format", format, live.container)
	if err != nil || identity != live.container+" "+*image+" "+live.project+" control-plane true" {
		return false
	}
	command := childCommand(ctx, "docker", "exec", live.container, "/app/server", "s2-confirm-account-key",
		"-conf", "/app/config.yaml", "-mxid", args[0], "-previous", args[1], "-current", args[2])
	command.Env = overlayEnv(live.env)
	if command.Run() != nil {
		return false
	}
	tap.mu.Lock()
	tap.confirmed[args[0]] = true
	tap.mu.Unlock()
	return true
}

func TestS3NativeConfirmationScope(t *testing.T) {
	target := "@s3b" + randomHex(16) + ":test.local"
	previous := base64.RawURLEncoding.EncodeToString(randomBytes(32))
	current := base64.RawURLEncoding.EncodeToString(randomBytes(32))
	check(t, validConfirmation([]string{target, previous, current}), "valid fixture confirmation rejected")
	for _, args := range [][]string{{}, {target, previous}, {target, previous, current, "extra"},
		{target, previous, previous}, {target, previous, current + "\n"}, {"@outside:test", previous, current}} {
		check(t, !validConfirmation(args), "malformed or unrelated confirmation accepted")
	}
}

const (
	pausedSendTimeout = 8 * time.Second
	pausedSendTxn     = "old-join"
)

type nativeSendPause struct {
	done chan struct{}
	hit  bool
}

func (tap *matrixTap) resetSendPause(scope [2]string, pause bool) {
	if previous := tap.sendPauses[scope]; previous != nil && !previous.hit {
		close(previous.done)
	}
	delete(tap.sendPauses, scope)
	if !pause {
		return
	}
	delete(tap.faultScopes, [3]string{"wait-paused-send", scope[0], scope[1]})
	if tap.registered[scope[0]] {
		tap.sendPauses[scope] = &nativeSendPause{done: make(chan struct{})}
	}
}

func (tap *matrixTap) waitPausedSend(ctx context.Context, scope [2]string, pause *nativeSendPause) bool {
	ctx, cancel := context.WithTimeout(ctx, pausedSendTimeout)
	defer cancel()
	select {
	case <-ctx.Done():
		return false
	case <-pause.done:
	}
	tap.mu.Lock()
	defer tap.mu.Unlock()
	if ctx.Err() != nil || !pause.hit || tap.sendPauses[scope] != pause || !tap.registered[scope[0]] {
		return false
	}
	tap.faultScopes[[3]string{"wait-paused-send", scope[0], scope[1]}] = true
	tap.faultHits["wait-paused-send"]++
	return true
}

func (live *stack) serveNativeFault(ctx context.Context, conn net.Conn, waits *sync.WaitGroup) {
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	reply := func(accepted bool) {
		_ = json.NewEncoder(conn).Encode(accepted)
		_ = conn.Close()
	}
	var args []string
	if json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&args) != nil || len(args) == 0 {
		reply(false)
		return
	}
	switch args[0] {
	case "confirm":
		_ = conn.SetDeadline(time.Now().Add(25 * time.Second))
		reply(live.confirmNativeAccount(ctx, args[1:]))
	case "wait-paused-send":
		if len(args) != 4 || args[3] != pausedSendTxn {
			reply(false)
			return
		}
		scope := [2]string{args[1], args[2]}
		live.native.mu.Lock()
		pause := live.native.sendPauses[scope]
		live.native.mu.Unlock()
		if pause == nil {
			reply(false)
			return
		}
		_ = conn.SetDeadline(time.Now().Add(pausedSendTimeout + time.Second))
		waits.Go(func() { reply(live.native.waitPausedSend(ctx, scope, pause)) })
	default:
		reply(live.nativeFault(args))
	}
}

func startNativeFaults(t *testing.T, ctx context.Context, live *stack) map[string]string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "evernet-s3-fault-")
	require(t, "create private native fault socket directory", err)
	t.Cleanup(func() {
		require(t, "remove private fault directory", os.RemoveAll(root))
		_, err := os.Lstat(root)
		check(t, os.IsNotExist(err), "private native wrappers survived cleanup")
	})
	socket := filepath.Join(root, "fault.sock")
	listener, err := net.Listen("unix", socket)
	require(t, "open isolated native fault endpoint", err)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var waits sync.WaitGroup
		defer waits.Wait()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			live.serveNativeFault(ctx, conn, &waits)
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		<-done
		for _, fault := range []string{"offline", "pause-departures", "pause-send", "pause-message-keys"} {
			t.Logf("native fault=%s HTTP hits=%d", fault, live.native.hits(fault))
		}
		t.Logf("native stage=wait-paused-send count=%d", live.native.hits("wait-paused-send"))
		live.native.assertPrivateWire(t)
	})
	binary, err := os.Executable()
	require(t, "resolve fault client binary", err)
	wrapper := filepath.Join(root, "fault")
	require(t, "write private native fault command", os.WriteFile(wrapper, []byte(`#!/bin/sh
test "${1:-}" != confirm || exit 2
exec "$EVERNET_S3_FAULT_BINARY" -test.run '^TestS3FaultCommand$' -- "$@"
`), 0700))
	operator := filepath.Join(root, "confirm")
	require(t, "write private native administrator wrapper", os.WriteFile(operator, []byte(`#!/bin/sh
test "$#" = 3 || exit 2
exec "$EVERNET_S3_FAULT_BINARY" -test.run '^TestS3FaultCommand$' -- confirm "$@" >/dev/null 2>&1
`), 0700))
	return map[string]string{
		"EVERNET_VERIFY_S3_FAULT": wrapper, "EVERNET_S3_FAULT_BINARY": binary, "EVERNET_S3_FAULT_SOCKET": socket,
		"EVERNET_VERIFY_S3_CONFIRM_ACCOUNT_KEY": operator,
	}
}

func verifyNativeFaultHTTP(t *testing.T, ctx context.Context, live *stack, env map[string]string) {
	t.Helper()
	tap := live.native
	command := func(args ...string) {
		t.Helper()
		cmd := childCommand(ctx, env["EVERNET_VERIFY_S3_FAULT"], args...)
		cmd.Env = overlayEnv(env)
		requireChildExit(t, "native fault command "+args[0], cmd.Run())
	}
	type request struct{ method, path, token, body string }
	probe := func(input request, expected ...int) {
		t.Helper()
		matrixRawRequest(t, ctx, tap.origin, input.method, input.path, input.token, []byte(input.body), expected...)
	}
	health := request{http.MethodGet, "/_evernet/matrix/v1/capabilities", "", ""}
	local := startSuite(t, ctx, live).newDevice(t, "a", nil)
	checkHealth := func(stage string, expected int) {
		t.Helper()
		for _, endpoint := range []struct {
			address string
			want    int
		}{{tap.origin + "/health", expected}, {live.control + "/v1/health", 200}} {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.address, nil)
			require(t, "construct health request", err)
			reply, err := matrixHTTP.Do(req)
			require(t, "probe isolated health endpoint", err)
			_ = reply.Body.Close()
			check(t, reply.StatusCode == endpoint.want, "native health failed at "+stage)
		}
		_, err := local.process.Ping(ctx)
		require(t, "Helper unavailable at "+stage, err)
		t.Logf("stage=%s Matrix health and capabilities HTTP=%d control HTTP=200 Helper ping=true", stage, expected)
	}
	checkHealth("before", 200)
	probe(health, 200)
	before := tap.hits("offline")
	command("offline")
	probe(health, 503)
	check(t, tap.hits("offline")-before == 1, "offline fault did not intercept exactly one live request")
	checkHealth("offline", 503)
	command("online")
	probe(health, 200)
	checkHealth("recovered", 200)
	check(t, tap.hits("offline")-before == 2, "offline fault did not also intercept Matrix health")
	local.stop(t, false)
	verifyOrphanRecovery(t, ctx, env)
	first := registerMatrix(t, ctx, tap.origin, "s3fault"+randomHex(6), randomHex(24))
	second := registerMatrix(t, ctx, tap.origin, "s3fault"+randomHex(6), randomHex(24))
	token, secondToken, mxid := text(first["access_token"]), text(second["access_token"]), text(first["user_id"])
	newRoom := func() string {
		t.Helper()
		result := matrixRequest(t, ctx, tap.origin, http.MethodPost, matrixPath("createRoom"), token, object{}, 200)
		room := text(result["room_id"])
		check(t, room != "", "fault proof fixture could not create isolated room")
		return room
	}
	room, other := newRoom(), newRoom()
	for _, tc := range []struct {
		name, set, reset string
		scope            []string
		hit, bypass      request
	}{
		{"pause-send", "pause-send", "resume-send", []string{mxid, room},
			request{http.MethodPut, matrixPath("rooms", room, "send", "m.room.encrypted", randomHex(8)), token, `{`},
			request{http.MethodPut, matrixPath("rooms", room, "send", "m.room.encrypted", randomHex(8)), secondToken, `{`}},
		{"pause-message-keys", "pause-message-keys", "resume-message-keys", []string{mxid, room},
			request{http.MethodPut, matrixPath("sendToDevice", "m.room.encrypted", randomHex(8)) + "?evernet_room_id=" + url.QueryEscape(room), token, `{`},
			request{http.MethodPut, matrixPath("sendToDevice", "m.room.encrypted", randomHex(8)) + "?evernet_room_id=" + url.QueryEscape(other), token, `{`}},
		{"pause-departures", "pause-departures", "resume-departures", []string{room},
			request{http.MethodPost, matrixPath("rooms", room, "kick"), token, `{"org.evernet.departure_id":"isolated-proof"}`},
			request{http.MethodPost, matrixPath("rooms", other, "leave"), token, `{"org.evernet.departure_id":"isolated-proof"}`}},
	} {
		probe(tc.hit, 400, 403)
		before := tap.hits(tc.name)
		command(append([]string{tc.set}, tc.scope...)...)
		probe(tc.hit, 503)
		probe(tc.bypass, 400, 403)
		if tc.name == "pause-departures" {
			probe(request{http.MethodPost, matrixPath("rooms", room, "kick"), token, `{}`}, 400, 403)
		}
		command(append([]string{tc.reset}, tc.scope...)...)
		probe(tc.hit, 400, 403)
		check(t, tap.hits(tc.name)-before == 1, "selected fault did not intercept exactly one live request")
		t.Logf("fault=%s hit HTTP=503 count=1, verified independent request and restored upstream rejection", tc.name)
	}
}

func TestS3InterruptedHost(t *testing.T) {
	if os.Getenv("EVERNET_S3_ORPHAN_PROBE") != "1" || *helper == "" {
		t.Skip("only the private native preflight runs this child")
	}
	registerS3Process("host", os.Args[0])
	process, err := core.StartHelper(t.Context(), *helper, core.HelperOptions{RequestTimeout: 8 * time.Second})
	require(t, "start separate Helper group", err)
	defer process.Close()
	_, err = process.Ping(t.Context())
	require(t, "ping real Helper before host interruption", err)
	_, _ = fmt.Fprintln(os.Stdout, process.PID())
	time.Sleep(30 * time.Second)
}

func verifyOrphanRecovery(t *testing.T, ctx context.Context, env map[string]string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	binary, err := os.Executable()
	require(t, "resolve preflight test binary", err)
	host := childCommand(ctx, binary, "-test.run=^TestS3InterruptedHost$", "-verify-s3-helper", env["EVERNET_VERIFY_S3_HELPER"])
	host.Env = append(overlayEnv(env), "EVERNET_S3_ORPHAN_PROBE=1", "EVERNET_VERIFY_S3_CHILD=1")
	output, err := host.StdoutPipe()
	require(t, "open host startup channel", err)
	require(t, "launch private Helper host", host.Start())
	defer func() {
		if host.ProcessState == nil {
			cancel()
			_ = host.Wait()
		}
	}()
	line, err := bufio.NewReader(output).ReadString('\n')
	require(t, "receive independent Helper startup proof", err)
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	require(t, "decode private Helper startup proof", err)
	group, err := syscall.Getpgid(pid)
	require(t, "inspect independent Helper process group", err)
	check(t, pid > 1 && pid != host.Process.Pid && group == pid, "Helper did not run in an independent process group")
	require(t, "interrupt only the isolated Helper host", host.Process.Kill())
	check(t, host.Wait() != nil, "interrupted host unexpectedly exited normally")
	eventually(t, ctx, "orphaned real Helper failed to exit", 10*time.Second, func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	})
	t.Log("isolated host killed after real Helper ping, separate Helper process group exited")
}

func (live *stack) nativeFault(args []string) bool {
	if len(args) == 0 {
		return false
	}
	valid := func(value, prefix string) bool {
		return strings.HasPrefix(value, prefix) && len(value) > 1 && len(value) <= 255 &&
			!strings.ContainsAny(value, "\r\n/\\\t ")
	}
	switch args[0] {
	case "online", "offline":
		if len(args) != 1 {
			return false
		}
		live.offline.Store(args[0] == "offline")
	case "pause-departures", "resume-departures":
		if len(args) < 2 || len(args) > 3 {
			return false
		}
		for _, room := range args[1:] {
			if !valid(room, "!") {
				return false
			}
		}
		for _, room := range args[1:] {
			live.native.holdMembership(room, args[0] == "pause-departures")
		}
	case "pause-send", "resume-send", "pause-message-keys", "resume-message-keys":
		if len(args) != 3 || !valid(args[1], "@") || !valid(args[2], "!") {
			return false
		}
		live.native.mu.Lock()
		defer live.native.mu.Unlock()
		pause := strings.HasPrefix(args[0], "pause-")
		if pause {
			found := false
			for _, user := range live.native.users {
				found = found || user == args[1]
			}
			if !found {
				return false
			}
		}
		scope := [2]string{args[1], args[2]}
		targets := live.native.sends
		if strings.HasSuffix(args[0], "message-keys") {
			targets = live.native.messageKeys
		} else {
			live.native.resetSendPause(scope, pause)
		}
		if pause {
			targets[scope] = true
		} else {
			delete(targets, scope)
		}
	default:
		return false
	}
	return true
}

func TestS3FaultCommand(t *testing.T) {
	socket := os.Getenv("EVERNET_S3_FAULT_SOCKET")
	if socket == "" {
		t.Skip("used only as a subprocess of the isolated native runner")
	}
	check(t, filepath.Base(socket) == "fault.sock" && strings.HasPrefix(filepath.Dir(socket), "/tmp/evernet-s3-fault-"),
		"invalid native fault socket path")
	separator := false
	var args []string
	for _, arg := range os.Args[1:] {
		if separator {
			args = append(args, arg)
		}
		separator = separator || arg == "--"
	}
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	require(t, "connect to private fault socket", err)
	defer conn.Close()
	require(t, "bound native fault command", conn.SetDeadline(time.Now().Add(nativeFaultTimeout(args))))
	require(t, "send native fault command", json.NewEncoder(conn).Encode(args))
	var accepted bool
	require(t, "read native fault status", json.NewDecoder(conn).Decode(&accepted))
	check(t, accepted, "unsupported native fault or unknown isolated actor")
}

func nativeFaultTimeout(args []string) time.Duration {
	if len(args) > 0 {
		switch args[0] {
		case "confirm":
			return 26 * time.Second
		case "wait-paused-send":
			return pausedSendTimeout + 2*time.Second
		}
	}
	return 2 * time.Second
}

type nativeRotation struct {
	kind, failure string
	before, after uint64
	waited        bool
	pausedBatches int
	newBatches    int
}

type nativeDigest = [sha256.Size]byte

type nativePayload struct {
	session, ciphertext nativeDigest
	keys                []nativeDigest
}

func (write *matrixWrite) captureNativePayload(toDevice bool) {
	raw := write.body
	write.body = nil
	var body object
	if json.Unmarshal(raw, &body) != nil {
		return
	}
	if !toDevice {
		session, cipher := text(body["session_id"]), text(body["ciphertext"])
		if session != "" && cipher != "" && body["org.evernet.send_generation"] == write.generation {
			write.native.session = sha256.Sum256([]byte(session))
			write.native.ciphertext = sha256.Sum256([]byte(cipher))
		}
		return
	}
	var keys []nativeDigest
	for user, recipients := range fields(body["messages"]) {
		devices := fields(recipients)
		if !strings.HasPrefix(user, "@") || len(devices) == 0 {
			return
		}
		for device, value := range devices {
			message := fields(value)
			ciphers := fields(message["ciphertext"])
			if device == "" || device == "*" || message["algorithm"] != "m.olm.v1.curve25519-aes-sha2" ||
				text(message["sender_key"]) == "" || len(ciphers) != 1 {
				return
			}
			for recipient, item := range ciphers {
				part := fields(item)
				cipher := text(part["body"])
				if recipient == "" || cipher == "" || part["type"] != float64(0) && part["type"] != float64(1) {
					return
				}
				keys = append(keys, sha256.Sum256([]byte(cipher)))
			}
		}
	}
	write.native.keys = keys
}

func (tap *matrixTap) nativeQueueRotation(actor, room string) nativeRotation {
	proof := nativeRotation{waited: tap.faultScopes[[3]string{"wait-paused-send", actor, room}]}
	var token, firstJoin, firstTxn, nextJoin, event, transaction string
	var priorGeneration uint64
	oldKeys, oldMessages := make(map[string]bool), make(map[string]bool)
	oldCiphers, oldSessions := make(map[nativeDigest]bool), make(map[nativeDigest]bool)
	rememberKeys := func(txn string, payload nativePayload) {
		oldKeys[txn] = true
		for _, cipher := range payload.keys {
			oldCiphers[cipher] = true
		}
	}
	var keysAcceptedAt int
	failed := func(stage string) nativeRotation {
		proof.failure = stage
		return proof
	}
	for index, write := range tap.writes {
		if tap.users[write.token] != actor {
			continue
		}
		route, err := url.ParseRequestURI(write.path)
		if err != nil {
			return failed("route")
		}
		txn, payload := filepath.Base(route.Path), write.native
		toDevice := strings.Contains(route.Path, "/sendToDevice/m.room.encrypted/")
		if firstJoin != "" && !write.paused && toDevice {
			if oldKeys[txn] {
				return failed("key_transaction_reused")
			}
			for _, cipher := range payload.keys {
				if oldCiphers[cipher] {
					return failed("key_ciphertext_reused")
				}
			}
		}
		keys := toDevice && route.Query().Get("evernet_room_id") == room
		message := strings.HasPrefix(route.Path, "/_matrix/client/v3/rooms/"+room+"/")
		if !keys && !message {
			continue
		}
		if txn == "" || txn == "." || txn == ".." || strings.HasSuffix(route.Path, "/") {
			return failed("transaction_id")
		}
		if keys {
			if len(payload.keys) == 0 {
				return failed("key_batch")
			}
		} else if !strings.Contains(route.Path, "/send/m.room.encrypted/") || payload.session == (nativeDigest{}) {
			return failed("ciphertext")
		}
		if firstJoin == "" && !write.paused {
			if keys {
				rememberKeys(txn, payload)
			} else {
				oldMessages[txn], oldSessions[payload.session], oldCiphers[payload.ciphertext] = true, true, true
			}
			continue
		}
		view := write.admission
		join := text(fields(fields(view["joined"])[actor])["join_event_id"])
		generation, err := strconv.ParseUint(write.generation, 10, 64)
		if err != nil || generation == 0 || view["room_id"] != room || view["frozen"] != false ||
			!strings.HasPrefix(join, "$") || view["generation"] != write.generation {
			return failed("admission")
		}
		if firstJoin == "" {
			token, firstJoin, proof.kind = write.token, join, text(view["kind"])
			proof.before = generation
		}
		if write.token != token || view["kind"] != proof.kind {
			return failed("sender_scope")
		}
		if join == firstJoin {
			if nextJoin != "" || generation < priorGeneration {
				return failed("stale_join")
			}
			priorGeneration = generation
			if keys {
				if proof.pausedBatches != 0 && !write.paused {
					return failed("old_keys")
				}
				if write.paused {
					proof.pausedBatches++
				}
				rememberKeys(txn, payload)
				continue
			}
		} else if keys {
			if proof.pausedBatches == 0 || write.paused || write.acceptedAt <= index || event != "" || generation <= priorGeneration ||
				nextJoin != "" && (join != nextJoin || generation != proof.after) {
				return failed("new_keys")
			}
			proof.newBatches++
			nextJoin, proof.after, keysAcceptedAt = join, generation, max(keysAcceptedAt, write.acceptedAt)
			continue
		}
		if write.paused {
			if join != firstJoin || nextJoin != "" || firstTxn != "" && firstTxn != txn {
				return failed("paused_transaction")
			}
			firstTxn = txn
			oldMessages[txn], oldSessions[payload.session], oldCiphers[payload.ciphertext] = true, true, true
			continue
		}
		if join != nextJoin || generation != proof.after || keysAcceptedAt > index || write.acceptedAt <= index ||
			oldMessages[txn] || oldSessions[payload.session] || oldCiphers[payload.ciphertext] || !strings.HasPrefix(write.event, "$") ||
			event != "" && (write.event != event || txn != transaction) {
			return failed("new_transaction")
		}
		transaction, event = txn, write.event
	}
	if firstTxn == "" || event == "" {
		return failed("missing_event")
	}
	return proof
}

func TestS3NativeQueueEvidence(t *testing.T) {
	const actor, room = "@sender:local", "!queue:local"
	view := func(join, generation string) object {
		return object{"kind": "space_room", "room_id": room, "frozen": false, "generation": generation,
			"joined": object{actor: object{"join_event_id": join}}}
	}
	message := func(txn, generation, session string) matrixWrite {
		return matrixWrite{
			token: "sender", path: matrixPath("rooms", room, "send", "m.room.encrypted", txn), generation: generation,
			body: []byte(fmt.Sprintf(`{"session_id":%q,"ciphertext":%q,"org.evernet.send_generation":%q}`, session, txn, generation)),
		}
	}
	keyPath := func(txn string) string {
		return matrixPath("sendToDevice", "m.room.encrypted", txn) + "?evernet_room_id=" + url.QueryEscape(room)
	}
	batch := func(ciphers ...string) []byte {
		devices := object{}
		for index, cipher := range ciphers {
			devices[fmt.Sprintf("device%d", index)] = object{
				"algorithm": "m.olm.v1.curve25519-aes-sha2", "sender_key": "fixture",
				"ciphertext": object{"recipient": object{"type": 1, "body": cipher}},
			}
		}
		wire, err := json.Marshal(object{"messages": object{"@peer:local": devices}})
		require(t, "encode fixture Olm batch", err)
		return wire
	}
	first := message("old-join", "3", "original")
	first.admission, first.paused = view("$first", "3"), true
	paused := matrixWrite{token: "sender", path: keyPath("paused"), generation: "5", admission: view("$first", "5"),
		body: batch("prior-a", "prior-b"), paused: true}
	shared := matrixWrite{token: "sender", path: keyPath("new"), generation: "7", admission: view("$next", "7"),
		body: batch("new-a", "new-b"), acceptedAt: 3}
	fresh := message("fresh", "7", "rotated")
	fresh.admission, fresh.event, fresh.acceptedAt = view("$next", "7"), "$fresh", 4
	tap := &matrixTap{
		users: map[string]string{"sender": actor, "peer": "@peer:local"},
		faultScopes: map[[3]string]bool{
			{"pause-send", actor, room}:         true,
			{"pause-message-keys", actor, room}: true,
		},
	}
	evidence := func(t *testing.T, writes []matrixWrite) nativeRotation {
		t.Helper()
		for index := range writes {
			writes[index].captureNativePayload(strings.Contains(writes[index].path, "/sendToDevice/"))
			check(t, writes[index].body == nil, "native evidence retained a request body")
		}
		tap.writes = writes
		queues, _, rotations := tap.nativeScopeCounts()
		check(t, queues == 1, "wrong number of native queue scopes")
		return rotations["space_room"]
	}
	proof := evidence(t, []matrixWrite{first, paused, shared, fresh})
	check(t, proof == (nativeRotation{kind: "space_room", before: 3, after: 7, pausedBatches: 1, newBatches: 1}),
		"valid new JOIN transaction lost its rotation proof")
	for _, test := range []struct {
		name   string
		change func([]matrixWrite)
	}{
		{"missing_admission", func(writes []matrixWrite) { writes[3].admission = nil }},
		{"frozen", func(writes []matrixWrite) {
			writes[2].admission = view("$next", "7")
			writes[2].admission["frozen"] = true
		}},
		{"same_join", func(writes []matrixWrite) {
			writes[2].admission, writes[3].admission = view("$first", "7"), view("$first", "7")
		}},
		{"wrong_recipient_room", func(writes []matrixWrite) {
			writes[2].path = matrixPath("sendToDevice", "m.room.encrypted", "batch") + "?evernet_room_id=other"
		}},
		{"different_sender", func(writes []matrixWrite) { writes[2].token = "peer" }},
		{"key_not_accepted", func(writes []matrixWrite) { writes[2].acceptedAt = 0 }},
		{"key_accepted_late", func(writes []matrixWrite) { writes[2].acceptedAt = 4 }},
		{"wrong_generation", func(writes []matrixWrite) { writes[2].generation = "3" }},
		{"stale_generation", func(writes []matrixWrite) {
			writes[2].generation, writes[2].admission = "5", view("$next", "5")
			writes[3].generation, writes[3].admission = "5", view("$next", "5")
			writes[3].body = message("fresh", "5", "rotated").body
		}},
		{"old_session", func(writes []matrixWrite) { writes[3].body = message("fresh", "7", "original").body }},
		{"old_transaction", func(writes []matrixWrite) { writes[3].path = first.path }},
		{"old_message_cipher", func(writes []matrixWrite) { writes[3].body = message("old-join", "7", "rotated").body }},
		{"old_key_transaction", func(writes []matrixWrite) { writes[2].path = paused.path }},
		{"old_key_batch", func(writes []matrixWrite) { writes[2].body = paused.body }},
		{"old_key_in_new_batch", func(writes []matrixWrite) { writes[2].body = batch("new-a", "new-b", "prior-a") }},
		{"missing_old_batch", func(writes []matrixWrite) { writes[1].body = nil }},
		{"missing_new_batch", func(writes []matrixWrite) { writes[2].body = nil }},
		{"empty_new_batch", func(writes []matrixWrite) { writes[2].body = batch() }},
		{"incomplete_new_batch", func(writes []matrixWrite) { writes[2].body = batch("new", "") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			writes := []matrixWrite{first, paused, shared, fresh}
			test.change(writes)
			check(t, evidence(t, writes).failure != "", "two fault hits incorrectly proved safe reentry")
		})
	}
	second := first
	second.body = message("old-join", "3", "replaced").body
	otherPause := paused
	otherPause.path, otherPause.body = keyPath("other"), batch("prior-c")
	later, last := shared, fresh
	later.acceptedAt, last.acceptedAt = 4, 5
	proof = evidence(t, []matrixWrite{first, paused, otherPause, later, last})
	check(t, proof.after == 7 && proof.pausedBatches == 2 && proof.failure == "", "independent old batches blocked rotation")
	proof = evidence(t, []matrixWrite{first, second, paused, later, last})
	check(t, proof.after == 7 && proof.failure == "", "fresh session was confused with an earlier session")
	earlierSession := last
	earlierSession.body = message("fresh", "7", "original").body
	earlierTxn, earlierBatch, mixed := later, later, later
	earlierTxn.path, earlierBatch.body = paused.path, paused.body
	mixed.path, mixed.body = keyPath("more"), batch("prior-b", "another")
	before := message("control", "3", "rotated")
	before.admission, before.acceptedAt, before.event = first.admission, 1, "$control"
	beforeKeys := paused
	beforeKeys.paused, beforeKeys.acceptedAt, beforeKeys.generation = false, 1, "3"
	beforeKeys.admission, beforeKeys.path, beforeKeys.body = first.admission, keyPath("control"), batch("new-b")
	unrelated := shared
	unrelated.path = matrixPath("sendToDevice", "m.room.encrypted", "separate") + "?evernet_room_id=other"
	unrelated.body, unrelated.admission = batch("separate"), nil
	proof = evidence(t, []matrixWrite{first, paused, unrelated, later, last})
	check(t, proof.after == 7 && proof.failure == "", "unrelated room traffic blocked a valid rotation")
	moved, movedTxn := unrelated, unrelated
	moved.body = batch("separate", "prior-b")
	movedTxn.path = matrixPath("sendToDevice", "m.room.encrypted", "paused") + "?evernet_room_id=other"
	retry, extra := first, fresh
	retry.paused = false
	extra.event, extra.acceptedAt = "$extra", 5
	for name, writes := range map[string][]matrixWrite{
		"faults_only":                  {first, paused},
		"stale_retry_refused_upstream": {first, paused, shared, fresh, retry},
		"second_event":                 {first, paused, shared, fresh, extra},
		"earlier_message_session":      {first, second, paused, later, earlierSession},
		"earlier_paused_transaction":   {first, paused, otherPause, earlierTxn, last},
		"earlier_paused_batch":         {first, paused, otherPause, earlierBatch, last},
		"old_after_new_batch":          {first, paused, shared, mixed, last},
		"session_before_pause":         {before, first, paused, later, last},
		"key_before_pause":             {beforeKeys, first, paused, later, last},
		"redirected_key_batch":         {first, paused, moved, later, last},
		"redirected_key_transaction":   {first, paused, movedTxn, later, last},
	} {
		t.Run(name, func(t *testing.T) {
			check(t, evidence(t, writes).failure != "", "missing or extra queue traffic passed")
		})
	}
}

func TestS3WaitPausedSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const actor, peer, room, other = "@sender:local", "@peer:local", "!queue:local", "!other:local"
		const payload = `{"session_id":"fixture","ciphertext":"fixture","org.evernet.send_generation":"3"}`
		live := &stack{}
		tap, server := newMatrixTap(t, "http://localhost", live.offline.Load)
		live.native = tap
		tap.users["sender"], tap.users["peer"], tap.registered[peer] = actor, peer, true
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var waits sync.WaitGroup
		command := func(args ...string) <-chan bool {
			t.Helper()
			client, endpoint := net.Pipe()
			require(t, "bound private fault command", client.SetDeadline(time.Now().Add(nativeFaultTimeout(args))))
			result := make(chan bool, 1)
			go func() {
				defer client.Close()
				var accepted bool
				if json.NewEncoder(client).Encode(args) != nil || json.NewDecoder(client).Decode(&accepted) != nil {
					t.Error("missing private fault response")
				}
				result <- accepted
			}()
			live.serveNativeFault(ctx, endpoint, &waits)
			synctest.Wait()
			return result
		}
		wait := func() <-chan bool { return command("wait-paused-send", actor, room, "old-join") }
		pause := func() {
			t.Helper()
			check(t, <-command("pause-send", actor, room), "failed to arm pause")
		}
		path := func(target, txn string) string {
			return matrixPath("rooms", target, "send", "m.room.encrypted", txn)
		}
		send := func(sender, route string, body io.Reader) {
			request := httptest.NewRequest(http.MethodPut, route, body)
			request.Header.Set("Authorization", "Bearer "+sender)
			request.Header.Set("EverNet-Room-Generation", "3")
			reply := httptest.NewRecorder()
			server.Handler.ServeHTTP(reply, request)
			if reply.Code != http.StatusServiceUnavailable {
				t.Error("request escaped the selected pause")
			}
		}
		original := path(room, "old-join")
		check(t, !<-wait(), "wait succeeded before startup")
		pause()
		send("sender", original, strings.NewReader(payload))
		check(t, !<-wait(), "login without registration satisfied the wait")
		tap.registered[actor] = true
		check(t, !<-wait(), "late registration adopted an earlier request")
		pause()
		for _, args := range [][]string{
			{}, {actor, room}, {actor, room, "old-join", "extra"}, {actor, room, "old-join-edit"},
			{peer, room, "old-join"}, {actor, other, "old-join"},
		} {
			check(t, !<-command(append([]string{"wait-paused-send"}, args...)...), "invalid or inactive wait scope accepted")
		}
		result := wait()
		check(t, len(result) == 0, "wait returned before the original request arrived")
		tap.holdReconciliation("old-join", true)
		query := httptest.NewRequest(http.MethodGet, "/_evernet/matrix/v1/rooms/"+url.PathEscape(room)+"/transactions/old-join", nil)
		query.Header.Set("Authorization", "Bearer sender")
		server.Handler.ServeHTTP(httptest.NewRecorder(), query)
		synctest.Wait()
		check(t, tap.reconciliationHeld("old-join") && len(result) == 0, "reconciling completed the wait before the PUT arrived")
		tap.holdReconciliation("old-join", false)
		check(t, <-command("pause-send", peer, room) && <-command("pause-send", actor, other), "independent pauses failed")
		send("peer", original, strings.NewReader(payload))
		send("sender", path(other, "old-join"), strings.NewReader(payload))
		send("sender", path(room, "old-join-edit"), strings.NewReader(payload))
		send("sender", matrixPath("rooms", room, "redact", "$target", "old-join"), strings.NewReader(payload))
		send("sender", original, strings.NewReader("{"))
		synctest.Wait()
		check(t, len(result) == 0, "other traffic satisfied the original transaction wait")
		send("sender", original, strings.NewReader(payload))
		check(t, <-result && tap.nativeQueueRotation(actor, room).waited, "intercepted original PUT did not satisfy the wait")
		send("sender", original, strings.NewReader(payload))
		check(t, <-wait() && tap.hits("wait-paused-send") == 2, "retry lost the active pause or its earlier hit")
		pause()
		check(t, !tap.nativeQueueRotation(actor, room).waited, "rearming retained the previous wait proof")
		result = wait()
		check(t, len(result) == 0, "a previous pause satisfied the new wait")
		reader, writer := io.Pipe()
		before := tap.checkpoint()
		hits := tap.hits("pause-send")
		go send("sender", original, reader)
		synctest.Wait()
		check(t, len(result) == 0 && tap.hits("pause-send") == hits+1 && tap.checkpoint() == before,
			"request headers counted as a captured encrypted PUT")
		check(t, <-command("resume-send", actor, room) && !<-result && !<-wait(), "released pause satisfied a wait")
		pause()
		result = wait()
		_, err := io.WriteString(writer, payload)
		require(t, "finish delayed request", err)
		require(t, "release delayed body", writer.Close())
		synctest.Wait()
		check(t, len(result) == 0 && tap.checkpoint() == before+1, "previous in-flight request crossed pauses")
		pause()
		send("sender", original, strings.NewReader(payload))
		check(t, !<-result && <-wait(), "a superseded waiter adopted a new pause")
		pause()
		started := time.Now()
		check(t, !<-wait() && time.Since(started) == pausedSendTimeout && time.Since(started) < 15*time.Second,
			"missing PUT did not fail within the host command budget")
		result = wait()
		cancel()
		synctest.Wait()
		check(t, len(result) == 1 && !<-result, "shutdown did not reject the outstanding wait")
		waits.Wait()
	})
}

func TestNativeFaultScope(t *testing.T) {
	tap := &matrixTap{
		users: map[string]string{"fixture-owner": "@owner:local", "fixture-peer": "@peer:local"},
		hold:  make(map[string]bool), sends: make(map[[2]string]bool), messageKeys: make(map[[2]string]bool),
	}
	live := &stack{native: tap}
	room, other := "!one:local", "!two:local"
	user, peer := "@owner:local", "@peer:local"
	check(t, live.nativeFault([]string{"offline"}) && live.offline.Load(), "global offline switch did not apply")
	check(t, live.nativeFault([]string{"online"}) && !live.offline.Load(), "global offline switch did not recover")
	check(t, !live.nativeFault([]string{"pause-send", "@unregistered:local", room}), "unregistered actor accepted")
	check(t, live.nativeFault([]string{"pause-send", user, room}), "valid isolated actor was rejected")
	check(t, tap.sends[[2]string{user, room}] && !tap.sends[[2]string{peer, room}] && !tap.sends[[2]string{user, other}],
		"send pause extended outside the selected actor and room")
	check(t, live.nativeFault([]string{"resume-send", user, room}) && !tap.sends[[2]string{user, room}], "send pause did not recover")
	check(t, live.nativeFault([]string{"pause-message-keys", user, room}), "valid isolated key sender was rejected")
	check(t, tap.messageKeys[[2]string{user, room}] && !tap.messageKeys[[2]string{peer, room}] &&
		!tap.messageKeys[[2]string{user, other}] && !tap.sends[[2]string{user, room}], "key pause extended outside its selected scope")
	check(t, live.nativeFault([]string{"resume-message-keys", user, room}) && !tap.messageKeys[[2]string{user, room}],
		"message key pause did not recover")
	check(t, !live.nativeFault([]string{"pause-departures", room, "invalid"}) && len(tap.hold) == 0,
		"malformed batch partially applied")
	check(t, live.nativeFault([]string{"pause-departures", room, other}), "two-room pause failed")
	check(t, live.nativeFault([]string{"resume-departures", room}), "single-room resume failed")
	check(t, !tap.hold["/_matrix/client/v3/rooms/"+room+"/leave"] && tap.hold["/_matrix/client/v3/rooms/"+other+"/kick"],
		"resume affected an independent room")
}
