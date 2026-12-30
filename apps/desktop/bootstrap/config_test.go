package bootstrap

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func configDirs(t *testing.T) (string, string) {
	t.Helper()
	user := t.TempDir()
	t.Setenv("EVERNET_DATA_DIR", user)
	for _, key := range []string{"EVERNET_CONTROL_PLANE_URL", "EVERNET_EASYTIER_NETWORK_NAME", "EVERNET_EASYTIER_NETWORK_SECRET", "EVERNET_EASYTIER_RELAY", "EVERNET_S2_DIRECT_LISTEN_IP"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	return t.TempDir(), user
}

func writeConfig(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopConfigPartialOverrides(t *testing.T) {
	install, user := configDirs(t)
	writeConfig(t, install, `{
   "easytier_network_name":"installed",
   "easytier_network_secret":"fixture",
   "easytier_relay":"tcp://install.invalid:11010"
 }`)
	writeConfig(t, user, `{
   "easytier_network_name":"user",
   "easytier_relay":"tcp://user.invalid:11010",
   "s2_direct_listen_ip":"127.0.0.1"
 }`)
	t.Setenv("EVERNET_EASYTIER_RELAY", "tcp://override.invalid:11010")
	cfg, err := LoadDesktopConfig(install)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NetworkName != "user" || cfg.NetworkSecret != "fixture" || cfg.Relay != "tcp://override.invalid:11010" || cfg.DirectListenIP != "127.0.0.1" {
		t.Fatal("incorrect connection settings")
	}
}

func TestDesktopConfigRejectsInvalidFiles(t *testing.T) {
	for _, tc := range []struct{ name, body, reason string }{
		{"broken", `{"easytier_network_secret":"sensitive"`, "JSON"},
		{"trailing", `{} {}`, "JSON"},
		{"null", `null`, "JSON"},
		{"unknown", `{"sensitive":"value"}`, "unknown"},
		{"type", `{"easytier_network_secret":42}`, "JSON"},
		{"blank", `{"easytier_network_secret":"  "}`, "easytier_network_secret"},
		{"null field", `{"easytier_relay":null}`, "easytier_relay"},
		{"lan", `{"control_plane_url":"http://192.168.1.10"}`, "control_plane_url"},
		{"public", `{"control_plane_url":"http://service.example"}`, "control_plane_url"},
		{"credentials", `{"control_plane_url":"https://user:sensitive@service.example"}`, "control_plane_url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			install, user := configDirs(t)
			for _, dir := range []string{user, install} {
				writeConfig(t, dir, tc.body)
				_, err := LoadDesktopConfig(install)
				if err == nil || !strings.Contains(err.Error(), filepath.Join(dir, "config.json")) || !strings.Contains(err.Error(), tc.reason) || strings.Contains(err.Error(), "sensitive") {
					t.Fatalf("unexpected diagnostic: %v", err)
				}
			}
		})
	}
}

func TestDesktopConfigPrecedence(t *testing.T) {
	for _, tc := range []struct{ name, installed, user, env, want string }{
		{"installed", "/install", "", "", "/install/v1/health"},
		{"user only", "", "/user", "", "/user/v1/health"},
		{"user overrides install", "/install", "/user", "", "/user/v1/health"},
		{"environment overrides files", "/install", "/user", "/env", "/env/v1/health"},
		{"environment only", "", "", "/env", "/env/v1/health"},
		{"unsafe environment", "", "/user", "http://remote.example", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			install, user := configDirs(t)
			probed := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/health") {
					select {
					case probed <- r.URL.Path:
					default:
					}
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer server.Close()
			for dir, path := range map[string]string{install: tc.installed, user: tc.user} {
				if path != "" {
					writeConfig(t, dir, `{"control_plane_url":"`+server.URL+path+`"}`)
				}
			}
			if tc.env != "" {
				endpoint := tc.env
				if strings.HasPrefix(endpoint, "/") {
					endpoint = server.URL + endpoint
				}
				t.Setenv("EVERNET_CONTROL_PLANE_URL", endpoint)
			}
			cfg, err := LoadDesktopConfig(install)
			if err != nil {
				t.Fatal(err)
			}
			bridge, stop := StartWithS2(t.Context(), "", cfg)
			defer stop()
			if tc.want == "" {
				if bridge.GetSnapshot().Configuration != "invalid" {
					t.Fatal("unsafe environment override was accepted")
				}
				return
			}
			select {
			case got := <-probed:
				if got != tc.want {
					t.Fatalf("probed %q, want %q", got, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("missing probe to %s", tc.want)
			}
		})
	}
}

func TestDesktopStartupConfigurationDiagnostics(t *testing.T) {
	for _, kind := range []string{"config_invalid", "config_unreadable"} {
		t.Run(kind, func(t *testing.T) {
			install, root := configDirs(t)
			t.Setenv("EVERNET_PROFILE_ID", "startup")
			if kind == "config_invalid" {
				writeConfig(t, install, `{"private-token":`)
			} else if err := os.Mkdir(filepath.Join(install, "config.json"), 0700); err != nil {
				t.Fatal(err)
			}
			_, _, err := StartDesktop(t.Context(), install, "", "")
			if err == nil {
				t.Fatal("invalid configuration accepted")
			}
			for _, component := range []string{"host", "rust-helper", "easytier", "system-mesh"} {
				data, err := os.ReadFile(filepath.Join(root, "logs", "startup", component+".log"))
				body := string(data)
				if err != nil || strings.Count(body, `"stage":"startup"`) != 1 || strings.Contains(body, "private-token") || strings.Contains(body, install) || strings.Contains(body, "config.json") {
					t.Fatalf("unsafe startup log %s %v", component, err)
				}
				if component == "host" && !strings.Contains(body, kind) {
					t.Fatalf("missing %s in %s", kind, body)
				}
			}
		})
	}
}
