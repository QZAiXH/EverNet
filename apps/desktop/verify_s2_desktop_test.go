//go:build darwin && verify_s2_desktop && !verify_s1_desktop

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
)

func TestMain(m *testing.M) {
	if os.Getenv("EVERNET_VERIFY_S2_CHILD") == "1" {
		data, err := os.ReadFile(os.Getenv("EVERNET_VERIFY_S2_CERT"))
		roots := x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(data) {
			fmt.Fprintln(os.Stderr, "isolated S2 control-plane certificate is required")
			os.Exit(1)
		}
		os.Setenv("GODEBUG", os.Getenv("GODEBUG")+",x509usefallbackroots=1")
		x509.SetFallbackRoots(roots)
		main()
		return
	}
	os.Exit(m.Run())
}

type s2WebView struct {
	requests  *os.File
	responses *os.File
	decoder   *json.Decoder
	command   *exec.Cmd
}

func startS2WebView(t *testing.T, executable, profile string) *s2WebView {
	t.Helper()
	readRequests, requests, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readRequests.Close()
	responses, writeResponses, err := os.Pipe()
	if err != nil {
		requests.Close()
		t.Fatal(err)
	}
	defer writeResponses.Close()
	command := exec.Command(executable)
	command.ExtraFiles = []*os.File{readRequests, writeResponses}
	command.Env = append(os.Environ(),
		"EVERNET_VERIFY_S2_CHILD=1", "MYGO_GENERATE=", "EVERNET_DESKTOP_DEV=1",
		"EVERNET_S2_DIRECT_LISTEN_IP=127.0.0.1", "EVERNET_PROFILE_ID="+profile,
		"EVERNET_DATA_DIR="+filepath.Join(os.Getenv("EVERNET_VERIFY_ROOT"), profile),
		"EVERNET_KEYCHAIN_SERVICE=com.evernet.verify."+os.Getenv("EVERNET_VERIFY_RUN")+"."+profile,
	)
	if err := command.Start(); err != nil {
		requests.Close()
		responses.Close()
		t.Fatal(err)
	}
	view := &s2WebView{requests: requests, responses: responses, decoder: json.NewDecoder(responses), command: command}
	t.Cleanup(func() {
		requests.Close()
		done := make(chan error, 1)
		go func() { done <- command.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("S2 WebView exit: %v", err)
			}
		case <-time.After(12 * time.Second):
			if err := forceStopS2WebView(command.Process); err != nil {
				t.Errorf("force-stop S2 WebView: %v", err)
			}
			<-done
			t.Error("S2 WebView did not exit after the test pipe closed")
		}
		responses.Close()
	})
	return view
}

