package verifys2

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type stack struct {
	env       []string
	args      []string
	name      string
	ownsImage bool
}

func withEnv(env []string, values map[string]string) []string {
	var result []string
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if _, replaced := values[name]; !replaced {
			result = append(result, entry)
		}
	}
	for name, value := range values {
		result = append(result, name+"="+value)
	}
	return result
}

func (s *stack) docker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = s.env
	cmd.WaitDelay = 2 * time.Second
	output, err := cmd.Output()
	return strings.TrimSpace(string(output)), err
}

func (s *stack) compose(ctx context.Context, args ...string) (string, error) {
	return s.docker(ctx, append(append([]string{}, s.args...), args...)...)
}

func (s *stack) run(t *testing.T, ctx context.Context, args ...string) string {
	t.Helper()
	output, err := s.compose(ctx, args...)
	if err != nil {
		t.Fatalf("Compose %s: %v (context: %v)", args[0], err, ctx.Err())
	}
	return output
}

func (s *stack) endpoint(t *testing.T, ctx context.Context, service, port string) string {
	t.Helper()
	address := s.run(t, ctx, "port", service, port)
	host, mapped, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" || mapped == "" || mapped == "0" {
		t.Fatalf("%s must have one dynamically published loopback port", service)
	}
	return "http://" + address
}

func startStack(t *testing.T, ctx context.Context, serverDir, image, origin string) (*stack, *matrixServer) {
	t.Helper()
	deploy, err := filepath.Abs(filepath.Join(serverDir, "deploy"))
	require(t, "resolve deployment directory", err)
	s := &stack{name: "evernet-s2-" + hex.EncodeToString(randomBytes(12)), env: os.Environ(), ownsImage: image == ""}
	host := os.Getenv("DOCKER_HOST")
	if host == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		host, err = s.docker(ctx, "context", "inspect", "--format", `{{(index .Endpoints "docker").Host}}`)
		require(t, "resolve local Docker endpoint", err)
	}
	if !strings.HasPrefix(host, "unix:///") || strings.ContainsAny(host, "\r\n") {
		t.Fatal("verify-s2 requires a local Docker Unix socket")
	}
	s.env = withEnv(s.env, map[string]string{"DOCKER_HOST": host, "DOCKER_CONTEXT": ""})
	if _, err := s.docker(ctx, "info", "--format", "{{.ServerVersion}}"); err != nil {
		if failure, ok := errors.AsType[*exec.ExitError](err); ok {
			t.Fatalf("local Docker unavailable: %s", strings.TrimSpace(string(failure.Stderr)))
		}
		t.Fatalf("local Docker unavailable: %v", err)
	}
	if image != "" && !regexp.MustCompile(`^(?:[a-zA-Z0-9_./:-]+@)?sha256:[a-f0-9]{64}$`).MatchString(image) {
		t.Fatal("-verify-s2-image requires a local image ID or a repository digest")
	}
	if image == "" && os.Getenv("EVERNET_BUILD_NETRC") == "" {
		t.Fatal("source build requires EVERNET_BUILD_NETRC or -verify-s2-image")
	}
	config, err := os.ReadFile(filepath.Join(deploy, "synapse", "homeserver.yaml"))
	require(t, "read Synapse configuration", err)
	dir := t.TempDir()
	synapseConfig := filepath.Join(dir, "homeserver.yaml")
	config = append(config, []byte("\nrc_registration: {per_second: 100, burst_count: 100}\ndelete_stale_devices_after: null\n")...)
	require(t, "write isolated Synapse configuration", os.WriteFile(synapseConfig, config, 0644))
	override := map[string]any{"services": map[string]any{"synapse": map[string]any{
		"volumes": []map[string]any{{
			"type": "bind", "source": synapseConfig, "target": "/etc/evernet/synapse/homeserver.yaml", "read_only": true,
		}},
	}}}
	overrideJSON, err := json.Marshal(override)
	require(t, "encode Compose override", err)
	overridePath := filepath.Join(dir, "compose.json")
	require(t, "write Compose override", os.WriteFile(overridePath, overrideJSON, 0600))
	s.args = []string{"compose", "--env-file", os.DevNull, "-p", s.name, "-f", filepath.Join(deploy, "docker-compose.yml")}
	if image != "" {
		s.args = append(s.args, "-f", filepath.Join(deploy, "docker-compose.release.yml"))
	}
	s.args = append(s.args, "-f", overridePath)
	s.env = withEnv(s.env, map[string]string{
		"COMPOSE_PROFILES": "bundled-db", "EVERNET_DATABASE_URL": "", "EVERNET_DB_CA_DIR": "",
		"SYNAPSE_DB_HOST": "", "SYNAPSE_DB_PORT": "", "SYNAPSE_DB_NAME": "", "SYNAPSE_DB_USER": "",
		"SYNAPSE_DB_SSLMODE": "", "SYNAPSE_DB_SSLROOTCERT": "",
		"EVERNET_HTTP_PORT": "0", "SYNAPSE_HTTP_PORT": "0", "SYNAPSE_REGISTRATION_MODE": "open",
		"POSTGRES_PASSWORD": hex.EncodeToString(randomBytes(24)), "EVERNET_DB_PASSWORD": hex.EncodeToString(randomBytes(24)),
		"SYNAPSE_DB_PASSWORD": hex.EncodeToString(randomBytes(24)), "SYNAPSE_REGISTRATION_SHARED_SECRET": "",
		"EVERNET_CONTROL_PLANE_IMAGE": image, "EVERNET_DEFAULT_HOMESERVER_URL": "",
		"EVERNET_SERVER_DISPLAY_NAME": "EverNet S2 verification", "EVERNET_ACCOUNT_RECOVERY_GUIDANCE": "",
		"EVERNET_S2_ORIGIN": origin, "EVERNET_S2_SYNAPSE_URL": "http://synapse:8008",
		"EVERNET_S2_SYNAPSE_TOKEN": "", "EVERNET_S2_PERMIT_SEED": base64.RawURLEncoding.EncodeToString(randomBytes(32)),
	})
	t.Cleanup(func() { s.cleanup(t) })
	t.Logf("Compose project %s", s.name)
	s.run(t, ctx, "up", "-d", "--wait", "--wait-timeout", "120", "postgres", "synapse")
	logVersion := s.run(t, ctx, "exec", "-T", "postgres", "psql", "-U", "postgres", "-Atqc", "SHOW server_version_num")
	if !regexp.MustCompile(`^19[0-9]{4}$`).MatchString(logVersion) {
		t.Fatalf("expected PostgreSQL 19, got server_version_num %q", logVersion)
	}
	t.Logf("PostgreSQL server_version_num=%s", logVersion)
	matrix := newMatrixServer(s.endpoint(t, ctx, "synapse", "8008"))
	t.Cleanup(matrix.http.CloseIdleConnections)
	reader := matrix.register(t, ctx, "s2_reader", "READER")
	s.env = withEnv(s.env, map[string]string{
		"EVERNET_S2_SYNAPSE_TOKEN": reader.Token, "EVERNET_DEFAULT_HOMESERVER_URL": matrix.base,
	})
	switch {
	case image == "":
		s.run(t, ctx, "build", "control-plane")
		s.run(t, ctx, "up", "-d", "--no-build", "--wait", "--wait-timeout", "120", "control-plane")
	case strings.HasPrefix(image, "sha256:"):
		s.run(t, ctx, "up", "-d", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "120", "control-plane")
	default:
		s.run(t, ctx, "up", "-d", "--no-build", "--wait", "--wait-timeout", "120", "control-plane")
	}
	container := s.run(t, ctx, "ps", "-q", "control-plane")
	actual, err := s.docker(ctx, "container", "inspect", "--format", "{{.Image}}", container)
	require(t, "inspect running control-plane image", err)
	if strings.HasPrefix(image, "sha256:") && actual != image {
		t.Fatalf("running control-plane image %q differs from requested ID", actual)
	}
	t.Logf("EverNet-server image %s", actual)
	return s, matrix
}

