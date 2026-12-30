package core_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	core "github.com/QZAiXH/EverNet/core/go"
)

// matrix-sdk 0.20.0 sends GET versions twice before the anonymous POST.
// Alternate small replies with JSON fields beyond the pipe buffer.
func registrationProbeServer(t *testing.T) (string, func(int)) {
	t.Helper()
	var requests atomic.Int32
	padding := strings.Repeat(" ", 128<<10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index := requests.Add(1) - 1
		if r.Header.Values("Authorization") != nil || r.Header.Values("Cookie") != nil || r.Header.Values("Evernet-Local") != nil {
			t.Error("unexpected credentials on anonymous probe")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("probe step %d request read failed (%T)", index+1, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		prefix := ""
		if index/3%2 == 1 {
			prefix = padding
		}
		if index%3 != 2 {
			if r.Method != http.MethodGet || r.RequestURI != "/_matrix/client/versions" || len(payload) != 0 {
				t.Errorf("expected empty versions GET at step %d", index+1)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if _, err := io.WriteString(w, prefix+`{"versions":["v1.16"]}`); err != nil {
				t.Errorf("versions response write failed (%T)", err)
			}
			return
		}
		var body map[string]any
		decodeErr := json.Unmarshal(payload, &body)
		auth, _ := body["auth"].(map[string]any)
		if r.Method != http.MethodPost || r.RequestURI != "/_matrix/client/v3/register" ||
			decodeErr != nil || len(body) != 2 || body["inhibit_login"] != true || len(auth) != 1 || auth["session"] != "" {
			t.Error("expected anonymous registration POST")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		if _, err := io.WriteString(w, prefix+`{"flows":[{"stages":["m.login.dummy"]}],"session":"fixture-session"}`); err != nil {
			t.Errorf("registration response write failed (%T)", err)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, func(round int) {
		t.Helper()
		if got := int(requests.Load()); got != 3*round {
			t.Fatalf("round %d received %d total requests, want %d", round, got, 3*round)
		}
	}
}

func TestGatewayDrainRepeatedRegistrationProbes(t *testing.T) {
	url, checkRound := registrationProbeServer(t)
	helper := startRustHelper(t, buildRustHelper(t), core.HelperOptions{})
	for round := 1; round <= 8; round++ {
		var result struct {
			Mode string `json:"registrationMode"`
		}
		params := map[string]string{"homeserverUrl": url}
		if err := helper.Call(t.Context(), "auth.probe_homeserver", params, &result); err != nil {
			t.Fatalf("round %d failed (%T)", round, err)
		}
		checkRound(round)
		if result.Mode != "open" {
			t.Fatalf("round %d did not complete the registration challenge", round)
		}
	}
}
