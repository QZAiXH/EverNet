package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func TestEasyTierSupervisorSwitchesRelayAndReapsProcesses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Unix executable fixtures")
	}
	corePath, cliPath, _, _ := writeBundleFixture(t, t.TempDir())
	t.Setenv("ET_CONFIG_FILE", "/path/from/parent")
	t.Setenv("ET_NETWORK_SECRET", "wrong-parent-secret")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	root := t.TempDir()
	var events DiagnosticEvents
	if err := events.Start(root, "default"); err != nil {
		t.Fatal(err)
	}
	tier, err := startEasyTier(ctx, EasyTierConfig{
		Events:   &events,
		CorePath: corePath, CLIPath: cliPath, NetworkName: "evernet-test", NetworkSecret: "fixture-secret",
		VirtualIPv4: "198.18.11.2/24", Relay: "tcp://127.0.0.1:23443",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tier.Close() })
	waitEasyTierTest(t, 3*time.Second, func() bool { return tier.Status(ctx).RelayConnected })
	if err := RecoverEasyTier(); err != nil {
		t.Fatal(err)
	}
	before := tier.Status(ctx)
	if err := tier.Reconnect(); err != nil {
		t.Fatal(err)
	}
	waitEasyTierTest(t, 3*time.Second, func() bool { return tier.Status(ctx).RelayConnected })
	initial := tier.Status(ctx)
	if before.PID == initial.PID || initial.Relay != before.Relay {
		t.Fatal("transport was not rebuilt")
	}
	arguments, err := os.ReadFile(filepath.Join(tier.dir, "params"))
	if err != nil {
		t.Fatal(err)
	}
	configPath := easyTierFixtureConfig(t, tier.dir)
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"no_tun = true", "bind_device = false", `tcp_whitelist = ["0"]`, `udp_whitelist = ["0"]`,
		`network_secret = "fixture-secret"`} {
		if !strings.Contains(string(config), expected) {
			t.Errorf("missing private config setting %q", expected)
		}
	}
	if !initial.Running || !initial.Ready || initial.PID == 0 || strings.Contains(string(arguments), "fixture-secret") {
		t.Fatalf("unexpected initial process status: %+v", initial)
	}
	if err := tier.SetRelay("tcp://user:secret@127.0.0.1:23444"); err == nil {
		t.Fatal("credential-bearing relay accepted")
	}
	old := tier.child
	const replacement = "tcp://127.0.0.1:23444"
	if err := tier.SetRelay(replacement); err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.done:
	default:
		t.Fatal("old process has not been reaped")
	}
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old config was not removed: %v", err)
	}
	waitEasyTierTest(t, 3*time.Second, func() bool { return tier.Status(ctx).RelayConnected })
	status := tier.Status(ctx)
	if status.PID == initial.PID || status.Relay != replacement {
		t.Fatalf("relay switch did not replace the subprocess: %+v", status)
	}
	tier.mu.Lock()
	err = tier.checkRouteLocked(ctx, netip.MustParseAddr("198.18.11.3"))
	missing := tier.checkRouteLocked(ctx, netip.MustParseAddr("198.18.11.4"))
	// The fixture rejects forwarding. Diagnostics still distinguish both mutations.
	for _, action := range []string{"add", "remove"} {
		if _, err := tier.cliLocked(ctx, "port-forward", action, "tcp", "private-bind", "private-destination"); err == nil {
			t.Error("fixture accepted forwarding")
		}
	}
	tier.mu.Unlock()
	if err != nil || missing == nil {
		t.Fatalf("overlay route validation: %v, %v", err, missing)
	}
	configPath = easyTierFixtureConfig(t, tier.dir)
	if err := tier.child.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitEasyTierTest(t, time.Second, func() bool {
		crashed := tier.Status(ctx)
		return !crashed.Running && crashed.Error != ""
	})
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("crashed process config was not removed: %v", err)
	}
	if err := tier.SetRelay(replacement); err != nil {
		t.Fatal(err)
	}
	waitEasyTierTest(t, time.Second, func() bool { return tier.Status(ctx).RelayConnected })
	child := tier.child
	stop()
	select {
	case <-child.done:
	case <-time.After(time.Second):
		t.Fatal("EasyTier process survived host cancellation")
	}
	if err := tier.Close(); err != nil {
		t.Fatal(err)
	}
	if tier.Status(t.Context()).Running {
		t.Fatal("closed EasyTier still reports running")
	}
	if _, err := os.Stat(tier.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("EasyTier process directory was not cleaned: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "logs", "default", "easytier.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"spawn", "unix_socket", "exit_code", "cleanup", "private_config", "node_info", "connector_list", "route_list", "forward_add", "forward_remove"} {
		if !strings.Contains(string(data), marker) {
			t.Errorf("missing %s in tier history", marker)
		}
	}
	for _, secret := range []string{"private-bind", "private-destination", "fixture-secret", "198.18.11", "evernet-test", "127.0.0.1", corePath, tier.dir} {
		if strings.Contains(string(data), secret) {
			t.Fatal("private EasyTier values in logs")
		}
	}
}

