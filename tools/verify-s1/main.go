package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

type fields map[string]any

type fixture struct {
	Body string `json:"body"`
}

type probeResult struct {
	Events          json.RawMessage `json:"events"`
	SecretSamples   []string        `json:"secretSamples"`
	KeychainSamples [][]byte        `json:"keychainSamples"`
	AccessTokens    []string        `json:"accessTokens"`
}

type account struct {
	MXID              string `json:"mxid"`
	DeviceID          string `json:"deviceId"`
	VerificationState string `json:"verificationState"`
	RecoveryState     string `json:"recoveryState"`
	First             bool   `json:"isFirstDevice"`
	CrossSigningReady bool   `json:"crossSigningReady"`
	BackupState       string `json:"backupState"`
}

type device struct {
	name   string
	helper *core.Helper
	events chan verification
	stderr *bytes.Buffer
}

type verification struct {
	Flow   string `json:"flowId"`
	Stage  string `json:"stage"`
	Emojis []struct {
		Symbol      string `json:"symbol"`
		Description string `json:"description"`
	} `json:"emojis"`
	Decimals []int `json:"decimals"`
}

type suite struct {
	ctx                    context.Context
	root                   string
	run                    string
	matrix                 string
	control                string
	http                   *http.Client
	report                 fields
	samples                [][]byte
	shortRegistrationToken *regexp.Regexp
	stderr                 []*bytes.Buffer
}

func check(ok bool, label string) {
	if !ok {
		panic(failure(label))
	}
}

type failure string

func must(err error, label string) {
	check(err == nil, label)
}

func passed(label string) {
	fmt.Fprintln(os.Stderr, "verify-s1 passed:", label)
}

func (s *suite) remember(secret string) {
	check(len(secret) >= 16, "synthetic scan sample is too short")
	s.samples = append(s.samples, []byte(secret))
}

func (s *suite) captureStderr() *bytes.Buffer {
	stderr := new(bytes.Buffer)
	s.stderr = append(s.stderr, stderr)
	return stderr
}

func (s *suite) probe(mode string, input fields, evidence ...string) probeResult {
	data, err := json.Marshal(input)
	must(err, "encode private SDK probe input")
	cmd := exec.CommandContext(s.ctx, os.Getenv("EVERNET_VERIFY_HELPER"), mode)
	cmd.Stdin = bytes.NewReader(data)
	stderr := s.captureStderr()
	cmd.Stderr = stderr
	output, err := cmd.Output()
	if err != nil {
		for _, line := range strings.Split(stderr.String(), "\n") {
			if label, ok := strings.CutPrefix(line, "verify-s1 driver: "); ok && probeLabel.MatchString(label) {
				panic(failure("SDK " + mode + ": " + label))
			}
		}
		panic(failure("SDK probe " + mode + " failed"))
	}
	var result probeResult
	must(json.Unmarshal(output, &result), "decode private SDK probe output")
	var envelope map[string]json.RawMessage
	must(json.Unmarshal(output, &envelope), "decode SDK evidence")
	for _, name := range evidence {
		check(len(envelope[name]) > 0 && envelope[name][0] == '{', "missing "+name+" evidence")
		s.report[name] = envelope[name]
	}
	for _, sample := range result.SecretSamples {
		s.remember(sample)
	}
	s.samples = append(s.samples, result.KeychainSamples...)
	if len(result.Events) > 0 {
		var fixtures []fixture
		must(json.Unmarshal(result.Events, &fixtures), "decode private fixture markers")
		for _, fixture := range fixtures {
			s.remember(fixture.Body)
		}
	}
	return result
}

var probeLabel = regexp.MustCompile(`^[A-Za-z0-9 _-]{1,100}$`)

func (s *suite) profileEnvironment(name string) {
	for key, value := range map[string]string{
		"EVERNET_DATA_DIR":         filepath.Join(s.root, name),
		"EVERNET_PROFILE_ID":       name,
		"EVERNET_KEYCHAIN_SERVICE": "com.evernet.verify." + s.run + "." + name,
	} {
		must(os.Setenv(key, value), "set isolated Helper configuration")
	}
}

