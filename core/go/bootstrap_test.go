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
		"https://example.com", "https://example.com:443/control", "https://[2001:db8::1]/control",
		"http://127.0.0.1:8080/control", "http://LOCALHOST/control",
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