func forceStopS2WebView(process *os.Process) (cleanupErr error) {
	defer func() {
		if err := process.Kill(); !errors.Is(err, os.ErrProcessDone) {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}()
	if err := process.Signal(syscall.SIGSTOP); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	parent := strconv.Itoa(process.Pid)
	for {
		output, err := exec.CommandContext(ctx, "/bin/ps", "-axo", "pid=,ppid=,state=").Output()
		if err != nil {
			return err
		}
		var children []int
		var state string
		for line := range strings.SplitSeq(string(output), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 3 {
				continue
			}
			if fields[0] == parent {
				state = fields[2]
			}
			if fields[1] == parent {
				pid, err := strconv.Atoi(fields[0])
				if err == nil && pid > 1 {
					children = append(children, pid)
				}
			}
		}
		if state == "" || strings.HasPrefix(state, "Z") {
			return nil
		}
		if !strings.HasPrefix(state, "T") {
			if err := ctx.Err(); err != nil {
				return err
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		for _, child := range children {
			target := child
			if group, err := syscall.Getpgid(child); err == nil && group == child {
				target = -child
			}
			if err := syscall.Kill(target, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				cleanupErr = errors.Join(cleanupErr, err)
			}
		}
		return cleanupErr
	}
}

func TestS2ForceStopReapsSeparateChildGroup(t *testing.T) {
	if os.Getenv("EVERNET_VERIFY_S2_STUCK_HOST") == "1" {
		child := exec.Command("/bin/sleep", "60")
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		fmt.Println(child.Process.Pid)
		_ = child.Wait()
		return
	}
	host := exec.Command(os.Args[0], "-test.run=^TestS2ForceStopReapsSeparateChildGroup$")
	host.Env = append(os.Environ(), "EVERNET_VERIFY_S2_STUCK_HOST=1")
	stdout, err := host.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	defer host.Wait()
	defer host.Process.Kill()
	if err := stdout.(*os.File).SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var childPID int
	if _, err := fmt.Fscan(stdout, &childPID); err != nil || childPID <= 1 {
		t.Fatalf("fixture did not start a separate process group: %v", err)
	}
	defer syscall.Kill(-childPID, syscall.SIGKILL)
	err = forceStopS2WebView(host.Process)
	_ = host.Wait()
	if err != nil {
		t.Fatal(err)
	}
	s2Reaped(t, []int{childPID})
}

func (view *s2WebView) eval(script string) (json.RawMessage, error) {
	deadline := time.Now().Add(58 * time.Second)
	_ = view.requests.SetWriteDeadline(deadline)
	_ = view.responses.SetReadDeadline(deadline)
	if err := json.NewEncoder(view.requests).Encode(script); err != nil {
		return nil, err
	}
	var response struct {
		Value  json.RawMessage
		Failed bool
	}
	if err := view.decoder.Decode(&response); err != nil {
		return nil, err
	}
	if response.Failed {
		return nil, errors.New("evaluation failed")
	}
	return response.Value, nil
}

func s2Script(t *testing.T, view *s2WebView, script string) json.RawMessage {
	t.Helper()
	raw, err := view.eval(script)
	if err != nil {
		t.Fatalf("WebView evaluation: %v", err)
	}
	return raw
}

func s2IPC[Value any](t *testing.T, view *s2WebView, method string, arguments ...any) Value {
	t.Helper()
	if arguments == nil {
		arguments = []any{}
	}
	encoded, err := json.Marshal(arguments)
	if err != nil {
		t.Fatalf("%s fixture arguments: %v", method, err)
	}
	raw, err := view.eval(fmt.Sprintf(`window.mygo.call("BootstrapBridge.%s", ...%s)`, method, encoded))
	if err != nil {
		t.Fatalf("%s over WebView IPC: %v", method, err)
	}
	var value Value
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("%s WebView response: %v", method, err)
	}
	return value
}

func s2OK[Value any](t *testing.T, view *s2WebView, method string, arguments ...any) Value {
	t.Helper()
	reply := s2IPC[bootstrap.S2Result[Value]](t, view, method, arguments...)
	if !reply.OK || reply.Value == nil {
		t.Fatalf("%s failed with %s", method, reply.Reason)
	}
	return *reply.Value
}

func s2Void(t *testing.T, view *s2WebView, method string, arguments ...any) {
	t.Helper()
	reply := s2IPC[struct {
		OK     bool
		Value  json.RawMessage
		Reason string
	}](t, view, method, arguments...)
	if !reply.OK || string(reply.Value) != "null" {
		t.Fatalf("%s failed to return a successful null receipt (%s)", method, reply.Reason)
	}
}

func s2Eventually(t *testing.T, label string, passed func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if passed() {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("S2 verification timed out waiting for %s", label)
}

func s2RegisterAccount(t *testing.T, view *s2WebView, username, password string) bootstrap.Account {
	t.Helper()
	s2Eventually(t, "WebView and startup probes", func() bool {
		raw, err := view.eval(`location.href === 'mygo://localhost/' && document.querySelector('[data-auth="logged-out"]') &&
		  window.mygo.call('BootstrapBridge.GetSnapshot').then(s => s.connectionState === 'online')`)
		return err == nil && string(raw) == "true"
	})
	snapshot := s2IPC[bootstrap.Snapshot](t, view, "GetSnapshot")
	account := s2IPC[bootstrap.Account](t, view, "SignUpForHomeserver", snapshot.Homeserver.DefaultURL,
		username, password, username, os.Getenv("EVERNET_VERIFY_S2_REGISTRATION_TOKEN"))
	s2Eventually(t, "first-device verification", func() bool {
		snapshot := s2IPC[bootstrap.Snapshot](t, view, "GetSnapshot")
		return snapshot.Account != nil && snapshot.Account.VerificationState == "verified"
	})
	s2IPC[bootstrap.Snapshot](t, view, "DismissFirstDeviceRecoveryPrompt")
	return account
}

func s2CopyAddress(t *testing.T, view *s2WebView, spaceName, expected, clipboardProbe string) {
	t.Helper()
	name, _ := json.Marshal(spaceName)
	steps := []struct{ label, selector string }{
		{string(name), ".space-rail button"}, {`"空间信息"`, ".workspace button"},
		{`"连接服务"`, "#context-drawer button"}, {`"复制地址"`, "#context-drawer button"},
	}
	for _, button := range steps[:3] {
		clickS2Button(t, view, button.label, button.selector)
	}
	checker := exec.CommandContext(t.Context(), clipboardProbe, expected)
	stream, err := checker.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := checker.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = checker.Wait()
		}
	}()
	ready, err := bufio.NewReader(stream).ReadString('\n')
	if err != nil || ready != "ready\n" {
		t.Fatal("could not snapshot the native pasteboard before copying")
	}
	clickS2Button(t, view, steps[3].label, steps[3].selector)
	err = checker.Wait()
	waited = true
	if err != nil {
		t.Fatalf("native pasteboard did not receive the expected address or could not be restored: %v", err)
	}
	t.Log("native macOS pasteboard received the loopback address and was restored")
}

func clickS2Button(t *testing.T, view *s2WebView, label, selector string) {
	t.Helper()
	script := fmt.Sprintf(`const button = [...document.querySelectorAll(%q)].find(element =>
		  (element.getAttribute('aria-label') === %[2]s || element.textContent.trim() === %[2]s) &&
		  element.getClientRects().length && !element.disabled && element.getAttribute('aria-disabled') !== 'true');
		  if (!button) return false; button.click(); return true;`, selector, label)
	s2Eventually(t, label, func() bool {
		return string(s2Script(t, view, script)) == "true"
	})
}

func buildPasteboardProbe(t *testing.T, dir string) string {
	t.Helper()
	source, binary := filepath.Join(dir, "pasteboard.swift"), filepath.Join(dir, "pasteboard")
	if err := os.WriteFile(source, []byte(pasteboardProbeSource), 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), "/usr/bin/swiftc", source, "-o", binary)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build macOS pasteboard probe: %v\n%s", err, output)
	}
	return binary
}

