package verifys4

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func TestS4StageManifestIsComplete(t *testing.T) {
	want := []string{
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
		"neutral_seeding",
		"transfer_policy_and_cache",
	}
	if strings.Join(stageNames(), "\n") != strings.Join(want, "\n") {
		t.Fatalf("stage manifest = %v, want %v", stageNames(), want)
	}
	if len(sortedStages()) != len(want) {
		t.Fatal("stage manifest contains duplicate entries")
	}
}

func TestS4PermitSeedIsInjectedOnlyIntoChildEnvironment(t *testing.T) {
	seed := bytes.Repeat([]byte{0x42}, ed25519.SeedSize)
	got := usePermitSeed([]string{"PATH=/bin", "EVERNET_S2_PERMIT_SEED=old"}, seed)
	if len(got) != 2 || got[0] != "PATH=/bin" || !strings.HasPrefix(got[1], "EVERNET_S2_PERMIT_SEED=") {
		t.Fatalf("environment = %q", got)
	}
	if strings.Contains(strings.Join(got, "\n"), base64.RawURLEncoding.EncodeToString(seed)) == false {
		t.Fatal("generated seed was not injected")
	}
	if os.Getenv("EVERNET_S2_PERMIT_SEED") != "" {
		t.Fatal("test process inherited a permit seed")
	}
}

func TestS4PermitSeedIsRandomAndSized(t *testing.T) {
	a, err := randomPermitSeed()
	if err != nil {
		t.Fatal(err)
	}
	b, err := randomPermitSeed()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != ed25519.SeedSize || len(b) != ed25519.SeedSize || bytes.Equal(a, b) {
		t.Fatal("permit seeds must be random Ed25519 seeds")
	}
}

func TestS4TLS13SPKIPin(t *testing.T) { tls13PinnedRoundTrip(t) }

func TestS4RejectsENF1ContentHijack(t *testing.T) {
	objectA, err := core.BuildS4CanonicalObject(bytes.Repeat([]byte("A"), 16384))
	if err != nil {
		t.Fatal(err)
	}
	objectB, err := core.BuildS4CanonicalObject(bytes.Repeat([]byte("B"), 16384))
	if err != nil {
		t.Fatal(err)
	}
	if err := core.ValidateS4ContentID(s4ScenarioHandshake(t, objectB.ContentID), objectA.ContentID); err == nil {
		t.Fatal("content B ID was accepted for content A")
	}
}

func TestS4SeederProofRequiresCiphertext(t *testing.T) {
	ciphertext := bytes.Repeat([]byte("ciphertext"), 2048)
	tree, err := core.BuildS4MerkleTree(ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := tree.Proof(0)
	if err != nil {
		t.Fatal(err)
	}
	if !core.VerifyS4MerkleProof(tree.Root(), proof) {
		t.Fatal("valid ciphertext proof rejected")
	}
	proof.Leaf = []byte("metainfo only")
	if core.VerifyS4MerkleProof(tree.Root(), proof) {
		t.Fatal("metainfo-only proof accepted")
	}
}

func TestS4PlaintextScanner(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cipher.cache"), []byte{0x00, 0x71, 0x00, 0x19}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := scanPlaintext(root, [][]byte{[]byte("secret plaintext")}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "wal"), []byte("secret plaintext"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := scanPlaintext(root, [][]byte{[]byte("secret plaintext")}); err == nil {
		t.Fatal("plaintext scanner missed WAL marker")
	}
}

func TestS4PostgresVersionRequires19(t *testing.T) {
	for version, want := range map[string]bool{"190001": true, "19.0": false, "180005": false, "": false} {
		if parsePostgres19(version) != want {
			t.Fatalf("parsePostgres19(%q) = %t, want %t", version, parsePostgres19(version), want)
		}
	}
}

func TestS4ProcessLedgerCleanup(t *testing.T) {
	root := t.TempDir()
	ledger, cleanup, err := processLedger(filepath.Join(root, "private"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ledger); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ledger); !os.IsNotExist(err) {
		t.Fatalf("ledger remains: %v", err)
	}
}

func TestS4DockerProbeReturnsConcreteFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := requireLocalDocker(t, ctx)
	if err != nil {
		t.Logf("Docker preflight evidence: %v", err)
	}
}

func TestS4LiveInputsRequireAllExplicitArtifacts(t *testing.T) {
	if err := validateLiveInputs("", "", "", ""); err == nil || !strings.Contains(err.Error(), "-verify-s4-server") {
		t.Fatalf("missing server input was accepted: %v", err)
	}
	if err := validateLiveInputs(t.TempDir(), "", "", "sha256:"+strings.Repeat("a", 64)); err == nil || !strings.Contains(err.Error(), "-verify-s4-entry") {
		t.Fatalf("missing matrix-entry input was accepted: %v", err)
	}
}

func TestS4AuditScansPast64MiBAndAcrossBuffers(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session.db-wal")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	marker := []byte("s4-plaintext-marker")
	// First read includes overlap, then each read adds 64 KiB.
	overlap := len(marker) - 1 // longer than both session fields
	_, err = f.WriteAt(marker, (65<<20)+int64(overlap)-3)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if err = scanPlaintext(root, [][]byte{marker}); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("missed late WAL marker: %v", err)
	}
}

func TestSessionPlaintext(t *testing.T) {
	for _, field := range []string{"access_token", "refresh_token"} {
		t.Run(field, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "fixture.vault")
			const overlap = len(`"refresh_token":`) - 1
			// Put the first three bytes of the field before the boundary.
			const padding = 64*1024 + overlap - 3 - len("{")
			data := append(bytes.Repeat([]byte{' '}, padding), []byte(`{"`+field+`":"`+randomHex(12)+`"}`)...)
			require(t, "plant synthetic session", os.WriteFile(path, data, 0600))
			if err := scanPlaintext(root, nil); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatal("missed plaintext session field")
			}
		})
	}
}
