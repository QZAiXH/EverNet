package verifys4

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestS4BundlePreflight(t *testing.T) {
	dir := t.TempDir()
	core, cli := []byte("core"), []byte("cli")
	manifest := fmt.Sprintf(`{
 "version" : "v2.7.1",
 "revision":"0d9c52b169dc2112687ddefcf571cd01d383193c",
 "patch_sha256":"57ca3aa703e34f42c2ca5bc366df057b1da694797bcd60b52feb542e431cbfdb",
 "management_patch_sha256":"45ab56eca2f924a57fa74fb829c03d2ec48bbe19c027bcc4ab8915da0ef190bf",
 "goos":"%s","goarch":"%s","core_sha256":"%x","cli_sha256":"%x"
 }`, runtime.GOOS, runtime.GOARCH, sha256.Sum256(core), sha256.Sum256(cli))
	write := func(name string, data []byte, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, mode); err != nil {
			t.Fatal(err)
		}
	}
	write("easytier-core", core, 0700)
	write("easytier-cli", cli, 0700)
	const name = "evernet-easytier.json"
	if err := validateEasyTierBundle(dir); err == nil {
		t.Fatal("accepted missing manifest")
	}
	write(name, []byte(manifest), 0600)
	if err := validateEasyTierBundle(dir); err != nil {
		t.Fatal(err)
	}
	for label, bad := range map[string]string{
		"malformed": `{"version":"v2.7.1",`,
		"old patch": strings.Replace(manifest,
			"57ca3aa703e34f42c2ca5bc366df057b1da694797bcd60b52feb542e431cbfdb",
			"26dd75b6f7d168882f1935eea0ae05308fc88fb7f82246e4cf2cd754d0e04cb9", 1),
		"platform": strings.Replace(manifest, runtime.GOOS, "other", 1),
	} {
		write(name, []byte(bad), 0600)
		if err := validateEasyTierBundle(dir); err == nil {
			t.Errorf("accepted %s", label)
		}
	}
	write(name, []byte(manifest), 0600)
	if err := os.Chmod(filepath.Join(dir, "easytier-cli"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateEasyTierBundle(dir); err == nil {
		t.Fatal("accepted non-executable CLI")
	}
	if err := os.Chmod(filepath.Join(dir, "easytier-cli"), 0700); err != nil {
		t.Fatal(err)
	}
	write("easytier-cli", core, 0700)
	if err := validateEasyTierBundle(dir); err == nil {
		t.Fatal("accepted mismatched CLI")
	}
}

func TestS4LocalImagePreflight(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "deploy"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "deploy", "docker-compose.yml"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte(`#!/bin/sh
[ "$1 $2 $3" = "image inspect --" ] && [ "$#" = 4 ] || exit 2
[ "$4" = "$AVAILABLE_IMAGE" ] && exit 0
echo "No such image: $4" >&2
exit 1
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	id := "sha256:" + strings.Repeat("a", 64)
	for _, image := range []string{id, "registry.example:5000/control@" + id} {
		t.Setenv("AVAILABLE_IMAGE", "")
		if err := validateLiveInputs(dir, docker, docker, image); err == nil || !strings.Contains(err.Error(), "-verify-s4-image") || !strings.Contains(err.Error(), "No such image") {
			t.Errorf("missing local %s: %v", image, err)
		}
		t.Setenv("AVAILABLE_IMAGE", image)
		if err := validateLiveInputs(dir, docker, docker, image); err != nil {
			t.Fatal(err)
		}
	}
	if err := validateLiveInputs(dir, docker, filepath.Join(dir, "deploy", "docker-compose.yml"), id); err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Errorf("non-executable helper: %v", err)
	}
}

func TestS4DockerEndpoint(t *testing.T) {
	const local = "unix:///run/docker.sock"
	const remote = "ssh://secret@example.org"
	for _, tc := range []struct{ name, host, context, endpoint, want string }{
		{"remote active", "", "", remote, ""},
		{"remote override", local, "remote", remote, ""},
		{"explicit remote", remote, "", local, ""},
		{"local active", "", "", local, local},
		{"explicit local", local, "", remote, local},
		{"local override", remote, "desktop", local, local},
		{"missing endpoint", "", "", "", ""},
		{"lookup failed", "", "broken", local, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			t.Setenv("DOCKER_HOST", tc.host)
			t.Setenv("DOCKER_CONTEXT", tc.context)
			t.Setenv("ENDPOINT", tc.endpoint)
			t.Setenv("MARK", filepath.Join(dir, "called"))
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(`#!/bin/sh
if [ "$1 $2" = "context inspect" ]; then
  [ "$DOCKER_CONTEXT" != broken ] || { echo secret >&2; exit 1; }
  echo "$ENDPOINT"
  exit 0
fi
echo "$DOCKER_HOST:$DOCKER_CONTEXT:$1" > "$MARK"
`), 0700); err != nil {
				t.Fatal(err)
			}
			err := requireLocalDocker(t, t.Context())
			data, readErr := os.ReadFile(os.Getenv("MARK"))
			if tc.want == "" {
				if err == nil || strings.Contains(err.Error(), "secret") || !os.IsNotExist(readErr) {
					t.Fatalf("expected safe refusal before daemon access, got %v, %v", err, readErr)
				}
			} else if err != nil || string(data) != tc.want+"::info\n" {
				t.Fatalf("expected pinned local info, got %q, %v", data, err)
			}
		})
	}
}
