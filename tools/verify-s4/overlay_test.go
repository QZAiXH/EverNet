package verifys4

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

type relayProcess struct {
	dir, bundle, address string
	pid                  int
}

func relayEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "ET_") {
			env = append(env, entry)
		}
	}
	return env
}

func (relay *relayProcess) cli(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, filepath.Join(relay.bundle, "easytier-cli"),
		append([]string{"--rpc-portal-unix", "relay.sock"}, args...)...)
	cmd.Dir, cmd.Env = relay.dir, relayEnv()
	return cmd.Run()
}

func newRelay(t *testing.T, bundle, network, secret string) *relayProcess {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.2:0")
	if err != nil {
		listener = mustListen(t)
	}
	address := "tcp://" + listener.Addr().String()
	require(t, "release relay listen address", listener.Close())
	dir, err := os.MkdirTemp("", "evernet-s4-relay-")
	require(t, "allocate relay working directory", err)
	t.Cleanup(func() { require(t, "remove relay working directory", os.RemoveAll(dir)) })
	config := fmt.Sprintf(`ipv4 = "198.18.77.1/24"
listeners = [%s]
stun_servers = []
stun_servers_v6 = []

[network_identity]
network_name = %s
network_secret = %s

[flags]
no_tun = true
bind_device = false
use_smoltcp = true
disable_p2p = true
disable_udp_hole_punching = true
disable_tcp_hole_punching = true
disable_upnp = true
enable_ipv6 = false
private_mode = true
enable_encryption = true
encryption_algorithm = "aes-gcm"
`, strconv.Quote(address), strconv.Quote(network), strconv.Quote(secret))
	require(t, "write relay configuration", os.WriteFile(filepath.Join(dir, "relay.toml"), []byte(config), 0600))
	return &relayProcess{dir: dir, bundle: bundle, address: address}
}

func (relay *relayProcess) start(t *testing.T, ctx context.Context) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	socket := filepath.Join(relay.dir, "relay.sock")
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		cancel()
		t.Fatalf("remove stale relay socket: %v", err)
	}
	cmd := exec.CommandContext(ctx, filepath.Join(relay.bundle, "easytier-core"), "--config-file", "relay.toml",
		"--disable-env-parsing", "--rpc-portal-unix", "relay.sock")
	cmd.Dir, cmd.Env = relay.dir, relayEnv()
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start isolated EasyTier relay: %v", err)
	}
	relay.pid = cmd.Process.Pid
	done := make(chan struct{})
	var exit error
	go func() {
		exit = cmd.Wait()
		close(done)
	}()
	stop := sync.OnceFunc(func() {
		if ctx.Err() == nil {
			select {
			case <-done:
				t.Errorf("EasyTier relay exited before shutdown: %v", exit)
			default:
			}
		}
		cancel()
		<-done
	})
	t.Cleanup(stop)
	eventually(t, ctx, 15*time.Second, "private EasyTier relay management", func() error {
		select {
		case <-done:
			t.Fatalf("EasyTier relay exited during startup: %v", exit)
		default:
		}
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return relay.cli(attempt, "node", "info")
	})
	return stop
}

func startTier(t *testing.T, ctx context.Context, config core.EasyTierConfig) *core.EasyTier {
	t.Helper()
	tier, err := core.StartEasyTier(ctx, config)
	require(t, "start verified EasyTier node", err)
	t.Cleanup(func() {
		require(t, "stop EasyTier node", tier.Close())
		if tier.Status(context.Background()).Running {
			t.Error("EasyTier node still running after cleanup")
		}
	})
	return tier
}

func eventually(t *testing.T, parent context.Context, within time.Duration, step string, try func() error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, within)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := try()
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: %v (%v)", step, err, ctx.Err())
		case <-ticker.C:
		}
	}
}

func procLoopback(endpoint string) bool {
	ip, _, ok := strings.Cut(endpoint, ":")
	raw, err := hex.DecodeString(ip)
	if !ok || err != nil || (len(raw) != 4 && len(raw) != 16) {
		return false
	}
	// procfs prints each 32-bit word in host order.
	for i := 0; i < len(raw); i += 4 {
		binary.BigEndian.PutUint32(raw[i:], binary.NativeEndian.Uint32(raw[i:]))
	}
	addr, ok := netip.AddrFromSlice(raw)
	return ok && addr.IsLoopback()
}

