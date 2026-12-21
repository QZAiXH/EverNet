package verifys4

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

func startHelper(t *testing.T, root string) *core.Helper {
	t.Helper()
	t.Setenv("EVERNET_DATA_DIR", root)
	t.Setenv("EVERNET_PROFILE_ID", "s4seeder")
	h, err := core.StartHelper(t.Context(), *verifyS4Helper, core.HelperOptions{RequestTimeout: 25 * time.Second, ShutdownTimeout: 10 * time.Second})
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
	t.Logf("Helper SQLCipher=%s secretStore=%s", caps.SQLCipherVersion, caps.SecretStore)
	return h
}

func registerHelper(t *testing.T, matrix string) {
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s4."+randomHex(12))
	h := startHelper(t, t.TempDir())
	var session struct {
		MXID   string `json:"mxid"`
		Device string `json:"deviceId"`
	}
	if err := h.Call(t.Context(), "auth.register", map[string]string{"homeserverUrl": matrix, "username": "s4" + randomHex(8), "password": randomHex(24)}, &session); err != nil {
		t.Fatalf("register isolated Helper on Synapse: %v", err)
	}
	if session.MXID == "" || session.Device == "" {
		t.Fatal("missing Matrix session")
	}
}

// A fresh profile must be able to consult secure storage before any login.
func TestS4HelperStoragePreflight(t *testing.T) {
	if !*verifyS4Enabled {
		t.Skip("requires real S4 Helper")
	}
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s4."+randomHex(12))
	h := startHelper(t, t.TempDir())
	var session any
	if err := h.Call(t.Context(), "auth.restore_session", nil, &session); err != nil {
		t.Fatal(err)
	}
	if session != nil {
		t.Fatal("unexpected pre-existing Helper session")
	}
}
