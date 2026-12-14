//go:build darwin && verify_s3_desktop && !verify_s1_desktop && !verify_s2_desktop

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/egoist/mygo"
)

func TestMain(m *testing.M) {
	if os.Getenv("EVERNET_VERIFY_S3_CHILD") != "1" {
		os.Exit(m.Run())
	}
	if path := os.Getenv("EVERNET_VERIFY_S3_CA"); path != "" {
		data, err := os.ReadFile(path)
		roots := x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(data) {
			fmt.Fprintln(os.Stderr, "subprocess could not load the isolated control-plane CA")
			os.Exit(1)
		}
		_ = os.Setenv("GODEBUG", os.Getenv("GODEBUG")+",x509usefallbackroots=1")
		x509.SetFallbackRoots(roots)
	}
	if err := runS3VerificationWindow(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

type s3FixtureCredentials struct {
	Username          string `json:"username"`
	Password          string `json:"password"`
	RegistrationToken string `json:"registration_token"`
}

type s3NativeFixture struct {
	t           *testing.T
	root        string
	executable  string
	env         []string
	run         string
	markers     []string
	credentials map[string]s3FixtureCredentials
	profiles    map[string]bool
	samples     map[string][][]byte
}

type s3NativeView struct {
	fixture     *s3NativeFixture
	profile     string
	account     bootstrap.Account
	credentials s3FixtureCredentials
	generation  uint64
	requests    *os.File
	responses   *os.File
	decoder     *json.Decoder
	command     *exec.Cmd
	closed      bool
	secondary   bool
}

func newS3NativeFixture(t *testing.T) *s3NativeFixture {
	t.Helper()
	if !strings.HasPrefix(os.Getenv("EVERNET_CONTROL_PLANE_URL"), "https://") {
		t.Fatal("EVERNET_CONTROL_PLANE_URL must specify the isolated HTTPS control plane")
	}
	helper := os.Getenv("EVERNET_VERIFY_S3_HELPER")
	if helper == "" {
		t.Fatal("EVERNET_VERIFY_S3_HELPER must specify a verify-s1 Helper binary")
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	run := "evernet-s1-" + hex.EncodeToString(nonce[:])
	root, err := os.MkdirTemp("", run+"-")
	if err != nil {
		t.Fatal("could not create the private native fixture directory")
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error("could not remove the private native fixture")
		}
	})
	path := filepath.Join(root, "desktop.test")
	helperPath := filepath.Join(root, "evernet-matrix-helper")
	copyS3FixtureExecutable(t, os.Args[0], path)
	copyS3FixtureExecutable(t, helper, helperPath)
	if err := os.CopyFS(filepath.Join(root, "web", "dist"), os.DirFS("web/dist")); err != nil {
		t.Fatal("build the desktop Web bundle before launching the native fixture")
	}
	var password [32]byte
	rand.Read(password[:])
	env := append(os.Environ(), "EVERNET_VERIFY_ROOT="+root,
		"EVERNET_VERIFY_RUN="+run, "EVERNET_VERIFY_KEYCHAIN_PASSWORD="+hex.EncodeToString(password[:]),
		"MYGO_GENERATE=", "EVERNET_DESKTOP_DEV=0")
	for _, stage := range []string{"keychain-preflight", "keychain-reopen"} {
		command := exec.CommandContext(t.Context(), helperPath, stage)
		command.Env = env
		if err := command.Run(); err != nil {
			t.Fatalf("isolated Keychain %s failed (%v)", stage, err)
		}
	}
	credentials := make(map[string]s3FixtureCredentials)
	if path := os.Getenv("EVERNET_VERIFY_S3_ACCOUNTS"); path != "" {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 32*1024 {
			t.Fatal("S3 account file must be private, regular and bounded")
		}
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &credentials) != nil || len(credentials) == 0 {
			t.Fatal("S3 test account file could not be loaded")
		}
	}
	fixture := &s3NativeFixture{t: t, root: root, executable: path, env: env, run: run, credentials: credentials,
		profiles: make(map[string]bool), samples: make(map[string][][]byte)}
	t.Cleanup(func() {
		var profiles []string
		for profile := range fixture.profiles {
			profiles = append(profiles, profile)
		}
		if len(profiles) > 0 {
			if _, err := fixture.inspectKeychain("cleanup", profiles...); err != nil {
				t.Error("could not clean isolated Keychain entries")
			}
		}
		for _, samples := range fixture.samples {
			for _, sample := range samples {
				clear(sample)
			}
		}
	})
	return fixture
}

func (fixture *s3NativeFixture) inspectKeychain(mode string, profiles ...string) ([][]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, filepath.Join(fixture.root, "evernet-matrix-helper"), mode)
	command.Env = fixture.env
	encoded, err := json.Marshal(struct {
		Profiles []string `json:"profiles"`
	}{Profiles: profiles})
	if err != nil {
		return nil, err
	}
	command.Stdin = bytes.NewReader(encoded)
	raw, err := command.Output()
	defer clear(raw)
	if err != nil {
		return nil, errors.New("isolated Keychain probe failed")
	}
	var report struct {
		Samples [][]byte `json:"keychainSamples"`
	}
	if json.Unmarshal(raw, &report) != nil {
		return nil, errors.New("invalid isolated Keychain probe response")
	}
	return report.Samples, nil
}

func copyS3FixtureExecutable(t *testing.T, source, target string) {
	t.Helper()
	input, err := os.Open(source)
	if err != nil {
		t.Fatal("could not open native fixture executable")
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal("could not create native fixture executable")
	}
	_, copyErr := io.Copy(output, input)
	if errors.Join(copyErr, output.Close()) != nil {
		t.Fatal("could not install native fixture executable")
	}
}

func (fixture *s3NativeFixture) launch(profile string) *s3NativeView {
	t := fixture.t
	t.Helper()
	fixture.profiles[profile] = true
	readRequests, requests, err := os.Pipe()
	if err != nil {
		t.Fatal("could not open request pipe")
	}
	defer readRequests.Close()
	responses, writeResponses, err := os.Pipe()
	if err != nil {
		requests.Close()
		t.Fatal("could not open response pipe")
	}
	defer writeResponses.Close()
	command := exec.Command(fixture.executable)
	command.Dir = fixture.root
	command.ExtraFiles = []*os.File{readRequests, writeResponses}
	command.Env = append(slices.Clone(fixture.env), "EVERNET_VERIFY_S3_CHILD=1",
		"EVERNET_S2_DIRECT_LISTEN_IP=127.0.0.1",
		"EVERNET_PROFILE_ID="+profile, "EVERNET_DATA_DIR="+filepath.Join(fixture.root, profile),
		"EVERNET_KEYCHAIN_SERVICE=com.evernet.verify."+fixture.run+"."+profile)
	if err := command.Start(); err != nil {
		requests.Close()
		responses.Close()
		t.Fatal("could not launch the native WebView")
	}
	view := &s3NativeView{fixture: fixture, profile: profile, requests: requests, responses: responses,
		decoder: json.NewDecoder(responses), command: command}
	t.Cleanup(view.close)
	s3Eventually(t, "native WebView bundle and local startup", func() bool {
		result, err := view.eval(`location.href === "mygo://localhost/" && !!document.querySelector("[data-auth]") &&
			window.mygo.call("BootstrapBridge.GetSnapshot").then(s => s.connectionState === "online" && s.sessionState === "ready")`)
		return err == nil && string(result) == "true"
	}, view.webState)
	s3DOM(t, view, "production Web bridge call observer",
		`window.mygo.call("S3NativeObservation.Calls", "GetSnapshot").then(calls => calls.some(call => call.phase === "returned"))`)
	return view
}

func (fixture *s3NativeFixture) account(profile string) *s3NativeView {
	t := fixture.t
	t.Helper()
	view := fixture.launch(profile)
	snapshot := s3IPC[bootstrap.Snapshot](t, view, "GetSnapshot")
	if snapshot.Account != nil {
		t.Fatal("fresh test profile unexpectedly restored an account")
	}
	credentials := fixture.credentials[profile]
	if len(fixture.credentials) == 0 {
		credentials = s3FixtureCredentials{
			Username: "s3" + profile + strings.TrimPrefix(fixture.run, "evernet-s1-"),
			Password: rand.Text(), RegistrationToken: os.Getenv("EVERNET_VERIFY_S3_REGISTRATION_TOKEN"),
		}
		s3IPC[bootstrap.Account](t, view, "SignUpForHomeserver", snapshot.Homeserver.DefaultURL,
			credentials.Username, credentials.Password, credentials.Username, credentials.RegistrationToken)
	} else {
		if credentials.Username == "" || credentials.Password == "" {
			t.Fatal("each native profile needs its own temporary credentials")
		}
		s3IPC[bootstrap.Account](t, view, "SignInForHomeserver", snapshot.Homeserver.DefaultURL, credentials.Username, credentials.Password)
	}
	view.credentials = credentials
	view.awaitAccount()
	view.register()
	s3IPC[bootstrap.Snapshot](t, view, "DismissFirstDeviceRecoveryPrompt")
	fixture.markers = append(fixture.markers, credentials.Password)
	if credentials.RegistrationToken != "" {
		fixture.markers = append(fixture.markers, credentials.RegistrationToken)
	}
	return view
}

func (view *s3NativeView) awaitAccount() {
	t := view.fixture.t
	var last bootstrap.Snapshot
	s3Eventually(t, "verified device and controlled S3 capability", func() bool {
		snapshot := s3IPC[bootstrap.Snapshot](t, view, "GetSnapshot")
		last = snapshot
		if snapshot.Account == nil || snapshot.Account.VerificationState != "verified" || snapshot.SessionGeneration == 0 {
			return false
		}
		view.account, view.generation = *snapshot.Account, snapshot.SessionGeneration
		return true
	}, func() string {
		return fmt.Sprintf("connection=%s local=%s session=%s generation=%d", last.ConnectionState,
			last.LocalCore, last.SessionState, last.SessionGeneration)
	})
}

func (view *s3NativeView) register() {
	t := view.fixture.t
	t.Helper()
	view.awaitCall("GetSnapshot", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.Generation == view.generation && call.State == "online"
	})
	view.checkRegistration(false)
	s3DOM(t, view, "Web registration accepted", `!document.querySelector('section[aria-label="联机设备登记"], section[aria-label="联机账号冻结"]')`)
}

func (view *s3NativeView) checkRegistration(rotating bool) {
	registered := `calls.some(call => call.phase === "returned" && call.ok && call.state === "registered")`
	if rotating {
		registered = `!!document.querySelector('section[aria-label="联机账号冻结"]')`
	}
	s3DOM(view.fixture.t, view, "production Web device registration", fmt.Sprintf(`(async () => {
		const calls = (await Promise.all(["GetS2Registration", "RegisterS2Device"].map(
			method => window.mygo.call("S3NativeObservation.Calls", method)))).flat();
		if (%s) return true;
		const button = [...document.querySelectorAll('section[aria-label="联机设备登记"] button')]
			.find(node => node.textContent.trim() === "登记设备" && node.getAttribute("aria-disabled") !== "true");
		button?.click();
		return false;
	})()`, registered))
}

func (view *s3NativeView) restart() *s3NativeView {
	view.close()
	restarted := view.fixture.launch(view.profile)
	restarted.awaitAccount()
	restarted.credentials = view.credentials
	if restarted.account.DeviceID != view.account.DeviceID || restarted.account.MXID != view.account.MXID {
		view.fixture.t.Fatal("native profile failed to restore the same identity")
	}
	restarted.register()
	return restarted
}

func (view *s3NativeView) crash() {
	t := view.fixture.t
	t.Helper()
	children, err := s3NativeChildren(view.command.Process.Pid)
	if err != nil || len(children) == 0 {
		t.Fatal("crash fixture did not observe a running Helper")
	}
	view.closed = true
	defer view.requests.Close()
	defer view.responses.Close()
	if err := view.command.Process.Kill(); err != nil {
		t.Fatal("could not stop the isolated desktop process")
	}
	_ = view.command.Wait()
	for _, child := range children {
		deadline := time.Now().Add(8 * time.Second)
		for syscall.Kill(child, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(25 * time.Millisecond)
		}
		if syscall.Kill(child, 0) == nil {
			_ = syscall.Kill(child, syscall.SIGKILL)
			t.Fatal("desktop crash left a Helper or network child running")
		}
	}
}

func (view *s3NativeView) close() {
	if view.closed {
		return
	}
	view.closed = true
	process := view.command.Process
	children, err := s3NativeChildren(process.Pid)
	if err != nil {
		view.fixture.t.Error("could not inspect native WebView child processes")
	}
	view.requests.Close()
	defer view.responses.Close()
	done := make(chan error, 1)
	go func() { done <- view.command.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			view.fixture.t.Error("native WebView did not exit cleanly")
		}
	case <-time.After(12 * time.Second):
		_ = process.Kill()
		<-done
		view.fixture.t.Error("native WebView did not stop when its fixture pipe closed")
	}
	for _, child := range children {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && syscall.Kill(child, 0) == nil {
			time.Sleep(20 * time.Millisecond)
		}
		if syscall.Kill(child, 0) == nil {
			_ = syscall.Kill(child, syscall.SIGKILL)
			view.fixture.t.Error("native WebView left a child process running")
		}
	}
}

func s3NativeChildren(parent int) ([]int, error) {
	raw, err := exec.Command("/bin/ps", "-axo", "pid=,ppid=").Output()
	if err != nil {
		return nil, err
	}
	var children []int
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == strconv.Itoa(parent) {
			if pid, err := strconv.Atoi(fields[0]); err == nil && pid > 1 {
				children = append(children, pid)
			}
		}
	}
	return children, nil
}

func (view *s3NativeView) killHelper() {
	t := view.fixture.t
	t.Helper()
	children, err := s3NativeChildren(view.command.Process.Pid)
	if err != nil {
		t.Fatal("could not inspect native WebView child processes")
	}
	var helperPID int
	for _, child := range children {
		output, err := exec.Command("/bin/ps", "-p", strconv.Itoa(child), "-o", "comm=").Output()
		if err == nil && filepath.Base(strings.TrimSpace(string(output))) == "evernet-matrix-helper" {
			helperPID = child
			break
		}
	}
	if helperPID == 0 || syscall.Kill(helperPID, syscall.SIGKILL) != nil {
		t.Fatal("could not stop the isolated WebView's Matrix Helper")
	}
	oldGeneration := view.generation
	s3Eventually(t, "Helper exit reaped and a newly scoped native session", func() bool {
		snapshot := s3IPC[bootstrap.Snapshot](t, view, "GetSnapshot")
		if snapshot.SessionGeneration <= oldGeneration || snapshot.Account == nil {
			return false
		}
		view.generation = snapshot.SessionGeneration
		return snapshot.LocalCore == core.StatusHealthy && snapshot.Account.DeviceID == view.account.DeviceID
	}, view.webState)
	s3Reject(t, view, "GetContactCard", map[string]any{"session_generation": oldGeneration}, "stale_session")
	if !errors.Is(syscall.Kill(helperPID, 0), syscall.ESRCH) {
		t.Fatal("restarted WebView left the old Helper running")
	}
}

func (view *s3NativeView) eval(script string) (json.RawMessage, error) {
	deadline := time.Now().Add(50 * time.Second)
	_ = view.requests.SetWriteDeadline(deadline)
	_ = view.responses.SetReadDeadline(deadline)
	if err := json.NewEncoder(view.requests).Encode(s3NativeEvaluation{Script: script, Secondary: view.secondary}); err != nil {
		return nil, errors.New("native request pipe failed")
	}
	var response struct {
		Value  json.RawMessage
		Failed bool
	}
	if err := view.decoder.Decode(&response); err != nil || response.Failed {
		return nil, errors.New("native evaluation failed")
	}
	return response.Value, nil
}

func s3IPC[Value any](t *testing.T, view *s3NativeView, method string, args ...any) Value {
	t.Helper()
	var value Value
	if args == nil {
		args = []any{}
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("%s argument encoding failed", method)
	}
	raw, err := view.eval(fmt.Sprintf(`window.mygo.call("S3NativeBridge.%s", ...%s)`, method, encoded))
	if err != nil || json.Unmarshal(raw, &value) != nil {
		t.Fatalf("%s did not return an IPC result through WKWebView", method)
	}
	return value
}

func s3Request[Value any](t *testing.T, view *s3NativeView, method string, input map[string]any) core.S3Result[Value] {
	t.Helper()
	params := map[string]any{"session_generation": view.generation}
	for key, value := range input {
		params[key] = value
	}
	result := s3IPC[core.S3Result[Value]](t, view, method, params)
	if result.SessionGeneration != params["session_generation"] || (result.OK && result.Revision == 0) {
		t.Fatalf("%s returned a foreign session or invalid revision", method)
	}
	return result
}

func s3OK[Value any](t *testing.T, view *s3NativeView, method string, input map[string]any) Value {
	t.Helper()
	result := s3Request[Value](t, view, method, input)
	if !result.OK || result.Value == nil {
		t.Fatalf("%s failed with %s", method, result.Reason)
	}
	return *result.Value
}

func s3Legacy[Value any](t *testing.T, view *s3NativeView, method string, args ...any) Value {
	t.Helper()
	result := s3IPC[bootstrap.S2Result[Value]](t, view, method, args...)
	if !result.OK || result.Value == nil {
		t.Fatalf("%s failed with %s", method, result.Reason)
	}
	return *result.Value
}

func s3Void(t *testing.T, view *s3NativeView, method string, input map[string]any) {
	t.Helper()
	if result := s3Request[any](t, view, method, input); !result.OK {
		t.Fatalf("%s failed with %s", method, result.Reason)
	}
}

func s3Reject(t *testing.T, view *s3NativeView, method string, input map[string]any, reasons ...string) {
	t.Helper()
	if len(reasons) == 0 {
		reasons = []string{"REASON_FORBIDDEN", "REASON_NOT_FOUND"}
	}
	if reply := s3Request[json.RawMessage](t, view, method, input); reply.OK || reply.Value != nil ||
		!slices.Contains(reasons, reply.Reason) {
		t.Fatalf("%s did not give a definitive refusal (%s)", method, reply.Reason)
	}
}

func s3Eventually(t *testing.T, label string, check func() bool, diagnostic func() string) {
	t.Helper()
	s3Wait(t, check, func() (string, string) { return label, diagnostic() })
}

func s3Wait(t *testing.T, check func() bool, diagnostic func() (string, string)) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) && t.Context().Err() == nil {
		if check() {
			return
		}
		time.Sleep(175 * time.Millisecond)
	}
	label, details := diagnostic()
	t.Fatalf("timed out waiting for %s (last: %s)", label, details)
}

func s3DOM(t *testing.T, view *s3NativeView, label, script string) {
	t.Helper()
	evaluated := false
	s3Eventually(t, label, func() bool {
		raw, err := view.eval(script)
		evaluated = err == nil
		return err == nil && string(raw) == "true"
	}, func() string { return fmt.Sprintf("evaluated=%t %s", evaluated, view.webState()) })
}

func (view *s3NativeView) webState() string {
	value, err := view.eval(`(async () => {
		const field = document.querySelector(".chat-stage textarea");
		const status = document.querySelector(".s3-room-status")?.textContent ?? "";
		const members = document.querySelector('.drawer-container [role=tabpanel][data-state=active] .s3-member-panel section[aria-label="群成员"]');
		const flags = {composer: !!field, composerDisabled: field?.disabled === true, roomStatus: !!document.querySelector(".s3-room-status"),
			authPending: status.includes("重新核实授权"), frozen: status.includes("此群已冻结"), rotating: status.includes("正在更换群密钥"),
			mayQueue: [...document.querySelectorAll(".chat-stage button")].some(node => node.textContent.trim() === "撰写待发消息" && !node.disabled),
			pendingRooms: document.querySelectorAll(".s3-departures details ul ul li button").length,
			memberError: !!members?.querySelector(":scope > [role=alert]"),
			inviteAlert: !!members?.querySelector('form[aria-label="邀请群成员"] [role=alert]'),
			trustChecks: document.querySelectorAll(".s3-checks li").length,
			dialog: !!document.querySelector("dialog[open]"), dialogError: !!document.querySelector("dialog[open] [role=alert]"),
			queueError: !!document.querySelector(".s3-queue .field-error"), activeTab: !!document.querySelector('[role=tab][aria-selected=true]'),
			recovery: !!document.querySelector(".s3-recovery"),
			queueRows: document.querySelectorAll(".s3-queue > li").length};
		const methods = ["GetSnapshot", "GetS2Registration", "RegisterS2Device", "ListRooms", "ListSpaceRooms", "ListSpaceMembers",
			"ListSpaceDepartures", "ConfirmSpaceDeparture", "ListRoomMembers", "InviteToRoom", "ListChatOperations", "SendChatOperation",
			"InspectContactCard", "VerifyContact", "CreateSpaceRoom", "CreateTemporaryRoom"];
		const results = await Promise.all(methods.map(method => window.mygo.call("S3NativeObservation.Calls", method)));
		return {flags, calls: results.flatMap(rows => rows.length ? [rows.at(-1)] : []).sort((left, right) => right.sequence - left.sequence).map(entry =>
			({method: entry.method, phase: entry.phase, ok: entry.ok, reason: entry.reason,
				...(entry.method === "InviteToRoom" ? {event: !!entry.inviteEventID} : {}),
				state: entry.state, generation: entry.generation, revision: entry.revision}))};
	})()`)
	if err != nil {
		return "page unavailable"
	}
	return string(value)
}

func (view *s3NativeView) resetCalls() {
	s3DOM(view.fixture.t, view, "reset Web call observation", `window.mygo.call("S3NativeObservation.Reset")`)
}

func (view *s3NativeView) pageID() uint64 {
	view.fixture.t.Helper()
	raw, err := view.eval(`window.mygo.call("S3NativeObservation.PageID")`)
	var page uint64
	if err != nil || json.Unmarshal(raw, &page) != nil || page == 0 {
		view.fixture.t.Fatal("could not identify the calling WebView")
	}
	return page
}

