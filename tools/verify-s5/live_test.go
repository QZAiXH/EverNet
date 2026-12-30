package verifys5

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	verifyS5Production = flag.String("verify-s5-production-helper", "", "Linux production helper with Secret Service support")
	verifyS5Enabled    = flag.Bool("verify-s5", false, "run the real S5 cross-repository suite")
	verifyS5Server     = flag.String("verify-s5-server", "", "EverNet-server checkout containing deploy/docker-compose.yml")
	verifyS5Image      = flag.String("verify-s5-image", "", "immutable EverNet-server image ID or digest")
	verifyS5Entry      = flag.String("verify-s5-entry", "", "black-box matrix-entry executable for the Synapse container architecture")
	verifyS5Helper     = flag.String("verify-s5-helper", "", "precompiled evernet-matrix-helper executable")
	verifyS5EasyTier   = flag.String("verify-s5-easytier", "", "patched EasyTier no-TUN bundle")
)

type liveStack struct {
	override string
	project  string
	dir      string
	env      []string
}

// Pin the daemon for all subprocesses through stack cleanup, even if the
// selected context changes after preflight.
func requireLocalDocker(t *testing.T, ctx context.Context) error {
	t.Helper()
	host := os.Getenv("DOCKER_HOST")
	if host == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		cmd := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("cannot resolve Docker context endpoint: %w", err)
		}
		host = strings.TrimSuffix(string(out), "\n")
	}
	if !strings.HasPrefix(host, "unix:///") || host == "unix:///" || strings.ContainsAny(host, "\r\n\x00") {
		return fmt.Errorf("effective Docker endpoint must use a local Unix socket (check DOCKER_CONTEXT and DOCKER_HOST)")
	}
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", host)
	if err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").Run(); err != nil {
		return fmt.Errorf("local docker info failed: %w", err)
	}
	return nil
}

func TestS5a(t *testing.T) {
	if !*verifyS5Enabled {
		t.Skip("enable with -args -verify-s5 and supply the server, image, entry, helper, production-helper and easytier flags")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	if err := requireLocalDocker(t, ctx); err != nil {
		t.Fatal("real S5 preflight: " + err.Error())
	}
	if err := validateLiveInputs(*verifyS5Server, *verifyS5Entry, *verifyS5Helper, *verifyS5Image); err != nil {
		t.Fatal("real S5 preflight: " + err.Error())
	}
	serverDir, err := filepath.Abs(*verifyS5Server)
	if err != nil {
		t.Fatal(err)
	}
	composeFile := filepath.Join(serverDir, "deploy", "docker-compose.yml")
	if _, err := os.Stat(composeFile); err != nil {
		t.Fatalf("EverNet-server deployment missing %s: %v", composeFile, err)
	}
	if err := validateEasyTierBundle(*verifyS5EasyTier); err != nil {
		t.Fatal(err)
	}
	seed, err := randomPermitSeed()
	if err != nil {
		t.Fatal(err)
	}
	entry, err := filepath.Abs(*verifyS5Entry)
	if err != nil {
		t.Fatal(err)
	}
	stack := newLiveStack(serverDir, entry, seed)
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s5."+randomHex(12))
	root := vaultRoot(t)
	probe := startHelper(t, "preflight")
	require(t, "stop preflight Helper", probe.Close())
	// Each scenario registers fresh accounts through the same loopback IP.
	dir := t.TempDir()
	config, err := os.ReadFile(filepath.Join(serverDir, "deploy/synapse/homeserver.yaml"))
	require(t, "read Synapse config", err)
	path := filepath.Join(dir, "homeserver.yaml")
	config = fmt.Appendf(config, `
rc_registration: {per_second: 100, burst_count: 100}
registration_shared_secret: "%s"
rc_login:
  address: {per_second: 100, burst_count: 100}
  account: {per_second: 100, burst_count: 100}
`, randomHex(32))
	require(t, "write isolated Synapse config", os.WriteFile(path, config, 0644))
	stack.override = filepath.Join(dir, "compose.json")
	override, err := json.Marshal(map[string]any{"services": map[string]any{"synapse": map[string]any{"volumes": []string{path + ":/etc/evernet/synapse/homeserver.yaml:ro"}}}})
	require(t, "encode override", err)
	require(t, "write override", os.WriteFile(stack.override, override, 0600))
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cleanupCancel()
		if err := stack.down(cleanupCtx); err != nil {
			t.Errorf("S5 stack cleanup: %v", err)
		}
		if err := inspectComposeResources(cleanupCtx, stack.project); err != nil {
			t.Errorf("S5 cleanup proof: %v", err)
		} else {
			t.Log("S5 cleanup: containers=0 networks=0 volumes=0")
		}
	})
	listener := mustListen(t)
	origin := "https://" + listener.Addr().String()
	stack.env = append(stack.env, "EVERNET_S2_ORIGIN="+origin, "EVERNET_MATRIX_ENTRY_KEY="+randomHex(32), "EVERNET_CONTROL_PLANE_IMAGE="+*verifyS5Image, "EVERNET_S2_SYNAPSE_TOKEN=")
	if err := stack.up(ctx, "postgres", "synapse"); err != nil {
		t.Fatal(err)
	}
	if err := stack.assertPostgres19(ctx); err != nil {
		t.Fatal(err)
	}
	matrix := stack.endpoint(t, ctx, "synapse", "8008")
	deletion, desktopMatrix := matrixProxy(t, matrix)
	admin := stack.adminToken(t, ctx, matrix)
	signout := stack.observeSignout(t)
	stack.env = append(stack.env, "EVERNET_SYNAPSE_ADMIN_URL=http://synapse:18081", "EVERNET_SYNAPSE_ADMIN_TOKEN="+admin, "EVERNET_S2_SYNAPSE_TOKEN="+readerToken(t, ctx, matrix), "EVERNET_DEFAULT_HOMESERVER_URL="+desktopMatrix)
	if err := stack.up(ctx, "control-plane"); err != nil {
		t.Fatal(err)
	}
	control := stack.endpoint(t, ctx, "control-plane", "8080")
	require(t, "control-plane health check", checkControlPlane(ctx, control))

	outage := startProxy(t, listener, control, deletion)
	f := &fixture{
		signout: signout, deletion: deletion, outage: outage,
		stack: stack, matrix: matrix, root: root, origin: origin,
		key:     ed25519.NewKeyFromSeed(seed),
		samples: vaultSamples(t, os.Getenv("EVERNET_VERIFY_VAULT_KEY")),
	}
	t.Run("lifecycle", lifecycle)
	t.Run("logout_all", f.logoutAll)
	t.Run("recovery", f.recovery)
	t.Run("sources", f.sources)
	t.Run("freeze", f.freeze)
	t.Run("fail_closed_30s", f.failClosed)
	t.Run("space_remove", func(t *testing.T) { f.departure(t, true) })
	t.Run("space_leave", func(t *testing.T) { f.departure(t, false) })
	t.Run("restart_exit", func(t *testing.T) { f.restart(t, false) })
	t.Run("restart_crash", func(t *testing.T) { f.restart(t, true) })
	t.Run("diagnostics", f.diagnostics)
	require(t, "audit stopped profiles", scanPlaintext(root, f.samples))
}

