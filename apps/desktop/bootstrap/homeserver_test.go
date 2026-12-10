package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func TestHostPersistsCustomHomeserverAcrossReopen(t *testing.T) {
	const recommended = "https://recommended.example"
	const custom = "https://custom.example"
	t.Setenv("EVERNET_DATA_DIR", t.TempDir())
	t.Setenv("EVERNET_PROFILE_ID", "ticket-01")

	open := func() (*BootstrapBridge, func()) {
		ctx, cancel := context.WithCancel(t.Context())
		bridge := newBootstrapBridge(ctx, true)
		helper := &matrixFixtureHelper{matrixFixture: func(method string, _ any, result any) error {
			if method != "auth.restore_session" {
				return fmt.Errorf("unexpected test RPC %s", method)
			}
			return json.Unmarshal([]byte("null"), result)
		}}
		done := make(chan struct{})
		go func() {
			defer close(done)
			bridge.run(ctx, func() managedHelper { return helper }, func(managedHelper) core.Diagnosis {
				bridge.updateBootstrap(&v1.GetBootstrapResponse{DefaultHomeserverUrl: recommended})
				return healthyDiagnosis()
			})
		}()
		stop := func() { cancel(); <-done }
		t.Cleanup(stop)
		awaitProbe(t, bridge)
		return bridge, stop
	}
	assertTarget := func(snapshot Snapshot, effective, custom string) {
		t.Helper()
		if snapshot.Homeserver.EffectiveURL != effective || snapshot.Homeserver.CustomURL != custom {
			t.Fatalf("unexpected target: %+v", snapshot.Homeserver)
		}
	}
	first, stop := open()
	assertTarget(first.GetSnapshot(), recommended, "")
	if _, err := first.SetCustomHomeserver(custom); err != nil {
		t.Fatal(err)
	}
	if _, err := first.SetCustomHomeserver("https://name:private@invalid.example"); err == nil {
		t.Fatal("accepted a URL with credentials")
	}
	stop()

	second, stopSecond := open()
	assertTarget(second.GetSnapshot(), custom, custom)
	cleared, err := second.ClearCustomHomeserver()
	if err != nil {
		t.Fatal(err)
	}
	assertTarget(cleared, recommended, "")
	stopSecond()
	third, _ := open()
	assertTarget(third.GetSnapshot(), recommended, "")
	const invalidStored = "https://name:private-stored-marker@invalid.example"
	if err := os.WriteFile(customHomeserverPath(), []byte(invalidStored), 0o600); err != nil {
		t.Fatal(err)
	}
	fourth, _ := open()
	snapshot := fourth.GetSnapshot()
	assertTarget(snapshot, recommended, "")
	if snapshot.ServerConfigInvalid {
		t.Fatal("invalid storage marked a usable recommended service invalid")
	}
	data, err := json.Marshal(snapshot)
	if err != nil || strings.Contains(string(data), "private-stored-marker") {
		t.Fatal("unsafe stored URL appeared in the startup snapshot")
	}
}

func TestHomeserverStorageFailureAndActiveAccountPreserveSelection(t *testing.T) {
	const current = "https://current.example"
	path := filepath.Join(t.TempDir(), "homeserver.url")
	bridge := &BootstrapBridge{homeserverPath: path}
	if _, err := bridge.SetCustomHomeserver(current); err != nil {
		t.Fatal(err)
	}
	bridge.setAccountLocked(&matrixAccount{Account: Account{MXID: "@user:example", DeviceID: "D"}, Generation: 1})
	if _, err := bridge.SetCustomHomeserver("https://new.example"); err == nil {
		t.Fatal("switched target while an account was active")
	}
	if _, err := bridge.ClearCustomHomeserver(); err == nil {
		t.Fatal("cleared target while an account was active")
	}
	if url, err := core.LoadCustomHomeserverURL(path); err != nil || url != current {
		t.Fatal("active account did not preserve the stored selection")
	}
	bridge.setAccountLocked(nil)
	bridge.logout = logoutNeedsRestore
	if _, err := bridge.SetCustomHomeserver("https://new.example"); err == nil {
		t.Fatal("changed the target while a prior session was unconfirmed")
	}
	if _, err := bridge.ClearCustomHomeserver(); err == nil {
		t.Fatal("cleared the target while a prior session was unconfirmed")
	}
	if url, err := core.LoadCustomHomeserverURL(path); err != nil || url != current {
		t.Fatal("unconfirmed account did not preserve the stored selection")
	}
	bridge.logout = logoutIdle
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := bridge.SetCustomHomeserver("https://new.example"); err == nil || snapshot.Homeserver.CustomURL != current ||
		strings.Contains(err.Error(), path) {
		t.Fatal("failed save changed the selection or exposed the storage path")
	}
	if snapshot, err := bridge.ClearCustomHomeserver(); err == nil || snapshot.Homeserver.CustomURL != current ||
		strings.Contains(err.Error(), path) {
		t.Fatal("failed clear changed the selection or exposed the storage path")
	}
}