func (view *s3NativeView) calls(method string) []s3WebCall {
	view.fixture.t.Helper()
	raw, err := view.eval(fmt.Sprintf(`window.mygo.call("S3NativeObservation.Calls", %s)`, s3JS(method)))
	var calls []s3WebCall
	if err != nil || json.Unmarshal(raw, &calls) != nil {
		view.fixture.t.Fatal("could not read the Web call observation")
	}
	return calls
}

func (view *s3NativeView) awaitCall(method string, match func(s3WebCall) bool) s3WebCall {
	t := view.fixture.t
	t.Helper()
	page := view.pageID()
	var last, selected s3WebCall
	var count int
	s3Wait(t, func() bool {
		calls := view.calls(method)
		count = max(count, len(calls))
		for _, call := range calls {
			last = call
			if match(call) {
				if call.PageID != page {
					t.Fatalf("Web %s reply came from another window", method)
				}
				if call.Requested != 0 && call.Generation != call.Requested {
					t.Fatalf("Web %s reply changed session generation (%d to %d)", method, call.Requested, call.Generation)
				}
				if call.OK && call.OperationID != "" && !call.OperationMatches {
					t.Fatalf("Web %s reply changed the operation, action or target", method)
				}
				selected = call
				return true
			}
		}
		return false
	}, func() (string, string) {
		return s3CallDiagnostic(method, count, last, view.webState())
	})
	return selected
}

func s3CallDiagnostic(method string, count int, last s3WebCall, page string) (string, string) {
	label := "Web " + method
	if method != "InviteToRoom" {
		return label, fmt.Sprintf("phase=%s ok=%t reason=%s state=%s generation=%d revision=%d %s",
			last.Phase, last.OK, last.Reason, last.State, last.Generation, last.Revision, page)
	}
	var snapshot struct {
		Flags *struct {
			MemberError bool `json:"memberError"`
			InviteAlert bool `json:"inviteAlert"`
		} `json:"flags"`
		Calls []struct {
			Method, Phase, Reason string
			OK, Event             bool
		} `json:"calls"`
	}
	if json.Unmarshal([]byte(page), &snapshot) != nil {
		snapshot.Flags, snapshot.Calls = nil, nil
	}
	event := last.InviteEventID != ""
	var memberReason string
	for _, call := range snapshot.Calls {
		switch call.Method {
		case "InviteToRoom":
			count = max(count, 1)
			last.Phase, last.OK, last.Reason, event = call.Phase, call.OK, call.Reason, call.Event
		case "ListRoomMembers":
			if call.Phase == "returned" && !call.OK {
				memberReason = s3DiagnosticReason(call.Reason)
			}
		}
	}
	if snapshot.Flags != nil && snapshot.Flags.InviteAlert {
		label = "Web InviteToRoom 邀请入群表单"
	}
	details := fmt.Sprintf("count=%d observed=%t flags=%s", count, count > 0, s3JS(snapshot.Flags))
	if count == 0 {
		details += " submitted=false phase=unobserved"
		if snapshot.Flags != nil && snapshot.Flags.MemberError {
			if !snapshot.Flags.InviteAlert {
				label = "Web ListRoomMembers before InviteToRoom"
			}
			if memberReason != "" {
				details += " memberReason=" + memberReason
			}
		}
		return label, details
	}
	switch last.Phase {
	case "waiting-to-submit":
		details += " submitted=false phase=waiting-to-submit"
	case "submitted", "rejected":
		details += " submitted=true phase=" + last.Phase
	case "held", "returned":
		details += fmt.Sprintf(" submitted=true phase=%s ok=%t event=%t reason=%s",
			last.Phase, last.OK, event, s3DiagnosticReason(last.Reason))
	default:
		details += " phase=unknown"
	}
	return label, details
}

func s3DiagnosticReason(reason string) string {
	if reason == "" {
		return "absent"
	}
	if reason == "stale_session" || v1.Reason_value[reason] > 0 {
		return reason
	}
	return "unknown"
}

func (view *s3NativeView) holdReply(method string) {
	view.holdCall(method, "reply")
}

func (view *s3NativeView) holdCall(method, at string) {
	t := view.fixture.t
	t.Helper()
	s3DOM(t, view, "hold actual Web bridge call", fmt.Sprintf(`window.mygo.call("S3NativeObservation.Hold", %s, %s)`,
		s3JS(method), s3JS(at)))
}

func (view *s3NativeView) releaseReply(method string) {
	t := view.fixture.t
	t.Helper()
	s3DOM(t, view, "release actual Web bridge call", fmt.Sprintf(`window.mygo.call("S3NativeObservation.Release", %s)`, s3JS(method)))
}

func s3JS(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func s3Click(t *testing.T, view *s3NativeView, selector, label string) {
	t.Helper()
	s3ClickNamed(t, view, selector, label, label)
}

func s3ClickNamed(t *testing.T, view *s3NativeView, selector, label, diagnostic string) {
	t.Helper()
	s3DOM(t, view, diagnostic, fmt.Sprintf(`(() => {
		const button = [...document.querySelectorAll(%s)].find(node =>
			(node.getAttribute("aria-label") || node.textContent.trim()) === %s && !node.disabled &&
			node.getAttribute("aria-disabled") !== "true");
		if (!button) return false;
		button.click(); return true
	})()`, s3JS(selector), s3JS(label)))
}

func s3OpenMembers(t *testing.T, view *s3NativeView) {
	t.Helper()
	s3DOM(t, view, "open member drawer", `(() => {
		if (document.querySelector(".drawer-container [role=tablist]")) return true;
		const opener = [...document.querySelectorAll(".chat-heading button")]
			.find(node => node.textContent.trim() === "空间信息");
		if (!opener || opener.disabled) return false;
		opener.click(); return true;
	})()`)
	s3SelectTab(t, view, ".drawer-container", "成员")
	s3DOM(t, view, "visible member panel", `!!document.querySelector('.drawer-container [role=tabpanel][data-state="active"] .s3-member-panel')`)
}

func s3SelectTab(t *testing.T, view *s3NativeView, container, label string) {
	t.Helper()
	s3DOM(t, view, label+" tab selected with a visible panel", fmt.Sprintf(`(() => {
		const tab = [...document.querySelectorAll(%s)]
			.find(node => node.textContent.trim() === %s);
		if (!tab) return false;
		if (tab.getAttribute("aria-selected") !== "true") {
			tab.dispatchEvent(new MouseEvent("mousedown", {bubbles: true, cancelable: true, button: 0}));
			tab.focus();
			return false;
		}
		const panel = document.getElementById(tab.getAttribute("aria-controls"));
		return !!panel && !panel.hidden && panel.getClientRects().length > 0;
	})()`, s3JS(container+" [role=tab]"), s3JS(label)))
}

func s3MemberAction(t *testing.T, view *s3NativeView, section, mxid, label string) {
	t.Helper()
	s3DOM(t, view, "select exact member in active panel", fmt.Sprintf(`(() => {
		const panel = document.querySelector('.drawer-container [role=tabpanel][data-state="active"]');
		const list = [...(panel?.querySelectorAll("section") ?? [])].find(node => node.getAttribute("aria-label") === %s);
		const row = [...(list?.querySelectorAll("li") ?? [])]
			.find(entry => entry.querySelector("span")?.textContent.split(" · ")[0] === %s);
		const button = [...(row?.querySelectorAll("button") ?? [])].find(node => node.textContent.trim() === %s);
		if (!button || button.disabled || !button.getClientRects().length) return false;
		button.click(); return true;
	})()`, s3JS(section), s3JS(mxid), s3JS(label)))
}

func s3Fill(t *testing.T, view *s3NativeView, selector, value string) {
	t.Helper()
	s3DOM(t, view, "form input", fmt.Sprintf(`(() => {
		const field = document.querySelector(%s);
		if (!field || field.disabled) return false;
		const type = field.tagName === "TEXTAREA" ? HTMLTextAreaElement : HTMLInputElement;
		Object.getOwnPropertyDescriptor(type.prototype, "value").set.call(field, %s);
		field.dispatchEvent(new Event("input", {bubbles:true}));
		return true
	})()`, s3JS(selector), s3JS(value)))
}

func s3OpenRoom(t *testing.T, view *s3NativeView, spaceName, roomName string) {
	t.Helper()
	s3DOM(t, view, "room selector reachable", `(() => {
		if (!document.querySelector(".workspace-primary[inert]")) return true;
		const close = document.querySelector('.drawer-container button[aria-label^="关闭"]');
		if (close) close.click();
		return false;
	})()`)
	if spaceName == "" {
		spaceName = "私聊"
	}
	s3DOM(t, view, "select room workspace", fmt.Sprintf(`(() => {
		const button = [...document.querySelectorAll(".space-rail button")]
			.find(node => node.getAttribute("aria-label") === %s);
		if (!button) return false;
		if (button.getAttribute("aria-pressed") === "true") return true;
		button.click(); return false;
	})()`, s3JS(spaceName)))
	s3DOM(t, view, "conversation selector", fmt.Sprintf(`(() => {
		const button = [...document.querySelectorAll(".conversation-list button")]
			.find(node => node.querySelector(".truncate")?.textContent === %s);
		if (!button) return false;
		button.click(); return true;
	})()`, s3JS(roomName)))
	s3DOM(t, view, "selected conversation is current", fmt.Sprintf(`(() => {
		const active = document.querySelector('.conversation-list button[aria-current=true] .truncate');
		return active?.textContent === %s;
	})()`, s3JS(roomName)))
}

func (fixture *s3NativeFixture) fault(action string, args ...string) {
	t := fixture.t
	t.Helper()
	path := os.Getenv("EVERNET_VERIFY_S3_FAULT")
	if path == "" {
		t.Fatal("EVERNET_VERIFY_S3_FAULT is required by this real-service scenario")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, path, append([]string{action}, args...)...)
	if err := command.Run(); err != nil {
		t.Fatalf("isolated stack fault command %s failed", action)
	}
}

func (fixture *s3NativeFixture) restoreFault(action string, args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Getenv("EVERNET_VERIFY_S3_FAULT"), append([]string{action}, args...)...)
	if err := command.Run(); err != nil {
		fixture.t.Errorf("isolated stack cleanup command %s failed", action)
	}
}

func (fixture *s3NativeFixture) pauseMessageKeys(view *s3NativeView, roomID string) {
	fixture.t.Cleanup(func() { fixture.restoreFault("resume-message-keys", view.account.MXID, roomID) })
	fixture.fault("pause-message-keys", view.account.MXID, roomID)
}

func (fixture *s3NativeFixture) scanStores(profile string, live ...bool) {
	t := fixture.t
	t.Helper()
	if len(live) > 0 && live[0] {
		samples, err := fixture.inspectKeychain("credentials", profile)
		if err != nil || len(samples) < 2 || len(samples[0]) != 32 || len(samples[1]) == 0 {
			t.Fatal("could not sample the isolated profile's SQLCipher key and session credentials")
		}
		fixture.samples[profile] = append(fixture.samples[profile], samples...)
	}
	var encrypted, wal bool
	err := filepath.WalkDir(filepath.Join(fixture.root, profile), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name := entry.Name()
		if !strings.Contains(name, ".sqlite3") && !strings.HasSuffix(name, ".db") &&
			!strings.HasSuffix(name, ".db-wal") && !strings.HasSuffix(name, ".db-shm") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if name == "evernet-local.sqlite3" && len(data) > 0 {
			encrypted = true
		}
		wal = wal || (strings.HasSuffix(name, "-wal") && len(data) > 32)
		if bytes.HasPrefix(data, []byte("SQLite format 3\x00")) {
			return errors.New("unencrypted SQLite header")
		}
		for _, marker := range fixture.markers {
			if bytes.Contains(data, []byte(marker)) {
				return errors.New("plaintext leaked into a database or WAL")
			}
		}
		for _, sample := range fixture.samples[profile] {
			if len(sample) > 0 && bytes.Contains(data, sample) {
				return errors.New("Keychain material appeared in a database or WAL")
			}
		}
		return nil
	})
	if err != nil || !encrypted || (len(live) > 0 && live[0] && !wal) {
		t.Fatal("could not verify the encrypted S3 database and its WAL files")
	}
}

func s3Room(t *testing.T, view *s3NativeView, roomID string, usable func(core.S3Room) bool) core.S3Room {
	t.Helper()
	var selected core.S3Room
	var last core.S3Result[core.S3Page[core.S3Room]]
	var membership, state string
	var bound bool
	s3Eventually(t, "room projection", func() bool {
		page := s3Request[core.S3Page[core.S3Room]](t, view, "ListRooms", nil)
		last = page
		if page.OK && page.Value != nil {
			for _, room := range page.Value.Items {
				if roomID != "" && room.RoomID != roomID {
					continue
				}
				membership, state, bound = room.Membership, "", room.BindingID != ""
				if room.Send != nil {
					state = room.Send.State
				} else if room.Trust != nil {
					state = room.Trust.State
				}
				if usable(room) {
					selected = room
					return true
				}
			}
		}
		return false
	}, func() string {
		return fmt.Sprintf("ok=%t reason=%s generation=%d revision=%d membership=%s send=%s bound=%t",
			last.OK, last.Reason, last.SessionGeneration, last.Revision, membership, state, bound)
	})
	return selected
}

func s3JoinInvite(t *testing.T, view *s3NativeView, invite core.S3RoomInvite) core.S3Room {
	t.Helper()
	s3Room(t, view, invite.RoomID, func(room core.S3Room) bool {
		return room.Membership == "invited" && room.InviteEventID == invite.InviteEventID
	})
	return s3OK[core.S3Room](t, view, "AcceptRoomInvite", map[string]any{
		"room_id": invite.RoomID, "invite_event_id": invite.InviteEventID,
	})
}

func s3VerifyPeer(t *testing.T, view, peer *s3NativeView) {
	t.Helper()
	card := s3OK[string](t, peer, "GetContactCard", nil)
	contact := s3OK[core.S3ContactCard](t, view, "InspectContactCard", map[string]any{"uri": card})
	if contact.MXID != peer.account.MXID {
		t.Fatal("inspected contact did not match the peer")
	}
	s3Void(t, view, "VerifyContact", map[string]any{"contact": contact})
}

func s3VerifiedDevice(t *testing.T, view *s3NativeView, profile string) *s3NativeView {
	t.Helper()
	ticket := s3IPC[bootstrap.RecoveryRevealTicket](t, view, "SetupRecoveryKey")
	key := s3IPC[string](t, view, "ClaimOneTimeRecoveryKey", ticket.RevealToken)
	if key == "" {
		t.Fatal("temporary recovery key was unavailable")
	}
	view.fixture.markers = append(view.fixture.markers, key)
	second := view.fixture.launch(profile)
	snapshot := s3IPC[bootstrap.Snapshot](t, second, "GetSnapshot")
	s3IPC[bootstrap.Account](t, second, "SignInForHomeserver", snapshot.Homeserver.DefaultURL,
		view.credentials.Username, view.credentials.Password)
	s3IPC[bootstrap.Account](t, second, "RecoverWithKey", key)
	second.awaitAccount()
	second.credentials = view.credentials
	if second.account.DeviceID == view.account.DeviceID {
		t.Fatal("recovery did not obtain a separate verified device")
	}
	return second
}

func s3CheckUnverifiedDevice(t *testing.T, view, verified *s3NativeView, revision uint64, hidden ...string) {
	t.Helper()
	current := s3IPC[bootstrap.Snapshot](t, view, "GetSnapshot")
	trusted := s3IPC[bootstrap.Snapshot](t, verified, "GetSnapshot")
	if current.SessionState != "ready" || current.Account == nil || current.SessionGeneration != 0 ||
		revision == 0 || current.SessionRevision != revision || current.Account.VerificationState != "unverified" ||
		current.Account.MXID == "" || current.Account.MXID != view.account.MXID || current.Account.DeviceID == "" ||
		current.Account.DeviceID != view.account.DeviceID || trusted.Account == nil || trusted.SessionState != "ready" ||
		trusted.Account.MXID != current.Account.MXID || trusted.Account.MXID != verified.account.MXID ||
		trusted.Account.DeviceID == "" || trusted.Account.DeviceID == current.Account.DeviceID ||
		trusted.Account.DeviceID != verified.account.DeviceID || trusted.Account.VerificationState != "verified" ||
		trusted.SessionGeneration == 0 || trusted.SessionGeneration != verified.generation {
		t.Fatal("expected the same signed-in account on distinct verified and unverified devices")
	}
	devices := s3IPC[[]bootstrap.DeviceInfo](t, view, "ListDevices")
	if !slices.ContainsFunc(devices, func(device bootstrap.DeviceInfo) bool {
		return device.IsCurrent && device.DeviceID == current.Account.DeviceID && !device.Verified
	}) || !slices.ContainsFunc(devices, func(device bootstrap.DeviceInfo) bool {
		return !device.IsCurrent && device.DeviceID == trusted.Account.DeviceID
	}) {
		t.Fatal("the live device list did not confirm the separate unverified login")
	}
	s3DOM(t, view, "same unverified device remains at the verification screen without S3", fmt.Sprintf(`(async () => {
		const snapshot = await window.mygo.call("BootstrapBridge.GetSnapshot");
		const identity = document.querySelector('[data-auth="verification-required"] .homeserver-address');
		return snapshot.sessionState === "ready" && snapshot.sessionRevision === %d &&
			snapshot.account?.mxid === %s && snapshot.account.deviceId === %s &&
			snapshot.account.verificationState === "unverified" && snapshot.sessionGeneration === undefined &&
			identity?.textContent === snapshot.account.mxid + " · " + snapshot.account.deviceId &&
			!document.querySelector(".chat-stage, .s3-messages");
	})()`, revision, s3JS(view.account.MXID), s3JS(view.account.DeviceID)))
	for _, body := range hidden {
		raw, err := view.eval(fmt.Sprintf(`!document.body.textContent.includes(%s)`, s3JS(body)))
		if err != nil || string(raw) != "true" {
			t.Fatal("the unverified device exposed group content")
		}
	}
}

func s3Operation(t *testing.T, view *s3NativeView, roomID string, match func(core.S3Operation) bool) core.S3Operation {
	t.Helper()
	var selected core.S3Operation
	var last core.S3Result[core.S3Page[core.S3Operation]]
	var states map[string]int
	s3Eventually(t, "operation state in the encrypted queue", func() bool {
		states = map[string]int{}
		input := map[string]any{"room_id": roomID, "limit": 24}
		for range 32 {
			page := s3Request[core.S3Page[core.S3Operation]](t, view, "ListChatOperations", input)
			last = page
			if !page.OK || page.Value == nil {
				return false
			}
			for _, operation := range page.Value.Items {
				states[operation.State+"/"+operation.Reason]++
				if match(operation) {
					selected = operation
					return true
				}
			}
			if page.Value.NextCursor == nil {
				return false
			}
			input["cursor"] = *page.Value.NextCursor
		}
		return false
	}, func() string {
		return fmt.Sprintf("ok=%t reason=%s generation=%d revision=%d states=%v",
			last.OK, last.Reason, last.SessionGeneration, last.Revision, states)
	})
	return selected
}

func s3Enqueue(t *testing.T, view *s3NativeView, roomID, id string, action core.S3ChatAction) core.S3Operation {
	t.Helper()
	result := s3OK[core.S3Operation](t, view, "SendChatOperation", map[string]any{
		"room_id": roomID, "operation_id": id, "action": action,
	})
	if result.OperationID != id || result.RoomID != roomID || result.Action.Kind != action.Kind ||
		result.Action.TargetEventID != action.TargetEventID {
		t.Fatal("operation acknowledgement did not preserve its original identity")
	}
	return result
}

func s3Sent(t *testing.T, view *s3NativeView, roomID, id string) core.S3Operation {
	t.Helper()
	return s3Operation(t, view, roomID, func(operation core.S3Operation) bool {
		return operation.OperationID == id && operation.State == "sent" && operation.EventID != ""
	})
}

func s3Timeline(t *testing.T, view *s3NativeView, roomID string, last *core.S3Result[core.S3Page[core.S3TimelineItem]]) ([]core.S3TimelineItem, bool) {
	t.Helper()
	input := map[string]any{"room_id": roomID}
	var items []core.S3TimelineItem
	for range 32 {
		page := s3Request[core.S3Page[core.S3TimelineItem]](t, view, "ListTimeline", input)
		*last = page
		if !page.OK || page.Value == nil {
			return nil, false
		}
		items = append(items, page.Value.Items...)
		if page.Value.NextCursor == nil {
			return items, true
		}
		input["cursor"] = *page.Value.NextCursor
	}
	t.Fatal("native timeline did not finish paging")
	return nil, false
}

func s3AwaitTexts(t *testing.T, view *s3NativeView, roomID string, required, forbidden []string) {
	t.Helper()
	var last core.S3Result[core.S3Page[core.S3TimelineItem]]
	var eventCount, matched int
	s3Eventually(t, "expected decrypted timeline without forbidden text", func() bool {
		items, ok := s3Timeline(t, view, roomID, &last)
		eventCount, matched = len(items), 0
		if !ok {
			return false
		}
		seen := make(map[string]int)
		for _, item := range items {
			if item.Text == nil {
				continue
			}
			for _, text := range forbidden {
				if strings.Contains(*item.Text, text) {
					t.Fatal("a deleted or unauthorized body reached the native timeline")
				}
			}
			seen[*item.Text]++
		}
		for _, text := range required {
			if seen[text] == 1 {
				matched++
			}
		}
		return matched == len(required)
	}, func() string {
		return fmt.Sprintf("ok=%t reason=%s generation=%d revision=%d events=%d matches=%d/%d",
			last.OK, last.Reason, last.SessionGeneration, last.Revision, eventCount, matched, len(required))
	})
}

