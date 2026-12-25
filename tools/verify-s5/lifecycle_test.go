package verifys5

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The host package owns the native tray probe, dialog hooks and process
// supervisor. Run its public scenarios in fresh processes so D-Bus, helper
// selection and the test certificate pool cannot leak across fixtures.
func lifecycle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux desktop checks")
	}
	helper, err := filepath.Abs(*verifyS5Production)
	require(t, "production helper path", err)
	require(t, "production Secret Service helper", requireExecutable(helper, "-verify-s5-production-helper"))
	cases := []string{"TestStatusNotifierWatcher", "TestHostHelperCrashRecovery", "TestHostVerifiedUnlock", "TestHostGracefulQuit", "TestHostStalledShutdown", "TestDesktopDiagnostic", "TestEasyTierHostCrash", "TestServiceGateRejectsRawUDP", "TestSystemMeshDenyPackets"}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-count=1", "-json", "-run", "^("+strings.Join(cases, "|")+")$", "./apps/desktop", "./apps/desktop/bootstrap", "./core/go")
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), "GOWORK=off", "EVERNET_TEST_HELPER_BIN="+helper, "EVERNET_VERIFY_ROOT=", "EVERNET_VERIFY_RUN=", "EVERNET_VERIFY_VAULT_KEY=", "EVERNET_HOST_SECRET_BUS=", "EVERNET_PRIVATE_TRAY_BUS=", "EVERNET_TEST_DIAGNOSTIC=", "EVERNET_CRASH_PARENT=", "EVERNET_HOST_TEST_SESSION=")
	data, runErr := cmd.Output()
	passed := make(map[string]bool)
	for line := range bytes.Lines(data) {
		var event struct{ Test, Action string }
		require(t, "host test event", json.Unmarshal(line, &event))
		if event.Action == "pass" {
			passed[event.Test] = true
		}
	}
	for _, name := range cases {
		if !passed[name] {
			t.Errorf("missing successful host check %s", name)
		} else {
			t.Log(name, "passed")
		}
	}
	require(t, "desktop and gate scenarios", runErr)
}
