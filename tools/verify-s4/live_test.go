package verifys4

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
	verifyS4Enabled  = flag.Bool("verify-s4", false, "run the real S4 cross-repository suite")
	verifyS4Server   = flag.String("verify-s4-server", "", "EverNet-server checkout containing deploy/docker-compose.yml")
	verifyS4Image    = flag.String("verify-s4-image", "", "immutable EverNet-server image ID or digest")
	verifyS4Entry    = flag.String("verify-s4-entry", "", "black-box matrix-entry executable for the Synapse container architecture")
	verifyS4Helper   = flag.String("verify-s4-helper", "", "precompiled evernet-matrix-helper executable")
	verifyS4EasyTier = flag.String("verify-s4-easytier", "", "patched EasyTier no-TUN bundle")
)

type liveStack struct {
	control  string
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

func TestS4Live(t *testing.T) {
	if !*verifyS4Enabled {
		t.Skip("enable with -args -verify-s4 -verify-s4-server <checkout> -verify-s4-easytier <bundle>")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	if err := requireLocalDocker(t, ctx); err != nil {
		t.Fatal("real S4 preflight: " + err.Error())
	}
	if err := validateLiveInputs(*verifyS4Server, *verifyS4Entry, *verifyS4Helper, *verifyS4Image); err != nil {
		t.Fatal("real S4 preflight: " + err.Error())
	}
	serverDir, err := filepath.Abs(*verifyS4Server)
	if err != nil {
		t.Fatal(err)
	}
	composeFile := filepath.Join(serverDir, "deploy", "docker-compose.yml")
	if _, err := os.Stat(composeFile); err != nil {
		t.Fatalf("EverNet-server deployment missing %s: %v", composeFile, err)
	}
	if err := validateEasyTierBundle(*verifyS4EasyTier); err != nil {
		t.Fatal(err)
	}
	seed, err := randomPermitSeed()
	if err != nil {
		t.Fatal(err)
	}
	entry, err := filepath.Abs(*verifyS4Entry)
	if err != nil {
		t.Fatal(err)
	}
	stack, err := newLiveStack(serverDir, entry, seed)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s4."+randomHex(12))
	root := vaultRoot(t)
	probe := startHelper(t, "preflight")
	require(t, "stop preflight Helper", probe.Close())
	// Each scenario registers fresh accounts through the same loopback IP.
	dir := t.TempDir()
	config, err := os.ReadFile(filepath.Join(serverDir, "deploy/synapse/homeserver.yaml"))
	require(t, "read Synapse config", err)
	path := filepath.Join(dir, "homeserver.yaml")
	config = append(config, []byte("\nrc_registration: {per_second: 100, burst_count: 100}\n")...)
	require(t, "write isolated Synapse config", os.WriteFile(path, config, 0644))
	stack.override = filepath.Join(dir, "compose.json")
	override, err := json.Marshal(map[string]any{"services": map[string]any{"synapse": map[string]any{"volumes": []string{path + ":/etc/evernet/synapse/homeserver.yaml:ro"}}}})
	require(t, "encode override", err)
	require(t, "write override", os.WriteFile(stack.override, override, 0600))
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cleanupCancel()
		if err := stack.down(cleanupCtx); err != nil {
			t.Errorf("S4 stack cleanup: %v", err)
		}
		if err := inspectComposeResources(cleanupCtx, stack.project); err != nil {
			t.Errorf("S4 cleanup proof: %v", err)
		} else {
			t.Log("S4 cleanup: containers=0 networks=0 volumes=0")
		}
	})
	listener := mustListen(t)
	origin := "https://" + listener.Addr().String()
	stack.env = append(stack.env, "EVERNET_S2_ORIGIN="+origin, "EVERNET_MATRIX_ENTRY_KEY="+randomHex(32), "EVERNET_CONTROL_PLANE_IMAGE="+*verifyS4Image, "EVERNET_S2_SYNAPSE_TOKEN=")
	if err := stack.up(ctx, "postgres", "synapse"); err != nil {
		t.Fatal(err)
	}
	if err := stack.assertPostgres19(ctx); err != nil {
		t.Fatal(err)
	}
	matrix := stack.endpoint(t, ctx, "synapse", "8008")
	stack.env = append(stack.env, "EVERNET_S2_SYNAPSE_TOKEN="+readerToken(t, ctx, matrix), "EVERNET_DEFAULT_HOMESERVER_URL="+matrix)
	if err := stack.up(ctx, "control-plane"); err != nil {
		t.Fatal(err)
	}
	stack.control = stack.endpoint(t, ctx, "control-plane", "8080")
	if err := stack.assertControlPlane(ctx); err != nil {
		t.Fatal(err)
	}
	var cache sync.Map
	// Pin both dynamically assigned loopback ports for service recreation.
	for key, address := range map[string]string{"EVERNET_HTTP_PORT": stack.control, "SYNAPSE_HTTP_PORT": matrix} {
		_, port, err := net.SplitHostPort(strings.TrimPrefix(address, "http://"))
		require(t, "mapped port", err)
		stack.env = append(stack.env, key+"="+port)
	}
	var binding bindingFixture
	var unregister unregisterProbe
	offline := startProxy(t, listener, stack.control, &cache, &binding, &unregister)
	f := &fixture{unregister: &unregister, binding: &binding, matrix: newMatrixServer(matrix), origin: origin, key: ed25519.NewKeyFromSeed(seed), root: root, offline: offline, cacheResponses: &cache}
	f.samples = append(vaultSamples(t, os.Getenv("EVERNET_VERIFY_VAULT_KEY")), []byte(f.matrix.password))
	t.Run("direct_and_overlay_transfer", f.transfer)
	t.Run("partial_seeding_swarm", f.swarm)
	t.Run("revoke_device_and_silent_root_rotation", f.revoke)
	t.Run("fail_closed_30s", f.failClosed)
	t.Run("content_hijack_and_seeder_proof_rejected", f.invalid)
	t.Run("helper_sqlcipher_restart_recovery", f.recovery)
	t.Run("chat_seeder_endpoints", f.chatSeederEndpoints)
	for _, kind := range []string{"direct", "temporary", "space"} {
		t.Run("chat_"+kind, func(t *testing.T) { f.chatMedia(t, kind) })
	}
	t.Run("chat_sources", f.chatSources)
	for _, exit := range []string{"leave", "kick", "space_exit"} {
		t.Run("chat_"+exit, func(t *testing.T) { f.chatDeparture(t, exit) })
	}
	t.Run("private_files", f.privateFiles)
	t.Run("neutral_seeding", f.neutralSeeding)
	t.Run("transfer_policy_and_cache", f.transferPolicyAndCache)
	t.Run("zero_plaintext_disk_audit", f.audit)
	t.Run("chat_entry", func(t *testing.T) { f.chatEntry(t, stack) })
	baseEnv := stack.env
	for _, mode := range []string{"lru", "disabled"} {
		t.Run("chat_cache_"+mode, func(t *testing.T) {
			setting := "MAX_BYTES=100000"
			if mode == "disabled" {
				setting = "MAX_FILE_BYTES=0"
			}
			stack.env = append(baseEnv, "EVERNET_S4_OFFLINE_CACHE_"+setting)
			require(t, "configure cache", stack.up(ctx, "--no-deps", "control-plane"))
			require(t, "check control", stack.assertControlPlane(ctx))
			if stack.endpoint(t, ctx, "control-plane", "8080") != stack.control {
				t.Fatal("control port changed")
			}
			f.chatFallback(t, mode)
		})
	}
	require(t, "final scan of all stopped profiles", scanPlaintext(f.root, f.samples))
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

func startProxy(t *testing.T, l net.Listener, upstream string, cache *sync.Map, binding *bindingFixture, unregister *unregisterProbe) func(bool) {
	cert, err := serverCertificate()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",x509usefallbackroots=1")
	pool := x509.NewCertPool()
	pool.AddCert(cert.Leaf)
	x509.SetFallbackRoots(pool)
	target, err := url.Parse(upstream)
	require(t, "parse control URL", err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(r *http.Response) error {
		if r.StatusCode == http.StatusOK && strings.HasPrefix(r.Request.URL.Path, "/v1/s4/deviceFileEncryptionKeys/") {
			return binding.respond(r)
		}
		if id, ok := strings.CutPrefix(r.Request.URL.Path, "/v1/s4/offlineCache/"); ok {
			cache.Store(r.Request.Method+id, r.StatusCode)
		}
		if r.Request.URL.Path == "/v1/s5/revocations/snapshot" {
			data, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil {
				return err
			}
			r.Body = io.NopCloser(bytes.NewReader(data))
			var payload struct {
				SnapshotCursor string
				Batch          struct{ HeadCursor string }
			}
			if json.Unmarshal(data, &payload) == nil {
				t.Logf("GET snapshot HTTP %d snapshotCursor=%q headCursor=%q", r.StatusCode, payload.SnapshotCursor, payload.Batch.HeadCursor)
			}
		}
		return nil
	}
	var mu sync.Mutex
	connections := map[net.Conn]bool{}
	var offline bool
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		down := offline
		mu.Unlock()
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodDelete && unregister.intercept(r.URL.Path) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	srv.ConnState = func(c net.Conn, state http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		switch state {
		case http.StateNew:
			connections[c] = true
		case http.StateClosed:
			delete(connections, c)
		}
	}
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
	return func(down bool) {
		mu.Lock()
		offline = down
		var active []net.Conn
		if down {
			for c := range connections {
				active = append(active, c)
			}
		}
		mu.Unlock()
		for _, c := range active {
			c.Close()
		}
	}
}

func newLiveStack(serverDir, entry string, seed []byte) (*liveStack, error) {
	digest := sha256.Sum256(seed)
	project := "evernet-s4-" + hex.EncodeToString(digest[:6])
	env := usePermitSeed(os.Environ(), seed)
	env = append(env, "COMPOSE_PROFILES=bundled-db", "EVERNET_DATABASE_URL=", "EVERNET_DB_CA_DIR=",
		"SYNAPSE_DB_HOST=", "SYNAPSE_DB_PORT=", "SYNAPSE_DB_NAME=", "SYNAPSE_DB_USER=",
		"SYNAPSE_DB_SSLMODE=", "SYNAPSE_DB_SSLROOTCERT=")
	env = append(env, "EVERNET_HTTP_PORT=0", "SYNAPSE_HTTP_PORT=0", "POSTGRES_PASSWORD="+randomHex(32), "SYNAPSE_DB_PASSWORD="+randomHex(32), "EVERNET_DB_PASSWORD="+randomHex(32), "EVERNET_S2_SYNAPSE_URL=http://synapse:8008", "EVERNET_MATRIX_ENTRY_BINARY="+entry, "SYNAPSE_REGISTRATION_MODE=open", "EVERNET_DEFAULT_HOMESERVER_URL=")
	return &liveStack{project: project, dir: serverDir, env: env}, nil
}

func (s *liveStack) compose(ctx context.Context, args ...string) ([]byte, error) {
	base := []string{"compose", "--env-file", os.DevNull, "-p", s.project, "-f", filepath.Join(s.dir, "deploy", "docker-compose.yml"), "-f", filepath.Join(s.dir, "deploy", "docker-compose.release.yml"), "-f", s.override}
	cmd := exec.CommandContext(ctx, "docker", append(base, args...)...)
	cmd.Dir, cmd.Env = s.dir, s.env
	return cmd.CombinedOutput()
}

func (s *liveStack) up(ctx context.Context, services ...string) error {
	args := append([]string{"up", "-d", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "180"}, services...)
	_, err := s.compose(ctx, args...)
	if err != nil {
		return fmt.Errorf("start isolated %v: %w", services, err)
	}
	return nil
}

func TestControlPlaneHealth(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusFound, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					w.WriteHeader(http.StatusOK)
					return
				}
				if r.Method != http.MethodGet || r.URL.Path != "/v1/health" {
					t.Errorf("unexpected probe %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(status)
			}))
			defer server.Close()
			stack := liveStack{control: server.URL}
			if err := stack.assertControlPlane(t.Context()); (err == nil) != (status == http.StatusOK) {
				t.Fatalf("health HTTP %d: %v", status, err)
			}
		})
	}
}

func (s *liveStack) assertControlPlane(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.control+"/v1/health", nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("control-plane health check failed: %w", err)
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
