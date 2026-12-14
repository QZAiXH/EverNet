package verifys3

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	desktopDir     = flag.String("verify-s3-desktop", "", "checkout with the S3 native bridge and built Web bundle")
	nativeRun      = flag.String("verify-s3-native-run", "^TestS3NativeWebView$", "native test or subtest pattern")
	fixtureCompile = flag.Bool("verify-s3-compile-fixtures", false, "compile frozen cross-repository fixtures without external services")
	testName       = regexp.MustCompile(`^Test[A-Za-z0-9_]+(?:/[A-Za-z0-9_]+)*$`)
)

func TestS3ServerAndLegacy(t *testing.T) {
	if !*enabled {
		t.Skip("explicitly select -verify-s3 to create isolated compatibility fixtures")
	}
	ctx := fixtureContext(t, 20*time.Minute)
	live := startStack(t, ctx, false)
	live.trackChildDocker(t)
	server, err := filepath.Abs(*serverDir)
	require(t, "resolve server source", err)
	client, err := filepath.Abs("../..")
	require(t, "resolve client source", err)
	helperPath, err := filepath.Abs(*helper)
	require(t, "resolve fixture Helper", err)

	scratch := t.TempDir()
	legacy, decoder, clientTest := buildCompatibilityFixtures(t, ctx, server, client, scratch)

	live.env["GOWORK"] = "off"
	live.env["EVERNET_TEST_DATABASE_URL"] = live.postgres
	live.env["EVERNET_TEST_MATRIX_ENTRY_URL"] = live.matrix
	live.env["EVERNET_TEST_COMPOSE_PROJECT"] = live.project
	live.env["EVERNET_TEST_LEGACY_DECODER"] = decoder
	live.env["EVERNET_TEST_S3_GO_CLIENT"] = clientTest
	live.env["EVERNET_TEST_S3_LIST_CLIENT"] = clientTest
	live.env["EVERNET_TEST_S3_HELPER"] = trackChildren(t, live.env, helperPath)
	executed := false
	t.Run("postgres_matrix", func(t *testing.T) {
		executed = true
		n1Path := postgresOverlay(t, server, client, scratch)
		tests := []string{
			"TestS3SpaceDepartureWithMatrixAndPostgres19",
			"TestS3ConcurrentOrdinaryMembership",
			"TestS3MigratesLegacyInvitesAndMemberships", "TestEntMigrationIdempotentOnPostgres19",
			"TestS2ControlPlaneWithPostgresAndSynapse",
			"TestS3HelperRecoversInterruptedSendAndRedaction", "TestS3HelperSpaceRecoversInterruptedSendAndRedaction",
			"TestS3HelperRecoversLostKeysAndRotates", "TestS3HelperSpaceRecoversLostKeysAndRotates",
		}
		pattern := "^(" + strings.Join(tests, "|") + ")$"
		for _, kind := range []string{"temporary", "associated"} {
			tests = append(tests, "TestS3ConcurrentOrdinaryMembership/"+kind)
			for _, operation := range []string{"concurrent", "self_leave", "kick"} {
				tests = append(tests, "TestS3ConcurrentOrdinaryMembership/"+kind+"/"+operation)
			}
		}
		runGo(t, ctx, server, live.env, tests, "-p", "1", "-mod=readonly", "-timeout=14m", "-overlay", n1Path,
			"./app/control-plane/internal/data", "-run", pattern)
	})
	t.Run("wire_contract", func(t *testing.T) {
		executed = true
		reusedGo(t, ctx, server, live.env, "./app/control-plane/internal/s2", []string{
			"TestS3LegacyDepartureWire", "TestS3DepartureIntentRecovery", "TestS3BoundedDepartureRecovery",
			"TestS3SpaceListsReadWholeSnapshot", "TestS3SpaceListByteLimit", "TestS3SpaceListWire", "TestS3DepartureRotatingClient",
		})
	})
	t.Run("published_entry", func(t *testing.T) {
		executed = true
		reusedGo(t, ctx, server, live.env, "./deploy/matrix-entry", []string{
			"TestPublishedMatrixEntry", "TestPrivateMatrixTrafficOnly", "TestHelperMatrixReadRoutes",
		})
	})
	t.Run("legacy_tcp", func(t *testing.T) {
		executed = true
		command := childCommand(ctx, live.env["EVERNET_S3_TEST_LAUNCHER"], decoder, "-test.run=^TestLegacyS3DepartureTCP$", "-test.v", "-test.timeout=5m",
			"-verify-s2", "-verify-s2-server", server, "-verify-s2-image", *image)
		command.Dir = legacy
		command.Env = overlayEnv(live.env)
		raw, err := command.Output()
		lines := strings.Split(string(raw), "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if err != nil || timingEvidence.MatchString(line) || scenarioEvidence.MatchString(line) {
				logChildDiagnostic(t, line)
			}
		}
		requireChildExit(t, "unchanged v0.3 TCP/REST/WS/SSE fixture", err)
		check(t, slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, "--- PASS: TestLegacyS3DepartureTCP (") }),
			"legacy TCP fixture did not execute")
		check(t, !slices.ContainsFunc(lines, func(line string) bool {
			return strings.HasPrefix(strings.TrimSpace(line), "--- SKIP:")
		}), "legacy TCP fixture skipped a selected case")
	})
	check(t, executed, "server and legacy filter selected no subtests")
}

func TestS3FixtureCompile(t *testing.T) {
	if !*fixtureCompile {
		t.Skip("explicitly select -verify-s3-compile-fixtures")
	}
	check(t, *serverDir != "", "set -verify-s3-server for compile-only fixture verification")
	ctx := fixtureContext(t, 8*time.Minute)
	server, err := filepath.Abs(*serverDir)
	require(t, "resolve server source", err)
	client, err := filepath.Abs("../..")
	require(t, "resolve client source", err)
	scratch := t.TempDir()
	buildCompatibilityFixtures(t, ctx, server, client, scratch)
	overlay := postgresOverlay(t, server, client, scratch)
	build(t, ctx, server, "test", "-mod=readonly", "-overlay", overlay, "-c", "-o",
		filepath.Join(scratch, "postgres.test"), "./app/control-plane/internal/data")
	t.Log("compiled the archived v0.3 client, signed Go fixtures and PostgreSQL integration packages")
}