func s3AwaitRedaction(t *testing.T, view *s3NativeView, roomID, eventID string) {
	t.Helper()
	var last core.S3Result[core.S3Page[core.S3TimelineItem]]
	var seen string
	s3Eventually(t, "redaction of the original event", func() bool {
		items, ok := s3Timeline(t, view, roomID, &last)
		return ok && slices.ContainsFunc(items, func(item core.S3TimelineItem) bool {
			if item.EventID != eventID {
				return false
			}
			seen = item.Kind
			return item.Kind == "redacted" && item.Text == nil
		})
	}, func() string {
		return fmt.Sprintf("ok=%t reason=%s generation=%d revision=%d target_kind=%s",
			last.OK, last.Reason, last.SessionGeneration, last.Revision, seen)
	})
}

func s3AwaitOperationEvent(t *testing.T, view *s3NativeView, roomID string, operation core.S3Operation) {
	t.Helper()
	if operation.EventID == "" || operation.Action.Text == nil {
		t.Fatal("a confirmed text operation did not include its event")
	}
	var last core.S3Result[core.S3Page[core.S3TimelineItem]]
	var copies int
	s3Eventually(t, "exact confirmed event appeared once in the peer timeline", func() bool {
		items, ok := s3Timeline(t, view, roomID, &last)
		copies = 0
		exact := false
		for _, item := range items {
			if item.Text != nil && *item.Text == *operation.Action.Text {
				copies++
				exact = exact || item.EventID == operation.EventID
			}
		}
		return ok && exact && copies == 1
	}, func() string {
		return fmt.Sprintf("ok=%t reason=%s generation=%d revision=%d matching_bodies=%d",
			last.OK, last.Reason, last.SessionGeneration, last.Revision, copies)
	})
}

func s3Rendered(t *testing.T, view *s3NativeView, required, forbidden []string) {
	t.Helper()
	if required == nil {
		required = []string{}
	}
	if forbidden == nil {
		forbidden = []string{}
	}
	s3DOM(t, view, "authorized WebView transcript", fmt.Sprintf(`(() => {
		const stage = document.querySelector(".chat-stage");
		if (!stage) return false;
		const content = stage.textContent;
		return %s.every(value => content.includes(value)) && %s.every(value => !content.includes(value))
	})()`, s3JS(required), s3JS(forbidden)))
}

func s3ReadyDirect(t *testing.T, fixture *s3NativeFixture) (*s3NativeView, *s3NativeView, string) {
	t.Helper()
	alice, bob := fixture.account("a"), fixture.account("b")
	s3Click(t, alice, ".space-rail button", "私聊")
	s3Click(t, alice, "button", "名片与私聊")
	s3Click(t, alice, "dialog[open] button", "我的名片")
	s3DOM(t, alice, "local contact QR", `!!document.querySelector("dialog[open] svg.s3-qr")`)
	bobCard := s3OK[string](t, bob, "GetContactCard", nil)
	contact := s3OK[core.S3ContactCard](t, alice, "InspectContactCard", map[string]any{"uri": bobCard})
	fingerprint := []byte(contact.MasterKeyFingerprint)
	if len(fingerprint) == 0 {
		t.Fatal("card fingerprint was missing")
	}
	if fingerprint[0] == 'A' {
		fingerprint[0] = 'B'
	} else {
		fingerprint[0] = 'A'
	}
	contact.MasterKeyFingerprint = string(fingerprint)
	s3Reject(t, alice, "VerifyContact", map[string]any{"contact": contact})
	s3Fill(t, alice, `dialog[open] input[maxlength="3000"]`, bobCard)
	s3Click(t, alice, "dialog[open] button", "查看指纹")
	s3Click(t, alice, "dialog[open] button", "确认指纹一致")
	s3Click(t, alice, "dialog[open] button", "发送私聊邀请")
	var invite core.S3RoomInvite
	var last core.S3Result[core.S3Page[core.S3RoomInvite]]
	s3Eventually(t, "inbound direct invitation", func() bool {
		page := s3Request[core.S3Page[core.S3RoomInvite]](t, bob, "ListRoomInvites", nil)
		last = page
		if page.OK && page.Value != nil && len(page.Value.Items) == 1 {
			invite = page.Value.Items[0]
			return invite.InviterMXID == alice.account.MXID
		}
		return false
	}, func() string {
		return fmt.Sprintf("ok=%t reason=%s generation=%d revision=%d", last.OK, last.Reason, last.SessionGeneration, last.Revision)
	})
	invited := s3Room(t, bob, invite.RoomID, func(room core.S3Room) bool { return room.Membership == "invited" })
	s3Reject(t, bob, "AcceptRoomInvite", map[string]any{"room_id": invite.RoomID, "invite_event_id": invite.InviteEventID})
	name := invited.Name
	if name == "" {
		name = alice.account.MXID
	}
	s3OpenRoom(t, bob, "", name)
	s3Click(t, bob, "button", "核验对方名片")
	s3VerifyOpenContact(t, bob, alice)
	s3Click(t, bob, "button", "接受邀请")
	for _, view := range []*s3NativeView{alice, bob} {
		s3Room(t, view, invite.RoomID, func(room core.S3Room) bool {
			return room.Membership == "joined" && room.Trust != nil && room.Trust.State == "verified"
		})
	}
	return alice, bob, invite.RoomID
}

func s3UIMessage(t *testing.T, view *s3NativeView, text string) {
	t.Helper()
	s3Fill(t, view, ".chat-stage textarea", text)
	s3Click(t, view, ".chat-stage button", "发送消息")
}

func s3RequireComposer(t *testing.T, view *s3NativeView) {
	t.Helper()
	s3DOM(t, view, "composer enabled for normal text", `!!document.querySelector(".chat-stage textarea:not(:disabled)")`)
}

func s3MessageAction(t *testing.T, view *s3NativeView, text, action string) {
	t.Helper()
	s3DOM(t, view, "timeline "+action, fmt.Sprintf(`(() => {
		const row = [...document.querySelectorAll(".s3-messages .message-list > li")]
			.find(entry => entry.querySelector("p")?.textContent === %s);
		const control = [...(row?.querySelectorAll("button") ?? [])]
			.find(button => button.textContent.trim() === %s && !button.disabled);
		if (!control) return false;
		control.click(); return true;
	})()`, s3JS(text), s3JS(action)))
}

func s3UISubmitted(t *testing.T, view *s3NativeView, roomID, action, targetID string) s3WebCall {
	t.Helper()
	return view.awaitCall("SendChatOperation", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.Generation == view.generation && call.Revision > 0 &&
			call.RoomID == roomID && call.OperationID != "" && call.Action == action && call.TargetEventID == targetID
	})
}

func s3UIRecover(t *testing.T, view *s3NativeView, roomID string) {
	t.Helper()
	view.resetCalls()
	s3Click(t, view, "button", "恢复本机历史")
	call := view.awaitCall("RestoreRoomHistory", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.RoomID == roomID && call.Generation == view.generation
	})
	keyLabels := map[string]string{"local_present": "本机已有密钥", "restored_from_backup": "已从备份恢复密钥"}
	cipherLabels := map[string]string{"present_decrypted": "密文存在且已解密", "present_undecryptable": "密文存在，暂无法解密"}
	if keyLabels[call.KeyRecovery] == "" || cipherLabels[call.CiphertextStatus] == "" {
		t.Fatalf("recovery did not report usable keys and existing ciphertext (%s, %s)", call.KeyRecovery, call.CiphertextStatus)
	}
	s3DOM(t, view, "separate actual key and ciphertext outcomes", fmt.Sprintf(`(() => {
		const values = [...document.querySelectorAll(".s3-recovery dd")].map(node => node.textContent);
		return values.length === 2 && values[0] === %s && values[1] === %s;
	})()`, s3JS(keyLabels[call.KeyRecovery]), s3JS(cipherLabels[call.CiphertextStatus])))
}

func s3UIClear(t *testing.T, view *s3NativeView, roomID string) {
	t.Helper()
	view.resetCalls()
	s3Click(t, view, "button", "清理本机历史")
	s3Click(t, view, "dialog[open] button", "确认清理")
	view.awaitCall("ClearRoomHistory", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.RoomID == roomID && call.Generation == view.generation
	})
}

func s3NoOperationBodies(t *testing.T, view *s3NativeView, roomID string, ids ...string) {
	t.Helper()
	input := map[string]any{"room_id": roomID}
	for range 32 {
		page := s3OK[core.S3Page[core.S3Operation]](t, view, "ListChatOperations", input)
		if slices.ContainsFunc(page.Items, func(operation core.S3Operation) bool {
			return slices.Contains(ids, operation.OperationID)
		}) {
			t.Fatal("a removed operation was exposed through the native queue")
		}
		if page.NextCursor == nil {
			return
		}
		input["cursor"] = *page.NextCursor
	}
	t.Fatal("queue scan did not finish")
}

func runS3NativeDirect(t *testing.T) {
	fixture := newS3NativeFixture(t)
	alice, bob, roomID := s3ReadyDirect(t, fixture)
	second := s3VerifiedDevice(t, alice, "cache-a")
	second.register()
	s3VerifyPeer(t, second, bob)
	s3Room(t, second, roomID, func(room core.S3Room) bool {
		return room.Membership == "joined" && room.Trust != nil && room.Trust.State == "verified"
	})
	original, edited, replyText := "s3-original-"+rand.Text(), "s3-edit-"+rand.Text(), "> 5 "+rand.Text()
	fixture.markers = append(fixture.markers, original, edited, replyText)
	s3OpenDirect(t, alice, roomID)
	s3UIMessage(t, alice, original)
	first := s3Operation(t, alice, roomID, func(operation core.S3Operation) bool {
		return operation.State == "sent" && operation.Action.Text != nil && *operation.Action.Text == original
	})
	if call := s3UISubmitted(t, alice, roomID, "text", ""); call.OperationID != first.OperationID {
		t.Fatal("Web composer discarded its original operation")
	}
	s3AwaitTexts(t, bob, roomID, []string{original}, nil)
	s3Rendered(t, bob, []string{original}, []string{})
	s3MessageAction(t, bob, original, "回复")
	s3UIMessage(t, bob, replyText)
	reply := s3Sent(t, bob, roomID, s3UISubmitted(t, bob, roomID, "reply", first.EventID).OperationID)
	if repeated := s3Enqueue(t, bob, roomID, reply.OperationID, reply.Action); repeated.EventID != reply.EventID || repeated.State != "sent" {
		t.Fatal("a repeated reply did not reconcile to its original event")
	}
	s3AwaitTexts(t, alice, roomID, []string{replyText}, nil)
	s3AwaitTexts(t, second, roomID, []string{replyText}, nil)
	s3OK[core.S3PrivateUnread](t, bob, "MarkReadPrivately", map[string]any{"room_id": roomID, "event_id": first.EventID})
	unread := s3OK[core.S3PrivateUnread](t, alice, "MarkReadPrivately", map[string]any{"room_id": roomID, "event_id": reply.EventID})
	if unread.LastReadEventID == nil || *unread.LastReadEventID != reply.EventID {
		t.Fatal("private unread acknowledgement lost its event")
	}
	s3Room(t, second, roomID, func(room core.S3Room) bool {
		return room.Unread.LastReadEventID != nil && *room.Unread.LastReadEventID == reply.EventID && room.Unread.UnreadCount == 0
	})
	s3Room(t, bob, roomID, func(room core.S3Room) bool {
		return room.Unread.LastReadEventID != nil && *room.Unread.LastReadEventID == first.EventID
	})
	s3MessageAction(t, alice, original, "编辑")
	s3UIMessage(t, alice, edited)
	edit := s3Sent(t, alice, roomID, s3UISubmitted(t, alice, roomID, "edit", first.EventID).OperationID)
	if repeated := s3Enqueue(t, alice, roomID, edit.OperationID, edit.Action); repeated.EventID != edit.EventID || repeated.State != "sent" {
		t.Fatal("a repeated edit did not reconcile to its original event")
	}
	s3AwaitTexts(t, bob, roomID, []string{edited}, nil)
	s3AwaitTexts(t, bob, roomID, []string{edited}, []string{original})
	s3Rendered(t, bob, []string{edited}, []string{original})

	s3AwaitTexts(t, second, roomID, []string{edited}, nil)
	s3AwaitTexts(t, second, roomID, []string{edited}, []string{original})
	fixture.scanStores(alice.profile, true)
	fixture.scanStores(bob.profile, true)
	fixture.scanStores(second.profile, true)
	bob.close()
	s3OpenDirect(t, second, roomID)
	s3Rendered(t, second, []string{edited}, []string{original})
	second.holdReply("SendChatOperation")
	s3MessageAction(t, second, edited, "撤回")
	s3Click(t, second, "dialog[open] button", "确认撤回")
	redaction := second.awaitCall("SendChatOperation", func(call s3WebCall) bool {
		return call.Phase == "held" && call.OK && call.Generation == second.generation && call.RoomID == roomID &&
			call.OperationID != "" && call.Action == "redact" && call.TargetEventID == first.EventID
	})
	redacted := s3Sent(t, second, roomID, redaction.OperationID)
	second.crash()
	s3ProfileUnlocked(t, second)
	fixture.scanStores(second.profile)
	second = second.restart()
	if repeated := s3Enqueue(t, second, roomID, redaction.OperationID, redacted.Action); repeated.EventID != redacted.EventID || repeated.State != "sent" {
		t.Fatal("redaction repeated after losing its Web reply did not keep the same event")
	}
	s3AwaitRedaction(t, alice, roomID, first.EventID)
	s3AwaitTexts(t, alice, roomID, []string{replyText}, []string{original, edited})
	s3Rendered(t, alice, []string{"消息已撤回", replyText}, []string{original, edited})
	checkRemoved := func(sender *s3NativeView) {
		s3NoOperationBodies(t, sender, roomID, first.OperationID, edit.OperationID)
		for _, operation := range []core.S3Operation{first, edit} {
			s3Reject(t, sender, "RetryChatOperation", map[string]any{"operation_id": operation.OperationID}, "REASON_NOT_FOUND")
		}
	}
	checkRemoved(alice)
	s3UIClear(t, alice, roomID)
	s3Rendered(t, alice, nil, []string{original, edited, replyText})
	checkRemoved(alice)
	alice = alice.restart()
	s3OpenDirect(t, alice, roomID)
	s3AwaitTexts(t, alice, roomID, nil, []string{original, edited, replyText})
	checkRemoved(alice)
	s3UIRecover(t, alice, roomID)
	s3AwaitTexts(t, alice, roomID, []string{replyText}, []string{original, edited})
	s3Rendered(t, alice, []string{replyText}, []string{original, edited})
	checkRemoved(alice)
	fixture.scanStores(alice.profile)
	bob = bob.restart()
	s3AwaitTexts(t, bob, roomID, []string{replyText}, []string{original, edited})
	s3AwaitRedaction(t, bob, roomID, first.EventID)
	direct := s3Room(t, bob, roomID, func(room core.S3Room) bool { return room.Membership == "joined" })
	name := direct.Name
	if name == "" {
		name = direct.PeerMXID
	}
	s3OpenRoom(t, bob, "", name)
	s3Rendered(t, bob, []string{"消息已撤回", replyText}, []string{original, edited})
	s3Void(t, bob, "ClearRoomHistory", map[string]any{"room_id": roomID})
	bob = bob.restart()
	s3AwaitTexts(t, bob, roomID, nil, []string{original, edited, replyText})
	restored := s3OK[core.S3RecoveryResult](t, bob, "RestoreRoomHistory", map[string]any{"room_id": roomID})
	if restored.KeyRecovery == nil || restored.CiphertextStatus == "" {
		t.Fatal("history recovery omitted key or ciphertext status")
	}
	s3AwaitTexts(t, bob, roomID, []string{replyText}, []string{original, edited})
	fixture.scanStores(bob.profile)

	s3IPC[[]bootstrap.DeviceInfo](t, alice, "DeleteDevice", second.account.DeviceID, alice.credentials.Password)
	s3Eventually(t, "revoked Matrix device released its session", func() bool {
		snapshot := s3IPC[bootstrap.Snapshot](t, second, "GetSnapshot")
		return snapshot.Account == nil && snapshot.SessionGeneration == 0
	}, second.webState)
	s3Reject(t, second, "GetContactCard", nil, "stale_session")
	s3ProfileUnlocked(t, second)
	s3KeychainCleared(t, second)

	previous := bob.generation
	s3IPC[bootstrap.Account](t, bob, "ResetCryptoIdentity", bob.credentials.Password)
	s3Room(t, alice, roomID, func(room core.S3Room) bool {
		return room.Trust != nil && room.Trust.State != "verified"
	})
	s3DOM(t, alice, "composer blocked after peer key change",
		`!!document.querySelector('.chat-stage textarea:disabled')`)
	bob.confirmRotatedAccount()
	if bob.generation <= previous {
		t.Fatal("identity reset did not publish a new generation")
	}
	s3Reject(t, bob, "GetContactCard", map[string]any{"session_generation": previous}, "stale_session")
	old := bob.generation
	s3IPC[any](t, bob, "SignOut")
	s3Reject(t, bob, "GetContactCard", map[string]any{"session_generation": old}, "stale_session")
	snapshot := s3IPC[bootstrap.Snapshot](t, bob, "GetSnapshot")
	if snapshot.Account != nil || snapshot.SessionGeneration != 0 {
		t.Fatal("logout retained an active account or chat session")
	}
	s3ProfileUnlocked(t, bob)
	s3KeychainCleared(t, bob)
	bob.close()
	if fresh := fixture.launch("b"); s3IPC[bootstrap.Snapshot](t, fresh, "GetSnapshot").Account != nil {
		t.Fatal("a signed-out profile returned after reopening its storage")
	}
}

func (view *s3NativeView) confirmRotatedAccount() {
	t := view.fixture.t
	t.Helper()
	previous, account := view.generation, view.account
	view.checkRegistration(true)
	s3Click(t, view, `section[aria-label="联机账号冻结"] button`, "查看冻结详情")
	registration := s3IPC[bootstrap.S2Result[bootstrap.S2Registration]](t, view, "GetS2Registration")
	if !registration.OK && registration.Reason != "REASON_ACCOUNT_KEY_FROZEN" {
		t.Fatalf("registration check did not report the controlled account freeze (%s)", registration.Reason)
	}
	if registration.Value == nil || registration.Value.PreviousFingerprint == "" || registration.Value.CurrentFingerprint == "" {
		view.resetCalls()
		s3Click(t, view, "dialog[open] button", "重试登记")
		view.awaitCall("RegisterS2Device", func(call s3WebCall) bool {
			return call.Phase == "returned" && call.OK && call.State == "frozen"
		})
		registration = s3IPC[bootstrap.S2Result[bootstrap.S2Registration]](t, view, "GetS2Registration")
	}
	frozen := registration.Value
	if !registration.OK || frozen == nil || frozen.State != "frozen" || frozen.Reason != "REASON_ACCOUNT_KEY_FROZEN" ||
		frozen.PreviousFingerprint == "" || frozen.CurrentFingerprint == "" || frozen.PreviousFingerprint == frozen.CurrentFingerprint {
		t.Fatal("rotation did not freeze the original business registration")
	}
	operator := os.Getenv("EVERNET_VERIFY_S3_CONFIRM_ACCOUNT_KEY")
	if operator == "" {
		t.Fatal("set EVERNET_VERIFY_S3_CONFIRM_ACCOUNT_KEY to the isolated control-plane operator command wrapper")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, operator, view.account.MXID, frozen.PreviousFingerprint, frozen.CurrentFingerprint).Run(); err != nil {
		t.Fatal("isolated s2-confirm-account-key failed")
	}
	view.resetCalls()
	s3Click(t, view, "dialog[open] button", "重试登记")
	registered := view.awaitCall("RegisterS2Device", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.State == "registered"
	})
	s3DOM(t, view, "finish registration or replace the frozen workspace", `(() => {
		const dialog = document.querySelector("dialog[open]");
		if (!dialog) return true;
		const done = [...dialog.querySelectorAll("button")].find(node => node.textContent.trim() === "完成");
		if (done && !done.disabled && done.getAttribute("aria-disabled") !== "true") done.click();
		return false;
	})()`)
	view.awaitAccount()
	if view.generation <= previous || view.account.MXID != account.MXID || view.account.DeviceID != account.DeviceID ||
		view.account.HomeserverURL != account.HomeserverURL {
		t.Fatal("registration did not restore the same verified device in a new session")
	}
	snapshot := view.awaitCall("GetSnapshot", func(call s3WebCall) bool {
		return call.Sequence > registered.Sequence && call.Phase == "returned" && call.State == "online" &&
			call.Generation == view.generation
	})
	view.awaitCall("GetS2Registration", func(call s3WebCall) bool {
		return call.Sequence > snapshot.Sequence && call.Phase == "returned" && call.OK && call.State == "registered"
	})
	view.awaitCall("ListRooms", func(call s3WebCall) bool {
		return call.Sequence > snapshot.Sequence && call.Phase == "returned" && call.OK && call.Generation == view.generation
	})
	s3DOM(t, view, "new chat workspace after account confirmation", `!!document.querySelector(".chat-stage") &&
		!document.querySelector('dialog[open], section[aria-label="联机设备登记"], section[aria-label="联机账号冻结"]')`)
	s3Reject(t, view, "GetContactCard", map[string]any{"session_generation": previous}, "stale_session")
}

func s3OpenDirect(t *testing.T, view *s3NativeView, roomID string) {
	t.Helper()
	room := s3Room(t, view, roomID, func(room core.S3Room) bool { return room.Membership == "joined" })
	name := room.Name
	if name == "" {
		name = room.PeerMXID
	}
	s3OpenRoom(t, view, "", name)
}

func s3ProfileUnlocked(t *testing.T, view *s3NativeView) {
	t.Helper()
	viewRoot := filepath.Join(view.fixture.root, view.profile)
	locks := 0
	if err := filepath.WalkDir(viewRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Name() != ".profile.lock" {
			return err
		}
		file, err := os.OpenFile(path, os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer file.Close()
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return err
		}
		locks++
		return nil
	}); err != nil || locks == 0 {
		t.Fatal("session termination did not release the encrypted profile lock")
	}
}

