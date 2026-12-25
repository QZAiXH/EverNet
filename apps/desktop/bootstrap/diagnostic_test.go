package bootstrap

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDesktopDiagnostic(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("isolated Linux certificate pool")
	}
	if os.Getenv("EVERNET_TEST_DIAGNOSTIC") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDesktopDiagnostic$")
		cmd.Env = append(os.Environ(), "EVERNET_TEST_DIAGNOSTIC=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	secrets := []string{"private-chat", "real-photo.jpg", "password-test", "recovery-key", "access-token", "private-key", "/home/private"}
	check := func(data []byte) {
		z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Error(err)
			return
		}
		for _, name := range []string{"summary.json", "host.log", "rust-helper.log", "easytier.log", "system-mesh.log"} {
			raw, err := fs.ReadFile(z, name)
			if err != nil || len(raw) == 0 {
				t.Errorf("missing %s", name)
			}
		}
		for _, entry := range z.File {
			raw, err := fs.ReadFile(z, entry.Name)
			if err != nil {
				t.Error(err)
			}
			for _, secret := range secrets {
				if bytes.Contains(data, []byte(secret)) || bytes.Contains(raw, []byte(secret)) {
					t.Errorf("leak in %s", entry.Name)
				}
			}
		}
	}
	var uploads atomic.Int32
	b, dest, _ := fileTestSession(t, &feedFixture{fail: make(chan struct{}), handle: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/s5/diagnostics" {
			return false
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		check(data)
		switch uploads.Add(1) {
		case 4:
			w.WriteHeader(403)
			fmt.Fprint(w, `{"reason":"REASON_FORBIDDEN","code":403,"message":"private-chat"}`)
		case 2:
			w.WriteHeader(429)
			fmt.Fprint(w, `{"reason":"REASON_RATE_LIMITED","code":429}`)
		default:
			fmt.Fprint(w, `{"reportId":"short-id","retentionDays":7,"expiresAt":"2027-01-01T00:00:00Z"}`)
		}
		return true
	}})
	scope := []byte(`{"session_generation":1}`)
	stale := []byte(`{"session_generation":2}`)
	b.mu.Lock()
	b.diagnostics.RustVersion = strings.Join(secrets, " ")
	b.mu.Unlock()
	for _, secret := range secrets {
		b.events.Helper(secret)
		b.events.Host(secret)
		b.events.Mesh(secret)
		b.events.EasyTier(secret)
	}
	b.saveDiagnostic = func() (string, error) { return dest, nil }
	if b.ExportDiagnosticBundle(stale).Reason != "stale_session" || b.UploadDiagnosticBundle(stale).Reason != "stale_session" || uploads.Load() != 0 {
		t.Fatal("stale action")
	}
	if result := b.ExportDiagnosticBundle(scope); !result.OK {
		t.Fatal(result)
	}
	data, err := os.ReadFile(dest + ".zip")
	if err != nil {
		t.Fatal(err)
	}
	check(data)
	b.removeTemp = func(string) error { return os.ErrPermission }
	b.saveDiagnostic = func() (string, error) { return dest + ".copy", nil }
	if got := b.ExportDiagnosticBundle(scope); got.Reason != "export_failed" {
		t.Fatal("silent temporary link cleanup failure", got)
	}
	b.saveDiagnostic = func() (string, error) { return dest + ".zip", nil }
	if got := b.ExportDiagnosticBundle(scope); !got.OK {
		t.Fatal("successful rename needs no cleanup", got)
	}
	b.removeTemp = os.Remove
	if result := b.UploadDiagnosticBundle(scope); !result.OK || *result.Value != "short-id" {
		t.Fatal(result)
	}
	if result := b.UploadDiagnosticBundle(scope); result.Reason != "REASON_RATE_LIMITED" {
		t.Fatal(result)
	}
	if b.GetHostState().AutoUpload || b.SetCrashUpload(stale, true) || !b.SetCrashUpload(scope, true) {
		t.Fatal("consent scope")
	}
	// Simulate a restart with the opted-in process's last on-disk state.
	b.mu.Lock()
	marker := b.s2.fileCacheDir + ".diagnostic"
	running, err := os.ReadFile(marker)
	if err != nil {
		b.mu.Unlock()
		t.Fatal(err)
	}
	b.endS3Locked()
	b.startS3Locked()
	b.mu.Unlock()
	awaitS3TestGeneration(t, b)
	if !b.GetHostState().AutoUpload || uploads.Load() != 2 {
		t.Fatal("clean restart")
	}
	b.mu.Lock()
	b.endS3Locked()
	if err := os.WriteFile(marker, running, 0600); err != nil {
		b.mu.Unlock()
		t.Fatal(err)
	}
	b.startS3Locked()
	b.mu.Unlock()
	generation := awaitS3TestGeneration(t, b)
	scope = fmt.Appendf(nil, `{"session_generation":%d}`, generation)
	deadline := time.Now().Add(3 * time.Second)
	for b.GetHostState().CrashReport == "" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if b.GetHostState().CrashReport != "short-id" || uploads.Load() != 3 || !b.SetCrashUpload(scope, false) {
		t.Fatal("crash upload")
	}
	if got := b.UploadDiagnosticBundle(scope); got.Reason != "REASON_FORBIDDEN" {
		t.Fatal(got)
	}
	if !b.GetS2Registration().OK {
		t.Fatal("registration")
	}
	SetSystemMeshPaused(b, true)
	enable := fmt.Appendf(nil, `{"session_generation":%d,"enabled":true}`, generation)
	if got := b.SetSystemMesh(enable); got.Reason != "REASON_UNAVAILABLE" {
		t.Fatal(got)
	}
	SetSystemMeshPaused(b, false)
	if got := b.ExportDiagnosticBundle(scope); !got.OK {
		t.Fatal(got)
	}
	zipFile, err := zip.OpenReader(dest + ".zip")
	if err != nil {
		t.Fatal(err)
	}
	defer zipFile.Close()
	for name, code := range map[string]string{"host.log": "REASON_FORBIDDEN", "system-mesh.log": "REASON_UNAVAILABLE"} {
		raw, err := fs.ReadFile(zipFile, name)
		if err != nil || !bytes.Contains(raw, []byte(code)) || bytes.Contains(raw, []byte("private-chat")) {
			t.Errorf("missing safe %s in %s", code, name)
		}
	}
	b.saveDiagnostic = func() (string, error) { return dest + ".late", b.SignOut() }
	if b.ExportDiagnosticBundle(scope).Reason != "stale_session" {
		t.Fatal("late dialog")
	}
	anonymous := []byte(`{"session_generation":0}`)
	if b.UploadDiagnosticBundle(anonymous).OK || uploads.Load() != 4 {
		t.Fatal("anonymous upload")
	}
	b.saveDiagnostic = func() (string, error) { return dest + ".local.zip", nil }
	if !b.ExportDiagnosticBundle(anonymous).OK {
		t.Fatal("login export")
	}
}
