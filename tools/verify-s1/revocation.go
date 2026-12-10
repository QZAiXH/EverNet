package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
	core "github.com/QZAiXH/EverNet/core/go"
)

func (s *suite) offlineRevocation() {
	target, err := url.Parse(s.matrix)
	must(err, "parse isolated Synapse URL")
	check(target.Scheme == "http" && target.Hostname() == "127.0.0.1", "revocation proxy requires loopback Synapse")
	var online atomic.Bool
	online.Store(true)
	offlineSync, rejectedSync := make(chan struct{}, 1), make(chan struct{}, 1)
	signal := func(channel chan<- struct{}) {
		select {
		case channel <- struct{}{}:
		default:
		}
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = s.http.Transport
	proxy.ModifyResponse = func(response *http.Response) error {
		if response.StatusCode == http.StatusUnauthorized && strings.HasSuffix(response.Request.URL.Path, "/sync") {
			raw, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil {
				return err
			}
			response.Body = io.NopCloser(bytes.NewReader(raw))
			var body struct {
				Code       string `json:"errcode"`
				SoftLogout bool   `json:"soft_logout"`
			}
			if json.Unmarshal(raw, &body) == nil && body.Code == "M_UNKNOWN_TOKEN" && !body.SoftLogout {
				signal(rejectedSync)
			}
		}
		return nil
	}
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if !online.Load() {
			if strings.HasSuffix(request.URL.Path, "/sync") {
				signal(offlineSync)
			}
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, request)
	}))
	defer listener.Close()

	user, password := "s1_"+strings.ToLower(rand.Text()), rand.Text()
	s.remember(password)
	b := s.helper("revoke-b")
	defer b.helper.Close()
	bID := s.authenticate(b, "register", user, password, "")
	other := s.helper("revoke-other")
	defer other.helper.Close()
	otherID := s.authenticate(other, "login", user, password, "")
	a := s.helper("revoke-a")
	defer a.helper.Close()
	var aID account
	s.call(a, "auth.login", fields{"homeserverUrl": listener.URL, "username": user, "password": password}, &aID)
	check(aID.MXID == bID.MXID && aID.DeviceID != "" && aID.DeviceID != bID.DeviceID,
		"A did not log in as a separate device")
	must(a.helper.Close(), "close A before disconnecting")
	profiles := []string{a.name, b.name, other.name}
	before := s.probe("credentials", fields{"profiles": profiles})
	check(len(before.AccessTokens) == 3 && len(before.KeychainSamples) >= 6, "missing isolated revocation credentials")

	online.Store(false)
	s.profileEnvironment(a.name)
	must(os.Setenv("EVERNET_CONTROL_PLANE_URL", s.control), "set isolated desktop control plane")
	stderr := s.captureStderr()
	bridge, stop := bootstrap.StartWithHelperOptions(s.ctx, os.Getenv("EVERNET_VERIFY_HELPER"), core.HelperOptions{
		RequestTimeout: 25 * time.Second, ShutdownTimeout: 8 * time.Second, FixtureStderr: stderr,
	})
	defer stop()
	waitSnapshot := func(predicate func(bootstrap.Snapshot) bool, label string) {
		timer := time.NewTimer(20 * time.Second)
		defer timer.Stop()
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for !predicate(bridge.GetSnapshot()) {
			select {
			case <-timer.C:
				panic(failure(label))
			case <-tick.C:
			}
		}
	}
	waitRequest := func(signal <-chan struct{}, label string) {
		select {
		case <-signal:
		case <-time.After(30 * time.Second):
			panic(failure(label))
		}
	}
	waitSnapshot(func(snapshot bootstrap.Snapshot) bool {
		return snapshot.Account != nil && snapshot.Account.MXID == aID.MXID && snapshot.Account.DeviceID == aID.DeviceID
	}, "desktop did not restore the original A while offline")
	waitRequest(offlineSync, "restored A did not attempt sync while offline")
	passed("desktop restored the original A on a disconnected transport")

	s.call(b, "devices.delete", fields{"deviceId": aID.DeviceID, "password": password}, nil)
	s.revoked(before.AccessTokens[0])
	check(bridge.GetSnapshot().Account != nil, "disconnected A did not retain its session")
	online.Store(true)
	waitRequest(rejectedSync, "real Synapse did not reject the reconnected A sync with a permanent 401")
	passed("real Synapse rejected A sync after B deleted A")
	waitSnapshot(func(snapshot bootstrap.Snapshot) bool {
		return snapshot.Account == nil && snapshot.ActiveVerification == nil && snapshot.LocalCore == core.StatusHealthy
	}, "desktop still projected A after real Synapse permanently rejected its sync")
	s.assertCleared(a)

	for _, survivor := range []*device{b, other} {
		must(survivor.helper.Close(), "close surviving Helper before checking its stores")
		databases, err := scanTree(filepath.Join(s.root, survivor.name), nil)
		check(err == nil && databases.Databases >= 2, "surviving Profile lost its SQLCipher stores")
	}
	s.assertDevices(before.AccessTokens[1], bID.DeviceID, otherID.DeviceID)
	s.assertDevices(before.AccessTokens[2], bID.DeviceID, otherID.DeviceID)
	after := s.probe("credentials", fields{"profiles": profiles[1:]})
	check(slices.Equal(after.AccessTokens, before.AccessTokens[1:]), "surviving Profile lost its native session")
	check(len(after.KeychainSamples) >= 4 && len(after.KeychainSamples) < len(before.KeychainSamples) &&
		slices.EqualFunc(after.KeychainSamples, before.KeychainSamples[len(before.KeychainSamples)-len(after.KeychainSamples):], bytes.Equal),
		"surviving Profile Keychain entries changed")
	for _, survivor := range []struct {
		name string
		id   account
	}{{b.name, bID}, {other.name, otherID}} {
		reopened := s.helper(survivor.name)
		defer reopened.helper.Close()
		s.restore(reopened, survivor.id)
	}
	stop()
	check(bytes.Count(stderr.Bytes(), []byte(`"event":"started"`)) == 1, "desktop restarted its Helper")
	s.report["offlineDeviceRevocation"] = fields{
		"sameDeviceRestoredOffline": true, "offlineSyncObserved": true, "permanentSynapseSync401": true,
		"desktopSignedOutWithOriginalHelper": true, "sqlcipherAndKeychainCleared": true,
		"onlineDeviceAndOtherProfilePreserved": true,
	}
	passed("offline A signed out and cleared its local Profile while B and another Profile survived")
}