func s3KeychainCleared(t *testing.T, view *s3NativeView) {
	t.Helper()
	if _, err := view.fixture.inspectKeychain("assert-cleared", view.profile); err != nil {
		t.Fatal("session termination left credentials in its isolated Keychain profile")
	}
}

func s3NativeSpace(t *testing.T, owner, bob, carol *s3NativeView) bootstrap.S2Space {
	t.Helper()
	if departures := s3OK[[]core.S3SpaceDeparture](t, owner, "ListSpaceDepartures", nil); departures == nil || len(departures) != 0 {
		t.Fatal("a fresh WebView must receive an explicit empty departure list")
	}
	space := s3Legacy[bootstrap.S2Space](t, owner, "CreateSpace", "S3 WebView Space")
	input := map[string]any{"space_id": space.SpaceID}
	s3Reject(t, owner, "CreateS3SpaceInvite", map[string]any{"space_id": space.SpaceID, "options": map[string]int{"max_uses": 0}}, "REASON_INVALID_REQUEST")
	live := s3OK[core.S3CreatedSpaceInvite](t, owner, "CreateS3SpaceInvite", input)
	if live.CreatedAt.IsZero() || live.ExpiresAt.Sub(live.CreatedAt) != 7*24*time.Hour || live.MaxUses != 1 {
		t.Fatal("default space invitation was not single-use for seven days")
	}
	s3Void(t, owner, "RevokeSpaceInvite", map[string]any{"space_id": space.SpaceID, "invite_id": live.InviteID})
	if reply := s3IPC[bootstrap.S2Result[bootstrap.S2Space]](t, bob, "JoinSpace", live.Code); reply.OK || reply.Reason != "REASON_SPACE_INVITE_INVALID" {
		t.Fatal("revoked space invitation still joined")
	}
	invites := s3OK[[]core.S3SpaceInvite](t, owner, "ListSpaceInvites", input)
	if !slices.ContainsFunc(invites, func(invite core.S3SpaceInvite) bool {
		return invite.InviteID == live.InviteID && invite.Status == "revoked"
	}) {
		t.Fatal("revoked space invitation did not appear as revoked")
	}
	s3Click(t, owner, ".space-rail button", space.Name)
	s3Click(t, owner, ".s3-sidebar-actions button", "空间邀请")
	s3Click(t, owner, "dialog[open] button", "创建空间邀请")
	s3DOM(t, owner, "Web invitation defaults", `(() => {
		const values = [...document.querySelectorAll("dialog[open] input[type=number]")].map(field => field.value);
		return values.length === 2 && values[0] === "1" && values[1] === "10080";
	})()`)
	owner.resetCalls()
	s3Click(t, owner, "dialog[open] button", "生成邀请")
	issued := owner.awaitCall("CreateS3SpaceInvite", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.SpaceID == space.SpaceID && call.InviteID != ""
	})
	if issued.InviteMaxUses != 1 || issued.InviteTTL != 7*24*time.Hour {
		t.Fatal("the Web invitation receipt did not authorize one use for seven days")
	}
	s3DOM(t, owner, "Web displays new invitation link", `!!document.querySelector('dialog[open] svg.s3-qr')`)
	s3Click(t, owner, "dialog[open] button", "撤销邀请")
	owner.awaitCall("RevokeSpaceInvite", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.SpaceID == space.SpaceID && call.InviteID == issued.InviteID
	})
	s3DOM(t, owner, "Web hides revoked invitation link", `!document.querySelector('dialog[open] svg.s3-qr')`)
	s3Click(t, owner, "dialog[open] button", "关闭空间邀请")
	short := s3Legacy[bootstrap.S2SpaceInvite](t, owner, "CreateSpaceInvite", space.SpaceID, map[string]int{"maxUses": 1, "ttlSeconds": 600})
	s3UIJoinSpace(t, bob, space, short.Code)
	modern := s3OK[core.S3CreatedSpaceInvite](t, owner, "CreateS3SpaceInvite", map[string]any{
		"space_id": space.SpaceID, "options": map[string]int{"max_uses": 2, "ttl_seconds": 900},
	})
	if modern.CreatedAt.IsZero() || modern.ExpiresAt.Sub(modern.CreatedAt) != 15*time.Minute || modern.MaxUses != 2 {
		t.Fatal("explicit new invitation options were lost")
	}
	s3UIJoinSpace(t, carol, space, "evernet://space-invite?v=1&code="+modern.Code)
	if rooms := s3OK[core.S3Page[core.S3Room]](t, carol, "ListRooms", nil); len(rooms.Items) != 0 {
		t.Fatal("joining a space implicitly joined its rooms")
	}
	return space
}

func s3UIJoinSpace(t *testing.T, view *s3NativeView, space bootstrap.S2Space, code string) {
	t.Helper()
	view.resetCalls()
	s3Click(t, view, ".space-rail button", "创建或加入空间")
	s3SelectTab(t, view, "dialog[open]", "加入")
	s3Fill(t, view, `dialog[open] [role=tabpanel][data-state=active] input[name=space]`, code)
	s3Click(t, view, "dialog[open] button", "加入空间")
	view.awaitCall("JoinSpace", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.SpaceID == space.SpaceID
	})
	s3DOM(t, view, "joined space selected in WebView", fmt.Sprintf(`(() => {
		return [...document.querySelectorAll(".space-rail [aria-pressed=true]")].some(
			node => node.getAttribute("aria-label") === %s);
	})()`, s3JS(space.Name)))
}

func s3CreateGroup(t *testing.T, owner *s3NativeView, space bootstrap.S2Space, name string) core.S3Room {
	t.Helper()
	mode, label, kind, method := "私聊", "创建临时群", "temporary_group", "CreateTemporaryRoom"
	if space.SpaceID != "" {
		mode, label, kind, method = space.Name, "创建关联群", "space_room", "CreateSpaceRoom"
	}
	s3ClickNamed(t, owner, ".space-rail button", mode, "select group workspace")
	s3Click(t, owner, "button", label)
	s3Fill(t, owner, `dialog[open] input[maxlength="100"]`, name)
	owner.resetCalls()
	s3Click(t, owner, "dialog[open] button", "创建群聊")
	created := owner.awaitCall(method, func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.Generation == owner.generation &&
			call.SpaceID == space.SpaceID && call.RoomID != ""
	})
	s3DOM(t, owner, "created group selected and creation dialog closed", fmt.Sprintf(`!document.querySelector("dialog[open]") &&
		document.querySelector('.conversation-list button[aria-current=true] .truncate')?.textContent === %s`, s3JS(name)))
	return s3Room(t, owner, created.RoomID, func(room core.S3Room) bool {
		return room.Name == name && room.Kind == kind && room.Membership == "joined"
	})
}

func s3Invite(t *testing.T, owner, target *s3NativeView, roomID string) core.S3RoomInvite {
	t.Helper()
	return s3OK[core.S3RoomInvite](t, owner, "InviteToRoom", map[string]any{"room_id": roomID, "mxid": target.account.MXID})
}

func s3UIInvite(t *testing.T, owner, target *s3NativeView, space bootstrap.S2Space, room core.S3Room) core.S3RoomInvite {
	t.Helper()
	s3OpenRoom(t, owner, space.Name, room.Name)
	s3OpenMembers(t, owner)
	form := `.drawer-container [role=tabpanel][data-state=active] form[aria-label="邀请群成员"]`
	s3DOM(t, owner, "inviter form offers only the recipient field", fmt.Sprintf(`(() => {
		const form = document.querySelector(%s);
		const members = form?.closest('section[aria-label="群成员"]');
		const rows = [...(members?.querySelectorAll("li span") ?? [])];
		return !!form && rows.length > 0 && !members.querySelector('[role="alert"]') &&
			rows.some(node => node.textContent.split(" · ")[0] === %s) &&
			!rows.some(node => node.textContent.split(" · ")[0] === %s) &&
			form.querySelectorAll("input, select, textarea").length === 1 &&
			!form.querySelector('input[type="checkbox"], input[type="radio"]');
	})()`, s3JS(form), s3JS(owner.account.MXID), s3JS(target.account.MXID)))
	if space.SpaceID == "" {
		s3Fill(t, owner, form+" input", target.account.MXID)
	} else {
		member := s3SpaceMember(t, owner, space.SpaceID, target.account.MXID)
		s3DOM(t, owner, "invite selects exact current space member", fmt.Sprintf(`(() => {
			const select = document.querySelector(%s);
			const option = [...(select?.options ?? [])].find(item => item.textContent === %s && item.value === %s);
			if (!option) return false;
			select.value = option.value; select.dispatchEvent(new Event("change", {bubbles: true}));
			return true;
		})()`, s3JS(form+" select"), s3JS(target.account.MXID), s3JS(member.MembershipID)))
	}
	owner.resetCalls()
	s3Click(t, owner, form+" button", "邀请入群")
	call := owner.awaitCall("InviteToRoom", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.RoomID == room.RoomID && call.MXID == target.account.MXID &&
			call.Generation == owner.generation && call.InviteEventID != ""
	})
	return core.S3RoomInvite{RoomID: room.RoomID, InviterMXID: owner.account.MXID,
		InviteeMXID: target.account.MXID, InviteEventID: call.InviteEventID}
}

func s3ObservedGroup(view *s3NativeView, room core.S3Room, phase string) string {
	return fmt.Sprintf(`window.mygo.call("S3NativeObservation.RoomObserved", %d, %s, %s, %s, %s, %s)`,
		view.generation, s3JS(room.RoomID), s3JS(room.JoinEventID), s3JS(room.BindingID), s3JS(room.Send.SendGeneration), s3JS(phase))
}

func s3WebGroupReady(t *testing.T, view *s3NativeView, room core.S3Room) {
	t.Helper()
	s3DOM(t, view, "original group and send generation rendered ready", fmt.Sprintf(`(async () => {
		if (!await %s) return false;
		const stage = document.querySelector(".chat-stage");
		const active = document.querySelector(".conversation-list button[aria-current=true] .truncate");
		return active?.textContent === %s && !!stage?.querySelector("textarea:not(:disabled)") &&
			!!stage.querySelector('button[aria-label="发送消息"]') && !stage.querySelector('button[aria-label="加入发送队列"]') &&
			!stage.querySelector(".s3-room-status")?.textContent.includes("正在更换群密钥") &&
			![...stage.querySelectorAll("button")].some(node => node.textContent.trim() === "撰写待发消息");
	})()`, s3ObservedGroup(view, room, "ready"), s3JS(room.Name)))
}

func s3UIGroupText(t *testing.T, view *s3NativeView, space bootstrap.S2Space, room core.S3Room, text, phase string) core.S3Operation {
	t.Helper()
	if room.Send == nil || room.Send.State != phase || room.Send.SendGeneration == "" ||
		room.Membership != "joined" || room.JoinEventID == "" {
		t.Fatal("group did not expose its expected send state and generation")
	}
	if room.Kind == "space_room" {
		if room.SpaceID != space.SpaceID || room.BindingID == "" {
			t.Fatal("the selected group no longer belongs to its original space binding")
		}
		bindings := s3OK[[]core.S3SpaceRoom](t, view, "ListSpaceRooms", map[string]any{"space_id": space.SpaceID})
		if !slices.ContainsFunc(bindings, func(binding core.S3SpaceRoom) bool {
			return binding.MatrixRoomID == room.RoomID && binding.BindingID == room.BindingID &&
				binding.SendGeneration == room.Send.SendGeneration && !binding.Frozen
		}) {
			t.Fatal("group's current send generation was not authorized by its space binding")
		}
	}
	s3OpenRoom(t, view, space.Name, room.Name)
	s3DOM(t, view, "current Web JOIN and send generation with matching active binding", s3ObservedGroup(view, room, phase))
	var previousCall uint64
	for _, call := range view.calls("SendChatOperation") {
		previousCall = max(previousCall, call.Sequence)
	}
	if phase == "rotating_keys" {
		s3DOM(t, view, "ordinary send blocked during rotation", `(() => {
			const stage = document.querySelector(".chat-stage");
			return !!stage?.querySelector("textarea:disabled") && !!stage.querySelector('button[aria-label="发送消息"]:disabled') &&
				[...stage.querySelectorAll("button")].some(node => node.textContent.trim() === "撰写待发消息") &&
				!stage.querySelector('button[aria-label="发送消息"]:not(:disabled)');
		})()`)
		s3Click(t, view, ".chat-stage button", "撰写待发消息")
		s3Fill(t, view, ".chat-stage textarea", text)
		s3Click(t, view, ".chat-stage button", "加入发送队列")
	} else {
		s3UIMessage(t, view, text)
	}
	call := view.awaitCall("SendChatOperation", func(call s3WebCall) bool {
		return call.Sequence > previousCall && (call.Phase == "returned" || call.Phase == "held") && call.OK && call.RoomID == room.RoomID &&
			call.Action == "text" && call.Generation == view.generation && call.OperationID != ""
	})
	if call.Requested != view.generation || call.JoinEventID != room.JoinEventID || call.SpaceID != room.SpaceID ||
		call.BindingID != room.BindingID || call.SendGeneration != room.Send.SendGeneration || call.RoomState != phase {
		t.Fatal("group submission did not match the observed JOIN, binding and send generation")
	}
	sent := s3Sent(t, view, room.RoomID, call.OperationID)
	if sent.Action.Kind != "text" || sent.Action.Text == nil || *sent.Action.Text != text {
		t.Fatal("Web group operation did not retain its original message")
	}
	return sent
}

func s3GroupState(t *testing.T, view *s3NativeView, roomID, state, previousGeneration string) core.S3Room {
	t.Helper()
	return s3Room(t, view, roomID, func(room core.S3Room) bool {
		return room.Membership == "joined" && room.Send != nil && room.Send.State == state &&
			room.Send.SendGeneration != previousGeneration
	})
}

func s3SendText(t *testing.T, view *s3NativeView, roomID, id, text string) core.S3Operation {
	t.Helper()
	s3Enqueue(t, view, roomID, id, core.S3ChatAction{Kind: "text", Text: &text})
	return s3Sent(t, view, roomID, id)
}