type fixture struct {
	signout              *signoutObserver
	deletion             *deleteFault
	stack                *liveStack
	matrix, root, origin string
	key                  ed25519.PrivateKey
	outage               *feedOutage
	samples              [][]byte
}

func (s *liveStack) endpoint(t *testing.T, ctx context.Context, service, port string) string {
	out, err := s.compose(ctx, "port", service, port)
	addr := strings.TrimSpace(string(out))
	host, _, splitErr := net.SplitHostPort(addr)
	if err != nil || splitErr != nil || host != "127.0.0.1" {
		t.Fatalf("missing loopback port for %s", service)
	}
	return "http://" + addr
}

func readerToken(t *testing.T, ctx context.Context, matrix string) string {
	body := map[string]any{"username": "reader" + randomHex(8), "password": randomHex(24)}
	for i := 0; i < 2; i++ {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, "POST", matrix+"/_matrix/client/v3/register", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var r struct {
			Token   string `json:"access_token"`
			Session string
		}
		err = json.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if err == nil && resp.StatusCode == 200 && r.Token != "" {
			return r.Token
		}
		if err != nil || resp.StatusCode != 401 || r.Session == "" {
			t.Fatalf("Synapse reader registration HTTP %d", resp.StatusCode)
		}
		body["auth"] = map[string]string{"type": "m.login.dummy", "session": r.Session}
	}
	t.Fatal("missing Synapse reader token")
	return ""
}

func startProxy(t *testing.T, l net.Listener, upstream string, deletion *deleteFault) *feedOutage {
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",x509usefallbackroots=1")
	cert, err := serverCertificate()
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(upstream)
	require(t, "parse control URL", err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode == 200 && resp.Request.Method == "DELETE" && resp.Request.URL.Path == "/v1/s2/devices/"+text(deletion.device.Load().(string)) {
			deletion.revocations.Add(1)
		}
		return nil
	}
	fault := &feedOutage{}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fault.block(r) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(tls.NewListener(l, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}))
	}()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		if err := <-done; err != http.ErrServerClosed {
			t.Error(err)
		}
	})
	return fault
}

// Let one final signed pull through and interrupt all subsequent revocation
// traffic for the provider alone. The visitor and other APIs stay online.
type feedOutage struct {
	mu       sync.Mutex
	provider string
	started  chan time.Time
}

