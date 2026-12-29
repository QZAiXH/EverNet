package diaglog

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func checkSecurity(t *testing.T, path, expected string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	want, err := windows.SecurityDescriptorFromString(expected)
	if err != nil {
		t.Fatal(err)
	}
	if sd.String() == "" || sd.String() != want.String() {
		t.Fatalf("%s: security %q, want %q", path, sd.String(), want.String())
	}
}

func TestWindowsPrivateLogs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	dir, err := prepareDir(root, "default")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "host.log")
	for _, s := range []string{"one", "two"} {
		f, err := openFile(path, false, true)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(s)
		if closeErr := f.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "onetwo" {
		t.Fatalf("append: %q %v", data, err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	for _, p := range []string{filepath.Join(root, "logs"), dir, path} {
		checkSecurity(t, p, "O:"+sid+"D:P(A;;FA;;;"+sid+")")
	}
}

// A junction exercises reparse handling even without symlink privileges.
func junction(t *testing.T, path, target string) {
	t.Helper()
	if out, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", path, target).CombinedOutput(); err != nil {
		t.Fatalf("junction: %v %q", err, out)
	}
}

func TestWindowsRedirectedLogs(t *testing.T) {
	root := t.TempDir()
	target := t.TempDir()
	junction(t, filepath.Join(root, "redirect"), target)
	if _, err := prepareDir(filepath.Join(root, "redirect", "data"), "default"); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("ancestor junction: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "data")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created through junction: %v", err)
	}
	dir, err := prepareDir(root, "default")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "host.log")
	f, err := openFile(path, false, true)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	link := filepath.Join(root, "link")
	if err := os.Link(path, link); err != nil {
		t.Fatal(err)
	}
	for _, appendMode := range []bool{false, true} {
		if _, err := openFile(path, false, appendMode); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("hardlink: %v", err)
		}
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".1", []byte("untrusted"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := rotate(path, false); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("replaced unprotected backup: %v", err)
	}
	if err := os.Remove(path + ".1"); err != nil {
		t.Fatal(err)
	}
	junction(t, path+".1", target)
	if err := rotate(path, false); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("backup junction: %v", err)
	}
	if err := os.Remove(path + ".1"); err != nil {
		t.Fatal(err)
	}
	if err := rotate(path, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatal(err)
	}
}

func desktopWithServiceRoot(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	saved := programData
	programData = func() (string, error) { return root, nil }
	t.Cleanup(func() { programData = saved })
	desktop, err := Open(t.TempDir(), "default")
	if err != nil {
		t.Fatal(err)
	}
	return desktop, filepath.Join(root, "EverNet", "logs", "service.log")
}

func TestWindowsServiceDegradation(t *testing.T) {
	desktop, path := desktopWithServiceRoot(t)
	check := func(kind string) {
		t.Helper()
		tail := string(desktop.Tail("system-mesh"))
		if !strings.Contains(tail, `"stage":"startup"`) || !strings.Contains(tail, `"op":"service_log"`) || !strings.Contains(tail, `"err_kind":"`+kind+`"`) || strings.Contains(tail, "EverNet") {
			t.Fatalf("expected desktop and %s: %s", kind, tail)
		}
	}
	check("missing")
	resolve := programData
	programData = func() (string, error) { return "", windows.ERROR_ACCESS_DENIED }
	check("unreadable")
	programData = resolve
	parent := filepath.Dir(filepath.Dir(path))
	if _, err := os.Stat(parent); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reader created directory: %v", err)
	}
	junction(t, parent, t.TempDir())
	check("unsafe")
	if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	check("unsafe")
	if _, err := OpenService(); err == nil {
		t.Fatal("adopted untrusted directory")
	}
}

func TestWindowsServiceReadOnlyMerge(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("service writer requires an elevated Windows test run")
	}
	desktop, path := desktopWithServiceRoot(t)
	service, err := OpenService()
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Record(Event{Op: "mesh", Stage: "parent_exit", Outcome: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := rotate(path, true); err != nil {
		t.Fatal(err)
	}
	if err := service.Record(Event{Op: "mesh", Stage: "startup_cleanup", Outcome: "ok"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Dir(filepath.Dir(path)), filepath.Dir(path)} {
		checkSecurity(t, p, "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FRFX;;;BU)")
	}
	for _, p := range []string{path, path + ".1"} {
		checkSecurity(t, p, "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;BU)")
	}
	// Deny write/delete sharing so even an elevated reader must use read-only access.
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	tail := string(desktop.Tail("system-mesh"))
	windows.CloseHandle(h)
	if !strings.Contains(tail, `"stage":"startup"`) || !strings.Contains(tail, "parent_exit") || !strings.Contains(tail, "startup_cleanup") || strings.Contains(tail, "service_log") {
		t.Fatalf("merge: %s", tail)
	}
	h, err = windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	tail = string(desktop.Tail("system-mesh"))
	windows.CloseHandle(h)
	if !strings.Contains(tail, `"err_kind":"unreadable"`) || !strings.Contains(tail, "parent_exit") || strings.Contains(tail, "startup_cleanup") {
		t.Fatalf("denied read: %s", tail)
	}

	if err := os.Link(path, filepath.Join(filepath.Dir(path), "alias")); err != nil {
		t.Fatal(err)
	}
	tail = string(desktop.Tail("system-mesh"))
	if !strings.Contains(tail, `"err_kind":"unsafe"`) || !strings.Contains(tail, "parent_exit") || strings.Contains(tail, "startup_cleanup") {
		t.Fatalf("unsafe service file: %s", tail)
	}
}
