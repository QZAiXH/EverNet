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
	for _, method := range []string{"SignOut", "SignUpWithToken", "ClaimOneTimeRecoveryKey", "ConfirmSasVerification"} {
		if !strings.Contains(string(source), "BootstrapBridge."+method) {
			t.Errorf("missing Bridge binding for %s", method)
		}
	}
	for _, method := range []string{
		"GetS2Registration", "RegisterS2Device", "RevokeS2Device",
		"ListSpaces", "CreateSpace", "CreateSpaceInvite", "JoinSpace",
		"ListServices", "PublishService", "CloseService", "CreateSource", "RevokeSource",
		"ListGrants", "RequestGrant", "ApproveGrant", "RevokeGrant",
		"ConnectService", "DisconnectService", "GetNetworkStatus", "SetRelay",
	} {
		if !strings.Contains(string(source), "BootstrapBridge."+method) {
			t.Errorf("missing S2 Bridge binding for %s", method)
		}
	}
	for _, method := range []string{
		"ListRooms", "ListRoomMembers", "ListTimeline", "MarkReadPrivately",
		"GetContactCard", "InspectContactCard", "VerifyContact", "StartDirectChat",
		"CreateTemporaryRoom", "CreateSpaceRoom", "InviteToRoom", "ListRoomInvites",
		"AcceptRoomInvite", "DeclineRoomInvite", "RevokeRoomInvite", "LeaveRoom", "RemoveRoomMember",
		"SendChatOperation", "ListChatOperations", "RetryChatOperation", "CancelChatOperation",
		"ClearRoomHistory", "RestoreRoomHistory", "CreateS3SpaceInvite", "ListSpaceInvites", "RevokeSpaceInvite",
		"ListSpaceMembers", "ListSpaceRooms", "UnbindSpaceRoom", "LeaveSpace", "RemoveSpaceMember",
		"ListSpaceDepartures", "ConfirmSpaceDeparture",
	} {
		if !strings.Contains(string(source), "BootstrapBridge."+method) {
			t.Errorf("missing S3 Bridge binding for %s", method)
		}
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