func easyTierFixtureConfig(t *testing.T, dir string) string {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(dir, "network-*.toml"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected one active configuration, got %v (%v)", entries, err)
	}
	for path, mode := range map[string]os.FileMode{dir: 0700, entries[0]: 0600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Fatalf("%s mode = %o, want %o", path, info.Mode().Perm(), mode)
		}
	}
	return entries[0]
}

func waitEasyTierTest(t *testing.T, within time.Duration, condition func() bool) {
	t.Helper()
	until := time.Now().Add(within)
	for !condition() {
		if time.Now().After(until) {
			t.Fatal("EasyTier did not reach the expected state")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestEasyTierInstalledBinaryAcceptsS2Flags(t *testing.T) {
	binary, _ := easyTierTestPair(t)
	tier := &EasyTier{
		config: EasyTierConfig{NetworkName: "evernet-test", NetworkSecret: "secret \"\\\n\x01\x7f汉字",
			VirtualIPv4: "198.18.11.2/24", Relay: "tcp://127.0.0.1:23443"},
		dir: t.TempDir(),
		forwards: map[string]netip.AddrPort{
			"127.0.0.1:21979": netip.MustParseAddrPort("198.18.11.3:21980"),
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	configPath, err := tier.writeConfigLocked()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, "--config-file", configPath, "--disable-env-parsing", "--check-config")
	cmd.Dir, cmd.Env = tier.dir, easyTierEnv()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(fmt.Errorf("EasyTier rejected the S2 flags: %w: %s", err, output))
	}
}

func TestEasyTierDeployedRelay(t *testing.T) {
	relay := os.Getenv("EVERNET_TEST_EASYTIER_RELAY")
	if relay == "" {
		t.Skip("requires a scoped EasyTier deployment")
	}
	corePath, cliPath := easyTierTestPair(t)
	testEasyTierGate(t, corePath, cliPath, os.Getenv("EVERNET_EASYTIER_NETWORK_NAME"), os.Getenv("EVERNET_EASYTIER_NETWORK_SECRET"), relay, "")
}

func TestEasyTierGateLoopbackAcrossRelaySwitch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix CLI wrapper to delay port-forward acknowledgement")
	}
	corePath, cliPath := easyTierTestPair(t)
	relayPath := easyTierTestRelay(t, corePath)
	t.Setenv("EVERNET_TEST_LITERAL_SECRET", "must-remain-unexpanded")
	nonce := s2Nonce()
	network := "evernet-test-" + s2Base64(nonce[:8])
	secret := s2Base64(nonce[8:]) + "-${EVERNET_TEST_LITERAL_SECRET}"
	first := startTestRelay(t, relayPath, network, secret)
	second := startTestRelay(t, relayPath, network, secret)
	testEasyTierGate(t, corePath, cliPath, network, secret, first, second)
}

func testEasyTierGate(t *testing.T, corePath, cliPath, network, secret, first, second string) {
	target := startTestEcho(t)
	listener, err := ListenOverlayGate()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	providerConfig := EasyTierConfig{
		CorePath: corePath, CLIPath: cliPath, NetworkName: network, NetworkSecret: secret,
		VirtualIPv4: "198.18.11.2/24", Relay: first, Gates: []*OverlayGateListener{listener},
	}
	provider, err := StartEasyTier(t.Context(), providerConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { provider.Close() })
	if err := listener.Close(); err == nil {
		t.Fatal("Gate port was released while EasyTier still exposes it")
	}
	visitorConfig := providerConfig
	visitorConfig.VirtualIPv4 = "198.18.11.3/24"
	visitorConfig.Gates = nil
	if second != "" {
		// Hold one successful add before its acknowledgement reaches the caller.
		visitorConfig.CLIPath = filepath.Join(t.TempDir(), "easytier-cli")
		t.Setenv("EVERNET_TEST_EASYTIER_CLI", cliPath)
		if err := os.WriteFile(visitorConfig.CLIPath, []byte(`#!/bin/sh
if [ "$5 $6" = "port-forward add" ] && [ -f pause-add ]; then
  "$EVERNET_TEST_EASYTIER_CLI" "$@" || exit $?
  printf '%s\n' "$8" > pending-bind
  while [ -f pause-add ]; do sleep 0.01; done
  exit 0
fi
exec "$EVERNET_TEST_EASYTIER_CLI" "$@"
`), 0700); err != nil {
			t.Fatal(err)
		}
		visitorConfig.CorePath = bundleWrappedCLI(t, corePath, visitorConfig.CLIPath)
	}
	visitor, err := StartEasyTier(t.Context(), visitorConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { visitor.Close() })
	gate, feed, issuer, rpc := gateTestSetup(t, 25*time.Second)
	issuer.port = uint32(target.Addr().(*net.TCPAddr).Port)
	issuer.protocol = "TCP+UDP"
	startUDPEcho(t, int(issuer.port))
	gate, err = NewServiceGate(gate.state, issuer.keys, "service", target.Addr().String(), &v1.ServiceAccess{Protocol: issuer.protocol, Ports: []uint32{issuer.port}})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if err := gate.ServeOverlay(t.Context(), listener, provider); err != nil {
			t.Error(err)
		}
	}()
	feed.pulls <- testRevocationReply{batch: revocationBatch("0", "0")}
	expectCursor(t, feed.watching, 0)
	destination := netip.AddrPortFrom(netip.MustParseAddr("198.18.11.2"), listener.Port())
	waitEasyTierTest(t, 10*time.Second, func() bool {
		return provider.Status(t.Context()).RelayConnected && visitor.Status(t.Context()).RelayConnected &&
			visitor.checkGateRoute(t.Context(), destination) == nil
	})
	requirePrivateEasyTierSocket(t, provider)
	requirePrivateEasyTierSocket(t, visitor)
	bind, release, err := visitor.forwardGate(t.Context(), destination)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { release() })
	now := time.Now().Unix()
	compact := issuer.issue(t, rpc.identity(), "permit", "source", "provider", "service", "0", now+60, now+120)
	check := func() net.Conn {
		t.Helper()
		conn, err := visitor.dialGate(t.Context(), destination, bind)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := proveToGate(t.Context(), conn, rpc, compact, "provider", "service", visitor.gateKey()); err != nil {
			t.Fatal(err)
		}
		expectEcho(t, conn)
		return conn
	}
	client := testVisitorClient(t, rpc, issuer, compact, func() *v1.ServiceEndpoints {
		return &v1.ServiceEndpoints{EasyTierGateAddress: new(destination.String())}
	})
	udp, err := client.DialVisitorService(t.Context(), "service", "grant", "UDP", uint16(issuer.port), visitor)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { udp.Close() })
	if err := udp.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	expectEcho(t, udp)
	original := check()
	if second == "" {
		return
	}
	pause := filepath.Join(visitor.dir, "pause-add")
	if err := os.WriteFile(pause, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		conn, err := client.DialVisitorService(ctx, "service", "grant", "UDP", uint16(issuer.port), visitor)
		if conn != nil {
			conn.Close()
		}
		result <- err
	}()
	var pending string
	waitEasyTierTest(t, 5*time.Second, func() bool {
		data, _ := os.ReadFile(filepath.Join(visitor.dir, "pending-bind"))
		pending = strings.TrimSpace(string(data))
		return pending != ""
	})
	cancel()
	if err := os.Remove(pause); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled flow returned %v", err)
	}
	expectEcho(t, original)
	expectEcho(t, udp)
	freed, err := net.Listen("tcp4", pending)
	if err != nil {
		t.Fatalf("cancelled forward still bound: %v", err)
	}
	freed.Close()
	if err := provider.SetRelay(second); err != nil {
		t.Fatal(err)
	}
	if err := visitor.SetRelay(second); err != nil {
		t.Fatal(err)
	}
	expectDisconnected(t, original, time.Second)
	expectDisconnected(t, udp, time.Second)
	waitEasyTierTest(t, 10*time.Second, func() bool {
		return provider.Status(t.Context()).RelayConnected && visitor.Status(t.Context()).RelayConnected &&
			visitor.checkGateRoute(t.Context(), destination) == nil
	})
	requirePrivateEasyTierSocket(t, provider)
	requirePrivateEasyTierSocket(t, visitor)
	check()
	backend := netip.AddrPortFrom(destination.Addr(), uint16(target.Addr().(*net.TCPAddr).Port))
	unsafeBind, releaseBackend, err := visitor.forwardGate(t.Context(), backend)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { releaseBackend() })
	bypass, err := visitor.dialGate(t.Context(), backend, unsafeBind)
	if err != nil {
		t.Fatal(err)
	}
	defer bypass.Close()
	if err := bypass.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_, _ = bypass.Write([]byte("blocked"))
	var response [1]byte
	if count, _ := bypass.Read(response[:]); count != 0 {
		t.Fatal("real local target port responded over EasyTier")
	}
	checkMeshForwardRelease(t, client, visitor, issuer.port)
}