func (s *suite) helper(name string) *device {
	s.profileEnvironment(name)
	stderr := s.captureStderr()
	helper, err := core.StartHelper(s.ctx, os.Getenv("EVERNET_VERIFY_HELPER"), core.HelperOptions{
		RequestTimeout: 25 * time.Second, ShutdownTimeout: 8 * time.Second, FixtureStderr: stderr,
	})
	must(err, "start real Matrix Helper")
	d := &device{name: name, helper: helper, events: make(chan verification, 64), stderr: stderr}
	helper.OnNotification(func(event core.HelperNotification) {
		if event.Method == "event.verification_updated" {
			var state verification
			if json.Unmarshal(event.Params, &state) == nil {
				select {
				case d.events <- state:
				default:
				}
			}
		}
	})
	return d
}

func (s *suite) call(d *device, method string, input, output any) {
	err := d.helper.Call(s.ctx, method, input, output)
	var rpc *core.HelperRPCError
	if errors.As(err, &rpc) {
		panic(failure(fmt.Sprintf("%s %s returned RPC %d", d.name, method, rpc.Code)))
	}
	must(err, d.name+" "+method+" transport failed")
}

func (s *suite) reject(d *device, method string, input any, code int) {
	var rpc *core.HelperRPCError
	err := d.helper.Call(s.ctx, method, input, nil)
	check(errors.As(err, &rpc) && rpc.Code == code, d.name+" "+method+" did not reject as expected")
}

func (s *suite) authenticate(d *device, method, username, password, token string) account {
	var result account
	s.call(d, "auth."+method, fields{
		"homeserverUrl": s.matrix, "username": username, "password": password, "registrationToken": token,
	}, &result)
	check(result.MXID != "" && result.DeviceID != "", "Matrix authentication did not establish a session")
	return result
}

func (s *suite) restore(d *device, id account) {
	var restored account
	s.call(d, "auth.restore_session", nil, &restored)
	check(restored.MXID == id.MXID && restored.DeviceID == id.DeviceID, d.name+" did not retain its Matrix device")
}

func waitStage(ctx context.Context, d *device, flow, stage string) verification {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		select {
		case event := <-d.events:
			if event.Flow == flow {
				check(event.Stage != "error" && event.Stage != "cancelled", "SAS terminated on "+d.name)
				if event.Stage == stage {
					return event
				}
			}
		case <-ctx.Done():
			panic(failure("missing SAS stage " + stage + " on " + d.name))
		}
	}
}

func (s *suite) sas(a, b *device) {
	var requested verification
	s.call(b, "verification.request_self", nil, &requested)
	check(requested.Flow != "", "missing SAS flow")
	input := fields{"flowId": requested.Flow}
	waitStage(s.ctx, a, requested.Flow, "requested")
	s.call(a, "verification.accept", input, nil)
	waitStage(s.ctx, b, requested.Flow, "ready")
	s.call(b, "verification.start_sas", input, nil)
	left := waitStage(s.ctx, a, requested.Flow, "keys_exchanged")
	right := waitStage(s.ctx, b, requested.Flow, "keys_exchanged")
	check(len(left.Emojis) == 7 && len(right.Emojis) == 7 && len(left.Decimals) == 3 && len(right.Decimals) == 3,
		"SAS must produce seven emojis and three decimals on both devices")
	for index, emoji := range left.Emojis {
		check(emoji.Symbol != "" && emoji == right.Emojis[index], "SAS emoji mismatch")
	}
	for index, number := range left.Decimals {
		check(number >= 1000 && number <= 9191 && number == right.Decimals[index], "SAS decimal mismatch")
	}
	s.call(a, "verification.confirm_sas", input, nil)
	s.call(b, "verification.confirm_sas", input, nil)
	waitStage(s.ctx, a, requested.Flow, "done")
	waitStage(s.ctx, b, requested.Flow, "done")
	s.awaitVerified(a)
	s.awaitVerified(b)
	s.report["sas"] = fields{"emojiPairs": 7, "decimalPairs": 3, "bothVerified": true}
}

