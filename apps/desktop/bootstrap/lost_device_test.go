package bootstrap

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

// Isolate the process-wide TLS root pool used by the signed S2 client.
func TestDeviceRecovery(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux test certificate pool")
	}
	if os.Getenv("EVERNET_TEST_DEVICE_RECOVERY") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDeviceRecovery$")
		cmd.Env = append(os.Environ(), "EVERNET_TEST_DEVICE_RECOVERY=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	const mxid = "@tester:example.test"
	encode := base64.RawURLEncoding.EncodeToString
	pub := encode(make([]byte, 32))
	sig := encode(make([]byte, 64))
	digest := sha256.Sum256([]byte("evernet.s2.register-device.v1\n" + encode([]byte(mxid)) + "\n" + encode([]byte("DEVICE")) + "\n" + pub + "\n"))
	var confirmations, revocations, registrations atomic.Int32
	var reset, offline atomic.Bool
	previous := encode(digest[:])
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/protojson")
		switch r.URL.Path {
		case "/v1/s2/registrationChallenges":
			fmt.Fprintf(w, `{"challenge":{"aud":"https://%s","challengeId":"id","mxid":"%s","deviceId":"DEVICE","devicePub":"%s","operationDigest":"%s","nonce":"%s","expiresAt":"%d"}}`, r.Host, mxid, pub, encode(digest[:]), pub, time.Now().Unix()+60)
		case "/v1/s2/devices":
			registrations.Add(1)
			if reset.Load() {
				if offline.Load() {
					http.Error(w, "private upstream details", http.StatusServiceUnavailable)
					return
				}
				fmt.Fprintf(w, `{"frozen":{"reason":"REASON_ACCOUNT_KEY_FROZEN","previousFingerprint":"%s","currentFingerprint":"%s"}}`, previous, pub)
				return
			}
			fmt.Fprintf(w, `{"device":{"deviceRef":"ref","mxid":"%s","deviceId":"DEVICE","devicePub":"%s"}}`, mxid, pub)
		case "/v1/s2/devices/" + encode([]byte("lost")):
			attempt := revocations.Add(1)
			if r.Method != "DELETE" || confirmations.Load() != attempt {
				t.Error("revoked before confirmation")
			}
			if attempt == 1 {
				w.WriteHeader(503)
			}
			fmt.Fprint(w, "{}")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	cert := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	deletes := 0
	b := newS2TestBridge(t, matrixFixture(func(method string, params, result any) error {
		switch method {
		case "business.getPublicKey":
			return json.Unmarshal(fmt.Appendf(nil, `{"mxid":"%s","device_id":"DEVICE","device_pub":"%s"}`, mxid, pub), result)
		case "business.signRegistrationChallenge", "business.sign":
			return json.Unmarshal(fmt.Appendf(nil, `{"business_signature":"%s","matrix_signature":"%s"}`, sig, sig), result)
		case "recovery.reset_key":
			return json.Unmarshal([]byte(`{"revealToken":"once"}`), result)
		case "recovery.reset_identity":
			reset.Store(true)
			return json.Unmarshal([]byte(`{"mxid":"@tester:example.test","deviceId":"DEVICE","verificationState":"verified","sessionGeneration":1,"homeserverUrl":"https://matrix.test"}`), result)
		case "devices.confirm_password":
			if params.(map[string]any)["password"] == "wrong" {
				return errors.New("rejected")
			}
			confirmations.Add(1)
			return json.Unmarshal([]byte("true"), result)
		case "devices.delete":
			deletes++
			if revocations.Load() != 2 {
				t.Fatal("Matrix deletion before successful revocation")
			}
			return errors.New("network failure")
		case "devices.retry_delete":
			deletes++
			fields := params.(map[string]any)
			if _, sent := fields["password"]; sent || fields["deviceId"] != "lost" || fields["sessionGeneration"] != uint64(1) {
				t.Fatal("retry must use only the active session and pending target")
			}
			return json.Unmarshal([]byte(`[{"deviceId":"DEVICE"}]`), result)
		}
		t.Fatalf("unexpected RPC %s", method)
		return nil
	}))
	b.restoring = false
	b.s2Config.origin = server.URL
	b.homeserver.DefaultURL = "https://matrix.test"
	b.account.HomeserverURL = b.homeserver.DefaultURL
	if _, err := b.DeleteDevice("lost", "wrong"); err == nil || revocations.Load() != 0 {
		t.Fatal("wrong password reached control plane")
	}
	if _, err := b.DeleteDevice("lost", "password"); err == nil || revocations.Load() != 1 || deletes != 0 {
		t.Fatal("first step failure did not stop sign-out")
	}
	if _, err := b.DeleteDevice("lost", "password"); err == nil || deletes != 1 {
		t.Fatal("missing Matrix failure")
	}

	events := recoveryEvents(t, b, "DEVICE_SIGN_OUT_FAILED", "DEVICE_SIGN_OUT_PENDING")
	for _, secret := range []string{"lost", "password", "network failure", "rejected"} {
		if strings.Contains(events, secret) {
			t.Fatal("private sign-out detail in bundle")
		}
	}
	if !slices.Equal(b.GetSnapshot().PendingMatrixSignOuts, []string{"lost"}) {
		t.Fatal("missing pending sign-out")
	}
	if _, err := b.RetryDeviceSignOut("other"); err == nil {
		t.Fatal("retried another device")
	}
	devices, err := b.RetryDeviceSignOut("lost")
	if err != nil || len(devices) != 1 || deletes != 2 || revocations.Load() != 2 || confirmations.Load() != 2 || len(b.GetSnapshot().PendingMatrixSignOuts) != 0 {
		t.Fatal("retry must complete Matrix only")
	}

	if _, err := b.ResetRecoveryKey(); err != nil || registrations.Load() != 1 {
		t.Fatal("rotation changed business registration")
	}
	offline.Store(true)
	if _, err := b.ResetCryptoIdentity("password"); err != nil {
		t.Fatal(err)
	}
	if b.GetSnapshot().PendingIdentityResetReason != "REASON_UNAVAILABLE" {
		t.Fatal("registration failure after reset was lost")
	}
	if b.ListSpaces().OK {
		t.Fatal("unresolved identity allowed business access")
	}
	if pending := b.GetS2Registration(); pending.OK || pending.Reason != "REASON_UNAVAILABLE" {
		t.Fatal("missing retryable failure")
	}
	offline.Store(false)
	frozen := b.GetS2Registration()
	if b.GetSnapshot().PendingIdentityResetReason != "" || !frozen.OK || frozen.Value.State != "frozen" || frozen.Value.PreviousFingerprint != previous || frozen.Value.CurrentFingerprint != pub {
		t.Fatal("identity reset lost frozen registration fingerprints")
	}
	if b.ListSpaces().Reason != "REASON_ACCOUNT_KEY_FROZEN" {
		t.Fatal("frozen account retained business access")
	}
}

func TestPendingSignOutCannotCrossSessions(t *testing.T) {
	b := newS2TestBridge(t, matrixFixture(func(method string, params, result any) error {
		t.Fatalf("stale retry reached %s", method)
		return nil
	}))
	b.restoring = false
	b.homeserver.DefaultURL = "https://matrix.test"
	b.pendingMatrixSignOuts = []string{"lost"}
	replacement := *b.account
	replacement.HomeserverURL = b.homeserver.DefaultURL
	b.setAccountLocked(&matrixAccount{Account: replacement, Generation: 2})
	if len(b.GetSnapshot().PendingMatrixSignOuts) != 0 {
		t.Fatal("pending state leaked")
	}
	if _, err := b.RetryDeviceSignOut("lost"); err == nil {
		t.Fatal("retry allowed for replacement session")
	}
}

func TestDeviceSignOutRequiresManagedVerifiedSession(t *testing.T) {
	const managed = "https://matrix.test"
	const custom = "https://custom.test"
	for _, tc := range []struct{ name, server, trust string }{
		{"verified custom", custom, "verified"},
		{"unverified custom", custom, "unverified"},
		{"unverified managed", managed, "unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newS2TestBridge(t, matrixFixture(func(method string, params, result any) error {
				t.Fatalf("ineligible session reached %s", method)
				return nil
			}))
			b.restoring = false
			b.homeserver.DefaultURL = managed
			b.homeserver.CustomURL = custom
			b.account.HomeserverURL = tc.server
			b.account.VerificationState = tc.trust
			if _, err := b.DeleteDevice("other", "password"); !errors.Is(err, errMatrixSessionEnded) {
				t.Fatal("ineligible session allowed device sign-out")
			}
			b.pendingMatrixSignOuts = []string{"other"}
			if _, err := b.RetryDeviceSignOut("other"); !errors.Is(err, errMatrixSessionEnded) {
				t.Fatal("ineligible session allowed pending retry")
			}
		})
	}
}