func buildCompatibilityFixtures(t *testing.T, ctx context.Context, server, client, scratch string) (string, string, string) {
	t.Helper()
	legacy := filepath.Join(scratch, "legacy")
	require(t, "create legacy staging directory", os.Mkdir(legacy, 0700))
	extractLegacy(t, ctx, client, legacy)
	legacyStack := filepath.Join(legacy, "tools/verify-s2/stack_test.go")
	stageSynapseRates(t, legacyStack, legacyStack, true)
	stageGateListener(t, filepath.Join(legacy, "tools/verify-s2/transport_test.go"))
	stageLegacyTCP(t, filepath.Join(server, "app/control-plane/internal/data/testdata/s3_legacy_tcp_test.go"),
		filepath.Join(legacy, "tools/verify-s2/s3_legacy_tcp_test.go"))
	extraLegacy, err := os.ReadFile(filepath.Join(client, "tools/verify-s3/testdata/legacy_ordinary_test.go"))
	require(t, "read ordinary membership TCP fixture", err)
	require(t, "stage ordinary membership TCP fixture", os.WriteFile(filepath.Join(legacy, "tools/verify-s2/s3_ordinary_test.go"), extraLegacy, 0600))
	decoder := filepath.Join(scratch, "legacy.test")
	build(t, ctx, legacy, "test", "-mod=readonly", "-c", "-o", decoder, "./tools/verify-s2")

	overlayPath := filepath.Join(scratch, "go-overlay.json")
	replacements := map[string]string{}
	for _, file := range []string{"s3_go_lists_test.go", "s3_go_departure_test.go"} {
		replacements[filepath.Join(client, "core/go", "verify_"+file)] =
			filepath.Join(server, "app/control-plane/internal/s2/testdata", file)
	}
	overlay, err := json.Marshal(object{"Replace": replacements})
	require(t, "encode Go compatibility overlay", err)
	require(t, "write Go compatibility overlay", os.WriteFile(overlayPath, overlay, 0600))
	clientTest := filepath.Join(scratch, "client.test")
	build(t, ctx, client, "test", "-mod=readonly", "-overlay", overlayPath, "-c", "-o", clientTest, "./core/go")
	return legacy, decoder, clientTest
}

func stageSynapseRates(t *testing.T, source, destination string, legacy bool) {
	t.Helper()
	raw, err := os.ReadFile(source)
	require(t, "read child Synapse configuration", err)
	const anchor = "delete_stale_devices_after: null"
	check(t, bytes.Count(raw, []byte(anchor)) == 1, "ambiguous child Synapse configuration")
	rates := "rc_message: {per_second: 0.2, burst_count: 32}\nrc_invites: {per_user: {per_second: 0.003, burst_count: 10}}\n"
	if legacy {
		rates = strings.ReplaceAll(rates, "\n", `\n`)
	}
	require(t, "stage isolated child Synapse configuration",
		os.WriteFile(destination, bytes.Replace(raw, []byte(anchor), []byte(rates+anchor), 1), 0600))
	t.Logf("isolated child Synapse legacy=%t message burst=32 invite per_user burst=10", legacy)
}

func postgresOverlay(t *testing.T, server, client, scratch string) string {
	t.Helper()
	serverIntegration := filepath.Join(server, "app/control-plane/internal/data/s3_integration_test.go")
	integration := filepath.Join(scratch, "s3_integration_test.go")
	stageS3Postgres(t, serverIntegration, integration)
	serverHelper := filepath.Join(server, "app/control-plane/internal/data/s3_helper_test.go")
	helperFixture := filepath.Join(scratch, "s3_helper_test.go")
	stageS3Helper(t, serverHelper, helperFixture)
	synapse := filepath.Join(server, "app/control-plane/internal/data/s2_synapse_test.go")
	childConfig := filepath.Join(scratch, "s2_synapse_test.go")
	stageSynapseRates(t, synapse, childConfig, false)
	gatewayDir := filepath.Join(server, "deploy/matrix-entry")
	lockSource, err := os.ReadFile(filepath.Join(gatewayDir, "rooms.go"))
	require(t, "inspect room queue observation point", err)
	count := "lock.writers.Len()"
	if bytes.Contains(lockSource, []byte("lock.users++")) {
		count = "lock.users - 1"
	}
	observer := filepath.Join(scratch, "s3_waiters.go")
	require(t, "stage read-only room queue observer", os.WriteFile(observer, []byte(`package gateway

func S3WaitingWriters(handler Handler, room string) int {
	entry := handler.(*gateway)
	entry.locks.Lock()
	defer entry.locks.Unlock()
	lock := entry.rooms[room]
	if lock == nil {
		return 0
	}
	return `+count+`
}
`), 0600))
	overlay, err := json.Marshal(object{"Replace": map[string]string{
		filepath.Join(gatewayDir, "s3_waiters.go"):                                    observer,
		filepath.Join(server, "app/control-plane/internal/data/verify_s3_n1_test.go"): filepath.Join(client, "tools/verify-s3/testdata/n1_test.go"),
		serverIntegration: integration,
		serverHelper:      helperFixture,
		synapse:           childConfig,
	}})
	require(t, "encode isolated Matrix ordering test overlay", err)
	overlayPath := filepath.Join(scratch, "n1-overlay.json")
	require(t, "write Matrix ordering test overlay", os.WriteFile(overlayPath, overlay, 0600))
	return overlayPath
}