func (s *suite) awaitVerified(d *device) {
	timeout := time.NewTimer(20 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		var status account
		s.call(d, "session.status", nil, &status)
		if status.VerificationState == "verified" && status.CrossSigningReady {
			return
		}
		select {
		case <-timeout.C:
			panic(failure(d.name + " did not become verified"))
		case <-tick.C:
		}
	}
}

func (s *suite) matrixRequest(method, path, token string) (int, fields) {
	return s.matrixJSON(method, path, token, nil)
}

func (s *suite) matrixJSON(method, path, token string, payload fields) (int, fields) {
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		must(err, "encode loopback Matrix verification request")
		bodyReader = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(s.ctx, method, s.matrix+path, bodyReader)
	must(err, "create loopback Matrix verification request")
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := s.http.Do(request)
	must(err, "complete loopback Matrix verification request")
	defer response.Body.Close()
	var body fields
	must(json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&body), "decode Matrix verification response")
	return response.StatusCode, body
}

func (s *suite) revoked(token string) {
	code, body := s.matrixRequest("GET", "/_matrix/client/v3/account/whoami", token)
	check(code == http.StatusUnauthorized && body["errcode"] == "M_UNKNOWN_TOKEN", "old access token remains usable")
}

func (s *suite) assertDevices(token string, expected ...string) {
	code, body := s.matrixRequest("GET", "/_matrix/client/v3/devices", token)
	devices, ok := body["devices"].([]any)
	check(code == http.StatusOK && ok, "list devices after password reauthentication")
	actual := make([]string, 0, len(devices))
	for _, value := range devices {
		device, ok := value.(map[string]any)
		check(ok, "invalid device response after password reauthentication")
		id, ok := device["device_id"].(string)
		check(ok, "missing device identifier after password reauthentication")
		actual = append(actual, id)
	}
	slices.Sort(actual)
	slices.Sort(expected)
	check(slices.Equal(actual, expected), "unexpected device after password reauthentication")
}

func (s *suite) cachedDeletion() {
	a, b := s.helper("cache-a"), s.helper("cache-b")
	defer a.helper.Close()
	defer b.helper.Close()
	user, password, wrong := strings.ToLower("s1_"+rand.Text()), rand.Text(), rand.Text()
	s.remember(password)
	s.remember(wrong)
	aID := s.authenticate(a, "register", user, password, "")
	bID := s.authenticate(b, "login", user, password, "")
	credentials := s.probe("credentials", fields{"profiles": []string{"cache-a", "cache-b"}})
	aToken, bToken := credentials.AccessTokens[0], credentials.AccessTokens[1]
	const deleteEndpoint = "/_matrix/client/v3/delete_devices"
	empty := fields{"devices": []string{}}
	code, _ := s.matrixJSON("POST", deleteEndpoint, aToken, empty)
	check(code == http.StatusOK, "Synapse fixture did not skip cached UIAA")
	empty["auth"] = fields{
		"type": "m.login.password", "password": wrong,
		"identifier": fields{"type": "m.id.user", "user": aID.MXID},
	}
	code, _ = s.matrixJSON("POST", deleteEndpoint, aToken, empty)
	check(code == http.StatusOK, "Synapse cached UIAA did not ignore the wrong password")
	for _, candidate := range []string{wrong, password} {
		s.reject(a, "devices.delete", fields{"deviceId": bID.DeviceID, "password": candidate}, -32005)
	}
	code, _ = s.matrixRequest("GET", "/_matrix/client/v3/account/whoami", bToken)
	check(code == http.StatusOK, "cached UIAA refusal revoked the fixture device")
	s.assertDevices(aToken, aID.DeviceID, bID.DeviceID)
	s.report["cachedDeviceDeletion"] = fields{
		"sessionTimeout": "10m", "emptyWithoutAuthStatus": http.StatusOK,
		"emptyWithWrongPasswordStatus": http.StatusOK,
		"refusedBothPasswords":         true, "targetStillAuthenticated": true, "deviceSetPreserved": true,
	}
	passed("cached UIAA failed closed and preserved the synthetic target")
}

