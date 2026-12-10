package core_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	core "github.com/QZAiXH/EverNet/core/go"
)

func TestBootstrapURLAllowsHTTPSAndExactLoopback(t *testing.T) {
	for _, raw := range []string{
		"https://example.com", "https://example.com:443/control", "https://[2001:db8::1]/control", "https://192.0.2.1",
		"http://127.0.0.1:8080/control", "http://LOCALHOST/control",
		"HTTPS://XN--BCHER-KVA.example/%E4%B8%AD", "https://xn--fa-hia.example.",
	} {
		t.Run(raw, func(t *testing.T) {
			if err := core.ValidateBootstrapURL(raw); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBootstrapURLRejectsUnsafeOrMalformedEndpoints(t *testing.T) {
	for _, raw := range []string{
		"", "example.com", "ftp://localhost", "https:///control", "https://user:password@example.com",
		"http://example.com", "http://127.0.0.1.evil.com", "http://localhost.", "http://127.0.0.2", "http://[::1]", "http://[::1]:8080/control", "http://[::ffff:127.0.0.1]",
		"https://example.com?", "https://example.com#", "https://example.com?q=value", "https://example.com/path#section",
		"https://example.com/\x00", "https://example.com/%0a", " https://example.com", "https://example.com:",
		"https://example.com:65536", "https://example.com:0", "https://-host.example", "https://example..com",
		"https://[name]/x", "https://2001:db8::1/x", "https://[fe80::1%25en0]/x",
		"https://matrix.123", "https://192.0.2.01", "https://0x7f000001", "https://192.0.2.1.",
		"https://xn--9.example", "https://xn--a.example", "https://xn--ab-j1t.example",
	} {
		t.Run(raw, func(t *testing.T) {
			if err := core.ValidateBootstrapURL(raw); !errors.Is(err, core.ErrInvalidBootstrapURL) {
				t.Fatalf("error = %v, want invalid URL", err)
			}
		})
	}
}

func TestBootstrapConfigWritesPrivateFileAndPreservesLastValidValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bootstrap-url")
	if got, err := core.LoadBootstrapURL(path); got != "" || err != nil {
		t.Fatalf("missing configuration = %q, %v", got, err)
	}
	if err := core.SaveBootstrapURL(path, "https://old.example"); err != nil {
		t.Fatal(err)
	}
	const endpoint = "http://localhost:8123/api"
	if err := core.SaveBootstrapURL(path, endpoint); err != nil {
		t.Fatal(err)
	}
	if err := core.SaveBootstrapURL(path, "http://unsafe.example"); !errors.Is(err, core.ErrInvalidBootstrapURL) {
		t.Fatalf("save invalid endpoint = %v", err)
	}
	if got, err := core.LoadBootstrapURL(path); got != endpoint || err != nil {
		t.Fatalf("saved configuration = %q, %v", got, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("file permissions = %o", info.Mode().Perm())
	}
	if err := os.WriteFile(path, []byte("https://secret:password@example.com"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := core.LoadBootstrapURL(path); !errors.Is(err, core.ErrInvalidBootstrapURL) {
		t.Fatalf("load invalid endpoint = %v", err)
	}
}

func TestCustomHomeserverURLPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom-homeserver-url")
	assertSaved := func(want string) {
		t.Helper()
		if got, err := core.LoadCustomHomeserverURL(path); got != want || err != nil {
			t.Fatalf("saved Homeserver = %q, %v, want %q", got, err, want)
		}
	}
	assertSaved("")
	for _, endpoint := range []string{"https://matrix.example", "http://localhost:8123/matrix"} {
		if err := core.SaveCustomHomeserverURL(path, endpoint); err != nil {
			t.Fatal(err)
		}
		if err := core.SaveCustomHomeserverURL(path, "http://unsafe.example"); !errors.Is(err, core.ErrInvalidBootstrapURL) {
			t.Fatalf("save invalid Homeserver = %v", err)
		}
		assertSaved(endpoint)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("file permissions = %o", info.Mode().Perm())
		}
	}
	if err := core.ClearCustomHomeserverURL(path); err != nil {
		t.Fatal(err)
	}
	assertSaved("")
	if err := os.WriteFile(path, []byte("https://matrix.example?credential=secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := core.LoadCustomHomeserverURL(path); got != "" || !errors.Is(err, core.ErrInvalidBootstrapURL) {
		t.Fatalf("load invalid Homeserver = %q, %v", got, err)
	}
	for range 2 {
		if err := core.ClearCustomHomeserverURL(path); err != nil {
			t.Fatal(err)
		}
		assertSaved("")
	}
}

func TestClearCustomHomeserverURLRemovesReadOnlyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom-homeserver-url")
	if err := core.SaveCustomHomeserverURL(path, "https://matrix.example"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := core.ClearCustomHomeserverURL(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleared configuration file still present or inaccessible: %v", err)
	}
}

func TestClearCustomHomeserverURLPreservesDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom-homeserver-url")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := core.ClearCustomHomeserverURL(path); err == nil {
		t.Error("clearing a directory returned success")
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Fatalf("configuration directory was not preserved: %v, %v", info, err)
	}
}

func TestResolveHomeserverURL(t *testing.T) {
	const recommended = "https://matrix.example"
	const custom = "http://localhost:8123/matrix"
	const invalid = "http://unsafe.example"
	for _, test := range []struct {
		name, defaultURL, customURL, want string
		wantError                         error
	}{
		{name: "use default", defaultURL: recommended, want: recommended},
		{name: "prefer custom", defaultURL: recommended, customURL: custom, want: custom},
		{name: "custom without default", customURL: custom, want: custom},
		{name: "custom with invalid default", defaultURL: invalid, customURL: custom, want: custom},
		{name: "missing", wantError: core.ErrMissingDefaultHomeserver},
		{name: "invalid default", defaultURL: invalid, wantError: core.ErrInvalidBootstrapURL},
		{name: "invalid custom", defaultURL: recommended, customURL: invalid, wantError: core.ErrInvalidBootstrapURL},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := core.ResolveHomeserverURL(test.defaultURL, test.customURL)
			if got != test.want || !errors.Is(err, test.wantError) {
				t.Errorf("resolved Homeserver = %q, %v, want %q, %v", got, err, test.want, test.wantError)
			}
		})
	}
}
