package verifys5

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

const (
	postgres19Pattern = `^19[0-9]{4}$`
)

func requireExecutable(path, name string) error {
	if path == "" {
		return fmt.Errorf("%s path is empty", name)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s %q: %w", name, path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%s %q is a directory", name, path)
	}
	if info.Mode()&0111 == 0 {
		return fmt.Errorf("%s %q is not executable", name, path)
	}
	return nil
}

func validateEasyTierBundle(dir string) error {
	if err := core.ValidateEasyTierBundle(dir); err != nil {
		return fmt.Errorf("-verify-s5-easytier requires the 04l bundle: %w", err)
	}
	return nil
}

func validateLiveInputs(server, entry, helper, image string) error {
	if server == "" {
		return errors.New("-verify-s5-server is required")
	}
	if entry == "" {
		return errors.New("-verify-s5-entry is required for the black-box matrix-entry path")
	}
	if helper == "" {
		return errors.New("-verify-s5-helper is required for the real SQLCipher Helper path")
	}
	if image == "" || !regexp.MustCompile(`^(?:[A-Za-z0-9_./:-]+@)?sha256:[a-f0-9]{64}$`).MatchString(image) {
		return fmt.Errorf("-verify-s5-image must be an immutable sha256 image ID or digest, got %q", image)
	}
	if err := requireExecutable(entry, "matrix-entry"); err != nil {
		return err
	}
	if err := requireExecutable(helper, "evernet-matrix-helper"); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(server, "deploy", "docker-compose.yml")); err != nil {
		return fmt.Errorf("EverNet-server deployment missing: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "image", "inspect", "--", image)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("-verify-s5-image %q: local docker image inspect failed: %w: %s", image, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func usePermitSeed(env []string, seed []byte) []string {
	without := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, "EVERNET_S2_PERMIT_SEED=") {
			without = append(without, item)
		}
	}
	return append(without, "EVERNET_S2_PERMIT_SEED="+base64.RawURLEncoding.EncodeToString(seed))
}

func randomPermitSeed() ([]byte, error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	return seed, nil
}

