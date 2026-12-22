package main

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestFrontendWithoutBuiltAssets(t *testing.T) {
	assets, closeAssets := openAssets(filepath.Join(t.TempDir(), "web", "dist"))
	defer closeAssets()
	page, err := fs.ReadFile(assets, "index.html")
	if err != nil || !strings.Contains(string(page), "桌面界面资源尚未安装") {
		t.Fatalf("missing resource page unavailable: %v", err)
	}
}

func TestFrontendServesOnlyPublicBundle(t *testing.T) {
	dist := t.TempDir()
	for _, name := range []string{"index.html", "app.js", "styles.css", "theme-init.js", "private.txt"} {
		if err := os.WriteFile(filepath.Join(dist, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	assets, closeAssets := openAssets(dist)
	defer closeAssets()
	server := frontendHandler(assets)
	for request, want := range map[string]string{"/": "index.html", "/app.js": "app.js", "/styles.css": "styles.css", "/theme-init.js": "theme-init.js"} {
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, request, nil))
		if response.Header().Get("Content-Security-Policy") != frontendCSP || !strings.Contains(frontendCSP, "script-src 'self';") {
			t.Fatal("missing restrictive script CSP")
		}
		if response.Code != http.StatusOK || response.Body.String() != want {
			t.Fatalf("GET %s = %d, %q", request, response.Code, response.Body.String())
		}
	}
	for _, request := range []string{"/private.txt", "/../index.html", "/index.html"} {
		response := httptest.NewRecorder()
		server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, request, nil))
		if response.Code != http.StatusNotFound {
			t.Fatalf("unexpected response for %s: %d", request, response.Code)
		}
	}
}

func TestDesktopAssetAndHelperDiscovery(t *testing.T) {
	install := t.TempDir()
	cwd := t.TempDir()
	t.Chdir(cwd)
	name := "evernet-matrix-helper"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	write := func(name, contents string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(contents), 0700); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		t.Helper()
		assets, closeAssets := frontendAssets(install)
		defer closeAssets()
		page, err := fs.ReadFile(assets, "index.html")
		if err != nil {
			t.Fatal(err)
		}
		return string(page)
	}
	devHelper := filepath.Join(cwd, "core", "rust", "target", "debug", name)
	write(filepath.Join(cwd, "web", "dist", "index.html"), "dev page")
	write(devHelper, "dev helper")
	for _, production := range []string{"", "true", "0"} {
		t.Setenv("EVERNET_DESKTOP_DEV", production)
		if page := read(); !strings.Contains(page, "桌面界面资源尚未安装") || findHelper(install) != "" {
			t.Fatalf("production used a working directory resource with flag %q", production)
		}
	}
	t.Setenv("EVERNET_DESKTOP_DEV", "1")
	if read() != "dev page" || findHelper(install) != devHelper {
		t.Fatal("explicit development mode did not use working directory resources")
	}
	installedHelper := filepath.Join(install, name)
	write(filepath.Join(install, "web", "dist", "index.html"), "installed page")
	write(installedHelper, "installed helper")
	if read() != "installed page" || findHelper(install) != installedHelper {
		t.Fatal("installed resources did not take precedence")
	}
}

func TestEverNetBindsOnlyBootstrapBridge(t *testing.T) {
	const child = "EVERNET_TEST_GENERATE_BINDINGS"
	if os.Getenv(child) == "1" {
		if err := run(); err != nil {
			t.Fatal(err)
		}
		return
	}
	// MyGo's application and protocol registries are process-wide.
	out := filepath.Join(t.TempDir(), "bindings.ts")
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestEverNetBindsOnlyBootstrapBridge$")
	command.Env = append(os.Environ(), child+"=1", "MYGO_GENERATE="+out, "EVERNET_CONTROL_PLANE_URL=")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("desktop binding generation: %v\n%s", err, output)
	}
	source, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	services := regexp.MustCompile(`(?m)^export const (\w+) = \{`).FindAllStringSubmatch(string(source), -1)
	if len(services) != 1 || services[0][1] != "BootstrapBridge" {
		t.Fatalf("unexpected application services: %v", services)
	}
	expected := strings.Fields(`
		AcceptRoomInvite AcceptVerification ApproveGrant CancelChatOperation CancelVerification
		ClaimOneTimeRecoveryKey ClearCustomHomeserver ClearRoomHistory CloseService ConfirmSasVerification
		ConfirmSpaceDeparture ConnectService CreateS3SpaceInvite CreateSource CreateSpace
		CreateSpaceInvite CreateSpaceRoom CreateTemporaryRoom DeclineRoomInvite DeleteDevice
		DisconnectService DismissFirstDeviceRecoveryPrompt GetContactCard GetNetworkStatus GetS2Registration
		GetSanitizedDiagnostics GetSnapshot InspectContactCard InviteToRoom JoinSpace
		LeaveRoom LeaveSpace ListChatOperations ListDevices ListGrants
		ListRoomInvites ListRoomMembers ListRooms ListServices ListSpaceDepartures
		ListSpaceInvites ListSpaceMembers ListSpaceRooms ListSpaces ListTimeline
		MarkReadPrivately MismatchSasVerification ProbeHomeserver ProbeHomeserverFor PublishService
		RecoverWithKey RegisterS2Device RemoveRoomMember RemoveSpaceMember RequestGrant
		RequestSelfVerification ResetCryptoIdentity ResetRecoveryKey RestoreRoomHistory Retry
		RetryChatOperation RevokeGrant RevokeRoomInvite RevokeS2Device RevokeSource
		RevokeSpaceInvite SendChatOperation SetCustomHomeserver SetRelay SetupRecoveryKey
		SignIn SignInForHomeserver SignOut SignUp SignUpForHomeserver
		SignUpWithToken StartDirectChat StartSasVerification UnbindSpaceRoom VerifyContact
		ChooseS4File SaveS4File SendChatAttachment ListAttachmentCards OpenFilePreview
		CloseFilePreview RevokeChatAttachment StartFileDownload SetFileTaskAction GetS4TransferSnapshot
    `)
	bound := map[string]bool{}
	for _, match := range regexp.MustCompile(`BootstrapBridge\.(\w+)`).FindAllStringSubmatch(string(source), -1) {
		bound[match[1]] = true
	}
	for _, method := range expected {
		if !bound[method] {
			t.Errorf("missing binding %s", method)
		}
		delete(bound, method)
	}
	if len(bound) != 0 {
		t.Errorf("unexpected bindings %v", bound)
	}
}

func TestS4DesktopCSP(t *testing.T) {
	shared, err := os.ReadFile("../../packages/shared-ts/src/index.ts")
	if err != nil || !strings.Contains(string(shared), `export const s4DesktopCSP = "`+frontendCSP+`"`) {
		t.Fatal("desktop CSP differs from shared contract", err)
	}
}

func TestFrontendThemeRunsBeforeStyles(t *testing.T) {
	html, err := os.ReadFile("web/src/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(html)
	script := strings.Index(page, `<script src="./theme-init.js"></script>`)
	stylesheet := strings.Index(page, `<link rel="stylesheet"`)
	if script < 0 || stylesheet < script {
		t.Fatal("theme initializer must be parser-blocking and precede the stylesheet")
	}
}