func TestRetryDeviceSignOutRequestsPasswordOnlyOnChallenge(t *testing.T) {
	b := newS2TestBridge(t, matrixFixture(func(method string, params, result any) error {
		switch method {
		case "devices.retry_delete":
			return &core.HelperRPCError{Code: matrixAuthenticationFailed}
		case "devices.delete":
			if params.(map[string]any)["password"] != "renewed" {
				t.Fatal("missing fresh confirmation")
			}
			return json.Unmarshal([]byte("[]"), result)
		default:
			t.Fatalf("unexpected RPC %s", method)
			return nil
		}
	}))
	b.restoring = false
	b.homeserver.DefaultURL = "https://matrix.test"
	b.account.HomeserverURL = b.homeserver.DefaultURL
	b.pendingMatrixSignOuts = []string{"lost"}
	if _, err := b.RetryDeviceSignOut("lost"); !errors.Is(err, errDevicePasswordRequired) || len(b.GetSnapshot().PendingMatrixSignOuts) != 1 {
		t.Fatal("missing renewed confirmation request")
	}
	recoveryEvents(t, b, "DEVICE_PASSWORD_REQUIRED")
	if _, err := b.DeleteDevice("lost", "renewed"); err != nil || len(b.GetSnapshot().PendingMatrixSignOuts) != 0 {
		t.Fatal("renewed confirmation failed")
	}
}