func stageS3Helper(t *testing.T, source, destination string) {
	t.Helper()
	raw, err := os.ReadFile(source)
	require(t, "read the existing encrypted Helper test fixture", err)
	fixture := string(raw)
	for _, change := range []struct{ from, to string }{
		{"generation any\n}", "generation any\n\tcloseFixture func()\n\tfixtureEnv []string\n}"},
		{"t.Cleanup(func() {\n\t\t_ = input.Close()", "closeFixture := sync.OnceFunc(func() {\n\t\t_ = input.Close()"},
		{"helper := &s3Helper{encode: json.NewEncoder(input), decode: json.NewDecoder(output)}",
			`t.Cleanup(func() {
		closeFixture()
		cleanup, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		proof := exec.CommandContext(cleanup, binary, "cleanup")
		proof.Env = env
		wire, err := json.Marshal(helperFields{"profiles": []string{profile}})
		if err != nil {
			t.Error("could not encode the isolated Keychain cleanup")
			return
		}
		proof.Stdin = bytes.NewReader(wire)
		if err := proof.Run(); err != nil {
			t.Error("could not verify isolated Keychain entries were removed")
		}
	})
	helper := &s3Helper{encode: json.NewEncoder(input), decode: json.NewDecoder(output), closeFixture: closeFixture, fixtureEnv: env}`},
	} {
		check(t, strings.Count(fixture, change.from) == 1, "Helper fixture no longer has a unique local probe anchor")
		fixture = strings.Replace(fixture, change.from, change.to, 1)
	}
	require(t, "stage the closable Helper fixture", os.WriteFile(destination, []byte(fixture), 0600))
}

func stageS3Postgres(t *testing.T, source, destination string) {
	t.Helper()
	raw, err := os.ReadFile(source)
	require(t, "read real PostgreSQL integration fixture", err)
	fixture := string(raw)
	for _, addition := range []struct{ after, checks string }{
		{"binding := bound.GetRoom().GetBindingId()\n\thttpFixture.ok(http.MethodPost, spacePath+\"/rooms\", owner, bind, bound)", `
	verifyS3BindingNegatives(t, matrix, httpFixture, owner, member, spacePath, room)
`},
		{`directPermit := httpFixture.permit(member, directGrant)`, `
	verifyN1Authorization(t, admin, matrix, owner, member, room, binding, membershipID,
		[]string{ownerSource, memberSource}, []string{visitorGrant, providerGrant},
		[]string{visitorPermit.PermitID, providerPermit.PermitID, directPermit.PermitID})
`},
		{"reinvite := inviteAndJoin(t, matrix, member, owner, room, binding, next)\n\tlatest := matrix.expect(http.StatusOK, http.MethodGet, s3AdmissionPath(room), \"\", owner, nil)\n\tlatestGeneration := stringField(t, latest, \"generation\")", `
	verifyLateDepartureReceipt(t, admin, matrix, control, owner, member, confirm, room, latest, confirmation)
`},
	} {
		check(t, strings.Count(fixture, addition.after) == 1, "PostgreSQL fixture no longer has a unique verification anchor")
		fixture = strings.Replace(fixture, addition.after, addition.after+addition.checks, 1)
	}
	require(t, "stage extended PostgreSQL fixture", os.WriteFile(destination, []byte(fixture), 0600))
}

var timingEvidence = regexp.MustCompile(`^\s*s3_legacy_tcp_test\.go:\d+: (` +
	`(push|pull) commit start=[0-9TZ:.+-]+ ack=[0-9TZ:.+-]+ batch=[0-9TZ:.+-]+ Gate close=[0-9TZ:.+-]+ peer close=[0-9TZ:.+-]+ cursor=\d+ scanned=\d+ head=\d+|` +
	`recovery new REST proof=[0-9TZ:.+-]+ scanned=\d+ head=\d+|` +
	`(push|pull) commit acknowledged=[0-9TZ:.+-]+ batch forwarded=[0-9TZ:.+-]+ Gate applied by peer close=[0-9TZ:.+-]+|` +
	`(push|pull) proved watermark=[0-9]+ independent stream echo=true|` +
	`recovery REST watermark=[0-9]+ denied prior Permits=[0-9]+ using fresh challenges independent stream echo=true|` +
	`last REST proof=[0-9TZ:.+-]+ hard_exp flow closed=[0-9TZ:.+-]+ all flows closed=[0-9TZ:.+-]+ invalid cursor and silent rotation disconnected)$`)

var scenarioEvidence = regexp.MustCompile(`^\s*(?:s3_(?:ordinary|legacy_tcp|integration)_test|(?:verify_s3_)?n1_test)\.go:\d+: (` +
	`N1 waiters=[12] upstream before drain=0 after drain=1 recovered sends=2 offline rotation=true|` +
	`N1 room associated=(?:true|false) operation=(?:leave|kick) space and independent streams echo=true|` +
	`N1 mode=(?:concurrent|self_leave|kick) admission HTTP=503, changed=[01] stale=[01] generations=\d+/\d+ remaining device decrypted=true former device old key=true new key=false|` +
	`N1 both room types and both member operations retained real PostgreSQL space authorization and Permit rows|` +
	`B6 own-room proof stayed usable after rejecting another room, shared creators and disabled kicking|` +
	`B7 late signed room receipt remained scoped to the original confirmed membership)$`)

func extractLegacy(t *testing.T, ctx context.Context, directory, target string) {
	t.Helper()
	command := childCommand(ctx, "git", "-C", directory, "archive", "ace14a01",
		"go.mod", "go.sum", "core/go", "protocol", "tools/verify-s2")
	stream, err := command.StdoutPipe()
	require(t, "open archive stream for frozen S2 client", err)
	require(t, "start frozen S2 archive", command.Start())
	defer func() {
		_ = stream.Close()
		if command.ProcessState == nil {
			_ = command.Wait()
		}
	}()
	archive := tar.NewReader(stream)
	for {
		file, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require(t, "read frozen S2 archive", err)
		check(t, filepath.IsLocal(file.Name), "frozen S2 archive contains a nonlocal path")
		path := filepath.Join(target, file.Name)
		switch file.Typeflag {
		case tar.TypeDir:
			require(t, "create archived S2 directory", os.MkdirAll(path, 0700))
		case tar.TypeReg:
			require(t, "create archived S2 parent", os.MkdirAll(filepath.Dir(path), 0700))
			out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			require(t, "stage immutable S2 source file", err)
			_, err = io.Copy(out, archive)
			require(t, "copy immutable S2 source file", errors.Join(err, out.Close()))
		case tar.TypeXGlobalHeader:
		default:
			t.Fatal("unexpected entry in frozen S2 archive")
		}
	}
	_, err = io.Copy(io.Discard, stream)
	require(t, "read remaining frozen S2 archive", err)
	require(t, "finish frozen S2 archive", command.Wait())
}