func TestEasyTierForwardReleaseReapsListenerWhenRelayManagementIsUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix executable fixture")
	}
	corePath, cliPath := easyTierTestPair(t)
	cliWrapper := filepath.Join(t.TempDir(), "easytier-cli")
	if err := os.WriteFile(cliWrapper, []byte(`#!/bin/sh
if [ "$5 $6" = "port-forward remove" ]; then
  exit 1
fi
if [ "$5 $6" = "port-forward add" ] && [ -f fail-add-response ]; then
  "$EVERNET_TEST_EASYTIER_CLI" "$@" || exit $?
  printf '%s\n' "$8" > response-lost-bind
  exit 1
fi
exec "$EVERNET_TEST_EASYTIER_CLI" "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVERNET_TEST_EASYTIER_CLI", cliPath)
	t.Setenv("EVERNET_TEST_LITERAL_SECRET", "must-remain-unexpanded")
	nonce := s2Nonce()
	tier, err := startEasyTier(t.Context(), EasyTierConfig{
		CorePath: bundleWrappedCLI(t, corePath, cliWrapper), CLIPath: cliWrapper, NetworkName: "evernet-test-" + s2Base64(nonce[:8]),
		NetworkSecret: s2Base64(nonce[8:]) + "-${EVERNET_TEST_LITERAL_SECRET}",
		VirtualIPv4:   "198.18.11.3/24", Relay: "tcp://127.0.0.1:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tier.Close() })
	waitEasyTierTest(t, 5*time.Second, func() bool { return tier.Status(t.Context()).Ready })
	destination := netip.MustParseAddrPort("198.18.11.2:23443")
	closedBind, closeForward, err := tier.forwardGate(t.Context(), destination)
	if err != nil {
		t.Fatal(err)
	}
	keptBind, keepForward, err := tier.forwardGate(t.Context(), destination)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { keepForward() })
	requirePrivateEasyTierSocket(t, tier)
	if err := tier.SetRelay("tcp://127.0.0.1:2"); err != nil {
		t.Fatal(err)
	}
	waitEasyTierTest(t, 5*time.Second, func() bool { return tier.Status(t.Context()).Ready })
	replacement := tier.child
	conn, err := net.DialTimeout("tcp4", closedBind, time.Second)
	if err != nil {
		t.Fatalf("replacement never replayed the forward: %v", err)
	}
	conn.Close()

	if err := closeForward(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", closedBind)
	if err != nil {
		t.Fatalf("released forward still binds %s: %v", closedBind, err)
	}
	listener.Close()
	select {
	case <-replacement.done:
	default:
		t.Fatal("replacement was not reaped after management failure")
	}
	waitEasyTierTest(t, 5*time.Second, func() bool { return tier.Status(t.Context()).Ready })
	conn, err = net.DialTimeout("tcp4", keptBind, time.Second)
	if err != nil {
		t.Fatalf("remaining forward was not restored: %v", err)
	}
	conn.Close()

	if err := os.WriteFile(filepath.Join(tier.dir, "fail-add-response"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	child := tier.child
	if _, _, err := tier.forwardGate(t.Context(), destination); err == nil {
		t.Fatal("forward succeeded without a management response")
	}
	select {
	case <-child.done:
	default:
		t.Fatal("process with unconfirmed forward was not reaped")
	}
	addedBind, err := os.ReadFile(filepath.Join(tier.dir, "response-lost-bind"))
	if err != nil {
		t.Fatalf("test did not simulate a lost response after the add: %v", err)
	}
	listener, err = net.Listen("tcp4", strings.TrimSpace(string(addedBind)))
	if err != nil {
		t.Fatalf("unconfirmed forward still binds: %v", err)
	}
	listener.Close()
	waitEasyTierTest(t, 5*time.Second, func() bool { return tier.Status(t.Context()).Ready })
	conn, err = net.DialTimeout("tcp4", keptBind, time.Second)
	if err != nil {
		t.Fatalf("confirmed forward was not restored: %v", err)
	}
	conn.Close()
}

func TestEasyTierRemoteOnlyForwardRejectsHostTCP(t *testing.T) {
	corePath, cliPath := easyTierTestPair(t)
	relayPath := easyTierTestRelay(t, corePath)
	nonce := s2Nonce()
	network, secret := "evernet-test-"+s2Base64(nonce[:8]), s2Base64(nonce[8:])
	first := startTestRelay(t, relayPath, network, secret)
	second := startTestRelay(t, relayPath, network, secret)
	echo := startTestEcho(t)
	destination := netip.MustParseAddrPort(echo.Addr().String())
	visitor, err := StartEasyTier(t.Context(), EasyTierConfig{
		CorePath: corePath, CLIPath: cliPath, NetworkName: network, NetworkSecret: secret,
		VirtualIPv4: "198.18.11.3/24", Relay: first,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { visitor.Close() })
	waitEasyTierTest(t, 10*time.Second, func() bool { return visitor.Status(t.Context()).RelayConnected })
	bind, release, err := visitor.forwardGate(t.Context(), destination)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	requireRefused := func() {
		t.Helper()
		conn, err := net.DialTimeout("tcp4", bind, time.Second)
		if err != nil {
			t.Fatalf("forward did not listen: %v", err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		_, _ = conn.Write([]byte("probe"))
		number, readErr := conn.Read(make([]byte, 5))
		var timeout net.Error
		if number != 0 || readErr == nil || (errors.As(readErr, &timeout) && timeout.Timeout()) {
			t.Fatalf("forward did not close the host connection: %d bytes (%v)", number, readErr)
		}
	}
	requireRefused()
	if err := visitor.SetRelay(second); err != nil {
		t.Fatal(err)
	}
	waitEasyTierTest(t, 10*time.Second, func() bool { return visitor.Status(t.Context()).RelayConnected })
	requireRefused()
}

func TestEasyTierInstalledBundle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix launcher")
	}
	const child = "EVERNET_TEST_SYMLINK_LAUNCH"
	if os.Getenv(child) == "1" {
		tier, err := StartEasyTier(t.Context(), EasyTierConfig{
			NetworkName: "evernet-test", NetworkSecret: "fixture-secret",
			VirtualIPv4: "198.18.11.2/24", Relay: "tcp://127.0.0.1:23443",
		})
		if err != nil {
			t.Fatal(err)
		}
		defer tier.Close()
		waitEasyTierTest(t, 3*time.Second, func() bool { return tier.Status(t.Context()).RelayConnected })
		return
	}
	install := t.TempDir()
	dir := filepath.Join(install, "easytier")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeBundleFixture(t, dir)
	app := filepath.Join(install, "EverNet")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(app, data, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "evernet")
	if err := os.Symlink(app, link); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"direct": app, "launcher": link} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), path, "-test.run=^TestEasyTierInstalledBundle$")
			cmd.Env = append(os.Environ(), child+"=1")
			if output, err := cmd.CombinedOutput(); err != nil {
				for _, line := range strings.Split(string(output), "\n") {
					t.Logf("child: %s", line)
				}
				t.Fatal(err)
			}
		})
	}
}

func bundleWrappedCLI(t *testing.T, corePath, cliPath string) string {
	t.Helper()
	dir := filepath.Dir(cliPath)
	core := filepath.Join(dir, "easytier-core")
	if err := os.Link(corePath, core); err != nil {
		data, err := os.ReadFile(corePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(core, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeFixtureManifest(t, dir)
	return core
}

func writeBundleFixture(t *testing.T, dir string) (string, string, *easyTierManifest, func()) {
	t.Helper()
	coreName, cliName := "easytier-core", "easytier-cli"
	if runtime.GOOS == "windows" {
		coreName += ".exe"
		cliName += ".exe"
	}
	corePath := filepath.Join(dir, coreName)
	cliPath := filepath.Join(dir, cliName)
	coreBytes := []byte(`#!/bin/sh
test -z "$ET_NETWORK_SECRET" && test -z "$ET_CONFIG_FILE" || exit 7
test "$1" = "--config-file" && test -r "$2" || exit 8
test "$#" -eq 5 && test "$3 $4 $5" = "--disable-env-parsing --rpc-portal-unix management.sock" || exit 9
printf '%s\n' "$@" > params
exec sleep 120
`)
	cliBytes := []byte(`#!/bin/sh
test "$1 $2" = "--rpc-portal-unix management.sock" || exit 8
shift 4
case "$1 $2" in
  'node info') test -s params && printf '{}\n' ;;
  'connector list') config=$(sed -n '2p' params)
                    relay=$(sed -n 's/^uri = "\(.*\)"$/\1/p' "$config")
                    test -n "$relay" && printf '[{"url":{"url":"%s"}}]\n' "$relay" ;;
  'route list') printf '[{"ipv4":"198.18.11.3/24","path_len":2}]\n' ;;
  *) exit 3 ;;