func (o *feedOutage) block(r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/v1/s5/revocations") {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider == "" || !strings.HasPrefix(r.Header.Get("Authorization"), o.provider) {
		return false
	}
	if o.started != nil {
		if r.URL.Path == "/v1/s5/revocations" {
			o.started <- time.Now()
			o.started = nil
		}
		return false
	}
	return true
}

func (o *feedOutage) arm(t *testing.T, owner *chatDevice, ch chan time.Time) {
	o.mu.Lock()
	o.provider = "EverNet-S2 " + text(owner.MXID) + "." + text(owner.Device) + "."
	o.started = ch
	o.mu.Unlock()
	t.Cleanup(o.resume)
}

func (o *feedOutage) interrupt(t *testing.T, owner *chatDevice) time.Time {
	ch := make(chan time.Time, 1)
	o.arm(t, owner, ch)
	select {
	case at := <-ch:
		return at
	case <-time.After(20 * time.Second):
		t.Fatal("missing signed refresh")
	}
	return time.Time{}
}

func (o *feedOutage) resume() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.provider = ""
	o.started = nil
}

func newLiveStack(serverDir, entry string, seed []byte) *liveStack {
	digest := sha256.Sum256(seed)
	project := "evernet-s5-" + hex.EncodeToString(digest[:6])
	env := usePermitSeed(os.Environ(), seed)
	// Keep the fixture on its own database even when the host uses external PostgreSQL.
	env = append(env, "COMPOSE_PROFILES=bundled-db", "EVERNET_DATABASE_URL=", "EVERNET_DB_CA_DIR=",
		"SYNAPSE_DB_HOST=", "SYNAPSE_DB_PORT=", "SYNAPSE_DB_NAME=", "SYNAPSE_DB_USER=",
		"SYNAPSE_DB_SSLMODE=", "SYNAPSE_DB_SSLROOTCERT=")
	env = append(env, "EVERNET_HTTP_PORT=0", "SYNAPSE_HTTP_PORT=0", "POSTGRES_PASSWORD="+randomHex(32), "SYNAPSE_DB_PASSWORD="+randomHex(32), "EVERNET_DB_PASSWORD="+randomHex(32), "EVERNET_S2_SYNAPSE_URL=http://synapse:8008", "EVERNET_MATRIX_ENTRY_BINARY="+entry, "SYNAPSE_REGISTRATION_MODE=open", "EVERNET_DEFAULT_HOMESERVER_URL=")
	return &liveStack{project: project, dir: serverDir, env: env}
}

func (s *liveStack) compose(ctx context.Context, args ...string) ([]byte, error) {
	return s.composeInput(ctx, "", args...)
}

func (s *liveStack) composeInput(ctx context.Context, input string, args ...string) ([]byte, error) {
	cmd := s.composeCommand(ctx, args...)
	cmd.Stdin = strings.NewReader(input)
	return cmd.CombinedOutput()
}

func (s *liveStack) composeCommand(ctx context.Context, args ...string) *exec.Cmd {
	base := []string{"compose", "--env-file", os.DevNull, "-p", s.project, "-f", filepath.Join(s.dir, "deploy", "docker-compose.yml"), "-f", filepath.Join(s.dir, "deploy", "docker-compose.release.yml"), "-f", s.override}
	cmd := exec.CommandContext(ctx, "docker", append(base, args...)...)
	cmd.Dir, cmd.Env = s.dir, s.env
	return cmd
}

func (s *liveStack) up(ctx context.Context, services ...string) error {
	args := append([]string{"up", "-d", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "180"}, services...)
	_, err := s.compose(ctx, args...)
	if err != nil {
		return fmt.Errorf("start isolated %v: %w", services, err)
	}
	return nil
}

func checkControlPlane(ctx context.Context, control string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, control+"/v1/health", nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected health status %s", resp.Status)
	}
	return nil
}

func (s *liveStack) assertPostgres19(ctx context.Context) error {
	out, err := s.compose(ctx, "exec", "-T", "postgres", "psql", "-U", "postgres", "-Atqc", "SHOW server_version_num")
	if err != nil {
		return fmt.Errorf("query PostgreSQL version: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if !parsePostgres19(string(out)) {
		return fmt.Errorf("expected PostgreSQL 19 server_version_num, got %q", strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *liveStack) down(ctx context.Context) error {
	out, err := s.compose(ctx, "down", "--volumes", "--remove-orphans")
	if err != nil {
		return fmt.Errorf("docker compose down: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func vaultSamples(t *testing.T, key string) [][]byte {
	t.Helper()
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 32 {
		t.Fatal("invalid fixture vault sample")
	}
	return [][]byte{[]byte(key), raw}
}
