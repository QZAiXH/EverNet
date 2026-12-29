package core_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	core "github.com/QZAiXH/EverNet/core/go"
)

func TestGatewayDrainRepeatedRegistrationProbes(t *testing.T) {
	// Put the required JSON fields beyond the pipe buffer on alternate rounds.
	var versionsSeen atomic.Bool
	var registrations atomic.Int32
	padding := strings.Repeat(" ", 128<<10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("unexpected authorization")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		prefix := ""
		if registrations.Load()%2 == 1 {
			prefix = padding
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /_matrix/client/versions":
			versionsSeen.Store(true)
			io.WriteString(w, prefix+`{"versions":["v1.16"]}`)
		case "POST /_matrix/client/v3/register":
			if !versionsSeen.Swap(false) {
				t.Error("missing versions request before registration")
			}
			registrations.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, prefix+`{"flows":[{"stages":["m.login.dummy"]}],"session":"fixture"}`)
		default:
			t.Error("unexpected gateway request")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	helper := startRustHelper(t, buildRustHelper(t), core.HelperOptions{})
	for round := 1; round <= 8; round++ {
		var result struct {
			Mode string `json:"registrationMode"`
		}
		params := map[string]string{"homeserverUrl": server.URL}
		if err := helper.Call(t.Context(), "auth.probe_homeserver", params, &result); err != nil {
			t.Fatalf("round %d failed (%T)", round, err)
		}
		if result.Mode != "open" || int(registrations.Load()) != round {
			t.Fatalf("round %d did not complete the registration challenge", round)
		}
	}
}