const pasteboardProbeSource = `
import AppKit
import Darwin

guard CommandLine.arguments.count == 2 else { exit(2) }
let expected = CommandLine.arguments[1]
let clipboard = NSPasteboard.general
let initialChange = clipboard.changeCount
let snapshot = (clipboard.pasteboardItems ?? []).map { item in
    item.types.compactMap { kind in item.data(forType: kind).map { (kind, $0) } }
}
guard clipboard.changeCount == initialChange else { exit(3) }
print("ready")
fflush(stdout)

let deadline = Date().addingTimeInterval(12)
while Date() < deadline {
    let change = clipboard.changeCount
    if change != initialChange && clipboard.string(forType: .string) == expected {
        let items = snapshot.map { representations -> NSPasteboardItem in
            let item = NSPasteboardItem()
            for (kind, data) in representations {
                item.setData(data, forType: kind)
            }
            return item
        }
        guard clipboard.changeCount == change else { exit(3) }
        clipboard.clearContents()
        if !items.isEmpty && !clipboard.writeObjects(items) { exit(4) }
        exit(0)
    }
    usleep(50_000)
}
exit(1)
`

func childS2Processes(t *testing.T, view *s2WebView, name string) []int {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "/bin/ps", "-axo", "pid=,ppid=,comm=").Output()
	if err != nil {
		t.Fatal(err)
	}
	parent := strconv.Itoa(view.command.Process.Pid)
	var pids []int
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[1] == parent && filepath.Base(strings.Join(fields[2:], " ")) == name {
			pid, _ := strconv.Atoi(fields[0])
			pids = append(pids, pid)
		}
	}
	return pids
}