func s3CheckPendingInvite(t *testing.T, view *s3NativeView, roomID string) {
	t.Helper()
	input := map[string]any{"room_id": roomID}
	err := s3PendingTimeline(func(cursor string) core.S3Result[core.S3Page[core.S3TimelineItem]] {
		if cursor != "" {
			input["cursor"] = cursor
		}
		return s3Request[core.S3Page[core.S3TimelineItem]](t, view, "ListTimeline", input)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func s3PendingTimeline(read func(string) core.S3Result[core.S3Page[core.S3TimelineItem]]) error {
	cursor := ""
	seen := map[string]bool{"": true}
	for range 32 {
		reply := read(cursor)
		if !reply.OK {
			if cursor == "" && reply.Value == nil && (reply.Reason == "REASON_FORBIDDEN" || reply.Reason == "REASON_NOT_FOUND") {
				return nil
			}
			return errors.New("the pending invite returned an unexpected timeline error")
		}
		if reply.Value == nil || slices.ContainsFunc(reply.Value.Items, func(item core.S3TimelineItem) bool { return item.Text != nil }) {
			return errors.New("the pending invite exposed history or omitted the timeline page")
		}
		if reply.Value.NextCursor == nil {
			return nil
		}
		cursor = *reply.Value.NextCursor
		if seen[cursor] {
			return errors.New("the pending invite timeline repeated a cursor")
		}
		seen[cursor] = true
	}
	return errors.New("the pending invite timeline did not finish paging")
}

func TestS3NativePendingInviteTimeline(t *testing.T) {
	type timeline = core.S3Result[core.S3Page[core.S3TimelineItem]]
	cursor, body := "second", "synthetic"
	start := timeline{OK: true, Value: &core.S3Page[core.S3TimelineItem]{NextCursor: &cursor}}
	finish := timeline{OK: true, Value: &core.S3Page[core.S3TimelineItem]{}}
	leak := timeline{OK: true, Value: &core.S3Page[core.S3TimelineItem]{Items: []core.S3TimelineItem{{Text: &body}}}}
	for _, test := range []struct {
		name  string
		pages []timeline
		valid bool
	}{
		{"forbidden", []timeline{{Reason: "REASON_FORBIDDEN"}}, true},
		{"not-found", []timeline{{Reason: "REASON_NOT_FOUND"}}, true},
		{"unavailable", []timeline{{Reason: "REASON_UNAVAILABLE"}}, false},
		{"empty", []timeline{start, finish}, true},
		{"first-body", []timeline{leak}, false},
		{"later-body", []timeline{start, leak}, false},
		{"repeated", []timeline{start, start}, false},
		{"interrupted", []timeline{start, {Reason: "REASON_UNAVAILABLE"}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			index := 0
			err := s3PendingTimeline(func(request string) timeline {
				if index >= len(test.pages) || (index == 0 && request != "") || (index > 0 && request != cursor) {
					t.Fatal("the timeline request lost its original cursor")
				}
				index++
				return test.pages[index-1]
			})
			if (err == nil) != test.valid || index != len(test.pages) {
				t.Fatal("pending invite did not inspect every required page")
			}
		})
	}
}

func runS3NativeHistory(t *testing.T, associated bool) {
	fixture := newS3NativeFixture(t)
	alice, bob, carol := fixture.account("a"), fixture.account("b"), fixture.account("c")
	var space bootstrap.S2Space
	if associated {
		space = s3NativeSpace(t, alice, bob, carol)
	}
	for _, pair := range [][2]*s3NativeView{{alice, bob}, {bob, alice}, {alice, carol}, {carol, alice}} {
		s3VerifyPeer(t, pair[0], pair[1])
	}
	room := s3CreateGroup(t, alice, space, "S3 History")
	roomID := room.RoomID
	s3JoinInvite(t, bob, s3Invite(t, alice, bob, roomID))
	initial := s3GroupState(t, alice, roomID, "rotating_keys", "")
	prefix := "s3-history-" + rand.Text() + "-"
	fixture.markers = append(fixture.markers, prefix)
	text := func(number int) string { return fmt.Sprintf("%s%03d", prefix, number) }
	var entries [144]core.S3Operation
	for number := 1; number <= 100; number++ {
		sender := alice
		if number%2 == 0 {
			sender = bob
		}
		if number == 1 {
			entries[1] = s3UIGroupText(t, alice, space, initial, text(1), "rotating_keys")
			if entries[1].Action.Text == nil || *entries[1].Action.Text != text(1) {
				t.Fatal("the first explicit Web queue submission lost its original text")
			}
		} else {
			entries[number] = s3SendText(t, sender, roomID, fmt.Sprintf("history-%03d", number), text(number))
		}
	}
	original := s3UIInvite(t, alice, carol, space, room)
	s3Room(t, carol, roomID, func(room core.S3Room) bool { return room.InviteEventID == original.InviteEventID })
	s3OpenRoom(t, carol, space.Name, room.Name)
	s3DOM(t, carol, "invite without a readable timeline", `!!document.querySelector(".s3-room-status") &&
		!document.querySelector(".chat-stage .s3-messages") && !document.querySelector(".s3-room-status input[type=checkbox]")`)
	s3CheckPendingInvite(t, carol, roomID)
	s3Reject(t, alice, "InviteToRoom", map[string]any{
		"room_id": roomID, "mxid": carol.account.MXID, "share_history": true,
	}, "REASON_INVALID_REQUEST")
	carol.resetCalls()
	carol.holdCall("AcceptRoomInvite", "submit")
	s3Click(t, carol, ".s3-room-status button", "接受邀请")
	carol.awaitCall("AcceptRoomInvite", func(call s3WebCall) bool {
		return call.Phase == "waiting-to-submit" && call.InviteEventID == original.InviteEventID && call.RoomID == roomID
	})
	s3OpenMembers(t, alice)
	alice.resetCalls()
	alice.holdReply("RevokeRoomInvite")
	s3MemberAction(t, alice, "群成员", carol.account.MXID, "撤销群邀请")
	s3Click(t, alice, "dialog[open] button", "确认撤销群邀请")
	alice.awaitCall("RevokeRoomInvite", func(call s3WebCall) bool {
		return call.Phase == "held" && call.OK && call.RoomID == roomID && call.MXID == carol.account.MXID &&
			call.InviteEventID == original.InviteEventID
	})
	replacement := s3Invite(t, alice, carol, roomID)
	if replacement.InviteEventID == original.InviteEventID {
		t.Fatal("a new invitation reused an expired event")
	}
	s3Room(t, carol, roomID, func(room core.S3Room) bool { return room.InviteEventID == replacement.InviteEventID })
	alice.releaseReply("RevokeRoomInvite")
	carol.releaseReply("AcceptRoomInvite")
	carol.awaitCall("AcceptRoomInvite", func(call s3WebCall) bool {
		return call.Phase == "returned" && !call.OK && call.InviteEventID == original.InviteEventID &&
			(call.Reason == "REASON_FORBIDDEN" || call.Reason == "REASON_NOT_FOUND")
	})
	staleInvite := map[string]any{"room_id": roomID, "invite_event_id": original.InviteEventID}
	s3Reject(t, carol, "AcceptRoomInvite", staleInvite)
	s3Reject(t, carol, "DeclineRoomInvite", staleInvite)
	staleInvite["mxid"] = carol.account.MXID
	s3Reject(t, alice, "RevokeRoomInvite", staleInvite)
	s3Reject(t, carol, "AcceptRoomInvite", map[string]any{"room_id": roomID}, "REASON_INVALID_REQUEST")
	s3Reject(t, carol, "DeclineRoomInvite", map[string]any{"room_id": roomID, "join_event_id": room.JoinEventID}, "REASON_INVALID_REQUEST")
	s3Reject(t, alice, "RevokeRoomInvite", map[string]any{"room_id": roomID, "mxid": carol.account.MXID}, "REASON_INVALID_REQUEST")
	s3Reject(t, carol, "AcceptRoomInvite", map[string]any{"room_id": roomID, "invite_event_id": room.JoinEventID})
	for number := 101; number <= 140; number++ {
		sender := alice
		if number%2 == 0 {
			sender = bob
		}
		entries[number] = s3SendText(t, sender, roomID, fmt.Sprintf("history-%03d", number), text(number))
	}
	beforeArrival := s3GroupState(t, alice, roomID, "ready", "")
	s3CheckPendingInvite(t, carol, roomID)
	s3OpenRoom(t, carol, space.Name, room.Name)
	s3DOM(t, carol, "replacement invitation still exposes no history before JOIN",
		`!!document.querySelector('.s3-room-status') && !document.querySelector('.s3-messages')`)
	carol.resetCalls()
	s3Click(t, carol, ".s3-room-status button", "接受邀请")
	carol.awaitCall("AcceptRoomInvite", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.InviteEventID == replacement.InviteEventID && call.RoomID == roomID
	})
	joined := s3Room(t, carol, roomID, func(room core.S3Room) bool { return room.Membership == "joined" })
	if joined.JoinEventID == "" {
		t.Fatal("actual JOIN event was missing")
	}
	forbidden := make([]string, 0, 142)
	for number := 1; number <= 140; number++ {
		forbidden = append(forbidden, text(number))
	}
	s3AwaitTexts(t, carol, roomID, nil, forbidden)
	prior := s3GroupState(t, alice, roomID, "rotating_keys", beforeArrival.Send.SendGeneration)
	alice.holdReply("SendChatOperation")
	entries[141] = s3UIGroupText(t, alice, space, prior, text(141), "rotating_keys")
	s3AwaitTexts(t, carol, roomID, []string{text(141)}, forbidden)
	s3OpenRoom(t, carol, space.Name, room.Name)
	s3Rendered(t, carol, []string{text(141)}, forbidden)

	beforeLeave := s3Room(t, alice, roomID, func(room core.S3Room) bool {
		return room.Send != nil && room.Send.State == "ready"
	})
	if beforeLeave.JoinEventID != prior.JoinEventID || beforeLeave.BindingID != prior.BindingID ||
		beforeLeave.Send.SendGeneration != prior.Send.SendGeneration {
		t.Fatal("the first post-JOIN send changed the sender's room or generation")
	}
	s3WebGroupReady(t, alice, beforeLeave)
	held := alice.awaitCall("SendChatOperation", func(call s3WebCall) bool {
		return call.Phase == "held" && call.OK && call.OperationID == entries[141].OperationID &&
			call.RoomID == roomID && call.SendGeneration == beforeLeave.Send.SendGeneration
	})
	carol.resetCalls()
	s3Click(t, carol, "button", "退出群聊")
	s3Click(t, carol, "dialog[open] button", "确认退群")
	carol.awaitCall("LeaveRoom", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.JoinEventID == joined.JoinEventID && call.RoomID == roomID
	})
	afterLeave := s3Room(t, alice, roomID, func(room core.S3Room) bool {
		if room.Send == nil || room.Send.SendGeneration == beforeLeave.Send.SendGeneration || room.Send.State != "rotating_keys" {
			return false
		}
		members := s3Request[core.S3Page[core.S3RoomMember]](t, alice, "ListRoomMembers", map[string]any{"room_id": roomID})
		return members.OK && members.Value != nil && !slices.ContainsFunc(members.Value.Items, func(member core.S3RoomMember) bool {
			return member.MXID == carol.account.MXID
		})
	})
	if afterLeave.JoinEventID != beforeLeave.JoinEventID || afterLeave.BindingID != beforeLeave.BindingID {
		t.Fatal("a peer leaving changed the sender's JOIN or space binding")
	}
	if associated {
		spaces := s3Legacy[[]bootstrap.S2Space](t, carol, "ListSpaces")
		if !slices.ContainsFunc(spaces, func(entry bootstrap.S2Space) bool { return entry.SpaceID == space.SpaceID }) {
			t.Fatal("leaving a Matrix room removed the space membership")
		}
	}
	entries[142] = s3UIGroupText(t, alice, space, afterLeave, text(142), "rotating_keys")
	alice.awaitCall("SendChatOperation", func(call s3WebCall) bool {
		return call.Sequence > held.Sequence && call.PageID == held.PageID && call.Phase == "returned" && call.OK &&
			call.OperationID == entries[142].OperationID && call.OperationID != held.OperationID &&
			call.SendGeneration == afterLeave.Send.SendGeneration
	})
	alice.releaseReply("SendChatOperation")
	alice.awaitCall("SendChatOperation", func(call s3WebCall) bool {
		return call.Sequence == held.Sequence && call.PageID == held.PageID && call.Phase == "returned" && call.OK &&
			call.OperationID == entries[141].OperationID && call.SendGeneration == held.SendGeneration
	})
	s3WebGroupReady(t, alice, afterLeave)
	s3Rendered(t, alice, []string{text(141), text(142)}, nil)
	s3DOM(t, alice, "one bubble per send across the delayed reply", fmt.Sprintf(`(() => {
		const rows = [...document.querySelectorAll(".s3-messages .message-list > li")];
		return %s.every(text => rows.filter(row => row.querySelector("p")?.textContent === text).length === 1);
	})()`, s3JS([]string{text(141), text(142)})))
	for _, number := range []int{141, 142} {
		s3AwaitOperationEvent(t, bob, roomID, entries[number])
	}
	rejoined := s3JoinInvite(t, carol, s3UIInvite(t, alice, carol, space, room))
	if rejoined.JoinEventID == joined.JoinEventID || rejoined.JoinEventID == "" {
		t.Fatal("rejoin did not establish a different JOIN")
	}
	s3Reject(t, carol, "LeaveRoom", map[string]any{"room_id": roomID, "join_event_id": joined.JoinEventID})
	s3Reject(t, alice, "RemoveRoomMember", map[string]any{
		"room_id": roomID, "mxid": carol.account.MXID, "join_event_id": joined.JoinEventID,
	})
	s3Reject(t, alice, "RemoveRoomMember", map[string]any{"room_id": roomID, "mxid": carol.account.MXID}, "REASON_INVALID_REQUEST")
	s3Reject(t, carol, "LeaveRoom", map[string]any{"room_id": roomID, "join_event_id": replacement.InviteEventID})
	s3Reject(t, alice, "RemoveRoomMember", map[string]any{
		"room_id": roomID, "mxid": carol.account.MXID, "invite_event_id": replacement.InviteEventID,
	}, "REASON_INVALID_REQUEST")
	entries[143] = s3UIGroupText(t, alice, space, s3GroupState(t, alice, roomID, "rotating_keys", afterLeave.Send.SendGeneration), text(143), "rotating_keys")
	forbidden = append(forbidden, text(142))
	visible := []string{text(141), text(143)}
	s3AwaitTexts(t, carol, roomID, visible, forbidden)
	s3AwaitOperationEvent(t, carol, roomID, entries[141])
	s3AwaitOperationEvent(t, carol, roomID, entries[143])

	s3OpenRoom(t, bob, space.Name, room.Name)
	s3DOM(t, bob, "recipient-specific trust block", fmt.Sprintf(`document.querySelector(".s3-checks")?.textContent.includes(%s) === true &&
		!!document.querySelector(".chat-stage textarea:disabled")`, s3JS(carol.account.MXID)))
	blockedBody := "s3-blocked-" + rand.Text()
	s3Enqueue(t, bob, roomID, "unchecked-peer", core.S3ChatAction{Kind: "text", Text: &blockedBody})
	s3Operation(t, bob, roomID, func(operation core.S3Operation) bool {
		return operation.OperationID == "unchecked-peer" && operation.State == "failed" &&
			operation.EventID == "" && slices.Contains(operation.PendingMembers, carol.account.MXID)
	})
	s3AwaitTexts(t, alice, roomID, visible, []string{blockedBody})
	s3AwaitTexts(t, carol, roomID, visible, append(slices.Clone(forbidden), blockedBody))
	unverified := fixture.launch("cache-b")
	snapshot := s3IPC[bootstrap.Snapshot](t, unverified, "GetSnapshot")
	if snapshot.Account != nil || snapshot.SessionGeneration != 0 {
		t.Fatal("the unverified test profile was not empty")
	}
	unverified.account = s3IPC[bootstrap.Account](t, unverified, "SignInForHomeserver", snapshot.Homeserver.DefaultURL,
		carol.credentials.Username, carol.credentials.Password)
	unverifiedRevision := s3IPC[bootstrap.Snapshot](t, unverified, "GetSnapshot").SessionRevision
	s3CheckUnverifiedDevice(t, unverified, carol, unverifiedRevision, blockedBody)
	s3UIVerifyGroupPeer(t, bob, carol)
	s3VerifyPeer(t, carol, bob)
	s3OK[core.S3Operation](t, bob, "RetryChatOperation", map[string]any{"operation_id": "unchecked-peer"})
	resumed := s3Sent(t, bob, roomID, "unchecked-peer")
	s3AwaitTexts(t, alice, roomID, append(slices.Clone(visible), blockedBody), nil)
	s3AwaitTexts(t, carol, roomID, append(slices.Clone(visible), blockedBody), forbidden)
	for _, recipient := range []*s3NativeView{alice, carol} {
		s3AwaitOperationEvent(t, recipient, roomID, resumed)
	}
	s3CheckUnverifiedDevice(t, unverified, carol, unverifiedRevision, blockedBody)

	edit := "s3-early-edit-" + rand.Text()
	reply := "> 5 " + rand.Text()
	legalReply := "> 5 " + rand.Text()
	forbidden = append(forbidden, edit)
	s3Enqueue(t, alice, roomID, "early-edit", core.S3ChatAction{Kind: "edit", TargetEventID: entries[99].EventID, Text: &edit})
	s3Operation(t, alice, roomID, func(operation core.S3Operation) bool {
		return operation.OperationID == "early-edit" && operation.State == "failed"
	})
	s3OK[core.S3Operation](t, alice, "CancelChatOperation", map[string]any{"operation_id": "early-edit"})
	s3Enqueue(t, alice, roomID, "early-reply", core.S3ChatAction{Kind: "reply", TargetEventID: entries[99].EventID, Text: &reply})
	resolved := s3Operation(t, alice, roomID, func(operation core.S3Operation) bool {
		return operation.OperationID == "early-reply" && (operation.State == "sent" || operation.State == "failed")
	})
	if resolved.State == "failed" {
		s3OK[core.S3Operation](t, alice, "CancelChatOperation", map[string]any{"operation_id": resolved.OperationID})
		s3Enqueue(t, alice, roomID, "visible-reply", core.S3ChatAction{Kind: "reply", TargetEventID: entries[141].EventID, Text: &reply})
		s3Sent(t, alice, roomID, "visible-reply")
	}
	s3AwaitTexts(t, carol, roomID, append(slices.Clone(visible), reply), forbidden)
	s3OpenRoom(t, alice, space.Name, room.Name)
	alice.resetCalls()
	s3MessageAction(t, alice, text(143), "回复")
	s3UIMessage(t, alice, legalReply)
	s3Sent(t, alice, roomID, s3UISubmitted(t, alice, roomID, "reply", entries[143].EventID).OperationID)
	s3AwaitTexts(t, carol, roomID, append(slices.Clone(visible), reply, legalReply), forbidden)
	carol = carol.restart()
	s3OpenRoom(t, carol, space.Name, room.Name)
	s3Rendered(t, carol, append(slices.Clone(visible), reply, legalReply), forbidden)
	s3UIClear(t, carol, roomID)
	s3DOM(t, carol, "completed local clear", `!document.querySelector("dialog[open]") &&
		!document.querySelector(".s3-messages")?.textContent.includes("正在清理")`)
	hidden := append(append(slices.Clone(forbidden), visible...), reply, legalReply, blockedBody)
	s3Rendered(t, carol, nil, hidden)
	s3AwaitTexts(t, carol, roomID, nil, hidden)
	fixture.scanStores(carol.profile, true)
	carol = carol.restart()
	s3AwaitTexts(t, carol, roomID, nil, hidden)
	s3OpenRoom(t, carol, space.Name, room.Name)
	s3UIRecover(t, carol, roomID)
	s3AwaitTexts(t, carol, roomID, append(slices.Clone(visible), reply, legalReply), forbidden)
	s3Rendered(t, carol, append(slices.Clone(visible), reply, legalReply), forbidden)
	s3AwaitOperationEvent(t, carol, roomID, entries[141])
	s3AwaitOperationEvent(t, carol, roomID, entries[143])

	beforeRotation := s3GroupState(t, bob, roomID, "ready", "")
	s3IPC[bootstrap.Account](t, carol, "ResetCryptoIdentity", carol.credentials.Password)
	s3Room(t, bob, roomID, func(room core.S3Room) bool {
		return room.Send != nil && room.Send.State == "pending_verification" &&
			slices.ContainsFunc(room.Send.PendingMembers, func(member core.S3PendingMember) bool {
				return member.MXID == carol.account.MXID && member.Reason == "key_changed"
			})
	})
	carol.confirmRotatedAccount()
	s3OpenRoom(t, bob, space.Name, room.Name)
	s3UIVerifyGroupPeer(t, bob, carol)
	s3VerifyPeer(t, carol, bob)
	s3VerifyPeer(t, alice, carol)
	s3VerifyPeer(t, carol, alice)
	afterRotation := "s3-new-key-" + rand.Text()
	fixture.markers = append(fixture.markers, afterRotation, edit, reply, legalReply, blockedBody)
	s3CheckUnverifiedDevice(t, unverified, carol, unverifiedRevision, blockedBody)
	rotating := s3Room(t, bob, roomID, func(room core.S3Room) bool {
		return room.JoinEventID == beforeRotation.JoinEventID && room.BindingID == beforeRotation.BindingID &&
			room.Send != nil && room.Send.State == "rotating_keys" && room.Send.SendGeneration == beforeRotation.Send.SendGeneration
	})
	postRotation := s3UIGroupText(t, bob, space, rotating, afterRotation, "rotating_keys")
	s3Room(t, bob, roomID, func(room core.S3Room) bool {
		return room.Send != nil && room.Send.State == "ready" && room.Send.SendGeneration == rotating.Send.SendGeneration
	})
	s3WebGroupReady(t, bob, rotating)
	for _, peer := range []*s3NativeView{alice, carol} {
		s3AwaitTexts(t, peer, roomID, []string{afterRotation}, nil)
		s3AwaitOperationEvent(t, peer, roomID, postRotation)
		s3OpenRoom(t, peer, space.Name, room.Name)
		s3Rendered(t, peer, []string{afterRotation}, nil)
	}
	s3AwaitTexts(t, carol, roomID, []string{afterRotation}, forbidden)
	fixture.scanStores(alice.profile, true)
	fixture.scanStores(bob.profile, true)
	fixture.scanStores(carol.profile, true)
	s3CheckUnverifiedDevice(t, unverified, carol, unverifiedRevision, blockedBody, afterRotation)
	s3Reject(t, unverified, "ListTimeline", map[string]any{
		"room_id": roomID, "session_generation": carol.generation,
	}, "stale_session")

	s3OpenRoom(t, alice, space.Name, room.Name)
	s3OpenMembers(t, alice)
	alice.resetCalls()
	alice.holdReply("RemoveRoomMember")
	s3MemberAction(t, alice, "群成员", carol.account.MXID, "移出群聊")
	s3Click(t, alice, "dialog[open] button", "确认移出群聊")
	alice.awaitCall("RemoveRoomMember", func(call s3WebCall) bool {
		return call.Phase == "held" && call.OK && call.RoomID == roomID && call.MXID == carol.account.MXID &&
			call.JoinEventID == rejoined.JoinEventID
	})
	s3NoRoomMember(t, alice, roomID, carol.account.MXID)
	latest := s3JoinInvite(t, carol, s3Invite(t, alice, carol, roomID))
	if latest.JoinEventID == rejoined.JoinEventID {
		t.Fatal("a new join reused the previous membership event")
	}
	alice.releaseReply("RemoveRoomMember")
	alice.awaitCall("RemoveRoomMember", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.RoomID == roomID && call.JoinEventID == rejoined.JoinEventID
	})
	s3Room(t, carol, roomID, func(room core.S3Room) bool {
		return room.Membership == "joined" && room.JoinEventID == latest.JoinEventID
	})
	s3OpenRoom(t, carol, space.Name, room.Name)
	s3DOM(t, carol, "newly joined Web conversation survived the original remove reply",
		`!!document.querySelector('.chat-stage textarea') &&
		![...document.querySelectorAll('.s3-room-status button')].some(button => button.textContent.trim() === "接受邀请")`)
	afterRejoin := "s3-new-generation-" + rand.Text()
	fixture.markers = append(fixture.markers, afterRejoin)
	postRejoin := s3UIGroupText(t, bob, space, s3GroupState(t, bob, roomID, "rotating_keys", beforeRotation.Send.SendGeneration),
		afterRejoin, "rotating_keys")
	for _, peer := range []*s3NativeView{alice, carol} {
		var denied []string
		if peer == carol {
			denied = forbidden
		}
		s3AwaitTexts(t, peer, roomID, []string{afterRotation, afterRejoin}, denied)
		s3AwaitOperationEvent(t, peer, roomID, postRejoin)
		s3OpenRoom(t, peer, space.Name, room.Name)
		s3Rendered(t, peer, []string{afterRotation, afterRejoin}, denied)
	}
	s3CheckUnverifiedDevice(t, unverified, carol, unverifiedRevision, blockedBody, afterRotation, afterRejoin)
	fixture.scanStores(unverified.profile, true)
}

func s3UIVerifyGroupPeer(t *testing.T, view, peer *s3NativeView) {
	t.Helper()
	s3ClickNamed(t, view, ".s3-checks button", "核验 "+peer.account.MXID, "verify exact group peer")
	s3VerifyOpenContact(t, view, peer)
}

func s3VerifyOpenContact(t *testing.T, view, peer *s3NativeView) {
	t.Helper()
	view.resetCalls()
	s3Fill(t, view, `dialog[open] input[maxlength="3000"]`, s3OK[string](t, peer, "GetContactCard", nil))
	s3Click(t, view, "dialog[open] button", "查看指纹")
	view.awaitCall("InspectContactCard", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.Generation == view.generation
	})
	s3Click(t, view, "dialog[open] button", "确认指纹一致")
	view.awaitCall("VerifyContact", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.Generation == view.generation
	})
	s3Click(t, view, "dialog[open] button", "完成")
}

func s3Echo(t *testing.T, address string) net.Conn {
	t.Helper()
	var stream net.Conn
	var connected bool
	s3Eventually(t, "authorized live TCP stream", func() bool {
		candidate, err := net.DialTimeout("tcp4", address, time.Second)
		connected = err == nil
		if err != nil {
			return false
		}
		if !s3EchoPulse(candidate) {
			candidate.Close()
			return false
		}
		stream = candidate
		return true
	}, func() string {
		return fmt.Sprintf("local_tcp_connected=%t echo_completed=%t", connected, stream != nil)
	})
	t.Cleanup(func() { stream.Close() })
	return stream
}

func s3EchoPulse(stream net.Conn) bool {
	const marker = "s3-native-tcp"
	_ = stream.SetDeadline(time.Now().Add(time.Second))
	if _, err := io.WriteString(stream, marker); err != nil {
		return false
	}
	buffer := make([]byte, len(marker))
	_, err := io.ReadFull(stream, buffer)
	return err == nil && string(buffer) == marker
}

func s3TCPDisconnected(t *testing.T, stream net.Conn) {
	t.Helper()
	_ = stream.SetReadDeadline(time.Now().Add(12 * time.Second))
	var buffer [1]byte
	if count, err := stream.Read(buffer[:]); count != 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("the online space TCP grant did not disconnect after revocation")
	}
}

func s3Grant(t *testing.T, owner, visitor *s3NativeView, resource string, scope bootstrap.S2SourceScope) bootstrap.S2Grant {
	t.Helper()
	source := s3Legacy[bootstrap.S2Source](t, owner, "CreateSource", resource, scope)
	request := s3Legacy[bootstrap.S2Grant](t, visitor, "RequestGrant", source.SourceID)
	return s3Legacy[bootstrap.S2Grant](t, owner, "ApproveGrant", request.GrantID, time.Now().UTC().Add(15*time.Minute).Format(time.RFC3339))
}

func s3NoRoomMember(t *testing.T, view *s3NativeView, roomID, mxid string) {
	t.Helper()
	var last core.S3Result[core.S3Page[core.S3RoomMember]]
	s3Eventually(t, "Matrix reports target neither JOIN nor INVITE", func() bool {
		last = s3Request[core.S3Page[core.S3RoomMember]](t, view, "ListRoomMembers", map[string]any{"room_id": roomID})
		return last.OK && last.Value != nil && last.Value.NextCursor == nil &&
			!slices.ContainsFunc(last.Value.Items, func(entry core.S3RoomMember) bool { return entry.MXID == mxid })
	}, func() string {
		return fmt.Sprintf("ok=%t reason=%s generation=%d revision=%d", last.OK, last.Reason, last.SessionGeneration, last.Revision)
	})
}

func s3SpaceMember(t *testing.T, view *s3NativeView, spaceID, mxid string) core.S3SpaceMember {
	t.Helper()
	var found core.S3SpaceMember
	var last core.S3Result[[]core.S3SpaceMember]
	s3Eventually(t, "signed space member generation", func() bool {
		last = s3Request[[]core.S3SpaceMember](t, view, "ListSpaceMembers", map[string]any{"space_id": spaceID})
		if last.OK && last.Value != nil {
			for _, member := range *last.Value {
				if member.MXID == mxid && member.MembershipID != "" {
					found = member
					return true
				}
			}
		}
		return false
	}, func() string {
		return fmt.Sprintf("ok=%t reason=%s generation=%d revision=%d", last.OK, last.Reason, last.SessionGeneration, last.Revision)
	})
	return found
}