func (s *stack) cleanup(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	passed := true
	args := []string{"down", "--volumes", "--remove-orphans"}
	if s.ownsImage {
		args = append(args, "--rmi", "local")
	}
	if _, err := s.compose(ctx, args...); err != nil {
		t.Errorf("Compose teardown for %s: %v", s.name, err)
		passed = false
	}
	for _, kind := range []string{"container", "network", "volume"} {
		args := []string{kind, "ls", "-q", "--filter", "label=com.docker.compose.project=" + s.name}
		if kind == "container" {
			args = append(args, "-a")
		}
		list, err := s.docker(ctx, args...)
		if err != nil || list != "" {
			t.Errorf("cleanup %s: remaining %s IDs %q, error %v", s.name, kind, list, err)
			passed = false
		}
	}
	if s.ownsImage {
		list, err := s.docker(ctx, "image", "ls", "-q", "--filter", "reference="+s.name+"-control-plane:latest")
		if err != nil || list != "" {
			t.Errorf("cleanup %s: remaining local image %q, error %v", s.name, list, err)
			return
		}
		t.Log("PASS project-local control-plane image removed")
	}
	if passed {
		stage(t, "Compose containers, network and volumes removed")
	}
}

func listenTCP(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require(t, "listen on loopback", err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

var controlCertificate = sync.OnceValues(func() (tls.Certificate, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	data, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		return tls.Certificate{}, err
	}
	cert, err := x509.ParseCertificate(data)
	if err != nil {
		return tls.Certificate{}, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	x509.SetFallbackRoots(roots)
	return tls.Certificate{Certificate: [][]byte{data}, PrivateKey: private, Leaf: cert}, nil
})

func trustControlTLS(t *testing.T) tls.Certificate {
	t.Helper()
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",x509usefallbackroots=1")
	cert, err := controlCertificate()
	require(t, "issue and trust isolated control-plane certificate", err)
	return cert
}

func TestControlTLSFixture(t *testing.T) {
	cert := trustControlTLS(t)
	_, err := cert.Leaf.Verify(x509.VerifyOptions{DNSName: "127.0.0.1"})
	require(t, "verify the fixture certificate for loopback", err)
	_, err = cert.Leaf.Verify(x509.VerifyOptions{DNSName: "192.0.2.1"})
	if _, ok := errors.AsType[x509.HostnameError](err); !ok {
		t.Fatalf("fixture certificate must be restricted to loopback: %v", err)
	}
}

func serveControlTLS(t *testing.T, listener net.Listener, upstream string) {
	t.Helper()
	cert := trustControlTLS(t)
	target, err := url.Parse(upstream)
	require(t, "parse control plane upstream", err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	transport := &http.Transport{
		DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, ResponseHeaderTimeout: 10 * time.Second,
	}
	proxy.Transport, proxy.FlushInterval = transport, -1
	server := &http.Server{
		Handler: proxy, ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}},
	}
	done := make(chan error, 1)
	go func() { done <- server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Errorf("close control-plane HTTPS proxy: %v", err)
		}
		transport.CloseIdleConnections()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("control-plane HTTPS proxy: %v", err)
		}
	})
}

func require(t *testing.T, step string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", step, err)
	}
}

func randomBytes(size int) []byte {
	data := make([]byte, size)
	rand.Read(data)
	return data
}

func stage(t *testing.T, name string) {
	t.Helper()
	t.Logf("PASS %s", name)
}
