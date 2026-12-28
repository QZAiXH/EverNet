package bootstrap

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsDesktopDataDirectory(t *testing.T) {
	install, override := configDirs(t)
	local := t.TempDir()
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("EVERNET_PROFILE_ID", "second")
	if err := os.Unsetenv("EVERNET_DATA_DIR"); err != nil {
		t.Fatal(err)
	}
	check := func(dir, network string) {
		t.Helper()
		if got := customHomeserverPath(); got != filepath.Join(dir, "homeserver-second.url") {
			t.Fatalf("unexpected profile path %q", got)
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		writeConfig(t, dir, `{"easytier_network_name":"`+network+`"}`)
		cfg, err := LoadDesktopConfig(install)
		if err != nil || cfg.NetworkName != network {
			t.Fatalf("user config missing from %q: %v", dir, err)
		}
	}
	check(filepath.Join(local, "EverNet"), "default")
	t.Setenv("LOCALAPPDATA", "")
	if desktopDataDir() != "" {
		t.Fatal("expected unavailable directory without LOCALAPPDATA")
	}
	t.Setenv("EVERNET_DATA_DIR", override)
	check(override, "override")
}