func stageGateListener(t *testing.T, source string) {
	t.Helper()
	input, err := os.ReadFile(source)
	require(t, "read the archived TCP test listener", err)
	fixture := string(input)
	for _, change := range []struct{ from, to string }{
		{"type dataPath struct {", "type dataPath struct {\n\tobserved *observedGateListener"},
		{"listener := listenTCP(t)\n\t\tcert, err := core.NewGateCertificate()",
			"listener := &observedGateListener{Listener: listenTCP(t)}\n\t\tpath.observed = listener\n\t\tcert, err := core.NewGateCertificate()"},
	} {
		check(t, strings.Count(fixture, change.from) == 1, "ambiguous TCP test listener observation point")
		fixture = strings.Replace(fixture, change.from, change.to, 1)
	}
	require(t, "stage TCP test listener outside the checkout", os.WriteFile(source, []byte(fixture), 0600))
}

func stageLegacyTCP(t *testing.T, source, target string) {
	t.Helper()
	input, err := os.ReadFile(source)
	require(t, "read repository compatibility fixture", err)
	fixture := string(input)
	for _, change := range []struct{ from, to string }{
		{"\"sync/atomic\"", "\"sync\"\n\t\"sync/atomic\""},
		{"eventTime *atomic.Int64", "eventTime *atomic.Int64\n\twantedPermit *atomic.Pointer[string]\n\tmatch *atomic.Uint64"},
		{"event.Reason == v1.Reason_REASON_PERMIT_REVOKED && event.PermitId != \"\"",
			"event.Reason == v1.Reason_REASON_PERMIT_REVOKED && observer.wantedPermit != nil && observer.wantedPermit.Load() != nil && event.PermitId == *observer.wantedPermit.Load()"},
		{"observer.eventTime.Store(time.Now().UnixNano())", `matched, err := strconv.ParseUint(event.Cursor, 10, 64)
			if err == nil && matched > 0 && matched <= cursor {
				observer.match.Store(matched)
				observer.eventTime.CompareAndSwap(0, time.Now().UnixNano())
			}`},
		{"var pushCursor, pullCursor atomic.Uint64", "var pushCursor, pullCursor, pushMatch, pullMatch atomic.Uint64\n\tvar issued sync.Map\n\tvar wantedPermit atomic.Pointer[string]"},
		{"switch request.URL.Path {\n\t\tcase \"/v1/s2/revocations/sse\":", `switch request.URL.Path {
		case "/v1/s2/permits":
			if request.Method == http.MethodPost {
				writer = &issuedPermitMonitor{ResponseWriter: writer, ledger: &issued}
			}
		case "/v1/s2/revocations/sse":`},
		{"eventTime: &pushed, through: &pushCursor", "eventTime: &pushed, through: &pushCursor, wantedPermit: &wantedPermit, match: &pushMatch"},
		{"eventTime: &pulled, through: &pullCursor", "eventTime: &pulled, through: &pullCursor, wantedPermit: &wantedPermit, match: &pullMatch"},
		{"flow := waitForEcho(t, ctx, proxy)", `priorFlow := test.path.observed.latest.Load()
		flow := waitForEcho(t, ctx, proxy)
		gateFlow := test.path.observed.latest.Load()
		if gateFlow == nil || gateFlow == priorFlow || gateFlow.closed.Load() != 0 {
			t.Fatal("no distinct active direct Gate flow for this Permit")
		}`},
		{
			"for _, account := range []*device{provider, visitor} {",
			"roots := make(map[string]string)\n\tfor _, account := range []*device{provider, visitor} {",
		},
		{
			"matrix.crossSign(t, ctx, account)",
			"roots[account.MXID] = matrix.crossSign(t, ctx, account)",
		},
		{
			"original := guest.proof.Load()",
			`verifyOrdinaryLegacyTCP(t, ctx, matrix, origin, id, owner, guest, roots, func() {
			require(t, "same space TCP flow after ordinary room exit", echo(flow))
			require(t, "independent TCP flow after ordinary room exit", echo(alive))
		})
		original := guest.proof.Load()
		if original == nil {
			t.Fatal("space stream did not use a signed Permit")
		}
		matched, ok := issued.Load(original.PermitHash)
		if !ok {
			t.Fatal("space stream Permit did not match the actual issuance response")
		}
		claims := matched.(v1.PermitClaims)
		pulled.Store(0)
		pushed.Store(0)
		pullMatch.Store(0)
		pushMatch.Store(0)
		wantedPermit.Store(&claims.PermitID)`,
		},
		{
			"var revokedGrant string",
			`var revokedGrant string
	var assertPriorPermit []func()`,
		},
		{
			"test.deniedWithSamePermit(proxy, guest, original)",
			`gateClose := time.Unix(0, gateFlow.closed.Load())
		cursor, scanned := pullMatch.Load(), pullCursor.Load()
		if mode == "push" {
			cursor, scanned = pushMatch.Load(), pushCursor.Load()
		}
		if cursor == 0 || cursor > scanned || gateClose.Before(delivered) || gateClose.After(closed) ||
			gateClose.After(before.Add(revocationBudget)) || claims.HardExp <= closed.Unix() {
			t.Fatal("Gate cancellation was not bounded by the selected batch and peer disconnect")
		}
		t.Logf("%s commit start=%s ack=%s batch=%s Gate close=%s peer close=%s cursor=%d scanned=%d head=%d",
			mode, before.Format(time.RFC3339Nano), ack.Format(time.RFC3339Nano), delivered.Format(time.RFC3339Nano),
			gateClose.Format(time.RFC3339Nano), closed.Format(time.RFC3339Nano), cursor, scanned, scanned)
		test.deniedWithSamePermit(proxy, guest, original)
		denied := guest.proof.Load()
		assertPriorPermit = append(assertPriorPermit, func() {
			if time.Now().Unix() >= claims.Exp {
				t.Fatal("original Permit expired before the recovered Gate was challenged")
			}
			test.deniedWithSamePermit(proxy, guest, original)
			if recovered := guest.proof.Load(); denied == nil || recovered.Nonce == denied.Nonce {
				t.Fatal("recovered Gate did not issue a new challenge for the prior Permit")
			}
		})
		require(t, "independent echo during ordinary revocation", echo(alive))
		watermark := pullCursor.Load()
		if mode == "push" {
			watermark = pushCursor.Load()
		}
		if watermark == 0 {
			t.Fatal("revocation transport did not show a nonzero complete watermark")
		}
		t.Logf("%s proved watermark=%d independent stream echo=true", mode, watermark)`,
		},
		{
			"offline.Store(false)\n\trecovered := waitForEcho(t, ctx, independent)",
			`previousWatermark := pullCursor.Load()
	resume := time.Now()
	offline.Store(false)
	eventually(t, ctx, revocationBudget, "new REST proof after complete disconnection", func() error {
		if lastPull.Load() <= resume.UnixNano() || pullCursor.Load() < previousWatermark || pullCursor.Load() < pullMatch.Load() {
			return errors.New("no fresh REST catch-up for the recovered Gate")
		}
		return nil
	})
	t.Logf("recovery new REST proof=%s scanned=%d head=%d", time.Unix(0, lastPull.Load()).Format(time.RFC3339Nano), pullCursor.Load(), pullCursor.Load())
	recovered := waitForEcho(t, ctx, independent)
	if len(assertPriorPermit) != 2 {
		t.Fatal("recovery must challenge both original Permits")
	}
	for _, deny := range assertPriorPermit {
		deny()
		require(t, "independent TCP flow after recovered Gate denied the old Permit", echo(recovered))
	}
	t.Logf("recovery REST watermark=%d denied prior Permits=%d using fresh challenges independent stream echo=true",
		pullCursor.Load(), len(assertPriorPermit))`,
		},
	} {
		check(t, strings.Count(fixture, change.from) == 1, "frozen TCP test fixture no longer contains a unique verification anchor")
		fixture = strings.Replace(fixture, change.from, change.to, 1)
	}
	require(t, "stage compatibility fixture outside the checkout", os.WriteFile(target, []byte(fixture), 0600))
}