func s2Reaped(t *testing.T, pids []int) {
	t.Helper()
	if len(pids) == 0 {
		t.Fatal("expected real EasyTier children before cleanup")
	}
	s2Eventually(t, "EasyTier child exit", func() bool {
		for _, pid := range pids {
			if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				return false
			}
		}
		return true
	})
}

func s2Echo(t *testing.T, address string) net.Conn {
	t.Helper()
	var conn net.Conn
	s2Eventually(t, "TCP payload over the local connection address", func() bool {
		current, err := net.DialTimeout("tcp4", address, time.Second)
		if err != nil {
			return false
		}
		const message = "s2-desktop-echo"
		current.SetDeadline(time.Now().Add(time.Second))
		_, err = io.WriteString(current, message)
		if err == nil {
			buffer := make([]byte, len(message))
			_, err = io.ReadFull(current, buffer)
			if err == nil && string(buffer) == message {
				conn = current
				return true
			}
		}
		current.Close()
		return false
	})
	t.Cleanup(func() { conn.Close() })
	return conn
}

func s2Closed(t *testing.T, conn net.Conn) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	var buffer [1]byte
	if read, err := conn.Read(buffer[:]); read != 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("live TCP flow survived cleanup: read=%d error=%v", read, err)
	}
}

func s2Approve(t *testing.T, provider, visitor *s2WebView, sourceID string) bootstrap.S2Grant {
	t.Helper()
	grant := s2OK[bootstrap.S2Grant](t, visitor, "RequestGrant", sourceID)
	if grant.State != "pending" {
		t.Fatalf("requested grant state = %q", grant.State)
	}
	rejected := s2IPC[bootstrap.S2Result[bootstrap.S2ServiceConnection]](t, visitor, "ConnectService", grant.GrantID)
	if rejected.OK || rejected.Reason != "REASON_GRANT_PENDING" {
		t.Fatalf("pending grant opened a local proxy or returned %s", rejected.Reason)
	}
	expiry := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)
	approved := s2OK[bootstrap.S2Grant](t, provider, "ApproveGrant", grant.GrantID, expiry)
	if approved.State != "approved" || approved.GrantID != grant.GrantID || approved.HardExp != expiry {
		t.Fatalf("approval returned unexpected state or fixed expiry")
	}
	return approved
}

