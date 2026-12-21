package verifys4

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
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
	"sync/atomic"
	"testing"
	"time"
)

var (
	verifyS4Enabled  = flag.Bool("verify-s4", false, "run the real S4-0 cross-repository suite")
	verifyS4Server   = flag.String("verify-s4-server", "", "EverNet-server checkout containing deploy/docker-compose.yml")
	verifyS4Image    = flag.String("verify-s4-image", "", "immutable EverNet-server image ID or digest")
	verifyS4Entry    = flag.String("verify-s4-entry", "", "black-box matrix-entry executable for the Synapse container architecture")
	verifyS4Helper   = flag.String("verify-s4-helper", "", "precompiled evernet-matrix-helper executable")
	verifyS4EasyTier = flag.String("verify-s4-easytier", "", "patched EasyTier no-TUN bundle")
)

type liveStack struct {
	project string
	dir     string
	env     []string
}

func TestS4Live(t *testing.T) {
	if !*verifyS4Enabled {
		t.Skip("enable with -args -verify-s4 -verify-s4-server <checkout> -verify-s4-easytier <bundle>")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	if _, err := requireLocalDocker(ctx); err != nil {
		t.Fatal("real S4-0 preflight: " + err.Error())
	}
	if err := validateLiveInputs(*verifyS4Server, *verifyS4Entry, *verifyS4Helper, *verifyS4Image); err != nil {
		t.Fatal("real S4-0 preflight: " + err.Error())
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
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cleanupCancel()
		if err := stack.down(cleanupCtx); err != nil {
			t.Errorf("S4 stack cleanup: %v", err)
		}
		if err := inspectComposeResources(cleanupCtx, stack.project); err != nil {
			t.Errorf("S4 cleanup proof: %v", err)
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
	if err := stack.assertControlPlane(ctx); err != nil {
		t.Fatal(err)
	}
	startProxy(t, listener, stack.endpoint(t, ctx, "control-plane", "8080"))
	t.Run("helper_sqlcipher_restart_recovery", func(t *testing.T) {
		registerHelper(t, matrix)
		t.Fatal("S4 recovery checks pending")
	})
	t.Fatal("S4 live scenarios incomplete")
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

func startProxy(t *testing.T, l net.Listener, upstream string) *atomic.Bool {
	cert, err := serverCertificate()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",x509usefallbackroots=1")
	pool := x509.NewCertPool()
	pool.AddCert(cert.Leaf)
	x509.SetFallbackRoots(pool)
	target, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	offline := new(atomic.Bool)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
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
	return offline
}

func newLiveStack(serverDir, entry string, seed []byte) (*liveStack, error) {
	digest := sha256.Sum256(seed)
	project := "evernet-s4-" + hex.EncodeToString(digest[:6])
	env := usePermitSeed(os.Environ(), seed)
	env = append(env, "EVERNET_HTTP_PORT=0", "SYNAPSE_HTTP_PORT=0", "POSTGRES_PASSWORD="+randomHex(32), "SYNAPSE_DB_PASSWORD="+randomHex(32), "EVERNET_DB_PASSWORD="+randomHex(32), "EVERNET_S2_SYNAPSE_URL=http://synapse:8008", "EVERNET_MATRIX_ENTRY_BINARY="+entry, "SYNAPSE_REGISTRATION_MODE=open", "EVERNET_DEFAULT_HOMESERVER_URL=")
	return &liveStack{project: project, dir: serverDir, env: env}, nil
}

func (s *liveStack) compose(ctx context.Context, args ...string) ([]byte, error) {
	base := []string{"compose", "--env-file", os.DevNull, "-p", s.project, "-f", filepath.Join(s.dir, "deploy", "docker-compose.yml"), "-f", filepath.Join(s.dir, "deploy", "docker-compose.release.yml")}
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

func (s *liveStack) assertControlPlane(ctx context.Context) error {
	out, err := s.compose(ctx, "exec", "-T", "control-plane", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/v1/health")
	if err != nil {
		return fmt.Errorf("control-plane health check failed: %w: %s", err, strings.TrimSpace(string(out)))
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