func (s *suite) registration(d *device, mode string) {
	var probe struct {
		Mode   string     `json:"registrationMode"`
		Stages [][]string `json:"uiaaStages"`
	}
	s.call(d, "auth.probe_homeserver", fields{"homeserverUrl": s.matrix}, &probe)
	check(probe.Mode == mode, "unexpected Synapse registration mode")
	want := []string{"m.login.dummy"}
	if mode == "token" {
		want = append([]string{"m.login.registration_token"}, want...)
	}
	for _, flow := range probe.Stages {
		if strings.Join(flow, ",") == strings.Join(want, ",") {
			s.report[mode+"Registration"] = fields{"stages": want}
			return
		}
	}
	panic(failure("expected Synapse UIAA stages absent"))
}

func (s *suite) logout(d *device, token string) {
	var result struct {
		LoggedOut bool `json:"loggedOut"`
	}
	s.call(d, "auth.logout", nil, &result)
	check(result.LoggedOut, "Matrix logout did not complete")
	s.revoked(token)
	s.assertCleared(d)
}

func (s *suite) assertCleared(d *device) {
	for _, name := range []string{"matrix-store", "profile-meta.json", ".logout-pending"} {
		_, err := os.Stat(filepath.Join(s.root, d.name, "profiles", d.name, name))
		check(os.IsNotExist(err), d.name+" left a local profile artifact after revocation")
	}
	s.probe("assert-cleared", fields{"profiles": []string{d.name}})
}

func (s *suite) verifyControl() {
	client, err := core.NewControlPlaneClient(s.control, 5*time.Second)
	must(err, "initialize real control-plane client")
	defer client.Close()
	health, err := client.Health(s.ctx)
	check(err == nil && health.GetReady() && health.GetProtocolVersion() == "0.2.0",
		"control-plane readiness or protocol version failed")
	config, err := client.Bootstrap(s.ctx)
	check(err == nil && config.GetDefaultHomeserverUrl() == s.matrix,
		"control-plane bootstrap did not advertise isolated Synapse")
	status, version := s.matrixRequest("GET", "/_synapse/admin/v1/server_version", "")
	check(status == http.StatusOK && version["server_version"] == "1.167.0", "unexpected Synapse server version")
	s.report["environment"] = fields{"controlPlaneProtocol": "0.2.0", "synapse": "1.167.0"}
}

func (s *suite) token(token string) {
	d := s.helper("token")
	defer d.helper.Close()
	s.registration(d, "token")
	user, password := "s1_"+rand.Text(), rand.Text()
	s.remember(password)
	s.rememberRegistrationToken(token)
	user = strings.ToLower(user)
	params := fields{"homeserverUrl": s.matrix, "username": user, "password": password}
	s.reject(d, "auth.register", params, -32012)
	wrongToken := rand.Text()
	params["registrationToken"] = wrongToken
	s.remember(wrongToken)
	s.reject(d, "auth.register", params, -32004)
	id := s.authenticate(d, "register", user, password, token)
	check(id.First && id.CrossSigningReady, "token registration did not bootstrap a new identity")
	credentials := s.probe("credentials", fields{"profiles": []string{"token"}})
	s.logout(d, credentials.AccessTokens[0])
	params["username"], params["registrationToken"] = user+"_replay", token
	s.reject(d, "auth.register", params, -32004)
	s.report["tokenRegistration"] = fields{
		"stages":     []string{"m.login.registration_token", "m.login.dummy"},
		"registered": id.First, "missingRejected": true, "wrongRejected": true, "replayRejected": true,
		"shortTokenContextualScan": s.shortRegistrationToken != nil,
	}
	passed("token UIAA registration and token replay rejection")
}

