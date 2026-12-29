package diaglog

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestProfileIsolationAndCrash(t *testing.T) {
	root := t.TempDir()
	if _, err := Open(root, "../escape"); err == nil {
		t.Fatal("accepted traversal")
	}
	first, err := Open(root, "one")
	if err != nil {
		t.Fatal(err)
	}
	if err = first.Write("host", Event{Op: "helper", Stage: "spawn", Outcome: "error", ErrKind: "spawn_error"}); err != nil {
		t.Fatal(err)
	}
	if err = first.Write("host", Event{Op: "private-token"}); err == nil {
		t.Fatal("accepted free text")
	}
	other, err := Open(root, "two")
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(root, "one")
	if err != nil {
		t.Fatal(err)
	}
	for _, comp := range []string{"host", "rust-helper", "system-mesh", "easytier"} {
		path := filepath.Join(root, "logs", "one", comp+".log")
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(data, []byte(`"previous_crash":true`)) || bytes.Contains(data, []byte("private-token")) {
			t.Fatalf("%s: %s %v", comp, data, err)
		}
		if runtime.GOOS != "windows" {
			for name, mode := range map[string]os.FileMode{path: 0600, filepath.Dir(path): 0700, filepath.Dir(filepath.Dir(path)): 0700} {
				info, err := os.Stat(name)
				if err != nil || info.Mode().Perm() != mode {
					t.Fatalf("unsafe mode %v %v", info, err)
				}
			}
		}
	}
	if !bytes.Contains(restarted.Tail("host"), []byte("spawn_error")) || bytes.Contains(other.Tail("host"), []byte("spawn_error")) {
		t.Fatal("wrong profile history")
	}
}

func TestBufferedEventsValidateAndRotateTogether(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root, "burst")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "logs", "burst", "rust-helper.log")
	before := bytes.Repeat([]byte{'\n'}, MaxFileBytes-200)
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("rust-helper", State("ready"), Event{Op: "private-token"}); err == nil {
		t.Fatal("accepted unsafe trailing event")
	}
	if err := store.Write("rust-helper", State("starting"), State("healthy"), State("ready")); err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(path + ".1")
	if err != nil || !bytes.Equal(backup, before) {
		t.Fatal("batch split across generations or invalid prefix persisted")
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > MaxFileBytes || bytes.Count(data, []byte{'\n'}) != 3 {
		t.Fatal("incorrect rolled file")
	}
	lines := bytes.Split(data, []byte{'\n'})
	for i, stage := range []string{"starting", "healthy", "ready"} {
		if !bytes.Contains(lines[i], []byte(stage)) {
			t.Fatal("events out of order")
		}
	}
}