esac
`)
	if err := os.WriteFile(corePath, coreBytes, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cliPath, cliBytes, 0700); err != nil {
		t.Fatal(err)
	}
	manifest, write := writeFixtureManifest(t, dir)
	return corePath, cliPath, manifest, write
}

func writeFixtureManifest(t *testing.T, dir string) (*easyTierManifest, func()) {
	t.Helper()
	coreName, cliName := easyTierExecutableNames()
	coreBytes, err := os.ReadFile(filepath.Join(dir, coreName))
	if err != nil {
		t.Fatal(err)
	}
	cliBytes, err := os.ReadFile(filepath.Join(dir, cliName))
	if err != nil {
		t.Fatal(err)
	}
	manifest := easyTierManifest{
		Version: easyTierVersion, Revision: easyTierRevision, PatchSHA256: easyTierPatchSHA256,
		ManagementPatchSHA256: easyTierManagementPatchSHA256,
		GOOS:                  runtime.GOOS, GOARCH: runtime.GOARCH,
		CoreSHA256: fmt.Sprintf("%x", sha256.Sum256(coreBytes)), CLISHA256: fmt.Sprintf("%x", sha256.Sum256(cliBytes)),
	}
	writeManifest := func() {
		t.Helper()
		data, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, easyTierBundleManifest), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest()
	return &manifest, writeManifest
}

func TestEasyTierRejectsMismatchedBundle(t *testing.T) {
	corePath, cliPath, manifest, writeManifest := writeBundleFixture(t, t.TempDir())
	originalChecksum := manifest.CoreSHA256
	if _, _, err := verifiedEasyTierPair(corePath, cliPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := verifiedEasyTierPair(corePath, filepath.Join(t.TempDir(), filepath.Base(cliPath))); err == nil {
		t.Fatal("accepted CLI from a separate bundle")
	}
	// Previous release allowed wildcard TCP port leases.
	manifest.PatchSHA256 = "26dd75b6f7d168882f1935eea0ae05308fc88fb7f82246e4cf2cd754d0e04cb9"
	writeManifest()
	if _, _, err := verifiedEasyTierPair(corePath, cliPath); err == nil {
		t.Fatal("accepted the wrong patch revision")
	}
	manifest.PatchSHA256 = easyTierPatchSHA256
	manifest.ManagementPatchSHA256 = ""
	writeManifest()
	if _, _, err := verifiedEasyTierPair(corePath, cliPath); err == nil {
		t.Fatal("accepted a bundle without private management")
	}
	manifest.ManagementPatchSHA256 = easyTierManagementPatchSHA256
	manifest.CoreSHA256 = strings.Repeat("0", 64)
	writeManifest()
	if _, _, err := verifiedEasyTierPair(corePath, cliPath); err == nil {
		t.Fatal("accepted the wrong core checksum")
	}
	manifest.CoreSHA256 = originalChecksum
	writeManifest()
	if err := os.WriteFile(cliPath, []byte("changed CLI"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := verifiedEasyTierPair(corePath, cliPath); err == nil {
		t.Fatal("accepted changed binary contents")
	}
}

func easyTierTestPair(t *testing.T) (string, string) {
	t.Helper()
	dir := os.Getenv("EVERNET_TEST_EASYTIER_BUNDLE")
	if dir == "" {
		t.Skip("EverNet EasyTier bundle unavailable (set EVERNET_TEST_EASYTIER_BUNDLE)")
	}
	name := "easytier-core"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	corePath, cliPath, err := verifiedEasyTierPair(filepath.Join(dir, name), "")
	if err != nil {
		t.Fatal(err)
	}
	return corePath, cliPath
}

func requirePrivateEasyTierSocket(t *testing.T, tier *EasyTier) {
	t.Helper()
	if runtime.GOOS == "windows" {
		// The native lifecycle test checks the pipe and configuration DACLs.
		return
	}
	easyTierFixtureConfig(t, tier.dir)
	info, err := os.Lstat(filepath.Join(tier.dir, easyTierManagementSocket))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		t.Fatalf("management endpoint is not a private Unix socket: %v", info.Mode())
	}
}

func easyTierTestRelay(t *testing.T, fallback string) string {
	t.Helper()
	if relay := os.Getenv("EVERNET_TEST_EASYTIER_RELAY_CORE"); relay != "" {
		path, err := filepath.Abs(relay)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	return fallback
}

func startTestRelay(t *testing.T, core, network, secret string, extra ...string) string {
	t.Helper()
	address, err := reserveEasyTierListenerAddress()
	if err != nil {
		t.Fatal(err)
	}
	portal, err := reserveLoopbackAddress()
	if err != nil {
		t.Fatal(err)
	}
	relay := "tcp://" + address
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, core, "--no-tun", "true", "--bind-device", "false", "--listeners", relay, "--rpc-portal", portal,
		"--disable-upnp", "true", "--disable-ipv6", "true", "--network-name", network,
		"--encryption-algorithm", "aes-gcm", "--stun-servers", "--stun-servers-v6")
	cmd.Args = append(cmd.Args, extra...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(easyTierEnv(), "ET_NETWORK_SECRET="+secret)
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})
	return relay
}

func TestEasyTierHostCrash(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Unix supervisor")
	}
	if os.Getenv("EVERNET_CRASH_PARENT") == "1" {
		tier, err := startEasyTier(t.Context(), EasyTierConfig{CorePath: filepath.Join(os.TempDir(), "easytier-core")})
		if err != nil {
			t.Fatal(err)
		}
		waitEasyTierTest(t, 3*time.Second, func() bool { _, err := os.Stat(filepath.Join(tier.dir, "ready")); return err == nil })
		fmt.Println(tier.dir)
		os.Exit(0)
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	path := filepath.Join(dir, "easytier-core")
	if err := os.WriteFile(path, []byte(`#!/usr/bin/env python3
