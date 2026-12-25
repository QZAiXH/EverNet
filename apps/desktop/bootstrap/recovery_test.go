package bootstrap

import (
	"bytes"
	"encoding/json"
	"fmt"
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
		case token, token + "-all":
			if body.MXID == "@a:test" && (body.RecoveryToken != token || !consumed.Swap(true)) {
				if body.SignOutOtherDevices != (body.RecoveryToken == token+"-all") {
					t.Error("incorrect session policy")
				}
				fmt.Fprint(w, "{}")
				return
			}
		}
		http.Error(w, body.RecoveryToken+password, 400)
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
	snapshot, err := json.Marshal(b.GetSnapshot())
	if err != nil || b.GetSnapshot().Account != nil {
		t.Fatal("reset changed session")
	}
	for _, secret := range []string{token, password} {
		if strings.Contains(string(snapshot)+logs.String()+rejection, secret) {
			t.Fatal("credential exposed")
		}
	}
}
