package verifys4

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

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
	return helperAt(t, profile, *verifyS4Helper)
}
func helperAt(t *testing.T, profile, binary string) *core.Helper {
	t.Helper()
	root := os.Getenv("EVERNET_VERIFY_ROOT")
	t.Setenv("EVERNET_DATA_DIR", filepath.Join(root, profile))
	t.Setenv("EVERNET_PROFILE_ID", profile)
	h, err := core.StartHelper(t.Context(), binary, core.HelperOptions{RequestTimeout: 25 * time.Second, ShutdownTimeout: 10 * time.Second})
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
		require(t, "session scan after Helper exit", scanPlaintext(root, nil))
	})
	caps, err := h.Capabilities(t.Context())
	if err != nil || caps.SQLCipherVersion == "" {
		t.Fatalf("SQLCipher capabilities: %v", err)
	}
	if caps.SecretStore != "linux-fixture-vault" && caps.SecretStore != "macos-keychain" {
		t.Fatalf("unsupported secretStore=%q, rebuild Helper with --features verify-linux-vault", caps.SecretStore)
	}
	t.Logf("Helper SQLCipher=%s secretStore=%s", caps.SQLCipherVersion, caps.SecretStore)
	return h
}

type identity struct {
	Generation uint64 `json:"sessionGeneration"`
	MXID       string `json:"mxid"`
	Device     string `json:"deviceId"`
}

func (f *fixture) registerHelper(t *testing.T, profile string) *core.Helper {
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s4."+randomHex(12))
	h := startHelper(t, profile)
	password := randomHex(24)
	f.samples = append(f.samples, []byte(password))
	registerSession(t, h, f.matrix.base, password)
	f.scanLiveHelper(t, h, "after registration")
	return h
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
	if err := h.Call(t.Context(), "auth.register", map[string]string{"homeserverUrl": matrix, "username": "s4" + randomHex(8), "password": password}, &session); err != nil {
		t.Fatalf("register isolated Helper on Synapse: %v", err)
	}
	if session.MXID == "" || session.Device == "" {
		t.Fatal("missing Matrix session")
	}
	require(t, "live session scan", scanPlaintext(os.Getenv("EVERNET_VERIFY_ROOT"), nil))
	return session
}

// A fresh profile must be able to consult secure storage before any login.
func TestS4HelperStoragePreflight(t *testing.T) {
	if !*verifyS4Enabled {
		t.Skip("requires real S4 Helper")
	}
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s4."+randomHex(12))
	vaultRoot(t)
	h := startHelper(t, "preflight")
	var session any
	if err := h.Call(t.Context(), "auth.restore_session", nil, &session); err != nil {
		t.Fatal(err)
	}
	if session != nil {
		t.Fatal("unexpected pre-existing Helper session")
	}
}

func TestVaultSamplesDetectBothForms(t *testing.T) {
	raw := make([]byte, 32)
	rand.Read(raw)
	key := hex.EncodeToString(raw)
	samples := vaultSamples(t, key)
	root := t.TempDir()
	path := filepath.Join(root, "synthetic.db-wal")
	for name, data := range map[string][]byte{"hex": []byte(key), "raw": raw} {
		t.Run(name, func(t *testing.T) {
			require(t, "write synthetic WAL", os.WriteFile(path, data, 0600))
			require(t, "control scan", scanPlaintext(root, nil))
			if scanPlaintext(root, samples) == nil {
				t.Fatal("missed synthetic vault sample")
			}
		})
	}
}