func s3DepartureHasRoom(departure core.S3SpaceDeparture, room core.S3Room, state string) bool {
	return slices.ContainsFunc(departure.Rooms, func(entry core.S3DepartureRoom) bool {
		return entry.MatrixRoomID == room.RoomID && entry.BindingID == room.BindingID && entry.Status == state
	})
}

func s3FrozenDepartureRoom(t *testing.T, owner *s3NativeView, space bootstrap.S2Space, departure core.S3SpaceDeparture, room core.S3Room) {
	t.Helper()
	frozen := s3Room(t, owner, room.RoomID, func(projection core.S3Room) bool {
		return projection.Send != nil && projection.Send.State == "frozen" && projection.BindingID == room.BindingID &&
			projection.SpaceID == space.SpaceID && projection.JoinEventID == room.JoinEventID &&
			projection.Send.DepartureIDs != nil && slices.Contains(*projection.Send.DepartureIDs, departure.DepartureID)
	})
	s3OpenRoom(t, owner, space.Name, frozen.Name)
	s3DOM(t, owner, "frozen room has no ordinary or queued send",
		`document.querySelector(".s3-room-status")?.textContent.includes("此群已冻结") === true &&
		!!document.querySelector(".chat-stage textarea:disabled") &&
		![...document.querySelectorAll(".chat-stage button")].some(button => button.textContent.trim() === "撰写待发消息")`)
}

func s3WebDeparture(t *testing.T, view *s3NativeView, method string, space bootstrap.S2Space, member core.S3SpaceMember, rooms ...core.S3Room) core.S3SpaceDeparture {
	t.Helper()
	call := view.awaitCall(method, func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.Generation == view.generation && call.SpaceID == space.SpaceID &&
			call.MembershipID == member.MembershipID && call.State == "revoked" && call.Departure != nil
	})
	departure := *call.Departure
	if (method == "RemoveSpaceMember" && call.MXID != member.MXID) || departure.SpaceID != space.SpaceID ||
		departure.MXID != member.MXID || departure.MembershipID != member.MembershipID ||
		departure.DepartureID == "" {
		t.Fatal("Web departure result changed its selected member generation")
	}
	for _, room := range rooms {
		if !s3DepartureHasRoom(departure, room, "pending") {
			t.Fatal("departure lost an original pending room or binding")
		}
	}
	return departure
}

func s3ConfirmPendingRoom(t *testing.T, view *s3NativeView, departure core.S3SpaceDeparture, room core.S3Room, related ...core.S3Room) {
	t.Helper()
	input := map[string]any{"space_id": departure.SpaceID, "departure_id": departure.DepartureID,
		"membership_id": departure.MembershipID, "matrix_room_id": room.RoomID, "binding_id": room.BindingID}
	var last core.S3Result[core.S3SpaceDeparture]
	s3Eventually(t, "original departure confirmed for the selected room and binding", func() bool {
		last = s3Request[core.S3SpaceDeparture](t, view, "ConfirmSpaceDeparture", input)
		if !last.OK || last.Value == nil || !s3DepartureHasRoom(*last.Value, room, "confirmed") {
			return false
		}
		if last.Value.DepartureID != departure.DepartureID || last.Value.SpaceID != departure.SpaceID ||
			last.Value.MembershipID != departure.MembershipID || last.Value.MXID != departure.MXID {
			t.Fatal("confirmation was attached to a different departure")
		}
		for _, pending := range related {
			if !s3DepartureHasRoom(*last.Value, pending, "pending") {
				t.Fatal("confirming one room incorrectly confirmed another")
			}
		}
		return true
	}, func() string {
		return fmt.Sprintf("ok=%t reason=%s generation=%d revision=%d", last.OK, last.Reason, last.SessionGeneration, last.Revision)
	})
}

func s3ClickPendingRoom(t *testing.T, owner *s3NativeView, departure core.S3SpaceDeparture, room core.S3Room) {
	t.Helper()
	s3DOM(t, owner, "open exact pending departure room", fmt.Sprintf(`(() => {
		const details = document.querySelector(".s3-departures details");
		if (!details) return false;
		if (!details.open) details.querySelector("summary").click();
		const person = [...details.querySelectorAll(":scope > ul > li")].find(node => node.querySelector(":scope > p")?.textContent === %s);
		const row = [...(person?.querySelectorAll(":scope > ul > li") ?? [])].find(node => {
			const label = node.querySelector("span")?.textContent.split(" · ")[0];
			return label === %s || label === %s;
		});
		const button = row?.querySelector("button");
		if (!button || button.disabled || button.getAttribute("aria-disabled") === "true" ||
			button.textContent.trim() !== "重试退群") return false;
		button.click(); return true;
	})()`, s3JS(departure.MXID), s3JS(room.Name), s3JS(room.RoomID)))
}

func s3StageDepartureConfirmation(t *testing.T, owner *s3NativeView, departure core.S3SpaceDeparture, room core.S3Room) {
	t.Helper()
	owner.resetCalls()
	owner.holdCall("ConfirmSpaceDeparture", "both")
	s3ClickPendingRoom(t, owner, departure, room)
	owner.awaitCall("ConfirmSpaceDeparture", func(call s3WebCall) bool {
		return call.Phase == "waiting-to-submit" && call.DepartureID == departure.DepartureID &&
			call.SpaceID == departure.SpaceID && call.RoomID == room.RoomID &&
			call.MembershipID == departure.MembershipID && call.BindingID == room.BindingID && call.Generation == owner.generation
	})
}

func s3UIConfirmRoom(t *testing.T, view *s3NativeView, departure core.S3SpaceDeparture, room, other core.S3Room, otherStatus string) {
	t.Helper()
	s3ClickPendingRoom(t, view, departure, room)
	view.awaitCall("ConfirmSpaceDeparture", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.Generation == view.generation &&
			call.DepartureID == departure.DepartureID && call.SpaceID == departure.SpaceID &&
			call.MembershipID == departure.MembershipID && call.RoomID == room.RoomID && call.BindingID == room.BindingID &&
			call.Departure != nil && call.Departure.DepartureID == departure.DepartureID && call.Departure.SpaceID == departure.SpaceID &&
			call.Departure.MXID == departure.MXID && call.Departure.MembershipID == departure.MembershipID &&
			s3DepartureHasRoom(*call.Departure, room, "confirmed") && s3DepartureHasRoom(*call.Departure, other, otherStatus)
	})
	if otherStatus == "pending" {
		s3DOM(t, view, "one confirmed room and one remaining pending room", `(() => {
			const rows = [...document.querySelectorAll(".s3-departures details ul ul li")];
			return rows.length === 2 && rows.filter(row => row.textContent.includes("退群已确认")).length === 1 &&
				rows.filter(row => row.textContent.includes("退群待处理") && row.querySelector("button")).length === 1;
		})()`)
	} else {
		s3DOM(t, view, "both Web departures confirmed", `!document.querySelector(".s3-departures")`)
	}
}

func runS3NativeDeparture(t *testing.T) {
	fixture := newS3NativeFixture(t)
	alice, bob, carol := fixture.account("a"), fixture.account("b"), fixture.account("c")
	space := s3NativeSpace(t, alice, bob, carol)
	for _, pair := range [][2]*s3NativeView{{alice, bob}, {bob, alice}, {alice, carol}, {carol, alice}} {
		s3VerifyPeer(t, pair[0], pair[1])
	}
	first := s3CreateGroup(t, alice, space, "S3 Departure First")
	second := s3CreateGroup(t, alice, space, "S3 Departure Second")
	for _, room := range []core.S3Room{first, second} {
		s3JoinInvite(t, bob, s3Invite(t, alice, bob, room.RoomID))
	}
	carolJoin := s3JoinInvite(t, carol, s3Invite(t, alice, carol, second.RoomID))
	originalBob := s3SpaceMember(t, alice, space.SpaceID, bob.account.MXID)
	first = s3GroupState(t, alice, first.RoomID, "rotating_keys", "")
	second = s3GroupState(t, alice, second.RoomID, "rotating_keys", "")

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal("real TCP listener was unavailable")
	}
	defer listener.Close()
	go func() {
		for {
			stream, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer stream.Close()
				_, _ = io.Copy(stream, stream)
			}()
		}
	}()
	publication := s3Legacy[bootstrap.S2Service](t, alice, "PublishService", bootstrap.S2PublishInput{
		Name: "S3 native TCP", LocalTarget: listener.Addr().String(),
	})
	visitor := s3Legacy[bootstrap.S2Registration](t, bob, "GetS2Registration")
	scoped := s3Grant(t, alice, bob, publication.ResourceRef, bootstrap.S2SourceScope{Kind: "space_service", SpaceID: space.SpaceID})
	direct := s3Grant(t, alice, bob, publication.ResourceRef, bootstrap.S2SourceScope{Kind: "direct_share", VisitorDeviceRef: visitor.DeviceRef})
	scopedProxy := s3Legacy[bootstrap.S2ServiceConnection](t, bob, "ConnectService", scoped.GrantID)
	directProxy := s3Legacy[bootstrap.S2ServiceConnection](t, bob, "ConnectService", direct.GrantID)
	scopedStream, directStream := s3Echo(t, scopedProxy.LocalAddress), s3Echo(t, directProxy.LocalAddress)
	reversePublication := s3Legacy[bootstrap.S2Service](t, bob, "PublishService", bootstrap.S2PublishInput{
		Name: "S3 reverse TCP", LocalTarget: listener.Addr().String(),
	})
	reverse := s3Grant(t, bob, alice, reversePublication.ResourceRef, bootstrap.S2SourceScope{Kind: "space_service", SpaceID: space.SpaceID})
	reverseProxy := s3Legacy[bootstrap.S2ServiceConnection](t, alice, "ConnectService", reverse.GrantID)
	reverseStream := s3Echo(t, reverseProxy.LocalAddress)

	s3OpenRoom(t, alice, space.Name, first.Name)
	s3OpenMembers(t, alice)
	s3MemberAction(t, alice, "空间成员", bob.account.MXID, "移出空间")
	defer fixture.restoreFault("resume-departures", first.RoomID, second.RoomID)
	fixture.fault("pause-departures", first.RoomID, second.RoomID)
	alice.resetCalls()
	s3Click(t, alice, "dialog[open] button", "确认移出空间")
	departure := s3WebDeparture(t, alice, "RemoveSpaceMember", space, originalBob, first, second)
	s3DOM(t, alice, "revoked access separated from pending Matrix leave",
		`document.querySelector(".s3-departures summary")?.textContent === "空间授权已撤，退群待处理"`)
	s3TCPDisconnected(t, scopedStream)
	s3TCPDisconnected(t, reverseStream)
	if !s3EchoPulse(directStream) {
		t.Fatal("the independent live TCP grant was interrupted")
	}
	if result := s3IPC[bootstrap.S2Result[bootstrap.S2ServiceConnection]](t, bob, "ConnectService", scoped.GrantID); result.OK ||
		!slices.Contains([]string{"REASON_GRANT_REVOKED", "REASON_SOURCE_REVOKED", "REASON_FORBIDDEN", "REASON_NOT_FOUND"}, result.Reason) {
		t.Fatal("a revoked space grant reopened TCP")
	}
	if result := s3IPC[bootstrap.S2Result[bootstrap.S2ServiceConnection]](t, alice, "ConnectService", reverse.GrantID); result.OK ||
		!slices.Contains([]string{"REASON_GRANT_REVOKED", "REASON_SOURCE_REVOKED", "REASON_FORBIDDEN", "REASON_NOT_FOUND"}, result.Reason) {
		t.Fatal("a removed provider's space grant reopened TCP")
	}
	for _, room := range []core.S3Room{first, second} {
		s3FrozenDepartureRoom(t, alice, space, departure, room)
	}
	bob.close()
	alice = alice.restart()
	s3Eventually(t, "two persisted room departures", func() bool {
		departures := s3OK[[]core.S3SpaceDeparture](t, alice, "ListSpaceDepartures", nil)
		return slices.ContainsFunc(departures, func(entry core.S3SpaceDeparture) bool {
			return entry.MXID == bob.account.MXID && entry.DepartureID == departure.DepartureID &&
				entry.MembershipID == originalBob.MembershipID && len(entry.Rooms) == 2 &&
				s3DepartureHasRoom(entry, first, "pending") && s3DepartureHasRoom(entry, second, "pending")
		})
	}, alice.webState)
	s3StageDepartureConfirmation(t, alice, departure, first)
	originalWindow := alice.pageID()
	alice.secondary = true
	s3DOM(t, alice, "second owner window loaded both pending rooms before compensation",
		`location.href === "mygo://localhost/" && document.querySelectorAll(".s3-departures details ul ul li button").length === 2`)
	if alice.pageID() == originalWindow || len(alice.calls("ConfirmSpaceDeparture")) != 0 {
		t.Fatal("the second window inherited the first window's pending confirmation")
	}
	fixture.fault("resume-departures", first.RoomID)
	unfrozenFirst := s3GroupState(t, alice, first.RoomID, "rotating_keys", first.Send.SendGeneration)
	s3NoRoomMember(t, alice, first.RoomID, bob.account.MXID)
	alice.secondary = false
	alice.releaseReply("ConfirmSpaceDeparture")
	delayed := alice.awaitCall("ConfirmSpaceDeparture", func(call s3WebCall) bool {
		return call.Phase == "held" && call.OK && call.Departure != nil && call.Departure.DepartureID == departure.DepartureID &&
			call.Departure.MembershipID == originalBob.MembershipID && s3DepartureHasRoom(*call.Departure, first, "confirmed") &&
			s3DepartureHasRoom(*call.Departure, second, "pending")
	})
	alice.secondary = true
	s3UIConfirmRoom(t, alice, departure, first, second, "pending")
	s3Room(t, alice, second.RoomID, func(room core.S3Room) bool { return room.Send != nil && room.Send.State == "frozen" })
	s3OpenRoom(t, alice, space.Name, second.Name)
	s3DOM(t, alice, "second room remains frozen while first can rotate",
		`document.querySelector(".s3-room-status")?.textContent.includes("此群已冻结") === true &&
			!!document.querySelector(".chat-stage textarea:disabled") && !document.querySelector(".chat-stage")?.textContent.includes("撰写待发消息")`)
	s3UIGroupText(t, alice, space, unfrozenFirst, "unfrozen-"+rand.Text(), "rotating_keys")
	fixture.fault("resume-departures", second.RoomID)
	unfrozenSecond := s3GroupState(t, alice, second.RoomID, "rotating_keys", second.Send.SendGeneration)
	s3NoRoomMember(t, alice, second.RoomID, bob.account.MXID)
	s3ConfirmPendingRoom(t, alice, departure, second)
	s3UIConfirmRoom(t, alice, departure, second, first, "confirmed")
	unfrozenText := "unfrozen-" + rand.Text()
	s3UIGroupText(t, alice, space, unfrozenSecond, unfrozenText, "rotating_keys")
	s3AwaitTexts(t, carol, second.RoomID, []string{unfrozenText}, nil)

	alice.secondary = false
	bob = bob.restart()
	reentry := s3OK[core.S3CreatedSpaceInvite](t, alice, "CreateS3SpaceInvite", map[string]any{"space_id": space.SpaceID})
	s3UIJoinSpace(t, bob, space, reentry.Code)
	currentBob := s3SpaceMember(t, alice, space.SpaceID, bob.account.MXID)
	if currentBob.MembershipID == originalBob.MembershipID {
		t.Fatal("space reentry reused a removed membership generation")
	}
	rejoined := s3JoinInvite(t, bob, s3Invite(t, alice, bob, first.RoomID))
	s3OpenRoom(t, alice, space.Name, first.Name)
	s3OpenMembers(t, alice)
	s3DOM(t, alice, "original window observes the rejoined space member", fmt.Sprintf(`(() => {
		const members = document.querySelector('.s3-member-panel section[aria-label="空间成员"]');
		return [...(members?.querySelectorAll("li span") ?? [])].some(node => node.textContent.split(" · ")[0] === %s);
	})()`, s3JS(bob.account.MXID)))
	alice.releaseReply("ConfirmSpaceDeparture")
	alice.awaitCall("ConfirmSpaceDeparture", func(call s3WebCall) bool {
		return call.Sequence == delayed.Sequence && call.Phase == "returned" && call.OK &&
			call.DepartureID == departure.DepartureID && call.RoomID == first.RoomID
	})
	s3DOM(t, alice, "late confirmation cannot recreate old departures", `!document.querySelector(".s3-departures")`)
	stale := s3Request[core.S3DepartureResult](t, alice, "RemoveSpaceMember", map[string]any{
		"space_id": space.SpaceID, "mxid": bob.account.MXID, "membership_id": originalBob.MembershipID,
	})
	if stale.OK && (stale.Value == nil || stale.Value.Departure == nil ||
		stale.Value.Departure.DepartureID != departure.DepartureID || stale.Value.Departure.MembershipID != originalBob.MembershipID) ||
		!stale.OK && stale.Reason != "REASON_NOT_FOUND" && stale.Reason != "REASON_FORBIDDEN" {
		t.Fatalf("old space removal did not resolve against its own generation (%s)", stale.Reason)
	}
	s3Room(t, bob, first.RoomID, func(room core.S3Room) bool {
		return room.JoinEventID == rejoined.JoinEventID && room.Send != nil && room.Send.State == "rotating_keys"
	})
	if member := s3SpaceMember(t, alice, space.SpaceID, bob.account.MXID); member != currentBob {
		t.Fatal("old removal changed the new membership")
	}
	rejoinText := "s3-new-space-generation-" + rand.Text()
	fixture.markers = append(fixture.markers, rejoinText)
	s3UIGroupText(t, alice, space, s3GroupState(t, alice, first.RoomID, "rotating_keys", unfrozenFirst.Send.SendGeneration),
		rejoinText, "rotating_keys")
	s3AwaitTexts(t, bob, first.RoomID, []string{rejoinText}, nil)

	first = s3GroupState(t, alice, first.RoomID, "ready", unfrozenFirst.Send.SendGeneration)
	second = s3GroupState(t, alice, second.RoomID, "ready", "")
	if first.BindingID == "" || second.BindingID == "" || first.BindingID == second.BindingID ||
		first.BindingID != unfrozenFirst.BindingID || second.BindingID != unfrozenSecond.BindingID ||
		second.Send.SendGeneration != unfrozenSecond.Send.SendGeneration {
		t.Fatal("space bindings or the unaffected second room changed during reentry")
	}
	s3WebGroupReady(t, alice, first)
	s3NoRoomMember(t, alice, first.RoomID, carol.account.MXID)
	s3OpenRoom(t, alice, space.Name, second.Name)
	s3WebGroupReady(t, alice, second)
	s3Eventually(t, "second room retains the original JOIN before self-leave", func() bool {
		members := s3Request[core.S3Page[core.S3RoomMember]](t, alice, "ListRoomMembers", map[string]any{"room_id": second.RoomID})
		return members.OK && members.Value != nil && members.Value.NextCursor == nil &&
			slices.ContainsFunc(members.Value.Items, func(member core.S3RoomMember) bool {
				return member.MXID == carol.account.MXID && member.Membership == "joined" &&
					member.JoinEventID != "" && member.JoinEventID == carolJoin.JoinEventID
			})
	}, alice.webState)
	carolMember := s3SpaceMember(t, carol, space.SpaceID, carol.account.MXID)
	s3OpenRoom(t, carol, space.Name, second.Name)
	s3OpenMembers(t, carol)
	s3Click(t, carol, `.drawer-container [role=tabpanel][data-state=active] button`, "退出空间")
	fixture.fault("pause-departures", first.RoomID, second.RoomID)
	carol.resetCalls()
	s3Click(t, carol, "dialog[open] button", "确认退出空间")
	self := s3WebDeparture(t, carol, "LeaveSpace", space, carolMember, first, second)
	if len(self.Rooms) != 2 || self.DepartureID == departure.DepartureID {
		t.Fatal("self-leave did not create a distinct two-room departure")
	}
	s3Eventually(t, "self-leave committed in the control plane", func() bool {
		spaces := s3Legacy[[]bootstrap.S2Space](t, carol, "ListSpaces")
		return !slices.ContainsFunc(spaces, func(entry bootstrap.S2Space) bool { return entry.SpaceID == space.SpaceID })
	}, carol.webState)
	s3Eventually(t, "owner sees both original bindings in the self-leave", func() bool {
		departures := s3OK[[]core.S3SpaceDeparture](t, alice, "ListSpaceDepartures", nil)
		return len(departures) == 1 && departures[0].SpaceID == space.SpaceID && departures[0].DepartureID == self.DepartureID &&
			departures[0].MXID == carol.account.MXID && departures[0].MembershipID == carolMember.MembershipID &&
			len(departures[0].Rooms) == 2 && s3DepartureHasRoom(departures[0], first, "pending") &&
			s3DepartureHasRoom(departures[0], second, "pending")
	}, alice.webState)
	for _, view := range []*s3NativeView{alice, carol} {
		s3DOM(t, view, "self-leave separates revoked space access from both pending rooms",
			`document.querySelector(".s3-departures summary")?.textContent === "空间授权已撤，退群待处理" &&
			document.querySelectorAll(".s3-departures details ul ul li button").length === 2`)
	}
	for _, room := range []core.S3Room{first, second} {
		s3FrozenDepartureRoom(t, alice, space, self, room)
	}
	fixture.fault("resume-departures", first.RoomID)
	absent := s3GroupState(t, alice, first.RoomID, "rotating_keys", first.Send.SendGeneration)
	s3NoRoomMember(t, alice, first.RoomID, carol.account.MXID)
	s3UIConfirmRoom(t, alice, self, first, second, "pending")
	s3FrozenDepartureRoom(t, alice, space, self, second)
	if absent.BindingID != first.BindingID || absent.JoinEventID != first.JoinEventID || alice.pageID() != originalWindow {
		t.Fatal("the original owner window lost its first binding after confirming absence")
	}
	firstText := "s3-after-absence-" + rand.Text()
	fixture.markers = append(fixture.markers, firstText)
	firstSent := s3UIGroupText(t, alice, space, absent, firstText, "rotating_keys")
	s3WebGroupReady(t, alice, absent)
	s3AwaitOperationEvent(t, bob, first.RoomID, firstSent)
	s3FrozenDepartureRoom(t, alice, space, self, second)
	alice.close()
	fixture.fault("resume-departures", second.RoomID)
	s3ConfirmPendingRoom(t, carol, self, second)
	s3UIConfirmRoom(t, carol, self, second, first, "confirmed")
	alice = alice.restart()
	s3NoRoomMember(t, alice, second.RoomID, carol.account.MXID)
	left := s3GroupState(t, alice, second.RoomID, "rotating_keys", second.Send.SendGeneration)
	if left.BindingID != second.BindingID || left.JoinEventID != second.JoinEventID {
		t.Fatal("the original second binding was replaced during self-leave")
	}
	secondText := "s3-after-leave-" + rand.Text()
	fixture.markers = append(fixture.markers, secondText)
	s3UIGroupText(t, alice, space, left, secondText, "rotating_keys")
	s3WebGroupReady(t, alice, left)
	s3Rendered(t, alice, []string{secondText}, nil)
	for _, view := range []*s3NativeView{alice, carol} {
		if len(s3OK[[]core.S3SpaceDeparture](t, view, "ListSpaceDepartures", nil)) != 0 {
			t.Fatal("confirmed self-leave left a room pending")
		}
		s3DOM(t, view, "self-leave completed without outstanding Web departures", `!document.querySelector(".s3-departures")`)
	}
}