func (s *suite) open() {
	s.verifyControl()
	user, password, wrong, passphrase := "s1_"+strings.ToLower(rand.Text()), rand.Text(), rand.Text(), rand.Text()
	s.remember(password)
	s.remember(wrong)
	s.remember(passphrase)
	a, b := s.helper("a"), s.helper("b")
	defer func() {
		_ = a.helper.Close()
		_ = b.helper.Close()
	}()
	s.registration(a, "open")
	aID := s.authenticate(a, "register", user, password, "")
	bID := s.authenticate(b, "login", user, password, "")
	check(aID.First && aID.CrossSigningReady && aID.VerificationState == "verified", "first device did not bootstrap identity")
	check(!bID.First && bID.VerificationState == "unverified" && bID.MXID == aID.MXID &&
		bID.DeviceID != aID.DeviceID, "B is not a distinct unverified device of A's account")
	s.reject(b, "recovery.setup", nil, -32007)
	passed("open UIAA registration and independent A/B sessions")
	var capabilities core.HelperCapabilities
	s.call(a, "system.capabilities", nil, &capabilities)
	check(capabilities.SQLCipherVersion != "" && capabilities.SecretStore == "macos-keychain" &&
		capabilities.MatrixEngine == "matrix-sdk-0.20.0", "Helper missing native encrypted storage or SDK")
	s.report["helper"] = fields{"sqlcipher": capabilities.SQLCipherVersion, "secretStore": capabilities.SecretStore,
		"matrixEngine": capabilities.MatrixEngine, "ipc": capabilities.IPCProtocolVersion}

	must(a.helper.Close(), "stop A before opening its SDK store")
	must(b.helper.Close(), "stop B before opening its SDK store")
	before := s.probe("before", fields{}, "unverifiedBlocked")
	passed("unverified B withheld five Megolm sessions")
	a, b = s.helper("a"), s.helper("b")
	s.restore(a, aID)
	s.restore(b, bID)
	s.sas(a, b)
	passed("A/B session restore and bilateral SAS")
	must(a.helper.Close(), "close A after SAS")
	must(b.helper.Close(), "close B after SAS")
	s.probe("verified", fields{"events": before.Events, "export_password": passphrase},
		"directDistribution", "requestForwarding", "keyExportImport")
	passed("direct delivery / key forwarding / export and import")

	a = s.helper("a")
	s.restore(a, aID)
	s.awaitVerified(a)
	c := s.helper("c")
	defer func() { _ = c.helper.Close() }()
	cID := s.authenticate(c, "login", user, password, "")
	check(cID.MXID == aID.MXID && cID.DeviceID != aID.DeviceID && cID.DeviceID != bID.DeviceID &&
		cID.VerificationState == "unverified" && cID.BackupState == "disabled",
		"C must start unverified with a fresh device and no backup")
	var ticket struct{ RevealToken string }
	s.call(a, "recovery.setup", nil, &ticket)
	var current account
	s.call(c, "session.status", nil, &current)
	check(current.BackupState == "incomplete", "C did not refresh the backup created by A")
	s.report["remoteBackupRefresh"] = fields{"initiallyDisabled": true, "remoteBackupIncomplete": true}
	s.remember(ticket.RevealToken)
	claim := fields{"revealToken": ticket.RevealToken}
	var recovery struct{ RecoveryKey string }
	s.call(a, "recovery.claim_one_time_key", claim, &recovery)
	s.remember(recovery.RecoveryKey)
	s.reject(a, "recovery.claim_one_time_key", claim, -32008)
	must(a.helper.Close(), "close A before backup and history probes")
	s.probe("recovered", fields{"events": before.Events, "recovery_key": recovery.RecoveryKey},
		"secretStorage", "encryptedBackup", "historyRecovery")
	passed("Secret Storage / encrypted backup / historical pagination")

	a, b = s.helper("a"), s.helper("b")
	s.restore(a, aID)
	s.restore(b, bID)
	s.reject(c, "recovery.recover_with_key", fields{"recoveryKey": wrong}, -32006)
	s.call(c, "recovery.recover_with_key", fields{"recoveryKey": recovery.RecoveryKey}, nil)
	s.awaitVerified(c)
	passed("one-time claim and recovery verification on fresh C")
	s.report["oneTimeRecovery"] = fields{"secondClaimRejected": true, "wrongKeyRejected": true, "newDeviceVerified": true}
	credentials := s.probe("credentials", fields{"profiles": []string{"a", "b", "c"}})
	check(len(credentials.AccessTokens) == 3 && len(credentials.KeychainSamples) >= 6,
		"expected three native Keychain sessions and their storage keys")
	aToken, bToken, cToken := credentials.AccessTokens[0], credentials.AccessTokens[1], credentials.AccessTokens[2]
	check(aToken != bToken && aToken != cToken && bToken != cToken, "fixture device tokens must be independent")
	s.logout(c, cToken)

	s.exitEvidence(a, b, aID, bID)
	passed("normal shutdown and SIGKILL plaintext scans")
	a, b = s.helper("a"), s.helper("b")
	s.restore(a, aID)
	s.restore(b, bID)
	s.report["persistence"] = fields{"normalCloseRestoredOriginalDevice": true, "sigkillRestoredOriginalDevice": true, "independentKeychainServices": 2}
	s.reset(a, c, aID, bID, user, password, wrong, aToken, recovery.RecoveryKey)
	passed("identity reset invalidated old recovery material")

	s.reject(a, "devices.delete", fields{"deviceId": aID.DeviceID, "password": password}, -32602)
	remove := fields{"deviceId": bID.DeviceID, "password": wrong}
	s.reject(a, "devices.delete", remove, -32004)
	code, _ := s.matrixRequest("GET", "/_matrix/client/v3/account/whoami", bToken)
	check(code == http.StatusOK, "incorrect UIAA password revoked B")
	s.assertDevices(aToken, aID.DeviceID, bID.DeviceID)
	remove["password"] = password
	s.call(a, "devices.delete", remove, nil)
	s.revoked(bToken)
	s.assertDevices(aToken, aID.DeviceID)
	must(b.helper.Close(), "close remotely revoked B")
	b = s.helper("b")
	var restored json.RawMessage
	s.call(b, "auth.restore_session", nil, &restored)
	check(string(restored) == "null", "remotely revoked B restored a session")
	s.assertCleared(b)
	code, _ = s.matrixRequest("POST", "/_matrix/client/v3/logout", aToken)
	check(code == http.StatusOK, "remote logout did not complete before simulating a lost reply")
	s.logout(a, aToken)
	s.report["deviceDeletion"] = fields{"selfRejected": true, "wrongPasswordRejected": true, "remoteRevocation": true,
		"revokedRestoreClearedStoreAndKeychain": true, "deviceSetExact": true}
	s.report["logout"] = fields{"remoteRevocation": true, "localStoresAndKeychainCleared": true, "lostReplyRetry": true}
	passed("device revocation and native profile cleanup")
}