func TestS2NativeWebView(t *testing.T) {
	for _, name := range []string{
		"EVERNET_CONTROL_PLANE_URL", "EVERNET_VERIFY_S2_CERT", "EVERNET_VERIFY_S2_HELPER", "EVERNET_EASYTIER_BUNDLE",
		"EVERNET_EASYTIER_NETWORK_NAME", "EVERNET_EASYTIER_NETWORK_SECRET", "EVERNET_EASYTIER_RELAY",
		"EVERNET_VERIFY_S2_SECOND_RELAY", "EVERNET_VERIFY_S2_SERVER", "EVERNET_VERIFY_S2_SERVER_CONFIG",
		"EVERNET_VERIFY_RUN", "EVERNET_VERIFY_ROOT", "EVERNET_VERIFY_KEYCHAIN_PASSWORD",
	} {
		if os.Getenv(name) == "" {
			t.Fatalf("S2 isolated native fixture requires %s", name)
		}
	}
	initialRelay, secondRelay := os.Getenv("EVERNET_EASYTIER_RELAY"), os.Getenv("EVERNET_VERIFY_S2_SECOND_RELAY")
	if initialRelay == secondRelay || !strings.HasPrefix(os.Getenv("EVERNET_CONTROL_PLANE_URL"), "https://") {
		t.Fatal("S2 requires two distinct relays and a trusted HTTPS control-plane origin")
	}
	target, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) { defer conn.Close(); _, _ = io.Copy(conn, conn) }(conn)
		}
	}()
	fixture := t.TempDir()
	clipboardProbe := buildPasteboardProbe(t, fixture)
	bundle := filepath.Join(fixture, "web", "dist")
	if err := os.CopyFS(bundle, os.DirFS("web/dist")); err != nil {
		t.Fatalf("copy the built desktop Web bundle: %v", err)
	}
	executable := filepath.Join(fixture, "desktop.test")
	copyS2Executable(t, os.Args[0], executable)
	copyS2Executable(t, os.Getenv("EVERNET_VERIFY_S2_HELPER"), filepath.Join(fixture, "evernet-matrix-helper"))

	var nonce [10]byte
	rand.Read(nonce[:])
	runID := hex.EncodeToString(nonce[:])
	password := "verify-s2-" + rand.Text()
	provider := startS2WebView(t, executable, "a")
	visitor := startS2WebView(t, executable, "b")
	account := s2RegisterAccount(t, provider, "s2a"+runID, password)
	s2RegisterAccount(t, visitor, "s2b"+runID, password)
	providerRegistration := s2OK[bootstrap.S2Registration](t, provider, "RegisterS2Device")
	visitorRegistration := s2OK[bootstrap.S2Registration](t, visitor, "RegisterS2Device")
	if providerRegistration.DeviceRef == "" || visitorRegistration.DeviceRef == "" ||
		providerRegistration.DeviceRef == visitorRegistration.DeviceRef {
		t.Fatal("isolated WebViews did not receive distinct device registrations")
	}
	space := s2OK[bootstrap.S2Space](t, provider, "CreateSpace", "S2-"+runID)
	invite := s2OK[bootstrap.S2SpaceInvite](t, provider, "CreateSpaceInvite", space.SpaceID, map[string]int{"maxUses": 1, "ttlSeconds": 600})
	if joined := s2OK[bootstrap.S2Space](t, visitor, "JoinSpace", invite.Code); joined.SpaceID != space.SpaceID || invite.MaxUses != 1 {
		t.Fatal("joining with the one-use space code returned the wrong space or invite limits")
	}
	service := s2OK[bootstrap.S2Service](t, provider, "PublishService", bootstrap.S2PublishInput{Name: "S2 TCP", LocalTarget: target.Addr().String()})
	source := s2OK[bootstrap.S2Source](t, provider, "CreateSource", service.ResourceRef,
		bootstrap.S2SourceScope{Kind: "space_service", SpaceID: space.SpaceID})
	grant := s2Approve(t, provider, visitor, source.SourceID)
	waitS2Relay(t, provider, initialRelay)
	waitS2Relay(t, visitor, initialRelay)

	receipt := s2OK[bootstrap.S2ServiceConnection](t, visitor, "ConnectService", grant.GrantID)
	address := receipt.LocalAddress
	if receipt.Path != "relay" || receipt.ResourceRef != service.ResourceRef ||
		receipt.HardExp != grant.HardExp {
		t.Fatal("connection did not use the expected relay and fixed deadline")
	}
	s2CopyAddress(t, visitor, space.Name, address, clipboardProbe)
	s2Echo(t, address).Close()
	for _, view := range []*s2WebView{provider, visitor} {
		pids := childS2Processes(t, view, "easytier-core")
		s2OK[bootstrap.S2NetworkStatus](t, view, "SetRelay", secondRelay)
		s2Reaped(t, pids)
		waitS2Relay(t, view, secondRelay)
	}
	clickS2Button(t, visitor, `"联机状态"`, `button[data-capsule="status"]`)
	clickS2Button(t, visitor, `"恢复默认"`, `[data-anchor="status"] button`)
	s2Eventually(t, "offline relay and closed local listener", func() bool {
		status := s2OK[bootstrap.S2NetworkStatus](t, visitor, "GetNetworkStatus")
		return status.State == "offline" && s2ListenerClosed(address)
	})
	newRelay, _ := json.Marshal(secondRelay)
	s2Script(t, visitor, fmt.Sprintf(`
		const relay = document.querySelector('[data-anchor="status"] input[name="relay"]');
		if (!relay) throw Error('missing relay controls');
		relay.value = %s;
		return true;`, newRelay))
	clickS2Button(t, visitor, `"切换中继"`, `[data-anchor="status"] button`)
	waitS2Relay(t, visitor, secondRelay)
	s2Eventually(t, "online relay in WebView", func() bool {
		return string(s2Script(t, visitor, `return document.querySelector('[data-anchor="status"]')
			.textContent.includes('联机运行中');`)) == "true"
	})
	clickS2Button(t, visitor, `"关闭联机状态"`, `[data-anchor="status"] button`)
	if !s2ListenerClosed(address) {
		t.Fatal("test expected the original relay listener to remain closed until reconnecting")
	}
	hasCopy := s2Script(t, visitor, `return [...document.querySelectorAll('#context-drawer button')].some(button =>
		button.textContent.trim() === '复制地址' && button.getClientRects().length &&
		!button.disabled && button.getAttribute('aria-disabled') !== 'true');`)
	if string(hasCopy) != "false" {
		t.Fatal("after disabling and re-enabling the relay, the drawer offers to copy the closed listener")
	}
	clickS2Button(t, visitor, `"连接服务"`, `#context-drawer button`)
	address = ""
	s2Eventually(t, "the connection address returned to the drawer", func() bool {
		raw := s2Script(t, visitor, `return document.querySelector('#context-drawer .s2-address code')?.textContent ?? '';`)
		return json.Unmarshal(raw, &address) == nil && address != ""
	})
	active := s2Echo(t, address)
	rejectedReset := s2Script(t, provider, `try {
		await window.mygo.call('BootstrapBridge.ResetCryptoIdentity', 'wrong-password');
		return false;
	} catch {
		return true;
	}`)
	if string(rejectedReset) != "true" {
		t.Fatal("Matrix accepted an incorrect password for identity reset")
	}
	s2Echo(t, address).Close()
	s2Void(t, provider, "RevokeGrant", grant.GrantID)
	s2Closed(t, active)
	active.Close()
	s2OK[[]bootstrap.S2Grant](t, visitor, "ListGrants")
	s2Eventually(t, "revoked local listener closure", func() bool { return s2ListenerClosed(address) })

	t.Run("provider logout withdraws published service", func(t *testing.T) {
		logoutProvider := startS2WebView(t, executable, "logout-retry")
		s2RegisterAccount(t, logoutProvider, "s2logout"+runID, password)
		s2OK[bootstrap.S2Registration](t, logoutProvider, "RegisterS2Device")
		s2OK[bootstrap.S2NetworkStatus](t, logoutProvider, "SetRelay", secondRelay)
		logoutService := s2OK[bootstrap.S2Service](t, logoutProvider, "PublishService",
			bootstrap.S2PublishInput{Name: "Service before logout", LocalTarget: target.Addr().String()})
		logoutSource := s2OK[bootstrap.S2Source](t, logoutProvider, "CreateSource", logoutService.ResourceRef,
			bootstrap.S2SourceScope{Kind: "direct_share", VisitorDeviceRef: visitorRegistration.DeviceRef})
		logoutGrant := s2Approve(t, logoutProvider, visitor, logoutSource.SourceID)
		logoutReceipt := s2OK[bootstrap.S2ServiceConnection](t, visitor, "ConnectService", logoutGrant.GrantID)
		logoutStream := s2Echo(t, logoutReceipt.LocalAddress)
		defer logoutStream.Close()
		pids := childS2Processes(t, logoutProvider, "easytier-core")
		s2IPC[any](t, logoutProvider, "SignOut")
		s2Reaped(t, pids)
		for _, listed := range s2OK[[]bootstrap.S2Service](t, visitor, "ListServices", "") {
			if listed.ResourceRef == logoutService.ResourceRef {
				t.Error("provider logout reaped the Gate but the service is still listed")
			}
		}
		s2Closed(t, logoutStream)
	})

	grant = s2Approve(t, provider, visitor, source.SourceID)
	receipt = s2OK[bootstrap.S2ServiceConnection](t, visitor, "ConnectService", grant.GrantID)
	active = s2Echo(t, receipt.LocalAddress)
	pids := childS2Processes(t, visitor, "easytier-core")
	s2IPC[any](t, visitor, "SignOut")
	s2Closed(t, active)
	s2Reaped(t, pids)
	if !s2ListenerClosed(receipt.LocalAddress) {
		t.Fatal("visitor listener survived logout")
	}

	pids = childS2Processes(t, provider, "easytier-core")
	s2IPC[bootstrap.Account](t, provider, "ResetCryptoIdentity", password)
	frozen := s2OK[bootstrap.S2Registration](t, provider, "RegisterS2Device")
	if frozen.State != "frozen" || frozen.PreviousFingerprint == "" || frozen.CurrentFingerprint == "" ||
		frozen.PreviousFingerprint == frozen.CurrentFingerprint {
		t.Fatal("registration omitted the master-key freeze or its fingerprints")
	}
	s2Reaped(t, pids)
	blocked := s2IPC[bootstrap.S2Result[[]bootstrap.S2Space]](t, provider, "ListSpaces")
	if blocked.OK || blocked.Reason != "REASON_ACCOUNT_KEY_FROZEN" {
		t.Fatalf("frozen device could still use the control plane (%s)", blocked.Reason)
	}
	if retry := s2OK[bootstrap.S2Registration](t, provider, "RegisterS2Device"); retry != frozen {
		t.Fatal("desktop retry cleared the master-key freeze")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, os.Getenv("EVERNET_VERIFY_S2_SERVER"), "s2-confirm-account-key",
		"--conf", os.Getenv("EVERNET_VERIFY_S2_SERVER_CONFIG"), "--mxid", account.MXID,
		"--previous", frozen.PreviousFingerprint, "--current", frozen.CurrentFingerprint).Run(); err != nil {
		t.Fatalf("local administrator could not confirm the observed master key: %v", err)
	}
	if registered := s2OK[bootstrap.S2Registration](t, provider, "RegisterS2Device"); registered.State != "registered" ||
		registered.DeviceRef == providerRegistration.DeviceRef {
		t.Fatal("admin confirmation failed to require a fresh device registration")
	}
	s2OK[bootstrap.S2Service](t, provider, "PublishService", bootstrap.S2PublishInput{Name: "S2 after confirmation", LocalTarget: target.Addr().String()})
	pids = childS2Processes(t, provider, "easytier-core")
	helpers := childS2Processes(t, provider, "evernet-matrix-helper")
	if len(helpers) != 1 {
		t.Fatal("expected a single Matrix helper under the provider host")
	}
	if err := syscall.Kill(helpers[0], syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	s2Reaped(t, pids)
}

func waitS2Relay(t *testing.T, view *s2WebView, relay string) {
	t.Helper()
	s2Eventually(t, "online no-TUN relay", func() bool {
		status := s2OK[bootstrap.S2NetworkStatus](t, view, "GetNetworkStatus")
		return status.RelayURL != nil && *status.RelayURL == relay && status.State == "online"
	})
}

func s2ListenerClosed(address string) bool {
	conn, err := net.DialTimeout("tcp4", address, time.Second)
	if conn != nil {
		conn.Close()
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

func copyS2Executable(t *testing.T, source, destination string) {
	t.Helper()
	input, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(output, input)
	if err := errors.Join(copyErr, output.Close()); err != nil {
		t.Fatal(err)
	}
}