import socket,time
s=socket.socket()
s.bind(("127.0.0.1",0))
s.listen()
with open("ready","w") as f: f.write(str(s.getsockname()[1]))
time.sleep(15)
`), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "easytier-cli"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	writeFixtureManifest(t, dir)
	parent := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestEasyTierHostCrash$")
	parent.Env = append(os.Environ(), "EVERNET_CRASH_PARENT=1")
	data, err := parent.Output()
	if err != nil {
		t.Fatal(err, string(data))
	}
	orphan := strings.TrimSpace(string(data))
	port, err := os.ReadFile(filepath.Join(orphan, "ready"))
	if err != nil {
		t.Fatal(err)
	}
	waitEasyTierTest(t, 3*time.Second, func() bool {
		l, err := net.Listen("tcp4", "127.0.0.1:"+string(port))
		if err != nil {
			return false
		}
		l.Close()
		return true
	})
	for range 2 {
		if err := RecoverEasyTier(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("stale private directory")
	}
}

func TestEasyTierRejectsPostStartTampering(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Unix executable fixtures")
	}
	core, cli, manifest, writeManifest := writeBundleFixture(t, t.TempDir())
	tier, err := StartEasyTier(t.Context(), EasyTierConfig{CorePath: core, CLIPath: cli, NetworkName: "evernet-test", NetworkSecret: "fixture", VirtualIPv4: "198.18.11.2/24", Relay: "tcp://127.0.0.1:23443"})
	if err != nil {
		t.Fatal(err)
	}
	defer tier.Close()
	waitEasyTierTest(t, 3*time.Second, func() bool { return tier.Status(t.Context()).Ready })
	manifest.ManagementPatchSHA256 = ""
	writeManifest()
	if err := tier.Reconnect(); err == nil || tier.Status(t.Context()).Running {
		t.Fatal("restarted with a modified patch pin")
	}
	manifest.ManagementPatchSHA256 = easyTierManagementPatchSHA256
	writeManifest()
	if err := tier.Reconnect(); err != nil {
		t.Fatal(err)
	}
	waitEasyTierTest(t, 3*time.Second, func() bool { return tier.Status(t.Context()).Ready })
	if err := os.WriteFile(cli, []byte("changed"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := tier.SetRelay("tcp://127.0.0.1:23444"); err == nil || tier.Status(t.Context()).Running {
		t.Fatal("restarted with a modified CLI")
	}
}