func runS3NativeOfflineQueue(t *testing.T) {
	fixture := newS3NativeFixture(t)
	alice, bob, roomID := s3ReadyDirect(t, fixture)
	s3OpenDirect(t, alice, roomID)
	s3RequireComposer(t, alice)
	text := "s3-offline-" + rand.Text()
	fixture.markers = append(fixture.markers, text)
	s3Fill(t, alice, ".chat-stage textarea", text)
	s3DOM(t, alice, "normal send enabled before cutting the network",
		`!!document.querySelector('.chat-stage button[aria-label="发送消息"]:not(:disabled)')`)
	bob.close()
	fixture.pauseMessageKeys(alice, roomID)
	defer fixture.restoreFault("online")
	fixture.fault("offline")
	s3Eventually(t, "offline snapshot retaining the healthy Helper and session generation", func() bool {
		snapshot := s3IPC[bootstrap.Snapshot](t, alice, "GetSnapshot")
		return snapshot.ConnectionState == "offline" && snapshot.LocalCore == core.StatusHealthy && snapshot.SessionGeneration == alice.generation
	}, alice.webState)
	s3DOM(t, alice, "actual Web composer can still queue while offline",
		`document.querySelector(".s3-room-status")?.textContent.includes("已离线，消息会在本机排队") === true &&
			!!document.querySelector('.chat-stage button[aria-label="发送消息"]:not(:disabled)')`)
	alice.resetCalls()
	s3UIMessage(t, alice, text)
	submitted := s3UISubmitted(t, alice, roomID, "text", "")
	if submitted.State != "sending" && submitted.State != "failed" {
		t.Fatal("the Web received a server-confirmed state while offline")
	}
	waiting := s3Operation(t, alice, roomID, func(operation core.S3Operation) bool {
		return operation.OperationID == submitted.OperationID && operation.Action.Text != nil && *operation.Action.Text == text
	})
	if waiting.State != "sending" && waiting.State != "failed" {
		t.Fatal("an offline item was presented as a server-confirmed send")
	}
	fixture.fault("online")
	s3DOM(t, alice, "red exclamation for a failed send", `!!document.querySelector(".s3-queue .field-error svg")`)
	alice.resetCalls()
	s3Click(t, alice, ".s3-queue button", "重试发送")
	retry := alice.awaitCall("RetryChatOperation", func(call s3WebCall) bool {
		return call.Phase == "returned" && call.OK && call.Generation == alice.generation &&
			call.OperationID == waiting.OperationID && call.Revision > 0
	})
	if retry.EventID != "" || (retry.State != "failed" && retry.State != "sending") {
		t.Fatal("the Web retry confirmed a send before the fault was released")
	}
	fixture.scanStores(alice.profile, true)
	alice.crash()
	s3ProfileUnlocked(t, alice)
	alice = alice.restart()
	s3Operation(t, alice, roomID, func(operation core.S3Operation) bool {
		return operation.OperationID == waiting.OperationID && operation.EventID == "" &&
			(operation.State == "sending" || operation.State == "failed")
	})
	fixture.fault("resume-message-keys", alice.account.MXID, roomID)
	sent := s3Sent(t, alice, roomID, waiting.OperationID)
	if sent.OperationID != waiting.OperationID {
		t.Fatal("offline retry replaced the original operation ID")
	}
	s3OpenDirect(t, alice, roomID)
	s3Rendered(t, alice, []string{text}, nil)
	s3DOM(t, alice, "confirmed send removed its pending row", `!document.querySelector(".s3-queue li")`)
	s3DOM(t, alice, "one confirmed Web bubble for the original ID", fmt.Sprintf(`(() => {
		return [...document.querySelectorAll(".s3-messages .message-list li > p")].filter(node => node.textContent === %s).length === 1;
	})()`, s3JS(text)))
	fixture.scanStores(alice.profile, true)
	alice.close()
	bob = bob.restart()
	s3AwaitTexts(t, bob, roomID, []string{text}, nil)
	s3AwaitOperationEvent(t, bob, roomID, sent)
	s3OpenDirect(t, bob, roomID)
	s3Rendered(t, bob, []string{text}, nil)
	alice = alice.restart()
	alice.killHelper()
	s3AwaitTexts(t, alice, roomID, []string{text}, nil)
	alice.crash()
	s3ProfileUnlocked(t, alice)
	fixture.scanStores(alice.profile)
	restarted := alice.restart()
	s3AwaitTexts(t, restarted, roomID, []string{text}, nil)
}

func s3CheckRestrictedQueue(t *testing.T, view *s3NativeView, want int) {
	t.Helper()
	s3DOM(t, view, "old queue permits checking or safe cancellation", fmt.Sprintf(`(() => {
		const rows = [...document.querySelectorAll(".s3-queue > li")];
		const has = (row, label) => [...row.querySelectorAll("button")].some(node => node.textContent.trim() === label);
		return rows.length === %d && rows.every(row =>
			has(row, "核对发送状态") && has(row, "取消发送") && !has(row, "重试发送") && !has(row, "排队重试"));
	})()`, want))
}

func runS3NativeOldQueue(t *testing.T, associated bool) {
	fixture := newS3NativeFixture(t)
	alice, bob, carol := fixture.account("a"), fixture.account("b"), fixture.account("c")
	var space bootstrap.S2Space
	if associated {
		space = s3NativeSpace(t, alice, bob, carol)
	}
	for _, pair := range [][2]*s3NativeView{{alice, bob}, {bob, alice}, {alice, carol}, {carol, alice}, {bob, carol}, {carol, bob}} {
		s3VerifyPeer(t, pair[0], pair[1])
	}
	room := s3CreateGroup(t, alice, space, "S3 Queue Membership")
	join := s3JoinInvite(t, bob, s3Invite(t, alice, bob, room.RoomID))
	s3SendText(t, alice, room.RoomID, "rotation-control", "rotation-"+rand.Text())
	preJoinTarget := s3SendText(t, bob, room.RoomID, "edit-control", "edit-target-"+rand.Text())
	declined := s3Invite(t, alice, carol, room.RoomID)
	s3Room(t, carol, room.RoomID, func(current core.S3Room) bool {
		return current.Membership == "invited" && current.InviteEventID == declined.InviteEventID
	})
	s3OpenRoom(t, carol, space.Name, room.Name)
	carol.resetCalls()
	carol.holdReply("DeclineRoomInvite")
	s3Click(t, carol, ".s3-room-status button", "拒绝邀请")
	rejection := carol.awaitCall("DeclineRoomInvite", func(call s3WebCall) bool {
		return call.Phase == "held" && call.OK && call.Generation == carol.generation &&
			call.RoomID == room.RoomID && call.InviteEventID == declined.InviteEventID
	})
	s3NoRoomMember(t, alice, room.RoomID, carol.account.MXID)
	replacement := s3Invite(t, alice, carol, room.RoomID)
	if replacement.InviteEventID == declined.InviteEventID {
		t.Fatal("a declined invitation was reused")
	}
	s3Room(t, carol, room.RoomID, func(current core.S3Room) bool {
		return current.Membership == "invited" && current.InviteEventID == replacement.InviteEventID
	})
	carol.releaseReply("DeclineRoomInvite")
	carol.awaitCall("DeclineRoomInvite", func(call s3WebCall) bool {
		return call.Sequence == rejection.Sequence && call.Phase == "returned" && call.OK && call.InviteEventID == declined.InviteEventID
	})
	s3Reject(t, carol, "DeclineRoomInvite", map[string]any{"room_id": room.RoomID, "invite_event_id": declined.InviteEventID})
	s3OpenRoom(t, carol, space.Name, room.Name)
	s3DOM(t, carol, "replacement invite remains selectable after old decline", `(() => {
		const buttons = [...document.querySelectorAll(".s3-room-status button")];
		return ["接受邀请", "拒绝邀请"].every(label => buttons.some(node => !node.disabled && node.textContent.trim() === label));
	})()`)
	s3CheckPendingInvite(t, carol, room.RoomID)
	carolJoin := s3JoinInvite(t, carol, replacement)
	crossBoundaryEdit := "cross-boundary-edit-" + rand.Text()
	fixture.markers = append(fixture.markers, crossBoundaryEdit)
	s3Enqueue(t, bob, room.RoomID, "cross-boundary-edit", core.S3ChatAction{
		Kind: "edit", TargetEventID: preJoinTarget.EventID, Text: &crossBoundaryEdit,
	})
	s3Operation(t, bob, room.RoomID, func(operation core.S3Operation) bool {
		return operation.OperationID == "cross-boundary-edit" && operation.State == "failed" &&
			len(operation.PendingMembers) == 0 && operation.EventID == ""
	})
	s3OK[core.S3Operation](t, bob, "CancelChatOperation", map[string]any{"operation_id": "cross-boundary-edit"})
	legal := "editable-" + rand.Text()
	legalEdit := "edited-control-" + rand.Text()
	fixture.markers = append(fixture.markers, legal, legalEdit)
	target := s3SendText(t, bob, room.RoomID, "editable-all", legal)
	s3AwaitTexts(t, carol, room.RoomID, []string{legal}, []string{crossBoundaryEdit})
	s3Enqueue(t, bob, room.RoomID, "edit-control-all", core.S3ChatAction{Kind: "edit", TargetEventID: target.EventID, Text: &legalEdit})
	s3Sent(t, bob, room.RoomID, "edit-control-all")
	s3AwaitTexts(t, carol, room.RoomID, []string{legalEdit}, []string{crossBoundaryEdit})
	defer fixture.restoreFault("resume-send", bob.account.MXID, room.RoomID)
	fixture.fault("pause-send", bob.account.MXID, room.RoomID)
	old := "old-join-" + rand.Text()
	next := "new-join-" + rand.Text()
	fixture.markers = append(fixture.markers, old, next)
	s3Enqueue(t, bob, room.RoomID, "old-join", core.S3ChatAction{Kind: "text", Text: &old})
	s3Operation(t, bob, room.RoomID, func(operation core.S3Operation) bool {
		return operation.OperationID == "old-join" && operation.State == "reconciling"
	})
	originalAction := core.S3ChatAction{Kind: "text", Text: &old}
	repeated := s3Enqueue(t, bob, room.RoomID, "old-join", originalAction)
	if repeated.State != "reconciling" || repeated.EventID != "" {
		t.Fatal("repeating an unconfirmed operation changed its local acknowledgement")
	}
	fixture.fault("wait-paused-send", bob.account.MXID, room.RoomID, "old-join")
	s3Void(t, carol, "LeaveRoom", map[string]any{"room_id": room.RoomID, "join_event_id": carolJoin.JoinEventID})
	fixture.pauseMessageKeys(bob, room.RoomID)
	s3JoinInvite(t, carol, s3Invite(t, alice, carol, room.RoomID))
	unprepared := "old-join-before-keys-" + rand.Text()
	fixture.markers = append(fixture.markers, unprepared)
	s3Enqueue(t, bob, room.RoomID, "old-join-before-keys", core.S3ChatAction{Kind: "text", Text: &unprepared})
	s3Operation(t, bob, room.RoomID, func(operation core.S3Operation) bool {
		return operation.OperationID == "old-join-before-keys" && operation.State == "failed"
	})
	edit := "old-join-edit-" + rand.Text()
	fixture.markers = append(fixture.markers, edit)
	s3Enqueue(t, bob, room.RoomID, "old-join-edit", core.S3ChatAction{
		Kind: "edit", TargetEventID: target.EventID, Text: &edit,
	})
	s3Operation(t, bob, room.RoomID, func(operation core.S3Operation) bool {
		return operation.OperationID == "old-join-edit" && operation.State == "failed"
	})
	s3Void(t, bob, "LeaveRoom", map[string]any{"room_id": room.RoomID, "join_event_id": join.JoinEventID})
	bob = bob.restart()
	rejoined := s3JoinInvite(t, bob, s3Invite(t, alice, bob, room.RoomID))
	if rejoined.JoinEventID == join.JoinEventID {
		t.Fatal("test did not cross two different JOINs")
	}
	s3Reject(t, bob, "SendChatOperation", map[string]any{
		"room_id": room.RoomID, "operation_id": "old-join",
		"action": core.S3ChatAction{Kind: "text", Text: &next},
	}, "REASON_FORBIDDEN")
	bob = bob.restart()
	s3Room(t, bob, room.RoomID, func(room core.S3Room) bool { return room.JoinEventID == rejoined.JoinEventID })
	s3OpenRoom(t, bob, space.Name, room.Name)
	ids := []string{"old-join", "old-join-before-keys", "old-join-edit"}
	forbidden := []string{old, unprepared, edit, crossBoundaryEdit}
	s3CheckRestrictedQueue(t, bob, len(ids))
	for _, changed := range []core.S3ChatAction{
		{Kind: "reply", TargetEventID: target.EventID, Text: &edit},
		{Kind: "edit", TargetEventID: preJoinTarget.EventID, Text: &edit},
	} {
		s3Reject(t, bob, "SendChatOperation", map[string]any{
			"room_id": room.RoomID, "operation_id": "old-join-edit", "action": changed,
		}, "REASON_FORBIDDEN")
	}
	s3Rendered(t, bob, nil, forbidden)
	s3UIClear(t, bob, room.RoomID)
	s3NoOperationBodies(t, bob, room.RoomID, ids...)
	for _, id := range ids {
		s3Reject(t, bob, "RetryChatOperation", map[string]any{"operation_id": id}, "REASON_NOT_FOUND")
	}
	s3CheckRestrictedQueue(t, bob, 0)
	s3Rendered(t, bob, nil, forbidden)
	bob = bob.restart()
	s3OpenRoom(t, bob, space.Name, room.Name)
	s3NoOperationBodies(t, bob, room.RoomID, ids...)
	s3CheckRestrictedQueue(t, bob, 0)
	s3UIRecover(t, bob, room.RoomID)
	s3CheckRestrictedQueue(t, bob, len(ids))
	s3Rendered(t, bob, nil, forbidden)
	fixture.fault("resume-send", bob.account.MXID, room.RoomID)
	fixture.fault("resume-message-keys", bob.account.MXID, room.RoomID)
	for id, action := range map[string]core.S3ChatAction{
		"old-join":             originalAction,
		"old-join-before-keys": {Kind: "text", Text: &unprepared},
		"old-join-edit":        {Kind: "edit", TargetEventID: target.EventID, Text: &edit},
	} {
		repeated := s3Enqueue(t, bob, room.RoomID, id, action)
		retried := s3OK[core.S3Operation](t, bob, "RetryChatOperation", map[string]any{"operation_id": id})
		for _, receipt := range []core.S3Operation{repeated, retried} {
			checking := id == "old-join" && receipt.State == "reconciling"
			expired := receipt.State == "failed" && receipt.Reason == "REASON_INVALID_REQUEST"
			if (!checking && !expired) || receipt.EventID != "" || receipt.OperationID != id || receipt.RoomID != room.RoomID ||
				receipt.Action.Kind != action.Kind || receipt.Action.TargetEventID != action.TargetEventID ||
				receipt.Action.Text == nil || *receipt.Action.Text != *action.Text {
				t.Fatalf("an earlier JOIN operation was changed or became sendable (state=%s reason=%s)", receipt.State, receipt.Reason)
			}
		}
	}
	s3CheckRestrictedQueue(t, bob, len(ids))
	fresh := s3UIGroupText(t, bob, space, s3GroupState(t, bob, room.RoomID, "rotating_keys", ""), next, "rotating_keys")
	s3AwaitTexts(t, alice, room.RoomID, []string{next}, forbidden)
	s3OpenRoom(t, bob, space.Name, room.Name)
	s3Rendered(t, bob, []string{next}, forbidden)
	for len(ids) > 0 {
		s3CheckRestrictedQueue(t, bob, len(ids))
		bob.resetCalls()
		s3Click(t, bob, ".s3-queue button", "核对发送状态")
		bob.awaitCall("ListChatOperations", func(call s3WebCall) bool {
			return call.Phase == "returned" && call.OK && call.RoomID == room.RoomID
		})
		s3Click(t, bob, ".s3-queue button", "取消发送")
		cancelled := bob.awaitCall("CancelChatOperation", func(call s3WebCall) bool {
			return call.Phase == "returned" && call.OK && call.State == "cancelled" && call.EventID == "" &&
				slices.Contains(ids, call.OperationID)
		})
		ids = slices.DeleteFunc(ids, func(id string) bool { return id == cancelled.OperationID })
	}
	s3CheckRestrictedQueue(t, bob, 0)
	for _, peer := range []*s3NativeView{alice, bob, carol} {
		s3AwaitTexts(t, peer, room.RoomID, []string{next, legalEdit}, forbidden)
		s3AwaitOperationEvent(t, peer, room.RoomID, fresh)
	}
	fixture.scanStores(bob.profile, true)
}

func TestS3NativeWebView(t *testing.T) {
	if os.Getenv("EVERNET_VERIFY_S3") != "1" {
		t.Skip("explicit opt-in and an isolated control-plane/Matrix stack are required")
	}
	t.Run("direct", runS3NativeDirect)
	t.Run("temporary_history", func(t *testing.T) { runS3NativeHistory(t, false) })
	t.Run("space_history", func(t *testing.T) { runS3NativeHistory(t, true) })
	t.Run("departure", runS3NativeDeparture)
	t.Run("offline_queue", runS3NativeOfflineQueue)
	t.Run("temporary_old_queue", func(t *testing.T) { runS3NativeOldQueue(t, false) })
	t.Run("space_old_queue", func(t *testing.T) { runS3NativeOldQueue(t, true) })
}

func TestS3NativeWebViewPreflight(t *testing.T) {
	if os.Getenv("EVERNET_VERIFY_S3_PREFLIGHT") != "1" {
		t.Skip("explicit opt-in for the isolated Keychain and WKWebView preflight")
	}
	fixture := newS3NativeFixture(t)
	view := fixture.launch("a")
	s3DOM(t, view, "native WebKit and working BootstrapBridge",
		`/AppleWebKit/.test(navigator.userAgent) &&
		 window.mygo.call("BootstrapBridge.GetSnapshot").then(s => s.localCore === "healthy")`)
	view.secondary = true
	s3DOM(t, view, "second isolated native window with no active account or generation",
		`location.href === "mygo://localhost/" && !!document.querySelector("[data-auth]") &&
		 window.mygo.call("BootstrapBridge.GetSnapshot").then(s => s.localCore === "healthy" &&
			s.account === null && s.sessionGeneration === undefined)`)
}