func build(t *testing.T, ctx context.Context, directory string, args ...string) {
	t.Helper()
	command := childCommand(ctx, "go", args...)
	command.Dir = directory
	command.Env = overlayEnv(map[string]string{"GOWORK": "off"})
	wire, err := command.Output()
	if err != nil {
		for line := range strings.SplitSeq(string(wire), "\n") {
			logChildDiagnostic(t, line)
		}
		var failure *exec.ExitError
		if errors.As(err, &failure) {
			for line := range strings.SplitSeq(string(failure.Stderr), "\n") {
				logChildDiagnostic(t, line)
			}
		}
	}
	requireChildExit(t, "build pinned Go compatibility test binary", err)
}

func reusedGo(t *testing.T, ctx context.Context, directory string, env map[string]string, pkg string, tests []string) {
	t.Helper()
	runGo(t, ctx, directory, env, tests, "-p", "1", "-mod=readonly", "-timeout=10m",
		pkg, "-run", "^("+strings.Join(tests, "|")+")$")
}

func runGo(t *testing.T, ctx context.Context, directory string, env map[string]string, tests []string, args ...string) map[string]string {
	t.Helper()
	command := childCommand(ctx, "go", append([]string{"test", "-json", "-count=1", "-exec", env["EVERNET_S3_TEST_LAUNCHER"]}, args...)...)
	command.Dir = directory
	command.Env = overlayEnv(env)
	wire, err := command.StdoutPipe()
	require(t, "open child test status stream", err)
	require(t, "launch isolated child tests", command.Start())
	stop := context.AfterFunc(ctx, func() { _ = wire.Close() })
	defer stop()
	scanner := bufio.NewScanner(wire)
	scanner.Buffer(make([]byte, 4096), 8<<20)
	status := make(map[string]string)
	for scanner.Scan() {
		var event struct{ Action, Test, Output string }
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		if event.Action == "output" || event.Action == "build-output" {
			logCaseDiagnostic(t, event.Test, event.Output)
		}
		recordStatus(status, event.Test, event.Action)
	}
	scanErr := scanner.Err()
	_ = wire.Close()
	waitErr := command.Wait()
	require(t, "read child test status", scanErr)
	for _, name := range tests {
		if status[name] != "pass" {
			t.Errorf("%s did not pass (status=%q)", name, status[name])
		} else {
			t.Logf("PASS %s", name)
		}
	}
	var skipped []string
	for name, action := range status {
		if action == "skip" && !slices.Contains(tests, name) {
			skipped = append(skipped, name)
		}
	}
	sort.Strings(skipped)
	for _, name := range skipped {
		t.Errorf("selected child subtest skipped: %s", safeTestName(name))
	}
	var failure *exec.ExitError
	if errors.As(waitErr, &failure) {
		t.Errorf("child verification exited with code %d", failure.ExitCode())
	} else {
		require(t, "wait for child verification", waitErr)
	}
	return status
}

func recordStatus(status map[string]string, name, action string) {
	if name == "" || status[name] == "skip" || status[name] == "fail" {
		return
	}
	switch action {
	case "pass", "fail", "skip":
		status[name] = action
	}
}

func safeTestName(name string) string {
	if testName.MatchString(name) {
		return name
	}
	return "redacted"
}