func mustListen(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func directGate(t *testing.T) (net.Listener, tls.Certificate, string) {
	t.Helper()
	cert, err := core.NewGateCertificate()
	require(t, "certificate", err)
	pin, err := core.GateTLSFingerprint(cert)
	require(t, "pin", err)
	return mustListen(t), cert, pin
}

var serverCertificate = sync.OnceValues(func() (tls.Certificate, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{SerialNumber: new(big.Int).SetInt64(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), DNSNames: []string{"127.0.0.1"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	x509.SetFallbackRoots(pool)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: private, Leaf: leaf}, nil
})

func scanPlaintext(root string, needles [][]byte) error {
	// Profile::save_session serializes MatrixSession as compact JSON.
	// Match public field names without requesting any Helper token.
	needles = append(needles, []byte(`"access_token":`), []byte(`"refresh_token":`))
	// Retain enough trailing bytes for matches split between reads.
	overlap := 0
	for _, needle := range needles {
		overlap = max(overlap, len(needle)-1)
	}
	buf := make([]byte, 64*1024+overlap)
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		for _, needle := range needles {
			if len(needle) > 0 && strings.Contains(entry.Name(), string(needle)) {
				return errors.New("plaintext marker found in profile entry name")
			}
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		// Windows rejects even an EOF read through the active profile lock.
		if runtime.GOOS == "windows" && entry.Name() == ".profile.lock" {
			info, err := file.Stat()
			if err != nil {
				return err
			}
			if info.Size() != 0 {
				return errors.New("nonempty profile lock")
			}
			return nil
		}
		kept := 0
		for {
			n, err := file.Read(buf[kept:])
			data := buf[:kept+n]
			for _, needle := range needles {
				if len(needle) > 0 && bytes.Contains(data, needle) {
					return errors.New("plaintext marker found in profile data")
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			kept = min(overlap, len(data))
			copy(buf, data[len(data)-kept:])
		}
	})
}

func inspectComposeResources(ctx context.Context, project string) error {
	for _, kind := range []string{"container", "network", "volume"} {
		args := []string{kind, "ls", "-q", "--filter", "label=com.docker.compose.project=" + project}
		if kind == "container" {
			args = append(args, "-a")
		}
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("inspect Docker %s: %w: %s", kind, err, strings.TrimSpace(string(out)))
		}
		if strings.TrimSpace(string(out)) != "" {
			return fmt.Errorf("Docker %s remain for project %s: %s", kind, project, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func parsePostgres19(version string) bool {
	return regexp.MustCompile(postgres19Pattern).MatchString(strings.TrimSpace(version))
}

func encode(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

func text(value string) string { return encode([]byte(value)) }

func require(t *testing.T, op string, err error) {
	t.Helper()
	if err != nil {
		if failure, ok := err.(*core.HTTPError); ok {
			t.Fatalf("%s: HTTP %d reason=%s", op, failure.StatusCode, failure.Reason)
		}
		t.Fatalf("%s: %v", op, err)
	}
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func vaultRoot(t *testing.T) string {
	// The isolated Rust fixture vault validates this exact prefix.
	run := "evernet-s4-" + randomHex(16)
	root, err := os.MkdirTemp("", run+"-")
	require(t, "vault root", err)
	t.Cleanup(func() { require(t, "remove vault", os.RemoveAll(root)) })
	t.Setenv("EVERNET_VERIFY_ROOT", root)
	t.Setenv("EVERNET_VERIFY_RUN", run)
	t.Setenv("EVERNET_VERIFY_VAULT_KEY", randomHex(32))
	return root
}

func startHelper(t *testing.T, profile string) *core.Helper {
	t.Helper()
	binary := *verifyS5Helper
	root := os.Getenv("EVERNET_VERIFY_ROOT")
	t.Setenv("EVERNET_DATA_DIR", filepath.Join(root, profile))
	t.Setenv("EVERNET_PROFILE_ID", profile)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h, err := core.StartHelper(ctx, binary, core.HelperOptions{RequestTimeout: 25 * time.Second, ShutdownTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !h.Reaped() {
			if err := h.Close(); err != nil {
				t.Error(err)
			}
		}
		if !h.Reaped() {
			t.Error("Helper not reaped")
		}
	})
	caps, err := h.Capabilities(t.Context())
	if err != nil || caps.SQLCipherVersion == "" {
		t.Fatalf("SQLCipher capabilities: %v", err)
	}
	wantStore := map[string]string{"linux": "linux-fixture-vault", "darwin": "macos-keychain", "windows": "windows-dpapi"}[runtime.GOOS]
	if caps.SecretStore != wantStore {
		t.Fatalf("secretStore=%q, want %q", caps.SecretStore, wantStore)
	}
	t.Logf("Helper SQLCipher=%s secretStore=%s", caps.SQLCipherVersion, caps.SecretStore)
	return h
}

type identity struct {
	Generation uint64 `json:"sessionGeneration"`
	MXID       string `json:"mxid"`
	Device     string `json:"deviceId"`
}

func (f *fixture) scanLiveHelper(t *testing.T, h *core.Helper, phase string) {
	t.Helper()
	require(t, phase, scanPlaintext(f.root, f.samples))
	// A successful RPC after the walk proves the Helper survived the scan.
	_, err := h.Capabilities(t.Context())
	require(t, "live Helper after scan", err)
	t.Logf("full fixture scan %s: Helper live", phase)
}

func registerSession(t *testing.T, h *core.Helper, matrix, password string) identity {
	t.Helper()
	var session identity
	if err := h.Call(t.Context(), "auth.register", map[string]string{"homeserverUrl": matrix, "username": "s5" + randomHex(8), "password": password}, &session); err != nil {
		t.Fatalf("register isolated Helper on Synapse: %v", err)
	}
	if session.MXID == "" || session.Device == "" {
		t.Fatal("missing Matrix session")
	}
	require(t, "live session scan", scanPlaintext(os.Getenv("EVERNET_VERIFY_ROOT"), nil))
	return session
}