func checkSocket(kind, state, local, remote string) (connected bool, err error) {
	if !procLoopback(local) {
		return false, errors.New("non-loopback local address")
	}
	// TCP LISTEN and unconnected UDP have no peer. Neither proves a live connection.
	if (strings.HasPrefix(kind, "tcp") && state == "0A") || (strings.HasPrefix(kind, "udp") && state == "07") {
		if remote != "00000000:0000" && remote != "00000000000000000000000000000000:0000" {
			return false, errors.New("unexpected peer")
		}
		return false, nil
	}
	if !procLoopback(remote) || strings.HasSuffix(remote, ":0000") {
		return false, errors.New("invalid or non-loopback peer")
	}
	// Only ESTABLISHED (also connected UDP) proves activity.
	return state == "01", nil
}

type socketTable struct {
	kind, data string
}

type socketSnapshot struct {
	descriptors map[string]bool
	tables      []socketTable
}

func (s socketSnapshot) check() (int, error) {
	active := 0
	for _, table := range s.tables {
		kind := table.kind
		for _, line := range strings.Split(table.data, "\n") {
			fields := strings.Fields(line)
			if len(fields) < 10 || !s.descriptors["socket:["+fields[9]+"]"] {
				continue
			}
			connected, err := checkSocket(kind, fields[3], fields[1], fields[2])
			if err != nil {
				return 0, fmt.Errorf("%s: %w", kind, err)
			}
			if connected {
				active++
			}
		}
	}
	if active == 0 {
		kinds := make([]string, len(s.tables))
		for i, table := range s.tables {
			kinds[i] = table.kind
		}
		return 0, fmt.Errorf("no live EasyTier sockets (inspected: %v)", kinds)
	}
	return active, nil
}

func collectSockets(root string, pid int) (socketSnapshot, error) {
	dir := filepath.Join(root, strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return socketSnapshot{}, fmt.Errorf("sidecar descriptors: %w", err)
	}
	s := socketSnapshot{descriptors: make(map[string]bool)}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err != nil {
			return socketSnapshot{}, fmt.Errorf("read sidecar descriptor: %w", err)
		}
		s.descriptors[target] = true
	}
	for _, kind := range []string{"tcp", "udp", "tcp6", "udp6"} {
		data, err := os.ReadFile(filepath.Join(root, "net", kind))
		if err != nil {
			return socketSnapshot{}, fmt.Errorf("%s network table: %w", kind, err)
		}
		s.tables = append(s.tables, socketTable{kind, string(data)})
	}
	return s, nil
}

// Cross-check each sidecar's own sockets against Linux network tables.
func loopbackOnly(t *testing.T, phase, role string, pid int) {
	t.Helper()
	label := "EasyTier phase=" + phase + " role=" + role
	snapshot, err := collectSockets("/proc", pid)
	require(t, label, err)
	active, err := snapshot.check()
	require(t, label, err)
	t.Logf("%s loopback-only active=%d", label, active)
}

type chatNetwork struct {
	listener      *core.OverlayGateListener
	node, visitor *core.EasyTier
	relay         *relayProcess
	address       string
}

func overlayNetwork(t *testing.T, ctx context.Context) chatNetwork {
	l, err := core.ListenOverlayGate()
	require(t, "overlay listener", err)
	t.Cleanup(func() {
		if err := l.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
	})
	network, secret := "evernet-s4-"+randomHex(6), randomHex(32)
	bundle, err := filepath.Abs(*verifyS4EasyTier)
	require(t, "bundle", err)
	r := newRelay(t, bundle, network, secret)
	r.start(t, t.Context())
	cfg := core.EasyTierConfig{CorePath: filepath.Join(bundle, "easytier-core"), CLIPath: filepath.Join(bundle, "easytier-cli"), NetworkName: network, NetworkSecret: secret, Relay: r.address, VirtualIPv4: "198.18.77.2/24"}
	visitor := startTier(t, t.Context(), core.EasyTierConfig{CorePath: cfg.CorePath, CLIPath: cfg.CLIPath, NetworkName: network, NetworkSecret: secret, Relay: r.address, VirtualIPv4: "198.18.77.3/24"})
	cfg.Gates = []*core.OverlayGateListener{l}
	node := startTier(t, t.Context(), cfg)
	eventually(t, ctx, 20*time.Second, "private relay route", func() error {
		for _, tier := range []*core.EasyTier{node, visitor} {
			st := tier.Status(ctx)
			if !st.Ready || !st.RelayConnected || st.Relay != r.address {
				return fmt.Errorf("relay unavailable ready=%t running=%t err=%s", st.Ready, st.Running, st.Error)
			}
		}
		cmd := exec.CommandContext(ctx, filepath.Join(bundle, "easytier-cli"), "--rpc-portal-unix", "relay.sock", "-o", "json", "route", "list")
		cmd.Dir, cmd.Env = r.dir, relayEnv()
		out, err := cmd.Output()
		if err != nil {
			return err
		}
		var routes []struct {
			IP     string `json:"ipv4"`
			Length int    `json:"path_len"`
		}
		if err = json.Unmarshal(out, &routes); err != nil {
			return err
		}
		missing := map[string]bool{"198.18.77.2": true, "198.18.77.3": true}
		for _, route := range routes {
			if route.Length > 0 {
				delete(missing, strings.Split(route.IP, "/")[0])
			}
		}
		if len(missing) == 0 {
			return nil
		}
		return errors.New("missing overlay route")
	})
	dst := net.JoinHostPort("198.18.77.2", strconv.Itoa(int(l.Port())))
	return chatNetwork{l, node, visitor, r, dst}
}