var (
	childLocation = regexp.MustCompile(`^\s*(?:(?:\.{1,2}/)?[a-zA-Z0-9_./-]+/)?((?:verify_s3_desktop|(?:verify_s[23]|s[23]|n1|native|published|postgres|fixture|groups|direct|departure)[a-zA-Z0-9_-]*_test)\.go):(\d{1,6})(?::\d{1,6})?:[ \t]*(.*)$`)
	childReason   = regexp.MustCompile(`\bREASON_[A-Z_]{1,60}\b`)
	childHTTP     = regexp.MustCompile(`\b(?:HTTP(?: status)?|status|returned)[=: ]+([1-5][0-9]{2})\b`)
	childWant     = regexp.MustCompile(`\bwant(?: HTTP)?[=: \[]+([1-5][0-9]{2})\b`)
	childFault    = regexp.MustCompile(`\bfault command (offline|online|pause-departures|resume-departures|pause-send|wait-paused-send|resume-send|pause-message-keys|resume-message-keys)\b`)
	childMetric   = regexp.MustCompile(`\b(?:(?:count|generation|revision|session_generation|pending_members|queueRows|attempts|exit_code)"?[:=][0-9]{1,20}|phase"?[:=]"?(?:submitted|returned|held|rejected|waiting-to-submit)|state"?[:=]"?(?:registered|frozen|unregistered|sent|failed|pending|reconciling|sending|online|offline|cancelled)|(?:ok|composerDisabled)"?[:=](?:true|false))\b`)
	childFlag     = regexp.MustCompile(`"(?:composer|roomStatus|composerDisabled|authPending|frozen|rotating|mayQueue|dialog|dialogError|queueError|memberError|activeTab|recovery)":(?:true|false)|"(?:pendingRooms|trustChecks|queueRows)":\d{1,6}\b`)
	childMethod   = regexp.MustCompile(`\b(?:GetSnapshot|GetS2Registration|RegisterS2Device|ListRooms|ListSpaceRooms|ListSpaceMembers|ListSpaceDepartures|ConfirmSpaceDeparture|ListRoomMembers|InviteToRoom|ListChatOperations|SendChatOperation|RetryChatOperation|InspectContactCard|VerifyContact|CreateSpaceRoom|CreateTemporaryRoom|AcceptRoomInvite|LeaveRoom|RemoveRoomMember)\b`)
	heldCall      = regexp.MustCompile(`"method":"(` + childMethod.String() + `)"[^{}]{0,512}"phase":"held"`)
)

func waitStage(diagnostic string) string {
	label, _, _ := strings.Cut(strings.TrimPrefix(diagnostic, "timed out waiting for "), " (last:")
	for _, stage := range []struct{ label, code string }{
		{"current Web JOIN and send generation with matching active binding", "join_binding"},
		{"ordinary send blocked during rotation", "rotation"},
		{"inviter form offers only the recipient field", "invite_form"},
		{"invite selects exact current space member", "select_member"},
		{"邀请入群", "invite"}, {"operation state in the encrypted queue", "queue_state"},
		{"撰写待发消息", "compose_queued"}, {"加入发送队列", "enqueue"},
		{"form input", "input"}, {"发送消息", "send"}, {"接受邀请", "accept"},
		{"确认退群", "leave"}, {"创建关联群", "create_associated"}, {"重试登记", "reregister"},
		{"room selector reachable", "room_selector"}, {"select room workspace", "workspace"},
	} {
		if strings.Contains(label, stage.label) {
			return " stage=" + stage.code
		}
	}
	if method := childMethod.FindString(label); method != "" {
		return " stage=" + method
	}
	return ""
}

func childDiagnostic(line string) string {
	parts := childLocation.FindStringSubmatch(strings.TrimSpace(line))
	if parts == nil {
		return ""
	}
	result := parts[1] + ":" + parts[2]
	diagnostic := parts[3]
	switch {
	case strings.HasPrefix(diagnostic, "timed out waiting"):
		result += " phase=wait" + waitStage(diagnostic)
	case strings.HasPrefix(diagnostic, "isolated Keychain"):
		result += " phase=keychain"
	case strings.Contains(diagnostic, "IPC result through WKWebView"):
		result += " phase=webview_ipc"
	case strings.Contains(diagnostic, "definitive refusal"):
		result += " phase=refusal"
	}
	if reason := childReason.FindString(diagnostic); reason != "" {
		result += " reason=" + safeReason(reason)
	}
	if http := childHTTP.FindStringSubmatch(diagnostic); http != nil {
		result += " HTTP=" + http[1]
		if want := childWant.FindStringSubmatch(diagnostic); want != nil {
			result += " want=" + want[1]
		}
	}
	if fault := childFault.FindStringSubmatch(diagnostic); fault != nil {
		result += " fault=" + fault[1]
	}
	for _, metric := range childMetric.FindAllString(diagnostic, 10) {
		result += " " + strings.NewReplacer(`"`, "", ":", "=").Replace(metric)
	}
	for _, flag := range childFlag.FindAllString(diagnostic, 18) {
		result += " " + strings.NewReplacer(`"`, "", ":", "=").Replace(flag)
	}
	for _, call := range heldCall.FindAllStringSubmatch(diagnostic, 4) {
		result += " held=" + call[1]
	}
	return result
}

func logChildDiagnostic(t *testing.T, line string) {
	t.Helper()
	logCaseDiagnostic(t, "", line)
}

func logCaseDiagnostic(t *testing.T, name, line string) {
	t.Helper()
	line = strings.TrimSpace(line)
	if timingEvidence.MatchString(line) || scenarioEvidence.MatchString(line) {
		if name == "" {
			t.Log(line)
		} else {
			t.Logf("%s %s", safeTestName(name), line)
		}
	} else if diagnostic := childDiagnostic(line); diagnostic != "" {
		t.Logf("child %s %s", safeTestName(name), diagnostic)
	}
}

func requireChildExit(t *testing.T, stage string, err error) {
	t.Helper()
	if err == nil {
		return
	}
	var failure *exec.ExitError
	if errors.As(err, &failure) {
		t.Fatalf("%s exited with code %s", stage, strconv.Itoa(failure.ExitCode()))
	}
	require(t, stage, err)
}