func TestRotateAndRevalidateEachComponent(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root, "default")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "logs", "default")
	for _, component := range []string{"host", "rust-helper", "easytier", "system-mesh"} {
		path := filepath.Join(dir, component+".log")
		// Fill to one byte below the limit using complete real events.
		for _, status := range []string{"ready", "degraded"} {
			if err := store.Write(component, State(status)); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := bytes.Split(bytes.TrimSpace(data), []byte{'\n'})
			last := append(bytes.Clone(lines[len(lines)-1]), '\n')
			full := bytes.Repeat(last, (MaxFileBytes-1)/len(last))
			full = append(full, bytes.Repeat([]byte{'\n'}, MaxFileBytes-1-len(full))...)
			if err = os.WriteFile(path, full, 0600); err != nil {
				t.Fatal(err)
			}
			if err = store.Write(component, State("paused")); err != nil {
				t.Fatal(err)
			}
			backup, err := os.ReadFile(path + ".1")
			if err != nil || !bytes.Equal(backup, full) {
				t.Fatalf("wrong backup %s %v", component, err)
			}
		}
		tail := store.Tail(component)
		if len(tail) > 512<<10 || !bytes.Contains(tail, []byte("degraded")) || !bytes.Contains(tail, []byte("paused")) || bytes.Contains(tail, []byte("ready")) {
			t.Fatalf("%s incorrect tail (%d)", component, len(tail))
		}
		current, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		injected := bytes.Replace(current, []byte("paused"), []byte("private-token"), 1)
		if err = os.WriteFile(path, injected, 0600); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(store.Tail(component), []byte("private-token")) {
			t.Fatal("untrusted event exported")
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 8 {
		t.Fatalf("unexpected generations %v %v", entries, err)
	}
}

func TestRejectRedirectedLogs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("junction coverage in Windows tests")
	}
	root := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(root, "logs")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root, "default"); err == nil {
		t.Fatal("followed directory link")
	}
	root = t.TempDir()
	store, err := Open(root, "default")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "logs", "default", "host.log")
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(target, "victim")
	if err = os.WriteFile(victim, []byte("private-token"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, link := range []func(string, string) error{os.Symlink, os.Link} {
		if err = link(victim, path); err != nil {
			t.Fatal(err)
		}
		if err = store.Write("host", State("ready")); err == nil || !bytes.Contains(store.Tail("host"), []byte(`"op":"desktop_log"`)) {
			t.Fatal("used redirected file")
		}
		if err = os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(victim); err != nil || string(data) != "private-token" {
		t.Fatal("modified victim")
	}
}

func TestRestartAfterInterruptedWrite(t *testing.T) {
	root := t.TempDir()
	if _, err := Open(root, "default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "logs", "default", "host.log")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(`{"ts":`)
	if closeErr := file.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	restarted, err := Open(root, "default")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(restarted.Tail("host"), []byte(`"previous_crash":true`)) {
		t.Fatal("interrupted record swallowed restart header")
	}
}

func TestConcurrentProfiles(t *testing.T) {
	root := t.TempDir()
	for profile, status := range map[string]string{"first": "ready", "second": "degraded"} {
		t.Run(profile, func(t *testing.T) {
			t.Parallel()
			store, err := Open(root, profile)
			if err != nil {
				t.Fatal(err)
			}
			for range 10 {
				if err := store.Write("host", State(status)); err != nil {
					t.Fatal(err)
				}
			}
			data := store.Tail("host")
			if bytes.Count(data, []byte(status)) != 10 || bytes.Count(data, []byte{'\n'}) != 11 {
				t.Fatalf("unexpected profile records %s", data)
			}
		})
	}
}

func TestStartupReasons(t *testing.T) {
	root := t.TempDir()
	for i, want := range []string{"first_launch", "clean_restart", "crash_restart"} {
		store, err := Open(root, "default")
		if err != nil {
			t.Fatal(err)
		}
		for _, component := range []string{"host", "rust-helper", "easytier", "system-mesh"} {
			data, err := os.ReadFile(filepath.Join(root, "logs", "default", component+".log"))
			if err != nil || !bytes.Contains(data, []byte(`"startup_reason":"`+want+`"`)) {
				t.Fatalf("missing %s in %s: %v", want, data, err)
			}
		}
		if i == 0 {
			if err = store.Write("host", Event{Op: "session", Stage: "shutdown", Outcome: "ok"}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestIncompleteDesktopHistory(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root, "default")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "logs", "default", "host.log")
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	check := func(kind string) {
		t.Helper()
		data := store.Tail("host")
		if !bytes.Contains(data, []byte(`"stage":"startup"`)) || !bytes.Contains(data, []byte(`"op":"desktop_log"`)) ||
			!bytes.Contains(data, []byte(`"err_kind":"`+kind+`"`)) || bytes.Contains(data, []byte("private-token")) {
			t.Errorf("incomplete snapshot: %s", data)
		}
	}
	check("missing")
	if err := os.Rename(path+".1", path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".1", 0700); err != nil {
		t.Fatal(err)
	}
	if data := store.Tail("host"); !bytes.Contains(data, []byte(`"op":"desktop_log"`)) || !bytes.Contains(data, []byte("first_launch")) {
		t.Errorf("unreadable backup: %s", data)
	}
	if err := os.Remove(path + ".1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("private-token"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err = Open(root, "default")
	if err != nil {
		t.Fatal(err)
	}
	check("unsafe")
	if data := store.Tail("host"); !bytes.Contains(data, []byte(`"startup_reason":"unknown"`)) || bytes.Contains(data, []byte("first_launch")) {
		t.Fatalf("lost history reported as first launch: %s", data)
	}
}

func TestVersionHeadersAcrossUpgrade(t *testing.T) {
	original := buildVersion
	t.Cleanup(func() { buildVersion = original })
	root := t.TempDir()
	for _, version := range []string{"0.7.4", "1.2", "1.2~rc1+build.3-1", "0.7.5-rc.1"} {
		buildVersion = version
		store, err := Open(root, "default")
		if err != nil {
			t.Fatal(err)
		}
		for _, component := range components {
			data := store.Tail(component)
			if !bytes.Contains(data, []byte(`"app":"`+version+`"`)) || !bytes.Contains(data, []byte(`"app":"0.7.4"`)) {
				t.Fatalf("missing release in %s: %s", component, data)
			}
		}
	}
	path := filepath.Join(root, "logs", "default", "host.log")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"0.7.4/private-token", "0.7.4-" + strings.Repeat("x", 65)} {
		if err := os.WriteFile(path, bytes.Replace(data, []byte("0.7.4"), []byte(invalid), 1), 0600); err != nil {
			t.Fatal(err)
		}
		buildVersion = invalid
		store, err := Open(root, "default")
		if err != nil {
			t.Fatal(err)
		}
		tail := store.Tail("host")
		if bytes.Contains(tail, []byte(invalid)) || !bytes.Contains(tail, []byte(`"app":"0.1.0-s0a"`)) || !bytes.Contains(tail, []byte(`"app":"0.7.5-rc.1"`)) {
			t.Fatalf("invalid version handling: %s", tail)
		}
	}
}
