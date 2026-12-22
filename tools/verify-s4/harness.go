package verifys4

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

const (
	postgres19Pattern = `^19[0-9]{4}$`
)

var requiredStages = []string{
	"postgresql19_synapse_matrix_entry_control_plane",
	"multi_device_direct_tls13_spki_pin",
	"easytier_no_tun_ciphertext_transport",
	"partial_seeding_swarm",
	"enf1_32byte_content_hijack_rejected",
	"seeder_merkle_possession_rejected",
	"revoke_device_realtime_disconnect",
	"synapse_silent_root_rotation_disconnect",
	"control_plane_30s_fail_closed",
	"helper_sqlcipher_global_content_restart_recovery",
	"restart_initial_fail_closed",
	"raw_database_wal_cache_zero_plaintext",
}

type stageResult struct {
	Name   string
	Passed bool
	Detail string
}

func stageNames() []string { return append([]string(nil), requiredStages...) }

func requireLocalDocker(ctx context.Context) (string, error) {
	if host := os.Getenv("DOCKER_HOST"); host != "" && !strings.HasPrefix(host, "unix://") {
		return "", fmt.Errorf("DOCKER_HOST must use a local Unix socket, got %q", host)
	}
	cmd := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker info failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func requireExecutable(path, name string) error {
	if path == "" {
		return fmt.Errorf("%s path is empty", name)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s %q: %w", name, path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%s %q is a directory", name, path)
	}
	if info.Mode()&0111 == 0 {
		return fmt.Errorf("%s %q is not executable", name, path)
	}
	return nil
}

func validateEasyTierBundle(dir string) error {
	if dir == "" {
		return errors.New("-verify-s4-easytier is required for the real overlay path")
	}
	for _, name := range []string{"easytier-core", "easytier-cli", "evernet-easytier.json"} {
		if err := requireExecutable(filepath.Join(dir, name), "EasyTier "+name); err != nil {
			if name == "evernet-easytier.json" {
				if _, statErr := os.Stat(filepath.Join(dir, name)); statErr == nil {
					continue
				}
			}
			return err
		}
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "evernet-easytier.json"))
	if err != nil {
		return fmt.Errorf("read EasyTier manifest: %w", err)
	}
	if !bytes.Contains(manifest, []byte(`"version":"v2.7.1"`)) {
		return fmt.Errorf("EasyTier manifest is not the patched v2.7.1 bundle")
	}
	return nil
}

func validateLiveInputs(server, entry, helper, image string) error {
	if server == "" {
		return errors.New("-verify-s4-server is required")
	}
	if entry == "" {
		return errors.New("-verify-s4-entry is required for the black-box matrix-entry path")
	}
	if helper == "" {
		return errors.New("-verify-s4-helper is required for the real SQLCipher Helper path")
	}
	if image == "" || !regexp.MustCompile(`^(?:[A-Za-z0-9_./:-]+@)?sha256:[a-f0-9]{64}$`).MatchString(image) {
		return fmt.Errorf("-verify-s4-image must be an immutable sha256 image ID or digest, got %q", image)
	}
	if err := requireExecutable(entry, "matrix-entry"); err != nil {
		return err
	}
	if err := requireExecutable(helper, "evernet-matrix-helper"); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(server, "deploy", "docker-compose.yml")); err != nil {
		return fmt.Errorf("EverNet-server deployment missing: %w", err)
	}
	return nil
}

func usePermitSeed(env []string, seed []byte) []string {
	without := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, "EVERNET_S2_PERMIT_SEED=") {
			without = append(without, item)
		}
	}
	return append(without, "EVERNET_S2_PERMIT_SEED="+base64.RawURLEncoding.EncodeToString(seed))
}

func randomPermitSeed() ([]byte, error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	return seed, nil
}

func tls13PinnedRoundTrip(t *testing.T) {
	t.Helper()
	private, err := serverCertificate()
	if err != nil {
		t.Fatal(err)
	}
	listener := mustListen(t)
	server := &http.Server{TLSConfig: &tls.Config{Certificates: []tls.Certificate{private}, MinVersion: tls.VersionTLS13}, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ciphertext") })}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.ServeTLS(listener, "", "") }()
	leaf := private.Leaf
	pin := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	pinText := base64.RawURLEncoding.EncodeToString(pin[:])
	config, err := core.S4PinnedTLSConfig(pinText)
	if err != nil {
		t.Fatal(err)
	}
	config.ServerName = "127.0.0.1"
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: config}}
	response, err := client.Get("https://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.TLS == nil || response.TLS.Version != tls.VersionTLS13 {
		t.Fatalf("TLS version = %v", response.TLS.Version)
	}
	bad, err := core.S4PinnedTLSConfig(base64.RawURLEncoding.EncodeToString(make([]byte, sha256.Size)))
	if err != nil {
		t.Fatal(err)
	}
	badClient := &http.Client{Transport: &http.Transport{TLSClientConfig: bad}}
	if _, err = badClient.Get("https://" + listener.Addr().String()); err == nil {
		t.Fatal("wrong SPKI pin was accepted")
	}
}

func mustListen(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func serverCertificate() (tls.Certificate, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{SerialNumber: new(big.Int).SetInt64(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), DNSNames: []string{"127.0.0.1"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: private, Leaf: leaf}, nil
}

func scanPlaintext(root string, needles [][]byte) error {
	// Profile::save_session serializes MatrixSession as compact JSON.
	// Match public field names without requesting any Helper token.
	needles = append(needles, []byte(`"access_token":`), []byte(`"refresh_token":`))
	// Retain enough trailing bytes for matches split between reads.
	overlap := 0
	for _, needle := range needles {
		overlap = max(overlap, len(needle)-1)
	}
	buf := make([]byte, 64*1024+overlap)
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		kept := 0
		for {
			n, err := file.Read(buf[kept:])
			data := buf[:kept+n]
			for _, needle := range needles {
				if len(needle) > 0 && bytes.Contains(data, needle) {
					return fmt.Errorf("plaintext marker found in %s", path)
				}
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			kept = min(overlap, len(data))
			copy(buf, data[len(data)-kept:])
		}
	})
}

func inspectComposeResources(ctx context.Context, project string) error {
	for _, kind := range []string{"container", "network", "volume"} {
		args := []string{kind, "ls", "-q", "--filter", "label=com.docker.compose.project=" + project}
		if kind == "container" {
			args = append(args, "-a")
		}
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("inspect Docker %s: %w: %s", kind, err, strings.TrimSpace(string(out)))
		}
		if strings.TrimSpace(string(out)) != "" {
			return fmt.Errorf("Docker %s remain for project %s: %s", kind, project, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func processLedger(root string) (string, func() error, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", nil, err
	}
	ledger := filepath.Join(root, "processes.log")
	file, err := os.OpenFile(ledger, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return "", nil, err
	}
	var once sync.Once
	cleanup := func() error {
		var closeErr error
		once.Do(func() { closeErr = file.Close(); _ = os.Remove(ledger) })
		return closeErr
	}
	return ledger, cleanup, nil
}

func parsePostgres19(version string) bool {
	return regexp.MustCompile(postgres19Pattern).MatchString(strings.TrimSpace(version))
}

func readLines(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var lines []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

func sortedStages() []string { result := stageNames(); sort.Strings(result); return result }