func TestS3ChildDiagnostic(t *testing.T) {
	status := make(map[string]string)
	const unusual = "TestSelected/mixed+#01"
	recordStatus(status, unusual, "skip")
	recordStatus(status, unusual, "pass")
	check(t, status[unusual] == "skip" && safeTestName(unusual) == "redacted", "unsafe names must not suppress a skip")
	const success = "   verify_s3_n1_test.go:267: N1 mode=kick admission HTTP=503, changed=1 stale=0 generations=3/4 remaining device decrypted=true former device old key=true new key=false\r\n"
	check(t, scenarioEvidence.MatchString(strings.TrimSpace(success)) && !scenarioEvidence.MatchString(strings.TrimSpace(success)+" private-value"),
		"N1 success lost its full evidence or retained an unapproved suffix")
	const timing = "  s3_legacy_tcp_test.go:385: pull commit start=12:00:01 ack=12:00:02 batch=12:00:03 Gate close=12:00:04 peer close=12:00:05 cursor=17 scanned=19 head=19\r\n"
	check(t, timingEvidence.MatchString(strings.TrimSpace(timing)) && !timingEvidence.MatchString(strings.TrimSpace(timing)+" private-value"),
		"TCP proof lost its times and watermarks or retained an unapproved suffix")
	for _, line := range []string{
		"s3_integration_test.go:263: B6 own-room proof stayed usable after rejecting another room, shared creators and disabled kicking",
		"s3_integration_test.go:311: N1 both room types and both member operations retained real PostgreSQL space authorization and Permit rows",
		"s3_integration_test.go:340: B7 late signed room receipt remained scoped to the original confirmed membership",
		"s3_legacy_tcp_test.go:305: N1 room associated=true operation=kick space and independent streams echo=true",
	} {
		if !scenarioEvidence.MatchString(line) || scenarioEvidence.MatchString(line+" private-value") {
			t.Error("caller attribution dropped fixed evidence or accepted unapproved data")
		}
	}
	for _, test := range []struct{ line, want string }{
		{"verify_s3_desktop_test.go:2765: isolated stack fault command wait-paused-send failed private-value",
			"verify_s3_desktop_test.go:2765 fault=wait-paused-send"},
		{" /fixture/s3_integration_test.go:311: POST /private returned 429, want 200: private-value\r\n", "s3_integration_test.go:311 HTTP=429 want=200"},
		{"s3_legacy_tcp_test.go:302: private-value HTTP 429 want 200", "s3_legacy_tcp_test.go:302 HTTP=429 want=200"},
		{"verify_s3_n1_test.go:267: status=503 count=2 generation=4 private-value", "verify_s3_n1_test.go:267 HTTP=503 count=2 generation=4"},
		{"verify_s3_desktop.go:400: private-value phase=returned state=frozen revision=6", "verify_s3_desktop.go:400 phase=returned state=frozen revision=6"},
		{`verify_s3_desktop_test.go:1786: timed out waiting for ordinary send blocked during rotation (last: {"private":"private-value","rotating":true,"mayQueue":false})`,
			"verify_s3_desktop_test.go:1786 phase=wait stage=rotation rotating=true mayQueue=false"},
		{`verify_s3_desktop_test.go:1786: timed out waiting for ordinary send blocked during rotation (last: evaluated=true {"calls":[{"method":"SendChatOperation","phase":"held","private":"private-value"}],"flags":{"composer":true,"mayQueue":false}})`,
			"verify_s3_desktop_test.go:1786 phase=wait stage=rotation phase=held composer=true mayQueue=false held=SendChatOperation"},
		{`verify_s3_desktop_test.go:1685: timed out waiting for invite selects exact current space member (last: private-value)`,
			"verify_s3_desktop_test.go:1685 phase=wait stage=select_member"},
	} {
		if got := childDiagnostic(test.line); got != test.want {
			t.Errorf("unexpected redacted diagnostic, wanted %s", test.want)
		}
	}
	result := childDiagnostic(`    /fixture/run/s3_n1_test.go:215: status=503 reason=REASON_FORBIDDEN Authorization: private-value`)
	check(t, result == "s3_n1_test.go:215 reason=REASON_FORBIDDEN HTTP=503", "child diagnosis retained unapproved data")
	check(t, childDiagnostic("token=private-value") == "", "non-test diagnostic was accepted")
	check(t, childDiagnostic("direct_test.go:7: REASON_PRIVATE_VALUE") == "direct_test.go:7 reason=unknown",
		"unrecognized reason was exposed")
	check(t, childDiagnostic("verify_s3_desktop_test.go:520: timed out waiting for private-value (generation=8 revision=9)") ==
		"verify_s3_desktop_test.go:520 phase=wait generation=8 revision=9", "known native stage did not redact the raw wait label")
}

func nativeTrackerOverlay(t *testing.T, directory string) string {
	t.Helper()
	scratch := t.TempDir()
	const target = "apps/desktop/verify_s3_process_identity_test.go"
	_, err := os.Stat(filepath.Join(directory, target))
	check(t, os.IsNotExist(err), "native identity fixture would replace an existing file")
	source, err := os.ReadFile("child_identity_test.go")
	require(t, "read process identity fixture", err)
	staged := filepath.Join(scratch, "identity_test.go")
	require(t, "stage independent native process registration",
		os.WriteFile(staged, bytes.Replace(source, []byte("package verifys3"), []byte("package main"), 1), 0600))
	wire, err := json.Marshal(object{"Replace": map[string]string{target: staged}})
	require(t, "encode native process overlay", err)
	overlay := filepath.Join(scratch, "overlay.json")
	require(t, "stage native process overlay", os.WriteFile(overlay, wire, 0600))
	return overlay
}