func TestStartupRestorePublishesOnlySafeConfirmedAccount(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	bridge := &BootstrapBridge{ctx: ctx, recheck: make(chan struct{}, 1)}
	bridge.diagnostics.Checking = true
	started, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	helper := &matrixFixtureHelper{matrixFixture: func(method string, _ any, result any) error {
		if method != "auth.restore_session" {
			return fmt.Errorf("unexpected test RPC %s", method)
		}
		close(started)
		select {
		case <-finish:
			return json.Unmarshal([]byte(`{
				"mxid":"@alice:example.test","deviceId":"D","verificationState":"verified","backupState":"enabled",
				"sessionGeneration":1,"password":"private-restore-marker","accessToken":"private-restore-marker",
				"registrationToken":"private-restore-marker","recoveryKey":"private-restore-marker","revealToken":"private-restore-marker"
			}`), result)
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		bridge.run(ctx, func() managedHelper { return helper }, func(managedHelper) core.Diagnosis { return healthyDiagnosis() })
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("restore did not start")
	}
	if snapshot := bridge.GetSnapshot(); snapshot.SessionState != "restoring" || snapshot.Account != nil || snapshot.ActiveVerification != nil {
		t.Fatal("startup exposed account state before restore completed")
	}
	close(finish)
	snapshot := awaitProbe(t, bridge)
	if snapshot.SessionState != "ready" || snapshot.Account == nil || snapshot.Account.VerificationState != "verified" ||
		snapshot.Account.BackupState != "enabled" {
		t.Fatal("restore failed to project confirmed account status")
	}
	data, err := json.Marshal(snapshot)
	if err != nil || strings.Contains(string(data), "private-restore-marker") || strings.Contains(snapshot.DiagnosticsText, "@alice") {
		t.Fatal("restore exposed credentials or account details in diagnostics")
	}
}

func TestHomeserverProbeInvalidatesPriorResult(t *testing.T) {
	bridge := &BootstrapBridge{homeserver: Homeserver{DefaultURL: "https://first.example"}}
	var fail, switchTarget bool
	bridge.matrix = matrixFixture(func(method string, params, result any) error {
		if method != "auth.probe_homeserver" || params.(map[string]string)["homeserverUrl"] != "https://first.example" {
			t.Fatalf("unexpected probe: %s %v", method, params)
		}
		if fail {
			return errors.New("unreachable")
		}
		if switchTarget {
			bridge.updateBootstrap(&v1.GetBootstrapResponse{DefaultHomeserverUrl: "https://second.example"})
		}
		return json.Unmarshal([]byte(`{"registrationMode":"token","uiaaStages":[["m.login.registration_token"]]}`), result)
	})
	if snapshot, err := bridge.ProbeHomeserver(); err != nil || snapshot.Homeserver.RegistrationMode != "token" {
		t.Fatalf("first probe: %+v, %v", snapshot.Homeserver, err)
	}
	fail = true
	if snapshot, err := bridge.ProbeHomeserver(); err == nil || snapshot.Homeserver.RegistrationMode == "token" ||
		len(snapshot.Homeserver.UIAAStages) != 0 {
		t.Fatalf("failed probe preserved the previous result: %+v, %v", snapshot.Homeserver, err)
	}
	fail, switchTarget = false, true
	if snapshot, _ := bridge.ProbeHomeserver(); snapshot.Homeserver.EffectiveURL != "https://second.example" ||
		snapshot.Homeserver.RegistrationMode == "token" || len(snapshot.Homeserver.UIAAStages) != 0 {
		t.Fatalf("late probe was attributed to the new target: %+v", snapshot.Homeserver)
	}
}

func TestPinnedHomeserverRejectsStaleForms(t *testing.T) {
	const first = "https://first.example"
	const second = "https://second.example"
	bridge := &BootstrapBridge{
		diagnostics: summarize(healthyDiagnosis(), true),
		homeserver:  Homeserver{DefaultURL: first},
	}
	var methods []string
	bridge.matrix = matrixFixture(func(method string, params, result any) error {
		methods = append(methods, method)
		if target := params.(map[string]string)["homeserverUrl"]; target != second {
			t.Errorf("sent a request to %q, want %q", target, second)
		}
		if method == "auth.probe_homeserver" {
			return json.Unmarshal([]byte(`{"registrationMode":"token"}`), result)
		}
		return json.Unmarshal([]byte(`{"mxid":"@user:second.example","deviceId":"D","homeserverUrl":"https://second.example","sessionGeneration":1}`), result)
	})
	pinned, ok := any(bridge).(interface {
		ProbeHomeserverFor(string) (Snapshot, error)
		SignInForHomeserver(string, string, string) (Account, error)
		SignUpForHomeserver(string, string, string, string, string) (Account, error)
	})
	if !ok {
		t.Fatal("host does not accept the form's intended homeserver")
	}
	bridge.updateBootstrap(&v1.GetBootstrapResponse{DefaultHomeserverUrl: second})
	if _, err := pinned.ProbeHomeserverFor(first); err == nil {
		t.Fatal("stale probe was accepted")
	}
	if _, err := pinned.SignInForHomeserver(first, "user", "synthetic-password"); err == nil {
		t.Fatal("stale login was accepted")
	}
	for _, token := range []string{"", "synthetic-token"} {
		if _, err := pinned.SignUpForHomeserver(first, "user", "synthetic-password", "User", token); err == nil {
			t.Fatal("stale registration was accepted")
		}
	}
	if len(methods) != 0 || bridge.GetSnapshot().SessionState != "ready" {
		t.Fatalf("stale forms made RPCs or altered the session: %v", methods)
	}
	if snapshot, err := pinned.ProbeHomeserverFor(second); err != nil || snapshot.Homeserver.RegistrationMode != "token" {
		t.Fatalf("current registration mode: %q, %v", snapshot.Homeserver.RegistrationMode, err)
	}
	if _, err := pinned.ProbeHomeserverFor(first); err == nil || bridge.GetSnapshot().Homeserver.RegistrationMode != "token" {
		t.Fatal("stale probe disrupted the current registration mode")
	}
	if _, err := pinned.SignUpForHomeserver(second, "user", "synthetic-password", "User", "synthetic-token"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(methods, ",") != "auth.probe_homeserver,auth.register" {
		t.Fatalf("unexpected RPCs: %v", methods)
	}
}