func (s *suite) reset(a, c *device, id, other account, user, password, wrong, token, oldKey string) {
	const backup = "/_matrix/client/v3/room_keys/version"
	accountData := "/_matrix/client/v3/user/" + id.MXID + "/account_data/m.secret_storage.default_key"
	code, oldStorage := s.matrixRequest("GET", accountData, token)
	check(code == http.StatusOK && oldStorage["key"] != nil, "missing original Secret Storage key reference")
	code, original := s.matrixRequest("GET", backup, token)
	version, ok := original["version"].(string)
	check(code == http.StatusOK && ok && version != "", "missing original server backup version")
	s.reject(a, "recovery.reset_identity", fields{"password": wrong}, -32004)
	code, retained := s.matrixRequest("GET", backup, token)
	check(code == http.StatusOK && retained["version"] == version, "wrong reset password changed backup")
	s.call(a, "recovery.reset_identity", fields{"password": password}, nil)
	s.assertDevices(token, id.DeviceID, other.DeviceID)
	code, disabled := s.matrixRequest("GET", accountData, token)
	check(code == http.StatusOK && disabled["key"] == nil, "old Secret Storage key reference remains active")
	code, deleted := s.matrixRequest("GET", backup+"/"+version, token)
	check(code == http.StatusNotFound && deleted["errcode"] == "M_NOT_FOUND", "old server backup version survived reset")
	fresh := s.authenticate(c, "login", user, password, "")
	check(fresh.VerificationState == "unverified", "fresh login after identity reset was automatically trusted")
	s.reject(c, "recovery.recover_with_key", fields{"recoveryKey": oldKey}, -32006)
	credentials := s.probe("credentials", fields{"profiles": []string{"c"}})
	s.logout(c, credentials.AccessTokens[0])
	s.report["identityReset"] = fields{"wrongPasswordPreservedBackup": true, "oldBackupDeleted": true,
		"oldSecretStorageDisabled": true, "oldRecoveryKeyRejected": true}
}