func TestS3Native(t *testing.T) {
	if !*enabled {
		t.Skip("explicitly select -verify-s3 to create an isolated native deployment")
	}
	check(t, *desktopDir != "", "-verify-s3-desktop requires the combined native host checkout")
	ctx := fixtureContext(t, 16*time.Minute)
	live := startStack(t, ctx, true)
	path, err := filepath.Abs(*helper)
	require(t, "resolve isolated native Helper path", err)
	env := startNativeFaults(t, ctx, live)
	env["GOWORK"] = "off"
	env["EVERNET_VERIFY_S3"] = "1"
	env["EVERNET_VERIFY_S3_CHILD"] = ""
	env["EVERNET_VERIFY_S3_PREFLIGHT"] = ""
	env["EVERNET_CONTROL_PLANE_URL"] = live.control
	env["EVERNET_VERIFY_S3_HELPER"] = trackChildren(t, env, path)
	env["EVERNET_VERIFY_S3_CA"] = live.ca
	env["EVERNET_VERIFY_S3_ACCOUNTS"] = ""
	env["EVERNET_VERIFY_S3_REGISTRATION_TOKEN"] = ""
	verified := false
	check(t, t.Run("transport", func(t *testing.T) {
		verifyNativeFaultHTTP(t, ctx, live, env)
		verified = true
	}) && verified, "required native fault preflight did not complete")
	observed := make(map[string]int)
	for _, fault := range []string{"offline", "offline-health", "pause-send", "pause-message-keys", "pause-departures"} {
		observed[fault] = live.native.hits(fault)
	}
	initialQueues, initialDepartures, _ := live.native.nativeScopeCounts()
	_, initialChildren, ok := trackedChildren(env["EVERNET_S3_PID_LEDGER"], env["EVERNET_S3_RUN"])
	check(t, ok && initialChildren["host"] > 0 && initialChildren["helper"] > 0, "native preflight lacked process ownership records")
	tests := []string{"TestS3NativeWebView"}
	if *nativeRun == "^TestS3NativeWebView$" {
		for _, name := range []string{"direct", "temporary_history", "space_history", "departure", "offline_queue", "temporary_old_queue", "space_old_queue"} {
			tests = append(tests, "TestS3NativeWebView/"+name)
		}
	}
	status := runGo(t, ctx, *desktopDir, env, tests,
		"-mod=readonly", "-overlay", nativeTrackerOverlay(t, *desktopDir), "-tags", "verify_s3_desktop", "-timeout=15m", "./apps/desktop", "-run", *nativeRun)
	_, children, ok := trackedChildren(env["EVERNET_S3_PID_LEDGER"], env["EVERNET_S3_RUN"])
	for _, role := range []string{"test", "host", "helper"} {
		check(t, ok && children[role] > initialChildren[role], "native run lacked new registered processes for "+role)
	}
	executed := false
	for name, action := range status {
		if strings.HasPrefix(name, "TestS3NativeWebView/") {
			if action != "pass" {
				t.Errorf("selected WebView subtest did not pass: %s (status=%s)", safeTestName(name), action)
			} else if !slices.Contains(tests, name) {
				t.Logf("PASS %s", safeTestName(name))
			}
			executed = true
		}
	}
	check(t, executed, "native run filter selected no WebView subtests")
	queues, departures, rotationsByKind := live.native.nativeScopeCounts()
	expectedQueues := 0
	for test, kind := range map[string]string{"temporary_old_queue": "temporary_group", "space_old_queue": "space_room"} {
		if status["TestS3NativeWebView/"+test] == "pass" {
			expectedQueues++
			proof, ok := rotationsByKind[kind]
			check(t, ok, test+" lacked admission evidence for the intercepted old JOIN")
			check(t, proof.waited, test+" lacked a completed wait-paused-send for the intercepted old JOIN")
			if proof.failure != "" {
				t.Errorf("native %s failed at %s generations=%d/%d", test, proof.failure, proof.before, proof.after)
			} else {
				t.Logf("native %s JOIN changed=true generations=%d/%d keys before message=true old transactions forwarded=0 new events=1 paused batches=%d new batches=%d reused ciphertexts=0",
					test, proof.before, proof.after, proof.pausedBatches, proof.newBatches)
			}
		}
	}
	check(t, queues-initialQueues >= expectedQueues, "native queue cases lacked distinct room-scoped send and key faults")
	if status["TestS3NativeWebView/departure"] == "pass" {
		check(t, departures-initialDepartures >= 2, "native departure lacked actual compensation faults in both rooms")
	}
	t.Logf("native observed %d distinct scopes with send and key faults and %d rooms with compensation faults",
		queues-initialQueues, departures-initialDepartures)
	for test, required := range map[string][]string{
		"offline_queue":       {"offline", "offline-health", "pause-message-keys"},
		"departure":           {"pause-departures"},
		"temporary_old_queue": {"pause-send", "pause-message-keys"},
		"space_old_queue":     {"pause-send", "pause-message-keys"},
	} {
		if status["TestS3NativeWebView/"+test] == "pass" {
			for _, action := range required {
				check(t, live.native.hits(action) > observed[action], "native case passed without a real fault hit: "+test+" "+action)
			}
		}
	}
	live.native.mu.Lock()
	defer live.native.mu.Unlock()
	rotations := 0
	for _, name := range []string{"direct", "temporary_history", "space_history"} {
		if status["TestS3NativeWebView/"+name] == "pass" {
			rotations++
		}
	}
	t.Logf("isolated native administrator confirmations=%d completed rotations=%d", len(live.native.confirmed), rotations)
	if len(live.native.confirmed) != rotations {
		t.Error("isolated administrator did not confirm exactly the selected rotations")
	}
	if status["TestS3NativeWebView/offline_queue"] == "pass" {
		recovered := 0
		for scope := range live.native.offlineKeys {
			if live.native.recoveredKeys[scope] && !live.native.messageKeys[scope] {
				recovered++
			}
		}
		check(t, recovered == 1 && !live.offline.Load(), "offline room did not resume the same sender's intercepted key batch")
		t.Log("offline queue Matrix-only outage and scoped key interruption recovered HTTP=200")
	}
}