func TestS3NativeInviteDiagnostic(t *testing.T) {
	const form = `{"flags":{"memberError":false,"inviteAlert":true,"text":"private"},"calls":[{"method":"ListRooms","reason":"REASON_UNAVAILABLE"}]}`
	const members = `{"flags":{"memberError":true,"inviteAlert":false},"calls":[{"method":"ListRoomMembers","phase":"returned","reason":"REASON_NOT_FOUND"}]}`
	const clean = `{"flags":{"memberError":false,"inviteAlert":false}}`
	const returned = `{"flags":{},"calls":[{"method":"InviteToRoom","phase":"returned","reason":"REASON_FORBIDDEN","mxid":"private"}]}`
	for _, test := range []struct {
		name, page, stage string
		count             int
		call              s3WebCall
		want              []string
	}{
		{"form", form, "邀请入群", 0, s3WebCall{},
			[]string{"count=0", "observed=false", "submitted=false", "phase=unobserved", `"memberError":false`, `"inviteAlert":true`}},
		{"members", members, "ListRoomMembers", 0, s3WebCall{},
			[]string{"count=0", "observed=false", `"memberError":true`, `"inviteAlert":false`, "REASON_NOT_FOUND"}},
		{"before-submit", clean, "InviteToRoom", 1, s3WebCall{Phase: "waiting-to-submit"},
			[]string{"count=1", "observed=true", "submitted=false", "phase=waiting-to-submit"}},
		{"in-flight", clean, "InviteToRoom", 1, s3WebCall{Phase: "submitted"},
			[]string{"observed=true", "submitted=true", "phase=submitted"}},
		{"arrived-during-diagnosis", returned, "InviteToRoom", 0, s3WebCall{},
			[]string{"count=1", "observed=true", "submitted=true", "phase=returned", "reason=REASON_FORBIDDEN"}},
		{"completed-during-diagnosis", returned, "InviteToRoom", 1, s3WebCall{Phase: "submitted"},
			[]string{"count=1", "phase=returned", "reason=REASON_FORBIDDEN"}},
		{"denied", form, "InviteToRoom", 1, s3WebCall{Phase: "returned", Reason: "REASON_FORBIDDEN"},
			[]string{"count=1", "submitted=true", "phase=returned", "ok=false", "reason=REASON_FORBIDDEN"}},
		{"stale", clean, "InviteToRoom", 1, s3WebCall{Phase: "returned", Reason: "stale_session"},
			[]string{"observed=true", "phase=returned", "reason=stale_session"}},
		{"held", clean, "InviteToRoom", 1, s3WebCall{Phase: "held", OK: true, InviteEventID: "private"},
			[]string{"submitted=true", "phase=held", "ok=true", "event=true"}},
		{"missing-event", clean, "InviteToRoom", 1, s3WebCall{Phase: "returned", OK: true},
			[]string{"phase=returned", "ok=true", "event=false"}},
		{"rejected", clean, "InviteToRoom", 1, s3WebCall{Phase: "rejected"},
			[]string{"submitted=true", "phase=rejected"}},
		{"unknown-reason", clean, "InviteToRoom", 1, s3WebCall{Phase: "returned", Reason: "REASON_PRIVATE"},
			[]string{"phase=returned", "reason=unknown"}},
		{"unknown-phase", "private", "InviteToRoom", 1, s3WebCall{Phase: "private"},
			[]string{"observed=true", "phase=unknown"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			call := test.call
			call.RoomID, call.MXID, call.State, call.OperationID = "private", "private", "private", "private"
			label, details := s3CallDiagnostic("InviteToRoom", test.count, call, test.page)
			if !strings.Contains(label, test.stage) || strings.Contains(strings.ToLower(label+details), "private") ||
				strings.Contains(details, "REASON_UNAVAILABLE") || strings.Contains(details, "generation=") || strings.Contains(details, "revision=") {
				t.Error("invitation diagnostic lost its stage or exposed unrelated data")
			}
			for _, field := range test.want {
				if !strings.Contains(details, field) {
					t.Errorf("missing fixed invitation diagnostic field %s", field)
				}
			}
		})
	}
}

func TestS3NativeObservationMatchesCurrentGroup(t *testing.T) {
	observer := &s3NativeObservation{holds: make(map[string]*s3NativeHold)}
	read := func(method string, value any) {
		t.Helper()
		input := `{"session_generation":3}`
		if method == "ListSpaceRooms" {
			input = `{"session_generation":3,"space_id":"space"}`
		}
		_, err := observer.observe(t.Context(), mygo.CallInfo{
			Method: "BootstrapBridge." + method, Args: []any{json.RawMessage(input)},
		}, func(context.Context) (any, error) { return value, nil })
		if err != nil {
			t.Fatal("room observation interrupted the original call")
		}
	}
	rooms := func(revision uint64, join, generation string) {
		read("ListRooms", core.S3Result[core.S3Page[core.S3Room]]{
			S3Version: core.S3Version{SessionGeneration: 3, Revision: revision}, OK: true,
			Value: &core.S3Page[core.S3Room]{Items: []core.S3Room{{
				RoomID: "!room", Membership: "joined", JoinEventID: join, SpaceID: "space", BindingID: "binding", Name: "synthetic-private-name",
				Send: &core.S3RoomSendState{State: "rotating_keys", SendGeneration: generation},
			}}},
		})
	}
	bindings := func(revision uint64, generation string, frozen bool) {
		read("ListSpaceRooms", core.S3Result[[]core.S3SpaceRoom]{
			S3Version: core.S3Version{SessionGeneration: 3, Revision: revision}, OK: true,
			Value: &[]core.S3SpaceRoom{{MatrixRoomID: "!room", BindingID: "binding", SendGeneration: generation, Frozen: frozen}},
		})
	}
	observed := func(session uint64, join string) bool {
		return observer.RoomObserved(session, "!room", join, "binding", "new", "rotating_keys")
	}
	read("GetSnapshot", bootstrap.Snapshot{SessionGeneration: 3, SnapshotSequence: 1})
	rooms(8, "$current", "new")
	bindings(9, "old", false)
	if observed(3, "$current") {
		t.Fatal("an older binding generation authorized a Web send")
	}
	bindings(10, "new", true)
	if observed(3, "$current") {
		t.Fatal("a frozen room authorized a Web send")
	}
	bindings(11, "new", false)
	rooms(6, "$old", "old")
	if !observed(3, "$current") || observed(2, "$current") || observed(3, "$old") {
		t.Fatal("a late response changed the accepted Web room or session")
	}
	encoded, err := json.Marshal(observer.Calls("ListRooms"))
	if err != nil || bytes.Contains(encoded, []byte("synthetic-private-name")) {
		t.Fatal("room observation exposed its display name")
	}
	rooms(12, "$new", "new")
	if observed(3, "$current") || !observed(3, "$new") {
		t.Fatal("a later JOIN reused an earlier authorization")
	}
	version := func(revision uint64) core.S3Version {
		return core.S3Version{SessionGeneration: 3, Revision: revision}
	}
	read("ListRooms", core.S3Result[core.S3Page[core.S3Room]]{
		S3Version: version(13), OK: true, Value: &core.S3Page[core.S3Room]{},
	})
	if observed(3, "$new") {
		t.Error("an empty room list retained a vanished room")
	}
	rooms(14, "$new", "new")
	read("ListRooms", core.S3Result[core.S3Page[core.S3Room]]{S3Version: version(15), Reason: "REASON_FORBIDDEN"})
	if observed(3, "$new") {
		t.Error("a denied room list retained a previous authorization")
	}
	rooms(16, "$new", "new")
	read("ListSpaceRooms", core.S3Result[[]core.S3SpaceRoom]{
		S3Version: version(17), OK: true, Value: &[]core.S3SpaceRoom{{MatrixRoomID: "!other", BindingID: "other"}},
	})
	if observed(3, "$new") {
		t.Error("a replaced binding list retained a vanished binding")
	}
	bindings(18, "new", false)
	read("ListSpaceRooms", core.S3Result[[]core.S3SpaceRoom]{S3Version: version(19), Reason: "REASON_FORBIDDEN"})
	if observed(3, "$new") {
		t.Error("a denied binding list retained a previous authorization")
	}
	bindings(20, "new", false)
	if !observed(3, "$new") {
		t.Fatal("a refreshed binding could not restore the current group")
	}
	read("GetSnapshot", bootstrap.Snapshot{SessionGeneration: 4, SnapshotSequence: 2})
	rooms(21, "$new", "new")
	if observed(3, "$new") {
		t.Error("an old room response survived a new Web session")
	}
}

func TestS3NativeObservationUsesCompleteRoomPages(t *testing.T) {
	pages := &s3NativePages{}
	first, second := pages.forPage(new(mygo.Page)), pages.forPage(new(mygo.Page))
	ctx := t.Context()
	read := func(observer *s3NativeObservation, method, input string, value any, during func()) {
		t.Helper()
		_, err := observer.observe(ctx, mygo.CallInfo{Method: "BootstrapBridge." + method, Args: []any{json.RawMessage(input)}},
			func(context.Context) (any, error) {
				if during != nil {
					during()
				}
				return value, nil
			})
		if err != nil {
			t.Fatal("room page was not returned")
		}
	}
	for _, observer := range []*s3NativeObservation{first, second} {
		read(observer, "GetSnapshot", `{}`, bootstrap.Snapshot{SessionGeneration: 3, SnapshotSequence: 1}, nil)
	}
	room := func(join string) core.S3Room {
		return core.S3Room{RoomID: "!room", Membership: "joined", JoinEventID: join,
			Permissions: &core.S3RoomPermissions{CanInvite: true},
			Send:        &core.S3RoomSendState{State: "ready", SendGeneration: "active"}}
	}
	page := func(observer *s3NativeObservation, revision uint64, cursor, next string, during func(), items ...core.S3Room) {
		t.Helper()
		value := core.S3Page[core.S3Room]{Items: items}
		if next != "" {
			value.NextCursor = &next
		}
		read(observer, "ListRooms", fmt.Sprintf(`{"session_generation":3,"cursor":%q}`, cursor),
			core.S3Result[core.S3Page[core.S3Room]]{S3Version: core.S3Version{SessionGeneration: 3, Revision: revision},
				OK: true, Value: &value}, during)
	}
	observed := func(observer *s3NativeObservation, join string) bool {
		return observer.RoomObserved(3, "!room", join, "", "active", "ready")
	}
	page(second, 1, "", "", nil, room("$second"))
	page(first, 2, "", "cursor", nil, room("$one"))
	if observed(first, "$one") || observed(first, "$second") || !observed(second, "$second") {
		t.Fatal("a partial or foreign page became the current room list")
	}
	page(first, 3, "cursor", "", nil)
	if !observed(first, "$one") {
		t.Fatal("a completed page cycle lost its first page")
	}
	page(first, 4, "", "cursor", nil)
	page(first, 7, "cursor", "", func() {
		page(first, 5, "", "cursor", nil)
		page(first, 6, "cursor", "", nil, room("$new"))
		if !observed(first, "$new") || observed(first, "$one") || observed(first, "$late") {
			t.Fatal("the new scan did not independently confirm its own JOIN")
		}
	}, room("$late"))
	if observed(first, "$new") || observed(first, "$one") || observed(first, "$late") || !observed(second, "$second") {
		t.Error("a newer conflicting JOIN on an old page did not restrict only its original window")
	}
	page(first, 8, "", "", nil, room("$new"))
	if !observed(first, "$new") || observed(first, "$one") || observed(first, "$late") {
		t.Fatal("a previous scan completed a different scan with the same cursor")
	}
	read(first, "SendChatOperation", `{"session_generation":3,"room_id":"!room","operation_id":"original","action":{"kind":"text"}}`,
		core.S3Result[core.S3Operation]{S3Version: core.S3Version{SessionGeneration: 3, Revision: 10}, OK: true,
			Value: &core.S3Operation{OperationID: "original", RoomID: "!room", Action: core.S3ChatAction{Kind: "text"}}},
		func() { page(first, 9, "", "", nil, room("$rejoined")) })
	calls := first.Calls("SendChatOperation")
	if len(calls) != 1 || calls[0].PageID != first.id || calls[0].Sequence == 0 || calls[0].JoinEventID != "$new" ||
		calls[0].RoomState != "ready" || calls[0].SendGeneration != "active" || !calls[0].OperationMatches ||
		!observed(first, "$rejoined") || len(second.Calls("SendChatOperation")) != 0 {
		t.Fatal("a send receipt was attributed to another window or a later JOIN")
	}
	page(first, 11, "", "cursor", nil, room("$rejoined"))
	read(first, "ListRooms", `{"session_generation":3,"cursor":"cursor"}`, core.S3Result[core.S3Page[core.S3Room]]{
		S3Version: core.S3Version{SessionGeneration: 3, Revision: 12}, Reason: "REASON_FORBIDDEN",
	}, nil)
	page(first, 13, "cursor", "", nil, room("$rejoined"))
	if observed(first, "$rejoined") || !observed(second, "$second") {
		t.Fatal("a rejected continuation reopened a scan or invalidated the other window")
	}

	other := room("$other")
	other.RoomID = "!other"
	absent := room("$absent")
	absent.RoomID = "!absent"
	left := room("$new")
	left.Membership = "left"
	frozen := room("$new")
	frozen.Send.State = "frozen"
	rotated := room("$new")
	rotated.Send.SendGeneration = "changed"
	rebound := room("$new")
	rebound.SpaceID, rebound.BindingID = "space", "binding"
	revoked := room("$new")
	revoked.Permissions.CanInvite = false
	renamed := room("$new")
	renamed.Name = "renamed"
	for _, test := range []struct {
		name     string
		revision uint64
		items    []core.S3Room
		keep     bool
	}{
		{"unchanged", 7, []core.S3Room{room("$new")}, true},
		{"renamed", 7, []core.S3Room{renamed}, true},
		{"unrelated", 7, []core.S3Room{absent}, true},
		{"empty", 7, nil, true},
		{"older", 3, []core.S3Room{left}, true},
		{"newer-than-first-page", 5, []core.S3Room{left}, false},
		{"left", 7, []core.S3Room{left}, false},
		{"frozen", 7, []core.S3Room{frozen}, false},
		{"generation", 7, []core.S3Room{rotated}, false},
		{"binding", 7, []core.S3Room{rebound}, false},
		{"invitation-permission", 7, []core.S3Room{revoked}, false},
		{"join", 7, []core.S3Room{room("$late"), absent}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			window := pages.forPage(new(mygo.Page))
			read(window, "GetSnapshot", `{}`, bootstrap.Snapshot{SessionGeneration: 3, SnapshotSequence: 1}, nil)
			page(window, 1, "", "cursor", nil)
			page(window, test.revision, "cursor", "more", func() {
				page(window, 4, "", "cursor", nil, room("$new"))
				page(window, 6, "cursor", "", nil, other)
			}, test.items...)
			if observed(window, "$new") != test.keep || observed(window, "$late") ||
				window.RoomObserved(3, "!absent", "$absent", "", "active", "ready") ||
				!window.RoomObserved(3, "!other", "$other", "", "active", "ready") {
				t.Fatal("a superseded continuation must only restrict conflicting rooms")
			}
			page(window, 8, "more", "", nil, room("$new"))
			if observed(window, "$new") != test.keep {
				t.Fatal("a superseded page chain restored room observation")
			}
			read(window, "SendChatOperation", `{"session_generation":3,"room_id":"!room"}`, nil, nil)
			sent := window.Calls("SendChatOperation")
			if len(sent) != 1 || (sent[0].JoinEventID == "$new") != test.keep ||
				!test.keep && (sent[0].JoinEventID != "" || sent[0].SendGeneration != "" || sent[0].RoomState != "") {
				t.Fatal("the send observation ignored the room restriction at submission")
			}
			page(window, 9, "", "cursor", nil, room("$new"))
			if observed(window, "$new") {
				t.Fatal("the first page alone restored a room")
			}
			page(window, 10, "cursor", "", nil, other)
			if !observed(window, "$new") {
				t.Fatal("a complete fresh scan did not confirm the room")
			}
		})
	}
}

func TestS3NativeObservationReorderedRestrictions(t *testing.T) {
	type rooms = core.S3Result[core.S3Page[core.S3Room]]
	type bindings = core.S3Result[[]core.S3SpaceRoom]
	version := func(revision uint64) core.S3Version {
		return core.S3Version{SessionGeneration: 3, Revision: revision}
	}
	room := core.S3Room{RoomID: "!room", SpaceID: "space", BindingID: "binding", Membership: "joined",
		JoinEventID: "$join", Send: &core.S3RoomSendState{State: "ready", SendGeneration: "active"}}
	attached := core.S3SpaceRoom{MatrixRoomID: room.RoomID, BindingID: room.BindingID, SendGeneration: room.Send.SendGeneration}
	frozen := attached
	frozen.Frozen = true
	ready := func(revision uint64) rooms {
		return rooms{S3Version: version(revision), OK: true, Value: &core.S3Page[core.S3Room]{Items: []core.S3Room{room}}}
	}
	active := func(revision uint64) bindings {
		return bindings{S3Version: version(revision), OK: true, Value: &[]core.S3SpaceRoom{attached}}
	}
	cursor := "more"
	partial := ready(5)
	partial.Value.NextCursor = &cursor
	for _, test := range []struct {
		name, method string
		first, late  any
		keep         bool
	}{
		{"denied-room", "ListRooms", ready(4), rooms{S3Version: version(5), Reason: "REASON_FORBIDDEN"}, false},
		{"vanished-room", "ListRooms", ready(4), rooms{S3Version: version(5), OK: true, Value: &core.S3Page[core.S3Room]{}}, false},
		{"partial-room", "ListRooms", ready(4), partial, false},
		{"denied-binding", "ListSpaceRooms", active(4), bindings{S3Version: version(5), Reason: "REASON_FORBIDDEN"}, false},
		{"vanished-binding", "ListSpaceRooms", active(4), bindings{S3Version: version(5), OK: true, Value: &[]core.S3SpaceRoom{}}, false},
		{"frozen-binding", "ListSpaceRooms", active(4), bindings{S3Version: version(5), OK: true, Value: &[]core.S3SpaceRoom{frozen}}, false},
		{"unchanged-binding", "ListSpaceRooms", active(4), active(5), true},
		{"old-denial", "ListRooms", ready(4), rooms{S3Version: version(3), Reason: "REASON_FORBIDDEN"}, true},
		{"late-ready", "ListRooms", rooms{S3Version: version(4), Reason: "REASON_FORBIDDEN"}, ready(5), false},
		{"late-active", "ListSpaceRooms", bindings{S3Version: version(4), Reason: "REASON_FORBIDDEN"}, active(5), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			observer := &s3NativeObservation{}
			read := func(method string, result any, during func()) {
				t.Helper()
				input := json.RawMessage(`{"session_generation":3}`)
				if method == "ListSpaceRooms" {
					input = json.RawMessage(`{"session_generation":3,"space_id":"space"}`)
				}
				_, err := observer.observe(t.Context(), mygo.CallInfo{Method: "BootstrapBridge." + method, Args: []any{input}},
					func(context.Context) (any, error) {
						if during != nil {
							during()
						}
						return result, nil
					})
				if err != nil {
					t.Fatal("observation interrupted the original Web call")
				}
			}
			observed := func() bool { return observer.RoomObserved(3, "!room", "$join", "binding", "active", "ready") }
			read("GetSnapshot", bootstrap.Snapshot{SessionGeneration: 3, SnapshotSequence: 1}, nil)
			read("ListRooms", ready(1), nil)
			read("ListSpaceRooms", active(2), nil)
			if !observed() {
				t.Fatal("the initial complete Web view was not observed")
			}
			read(test.method, test.late, func() {
				read(test.method, test.first, nil)
			})
			if observed() != test.keep {
				t.Fatal("submission order overrode the current room or binding restriction")
			}
			read("ListRooms", ready(6), nil)
			read("ListSpaceRooms", active(7), nil)
			if !observed() {
				t.Fatal("a fresh complete view could not restore the confirmed group")
			}
		})
	}
}

func TestS3NativeObservationPreservesBoundCall(t *testing.T) {
	pages := &s3NativePages{}
	observer, other := pages.forPage(new(mygo.Page)), pages.forPage(new(mygo.Page))
	if !observer.Hold("SendChatOperation", "both") {
		t.Fatal("could not hold the first Web send")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	completed := make(chan any, 1)
	invoked := make(chan struct{}, 1)
	expected := core.S3Result[core.S3Operation]{
		S3Version: core.S3Version{SessionGeneration: 3, Revision: 8}, OK: true,
		Value: &core.S3Operation{OperationID: "original", State: "sending", RoomID: "!test",
			Action: core.S3ChatAction{Kind: "edit", TargetEventID: "$first"}},
	}
	go func() {
		reply, _ := observer.observe(ctx, mygo.CallInfo{
			Method: "BootstrapBridge.SendChatOperation",
			Args: []any{json.RawMessage(`{"session_generation":3,"room_id":"!test",
				"operation_id":"original","action":{"kind":"edit","target_event_id":"$first","text":"synthetic-body"}}`)},
		}, func(context.Context) (any, error) {
			invoked <- struct{}{}
			return expected, nil
		})
		completed <- reply
	}()
	wait := func(phase string) s3WebCall {
		t.Helper()
		for ctx.Err() == nil {
			calls := observer.Calls("SendChatOperation")
			if len(calls) == 1 && calls[0].Phase == phase {
				return calls[0]
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("observer did not reach %s", phase)
		return s3WebCall{}
	}
	received := wait("waiting-to-submit")
	if received.OperationID != "original" || received.TargetEventID != "$first" || received.Generation != 3 {
		t.Fatal("observer did not keep the original operation and target")
	}
	if other.id == observer.id || other.Release("SendChatOperation") || len(other.Calls("SendChatOperation")) != 0 ||
		!other.Hold("SendChatOperation", "both") {
		t.Fatal("an unrelated window could observe, release or block the original request")
	}
	select {
	case <-invoked:
		t.Fatal("the original call ran before being released")
	default:
	}
	if !observer.Release("SendChatOperation") {
		t.Fatal("could not release the original request")
	}
	held := wait("held")
	encoded, err := json.Marshal(held)
	if err != nil || !held.OK || !held.OperationMatches || held.Requested != 3 || held.State != "sending" ||
		held.Revision != 8 || bytes.Contains(encoded, []byte("synthetic-body")) {
		t.Fatal("observer lost receipt metadata or retained message text")
	}
	for range 512 {
		_, err := observer.observe(ctx, mygo.CallInfo{Method: "BootstrapBridge.GetSnapshot"}, func(context.Context) (any, error) {
			return bootstrap.Snapshot{SessionGeneration: 3, ConnectionState: "online"}, nil
		})
		if err != nil {
			t.Fatal("background polling failed during the held response")
		}
	}
	_, err = observer.observe(ctx, mygo.CallInfo{
		Method: "BootstrapBridge.SendChatOperation",
		Args:   []any{json.RawMessage(`{"session_generation":3,"operation_id":"other"}`)},
	}, func(context.Context) (any, error) { return expected, nil })
	calls := observer.Calls("SendChatOperation")
	if err != nil || len(calls) != 2 || calls[0].Sequence != held.Sequence || calls[0].Phase != "held" ||
		calls[1].Phase != "returned" || calls[1].OperationMatches {
		t.Fatal("concurrent call replaced the held reply or accepted another operation's identity")
	}
	other.Reset()
	if len(observer.Calls("SendChatOperation")) != 2 {
		t.Fatal("resetting another window removed the original observations")
	}
	observer.Reset()
	if !observer.Release("SendChatOperation") {
		t.Fatal("reset of observations lost the held reply")
	}
	select {
	case actual := <-completed:
		if actual != expected {
			t.Fatal("observation changed the original reply")
		}
	case <-ctx.Done():
		t.Fatal("the original reply remained held")
	}
}