func driver() (status int) {
	defer func() {
		if result := recover(); result != nil {
			label, ok := result.(failure)
			if !ok {
				label = "unexpected verification driver failure"
			}
			fmt.Fprintln(os.Stderr, "verify-s1 driver:", label)
			status = 1
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 360*time.Second)
	defer cancel()
	s := suite{
		ctx: ctx, root: os.Getenv("EVERNET_VERIFY_ROOT"), run: os.Getenv("EVERNET_VERIFY_RUN"),
		matrix: os.Getenv("EVERNET_VERIFY_HOMESERVER"), control: os.Getenv("EVERNET_VERIFY_CONTROL_URL"),
		report: fields{},
		http: &http.Client{
			Timeout: 12 * time.Second, Transport: &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	check(len(os.Args) == 2 && strings.HasPrefix(s.run, "evernet-s1-") && filepath.IsAbs(s.root) &&
		strings.HasPrefix(s.matrix, "http://127.0.0.1:"), "isolated launcher configuration missing")
	s.remember(os.Getenv("EVERNET_VERIFY_KEYCHAIN_PASSWORD"))
	var profiles []string
	cleanup := func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		s.ctx = cleanup
		if len(profiles) > 0 {
			cleanupProfiles := profiles
			profiles = nil
			s.probe("cleanup", fields{"profiles": cleanupProfiles})
		}
	}
	defer cleanup()
	switch os.Args[1] {
	case "open":
		profiles = []string{"a", "b", "c", "revoke-a", "revoke-b", "revoke-other", logoutProfile}
		s.logoutCleanup()
		s.offlineRevocation()
		s.open()
	case "logout-fresh-host":
		s.freshLogoutHost()
	case "token":
		profiles = []string{"token"}
		var token string
		must(json.NewDecoder(io.LimitReader(os.Stdin, 8192)).Decode(&token), "read private registration token")
		check(token != "", "missing registration token")
		s.token(token)
	case "cached":
		profiles = []string{"cache-a", "cache-b"}
		s.cachedDeletion()
	default:
		panic(failure("unknown verification scenario"))
	}
	cleanup()
	s.report[os.Args[1]+"RawDiagnostics"] = s.scanStderr()
	must(json.NewEncoder(os.Stdout).Encode(s.report), "encode sanitized evidence")
	return
}

func main() {
	if len(os.Args) == 1 && os.Getenv("EVERNET_VERIFY_LOGOUT_RELAY") == "1" {
		os.Exit(logoutRelay())
	}
	os.Exit(driver())
}
