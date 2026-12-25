package bootstrap

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLoginRecovery(t *testing.T) {
	const password = "test-password-only"
	const token = "test-token-only"
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	var consumed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MXID, RecoveryToken, NewPassword string
			SignOutOtherDevices              bool
		}
		if r.Method != "POST" || r.RequestURI != "/v1/s5/login:resetPassword" ||
			r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body.NewPassword != password {
			t.Error("unexpected login reset request")
		}
		switch body.RecoveryToken {
		case token + "-offline":
			http.Error(w, password, 503)
			return
		case token, token + "-all":
			if body.MXID == "@a:test" && (body.RecoveryToken != token || !consumed.Swap(true)) {
				if body.SignOutOtherDevices != (body.RecoveryToken == token+"-all") {
					t.Error("incorrect session policy")
				}
				fmt.Fprint(w, "{}")
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"code":400,"reason":"REASON_LOGIN_RECOVERY_INVALID","message":%q}`, body.RecoveryToken+password)
	}))
	defer server.Close()
	b := newBootstrapBridge(t.Context(), true)
	b.restoring = false
	b.logout = logoutIdle
	b.s2Config.origin = server.URL
	b.homeserver.DefaultURL = "https://matrix.test"
	for _, all := range []bool{false, true} {
		code := token
		if all {
			code += "-all"
		}
		if err := b.ResetLoginPassword("@a:test", code, password, all); err != nil {
			t.Fatal(err)
		}
	}
	var rejection string
	for _, input := range [][2]string{{"@a:test", token + "-invalid"}, {"@a:test", token + "-expired"}, {"@a:test", token}, {"@b:test", token + "-all"}} {
		err := b.ResetLoginPassword(input[0], input[1], password, false)
		if err == nil || (rejection != "" && rejection != err.Error()) {
			t.Fatal("expected uniform rejection")
		}
		rejection = err.Error()
	}
	if err := b.ResetLoginPassword("@a:test", token+"-offline", password, false); err == nil {
		t.Fatal("expected unconfirmed reset")
	}
	events := recoveryEvents(t, b, "REASON_LOGIN_RECOVERY_INVALID", "LOGIN_RESET_UNCONFIRMED")
	snapshot, err := json.Marshal(b.GetSnapshot())
	if err != nil || b.GetSnapshot().Account != nil {
		t.Fatal("reset changed session")
	}
	for _, secret := range []string{token, password} {
		if strings.Contains(string(snapshot)+logs.String()+rejection+events, secret) {
			t.Fatal("credential exposed")
		}
	}
}

func recoveryEvents(t *testing.T, b *BootstrapBridge, codes ...string) string {
	t.Helper()
	data, err := b.diagnosticBundle(false)
	if err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	log, err := fs.ReadFile(z, "host.log")
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range codes {
		if !bytes.Contains(log, []byte(" "+code+"\n")) {
			t.Errorf("missing diagnostic %s", code)
		}
	}
	return string(log)
}

func TestLoginRecoveryProtocolReasons(t *testing.T) {
	for _, tc := range []struct {
		status       int
		reason, want string
	}{
		{400, "REASON_LOGIN_RECOVERY_INVALID", "REASON_LOGIN_RECOVERY_INVALID"},
		{400, "REASON_INVALID_REQUEST", "REASON_INVALID_REQUEST"},
		{429, "REASON_RATE_LIMITED", "REASON_RATE_LIMITED"},
		{503, "REASON_UNAVAILABLE", "REASON_UNAVAILABLE"},
		{400, "REASON_PRIVATE_DATA", "LOGIN_RESET_UNCONFIRMED"},
		{503, "REASON_LOGIN_RECOVERY_INVALID", "LOGIN_RESET_UNCONFIRMED"},
	} {
		t.Run(fmt.Sprintf("%d/%s", tc.status, tc.reason), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"code":%d,"reason":%q,"message":"private-password","metadata":{"token":"private-token"}}`, tc.status, tc.reason)
			}))
			defer server.Close()
			b := newBootstrapBridge(t.Context(), true)
			b.restoring = false
			b.logout = logoutIdle
			b.s2Config.origin = server.URL
			b.homeserver.DefaultURL = "https://matrix.test"
			err := b.ResetLoginPassword("@a:test", "private-token", "private-password", false)
			if err == nil {
				t.Fatal("expected reset failure")
			}
			if tc.want != "LOGIN_RESET_UNCONFIRMED" && tc.want != "REASON_LOGIN_RECOVERY_INVALID" && err.Error() != tc.want {
				t.Error("bridge lost server reason")
			}
			events := recoveryEvents(t, b, tc.want)
			for _, secret := range []string{"private-password", "private-token", "REASON_PRIVATE_DATA"} {
				if strings.Contains(events+err.Error(), secret) {
					t.Fatal("server input leaked")
				}
			}
		})
	}
}