func (f *fixture) transfer(t *testing.T) {
	x := f.file(t)
	a, release := x.pausedSource(t)
	defer release()
	b := x.permit(t, f.account(t, 1)[0])
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	direct := a.source(b, x.ContentID)
	peer := connect(t, direct)
	if peer.Conn.(*tls.Conn).ConnectionState().Version != tls.VersionTLS13 {
		t.Fatal("TLS version")
	}
	require(t, "close direct peer", peer.Close())

	network := overlayNetwork(t, ctx)
	l, node, visitor, r, dst := network.listener, network.node, network.visitor, network.relay, network.address
	done := make(chan error, 1)
	go func() { done <- a.gate.ServeOverlay(t.Context(), l, node) }()
	t.Cleanup(func() { require(t, "stop overlay", <-done) })
	raw, err := decodeContentID(x.ContentID)
	require(t, "overlay content ID", err)
	src := core.S4Source{Dial: func(ctx context.Context, sharing bool) (*core.S4Peer, error) {
		return core.DialS4FileGateViaEasyTier(ctx, visitor, dst, a.ref, b.token, b.sign(a.ref), raw, sharing)
	}}
	checkLoopback := func(phase string) {
		t.Helper()
		loopbackOnly(t, phase, "seeder", node.Status(ctx).PID)
		loopbackOnly(t, phase, "relay", r.pid)
		loopbackOnly(t, phase, "visitor", visitor.Status(ctx).PID)
	}
	// Hold the second block until all three processes have been checked.
	blocks := x.cache(t)
	downloaded := x.startDownload(ctx, blocks, src, core.S4DownloadOptions{})
	defer func() { release(); cancel(); <-downloaded }()
	waitFirstBlock(t, ctx, "first overlay block", downloaded, func() bool {
		_, ok := blocks.ReadBlock(x.ContentID, 0)
		return ok
	})
	checkLoopback("first-block-paused")
	release()
	require(t, "overlay download", <-downloaded)
	checkLoopback("complete")
	require(t, "pinned download", x.download(ctx, x.cache(t), direct, core.S4DownloadOptions{}))
}

func TestProcLoopback(t *testing.T) {
	for endpoint, want := range map[string]bool{"0200007F:1234": true, "0000000000000000FFFF00000200007F:1234": true, "00000000000000000000000001000000:1234": true, "0101A8C0:1234": false, "invalid": false} {
		if procLoopback(endpoint) != want {
			t.Errorf("wrong classification for %s", endpoint)
		}
	}
}

func TestEasyTierSockets(t *testing.T) {
	const local, anyAddr, external = "0200007F:1234", "00000000:0000", "0101A8C0:1234"
	for _, tc := range []struct {
		kind, state, bind, peer string
		connected, valid        bool
	}{
		{"tcp", "0A", local, anyAddr, false, true},
		{"tcp", "0A", "00000000:1234", anyAddr, false, false},
		{"tcp", "01", local, anyAddr, false, false},
		{"udp", "07", local, anyAddr, false, true},
		{"udp", "07", external, anyAddr, false, false},
		{"udp", "01", local, external, false, false},
		{"tcp", "01", local, local, true, true},
		{"tcp", "08", local, local, false, true}, // CLOSE_WAIT cannot prove an active connection.
		{"tcp6", "0A", "00000000000000000000000000000000:1234", "00000000000000000000000000000000:0000", false, false},
		{"udp6", "07", "00000000000000000000000000000000:1234", "00000000000000000000000000000000:0000", false, false},
		{"udp", "07", "00000000:1234", anyAddr, false, false},
		{"tcp", "01", local, external, false, false},
		{"udp", "01", local, local, true, true},
	} {
		connected, err := checkSocket(tc.kind, tc.state, tc.bind, tc.peer)
		if connected != tc.connected || (err == nil) != tc.valid {
			t.Errorf("wrong socket classification %+v", tc)
		}
	}
}
