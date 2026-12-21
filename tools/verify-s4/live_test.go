package verifys4

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	if err := stack.up(ctx, composeFile, *verifyS4Image); err != nil {
		t.Fatal(err)
	}
	if err := stack.assertPostgres19(ctx); err != nil {
		t.Fatal(err)
	}
	if err := stack.assertControlPlane(ctx); err != nil {
		t.Fatal(err)
	}
	// The network actor currently cannot complete the production handshake. The
	// client branch sends file_pop before reading ServeDirect's server nonce.
	// Keep this as an explicit blocker instead of turning a Compose smoke test
	// into a false green E2E result.
	t.Fatal("S4-0 live blocker: 04b DialS4FileGateDirect does not read ServeDirect's 32-byte file_pop nonce, so a real file_pop cannot be signed before the gate proof")
}

func newLiveStack(serverDir, entry string, seed []byte) (*liveStack, error) {
	digest := sha256.Sum256(seed)
	project := "evernet-s4-" + hex.EncodeToString(digest[:6])
	env := usePermitSeed(os.Environ(), seed)
	env = append(env, "EVERNET_HTTP_PORT=0", "SYNAPSE_HTTP_PORT=0", "POSTGRES_PASSWORD="+hex.EncodeToString(seed), "SYNAPSE_DB_PASSWORD="+hex.EncodeToString(seed), "EVERNET_DB_PASSWORD="+hex.EncodeToString(seed), "EVERNET_S2_SYNAPSE_URL=http://synapse:8008", "EVERNET_MATRIX_ENTRY_BINARY="+entry, "SYNAPSE_REGISTRATION_MODE=open", "EVERNET_DEFAULT_HOMESERVER_URL=")
	return &liveStack{project: project, dir: serverDir, env: env}, nil
}

func (s *liveStack) compose(ctx context.Context, args ...string) ([]byte, error) {
	base := []string{"compose", "--env-file", os.DevNull, "-p", s.project, "-f", filepath.Join(s.dir, "deploy", "docker-compose.yml")}
	cmd := exec.CommandContext(ctx, "docker", append(base, args...)...)
	cmd.Dir, cmd.Env = s.dir, s.env
	return cmd.CombinedOutput()
}

func (s *liveStack) up(ctx context.Context, composeFile, image string) error {
	if image != "" && !strings.HasPrefix(image, "sha256:") {
		return fmt.Errorf("-verify-s4-image must be an immutable sha256 digest, got %q", image)
	}
	args := []string{"-f", filepath.Join(s.dir, "deploy", "docker-compose.release.yml"), "up", "-d", "--pull", "never", "--wait", "--wait-timeout", "180", "postgres", "synapse", "control-plane"}
	s.env = append(s.env, "EVERNET_CONTROL_PLANE_IMAGE="+image)
	out, err := s.compose(ctx, args...)
	if err != nil {
		return fmt.Errorf("start isolated PostgreSQL/Synapse stack: %w: %s", err, strings.TrimSpace(string(out)))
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
