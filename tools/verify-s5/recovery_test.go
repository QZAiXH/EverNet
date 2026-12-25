package verifys5

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
	core "github.com/QZAiXH/EverNet/core/go"
)

func (s *liveStack) adminToken(t *testing.T, ctx context.Context, matrix string) string {
	password := randomHex(24)
	_, err := s.composeInput(ctx, password+"\n", "exec", "-T", "synapse", "register_new_matrix_user", "-c", "/etc/evernet/synapse/homeserver.yaml", "-u", "operator", "--admin", "--password-file", "/dev/stdin", "http://127.0.0.1:8008")
	require(t, "provision isolated operator", err)
	body, err := json.Marshal(map[string]any{"type": "m.login.password", "identifier": map[string]string{"type": "m.id.user", "user": "operator"}, "password": password})
	require(t, "login body", err)
	req, err := http.NewRequestWithContext(ctx, "POST", matrix+"/_matrix/client/v3/login", bytes.NewReader(body))
	require(t, "operator request", err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	require(t, "operator login", err)
	defer resp.Body.Close()
	var login struct {
		Token string `json:"access_token"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&login) != nil || login.Token == "" {
		t.Fatalf("operator login HTTP %d", resp.StatusCode)
	}
	return login.Token
}

func (s *liveStack) admin(t *testing.T, command string, args ...string) []byte {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, err := s.compose(ctx, append([]string{"exec", "-T", "control-plane", "/app/server", command, "-conf", "/app/config.yaml"}, args...)...)
	require(t, command, err)
	return out
}

// Allow password challenges (empty device list) through. Interrupt only
// the final Matrix deletion while the control plane stays reachable.
type deleteFault struct {
	device      atomic.Value
	armed, hit  atomic.Bool
	revocations atomic.Int32
	retry       atomic.Bool
}

func matrixProxy(t *testing.T, matrix string) (*deleteFault, string) {
	target, err := url.Parse(matrix)
	require(t, "Matrix URL", err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	fault := new(deleteFault)
	fault.device.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/delete_devices") {
			body, err := io.ReadAll(r.Body)
			r.Body.Close()
			var request struct{ Devices []string }
			if err != nil || json.Unmarshal(body, &request) != nil {
				w.WriteHeader(400)
				return
			}
			if slices.Equal(request.Devices, []string{fault.device.Load().(string)}) {
				if !fault.armed.Load() {
					fault.retry.Store(true)
				} else {
					fault.hit.Store(fault.revocations.Load() == 1)
					w.WriteHeader(http.StatusBadGateway)
					return
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return fault, srv.URL
}

func (f *fixture) desktop(t *testing.T) *bootstrap.BootstrapBridge {
	profile := "desktop" + randomHex(6)
	t.Setenv("EVERNET_DATA_DIR", filepath.Join(f.root, profile))
	t.Setenv("EVERNET_PROFILE_ID", profile)
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s5."+profile)
	t.Setenv("EVERNET_CONTROL_PLANE_URL", f.origin)
	b, stop := bootstrap.Start(t.Context(), *verifyS5Helper)
	t.Cleanup(stop)
	awaitChat(t, "desktop ready", func() bool {
		snapshot := b.GetSnapshot()
		return snapshot.SessionState == "ready" && snapshot.Service == core.StatusHealthy
	})
	return b
}

func (f *fixture) issueToken(t *testing.T, d *chatDevice) string {
	out := f.stack.admin(t, "issue-login-recovery", "-mxid", d.MXID)
	var issue struct {
		RecoveryToken string
		ExpiresAt     time.Time
	}
	for line := range bytes.Lines(out) {
		if json.Unmarshal(line, &issue) == nil && issue.RecoveryToken != "" {
			break
		}
	}
	if issue.RecoveryToken == "" || !issue.ExpiresAt.After(time.Now()) {
		t.Fatal("missing active recovery token")
	}
	f.samples = append(f.samples, []byte(issue.RecoveryToken))
	return issue.RecoveryToken
}

func (f *fixture) resetPassword(t *testing.T, d *chatDevice, logout bool) string {
	password := randomHex(24)
	f.samples = append(f.samples, []byte(password))
	client, err := core.NewControlPlaneClient(f.origin, 20*time.Second)
	require(t, "login recovery client", err)
	defer client.Close()
	if !logout {
		// Advance only the isolated token's timestamps, preserving its lifetime.
		expired := f.issueToken(t, d)
		query := "UPDATE login_recovery_tokens SET issued_at=issued_at-interval '1 hour', expires_at=expires_at-interval '1 hour' WHERE id='" + digest([]byte(expired)) + "'"
		result, err := f.stack.compose(t.Context(), "exec", "-T", "postgres", "psql", "-U", "postgres", "-d", "evernet", "-Atc", query)
		require(t, "age isolated recovery token", err)
		if strings.TrimSpace(string(result)) != "UPDATE 1" {
			t.Fatal("missing recovery token fixture")
		}
		if !errors.Is(client.ResetLoginPassword(t.Context(), d.MXID, expired, password, false), core.ErrLoginRecoveryInvalid) {
			t.Fatal("expired token not rejected")
		}
	}
	token := f.issueToken(t, d)
	reset := func(id string) error {
		return client.ResetLoginPassword(t.Context(), id, token, password, logout)
	}
	if !errors.Is(reset("@other:evernet.localhost"), core.ErrLoginRecoveryInvalid) {
		t.Fatal("wrong account not rejected")
	}
	if logout {
		result := make(chan error, 1)
		go func() { result <- reset(d.MXID) }()
		// Always unblock the proxy on an assertion failure so another
		// scenario can use the isolated admin endpoint.
		released := false
		defer func() {
			if !released {
				if err := f.signout.release(); err != nil {
					t.Error(err)
				}
			}
		}()
		select {
		case <-f.signout.pending:
		case err := <-result:
			t.Fatalf("reset completed before Matrix ordering check: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("missing Matrix password reset")
		}
		// The admin request is still blocked before matrix-entry.
		_, err = d.client.ListSpaces(t.Context())
		if failure, ok := errors.AsType[*core.HTTPError](err); !ok || failure.Reason != "REASON_DEVICE_REVOKED" {
			t.Fatal("device still authorized when Matrix sign-out began")
		}
		var devices []bootstrap.DeviceInfo
		require(t, "Matrix session before sign-out", d.helper.Call(t.Context(), "devices.list", nil, &devices))
		if !slices.ContainsFunc(devices, func(info bootstrap.DeviceInfo) bool { return info.DeviceID == d.Device }) {
			t.Fatal("Matrix session ended before sign-out")
		}
		require(t, "release Matrix sign-out", f.signout.release())
		released = true
		require(t, "consume global sign-out token", <-result)
	} else {
		require(t, "consume recovery token", reset(d.MXID))
	}
	if !errors.Is(reset(d.MXID), core.ErrLoginRecoveryInvalid) {
		t.Fatal("token replay not rejected")
	}
	return password
}

func (f *fixture) recovery(t *testing.T) {
	d, owner := f.device(t), f.device(t)
	d.verify(t, owner)
	owner.verify(t, d)
	require(t, "retain ciphertext", d.files.SetS4TransferPolicy(t.Context(), core.S4TransferPolicy{CacheQuotaBytes: 64 << 20}))
	space := privateSpace(t, owner, d)
	data := f.markedWave(256 << 10)
	card := publishPrivate(t, owner, core.S4PrivateFileTarget{Kind: "space_file", SpaceID: space}, data)
	file := approve(t, owner, d, card, data)
	service := publishService(t, owner, false)
	active := service.connect(t, d, "")
	mesh := openMesh(t, d, service)
	flow := mesh.connect(t, active)
	key := func(method string) string {
		var ticket struct{ RevealToken string }
		require(t, method, d.helper.Call(t.Context(), method, nil, &ticket))
		var claim struct{ RecoveryKey string }
		require(t, "claim recovery key", d.helper.Call(t.Context(), "recovery.claim_one_time_key", map[string]string{"revealToken": ticket.RevealToken}, &claim))
		if claim.RecoveryKey == "" {
			t.Fatal("empty recovery key")
		}
		f.samples = append(f.samples, []byte(ticket.RevealToken), []byte(claim.RecoveryKey))
		return claim.RecoveryKey
	}
	old := key("recovery.setup")
	password := f.resetPassword(t, d, false)
	active.alive(t)
	current := key("recovery.reset_key")
	if current == old {
		t.Fatal("key did not rotate")
	}
	reg, err := d.client.RegisterDevice(t.Context())
	require(t, "refresh after rotation", err)
	if reg.GetDevice().GetDeviceRef() != d.ref {
		t.Fatal("rotation changed device trust")
	}
	active.alive(t)
	b := f.desktop(t)
	user, _, _ := strings.Cut(strings.TrimPrefix(d.MXID, "@"), ":")
	account, err := b.SignIn(user, password)
	require(t, "fresh password login", err)
	if account.VerificationState != "unverified" || account.DeviceID == d.Device || account.MXID != d.MXID {
		t.Fatal("expected new unverified device")
	}
	if _, err = b.RecoverWithKey(old); err == nil {
		t.Fatal("old key accepted")
	}
	account, err = b.RecoverWithKey(current)
	require(t, "recover new installation", err)
	if account.VerificationState != "verified" {
		t.Fatal("identity not recovered")
	}
	registration := b.RegisterS2Device()
	if !registration.OK || registration.Value == nil || registration.Value.DeviceRef == "" || registration.Value.DeviceRef == d.ref {
		t.Fatalf("new registration: %s", registration.Reason)
	}
	if result := b.ConnectService(active.grant); result.OK || result.Reason != "REASON_NOT_FOUND" {
		t.Fatalf("fresh device grant isolation: %s", result.Reason)
	}
	active.alive(t)
	file.alive(t)
	flow.alive(t)
	if b.GetHostState().AutoUpload {
		t.Fatal("automatic diagnostic upload enabled by default")
	}
	awaitChat(t, "desktop session", func() bool { return b.GetSnapshot().SessionGeneration != 0 })
	query := fmt.Appendf(nil, `{"session_generation":%d,"resource_ref":%q}`, b.GetSnapshot().SessionGeneration, file.grant.ResourceRef)
	grants := b.ListFileGrants(query)
	if !grants.OK || grants.Value == nil {
		t.Fatalf("fresh file grant listing: %s", grants.Reason)
	}
	page, ok := (*grants.Value).(core.S3Page[core.S4FileGrant])
	if !ok || len(page.Items) != 0 || page.NextCursor != nil {
		t.Fatal("fresh installation inherited private file access")
	}
	scope := fmt.Appendf(nil, `{"session_generation":%d}`, b.GetSnapshot().SessionGeneration)
	receipt := b.UploadDiagnosticBundle(scope)
	if !receipt.OK || receipt.Value == nil {
		t.Fatalf("desktop upload: %s", receipt.Reason)
	}
	stored := f.stack.storedBundle(t, d.MXID, *receipt.Value)
	samples := append([][]byte{[]byte(d.MXID), []byte(d.Device), []byte(account.DeviceID)}, f.samples...)
	require(t, "scan desktop upload", scanBundle(stored, samples))

	checkSeederRevoked := f.contributingDevice(t, owner, d, file, card)
	f.deletion.device.Store(d.Device)
	f.deletion.armed.Store(true)
	_, err = b.DeleteDevice(d.Device, password)
	f.deletion.armed.Store(false)
	if err == nil || !f.deletion.hit.Load() || !slices.Contains(b.GetSnapshot().PendingMatrixSignOuts, d.Device) {
		t.Fatalf("missing pending Matrix retry: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	active.cut(t, deadline)
	expectClose(t, file.peer, deadline)
	expectPreviewClosed(t, file.preview, deadline)
	// Device revocation ends the entire subscription, including DNS.
	select {
	case <-mesh.Done():
	case <-time.After(time.Until(deadline)):
		t.Fatal("revoked device retained mesh")
	}
	if mesh.DNSAvailable() {
		t.Fatal("revoked device retained split DNS")
	}
	if _, ok := mesh.Lookup(flow.stream.source); ok {
		t.Fatal("revoked device retained mapping")
	}
	_, err = d.client.EnsureRegistered(t.Context())
	if failure, ok := errors.AsType[*core.HTTPError](err); !ok || failure.Reason != "REASON_DEVICE_REVOKED" {
		t.Fatal("expected revoked registration")
	}
	present := func(devices []bootstrap.DeviceInfo) bool {
		return slices.ContainsFunc(devices, func(info bootstrap.DeviceInfo) bool { return info.DeviceID == d.Device })
	}
	devices, err := b.ListDevices()
	require(t, "pending devices", err)
	if !present(devices) {
		t.Fatal("Matrix deletion bypassed outage")
	}
	checkSeederRevoked()
	devices, err = b.RetryDeviceSignOut(d.Device)
	if err != nil {
		// Synapse can require fresh password confirmation on the retry.
		if !f.deletion.retry.Load() || !strings.Contains(err.Error(), "重新验证") {
			t.Fatal("retry did not reach Matrix password challenge")
		}
		devices, err = b.DeleteDevice(d.Device, password)
	}
	require(t, "retry Matrix deletion", err)
	if !f.deletion.retry.Load() || f.deletion.revocations.Load() != 1 || present(devices) || len(b.GetSnapshot().PendingMatrixSignOuts) != 0 {
		t.Fatal("device deletion incomplete")
	}
	active.denied(t)
}

func (f *fixture) logoutAll(t *testing.T) {
	d, owner := f.device(t), f.device(t)
	active := publishService(t, owner, false).connect(t, d, "")
	require(t, "list devices before reset", d.helper.Call(t.Context(), "devices.list", nil, &[]bootstrap.DeviceInfo{}))
	password := f.resetPassword(t, d, true)
	active.cut(t, time.Now().Add(10*time.Second))
	b := f.desktop(t)
	user, _, _ := strings.Cut(strings.TrimPrefix(d.MXID, "@"), ":")
	account, err := b.SignIn(user, password)
	require(t, "login after global signout", err)
	devices, err := b.ListDevices()
	require(t, "list after global signout", err)
	if account.MXID != d.MXID || account.DeviceID == d.Device || len(devices) != 1 || devices[0].DeviceID != account.DeviceID {
		t.Fatal("old Matrix session survived global signout")
	}
}
