package verifys4

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	core "github.com/QZAiXH/EverNet/core/go"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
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
	listener := mustListen(t)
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

func gateRelayKey(network, secret string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = io.WriteString(mac, "evernet.s2.easytier-gate-key.v1\n"+network)
	return mac.Sum(nil)
}

// Cross-check each sidecar's own sockets against Linux network tables.
func loopbackOnly(t *testing.T, pid int) {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(dir)
	require(t, "sidecar descriptors", err)
	sockets := map[string]bool{}
	for _, e := range entries {
		target, _ := os.Readlink(filepath.Join(dir, e.Name()))
		sockets[target] = true
	}
	seen := false
	for _, kind := range []string{"tcp", "udp", "tcp6", "udp6"} {
		data, err := os.ReadFile("/proc/net/" + kind)
		require(t, "network table", err)
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 10 || !sockets["socket:["+fields[9]+"]"] {
				continue
			}
			ip, port, _ := strings.Cut(fields[2], ":")
			if port == "0000" {
				continue
			}
			if ip != "0100007F" && ip != "0000000000000000FFFF00000100007F" && ip != "00000000000000000000000001000000" {
				t.Fatal("non-loopback EasyTier traffic")
			}
			seen = true
		}
	}
	if !seen {
		t.Fatal("no live EasyTier sockets")
	}
}
func (f *fixture) transfer(t *testing.T) {
	x := f.file(t)
	a := x.listen(t, x.owner, x.seed, nil)
	b := x.permit(t, f.account(t, 1)[0])
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	direct := a.source(b, x.ContentID)
	peer := connect(t, direct)
	if peer.Conn.(*tls.Conn).ConnectionState().Version != tls.VersionTLS13 {
		t.Fatal("TLS version")
	}
	peer.Close()
	require(t, "pinned download", x.download(ctx, x.cache(t), direct, core.S4DownloadOptions{}))
	l, err := core.ListenOverlayGate()
	require(t, "overlay listener", err)
	t.Cleanup(func() { l.Close() })
	network, secret := "evernet-s4-"+randomHex(6), randomHex(32)
	bundle, err := filepath.Abs(*verifyS4EasyTier)
	require(t, "bundle", err)
	r := newRelay(t, bundle, network, secret)
	r.start(t, t.Context())
	node := startTier(t, t.Context(), core.EasyTierConfig{CorePath: filepath.Join(bundle, "easytier-core"), CLIPath: filepath.Join(bundle, "easytier-cli"), NetworkName: network, NetworkSecret: secret, Relay: r.address, VirtualIPv4: "198.18.77.2/24", Gates: []*core.OverlayGateListener{l}})
	done := make(chan error, 1)
	go func() { done <- a.gate.ServeOverlay(t.Context(), l, node) }()
	t.Cleanup(func() { require(t, "stop overlay", <-done) })
	eventually(t, ctx, 20*time.Second, "private relay route", func() error {
		st := node.Status(ctx)
		if !st.Ready || !st.RelayConnected || st.Relay != r.address {
			return fmt.Errorf("relay unavailable ready=%t running=%t err=%s", st.Ready, st.Running, st.Error)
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
		for _, route := range routes {
			if strings.Split(route.IP, "/")[0] == "198.18.77.2" && route.Length > 0 {
				return nil
			}
		}
		return errors.New("missing overlay route")
	})
	local := mustListen(t)
	bind := local.Addr().String()
	local.Close()
	dst := net.JoinHostPort("198.18.77.2", strconv.Itoa(int(l.Port())))
	require(t, "forward", r.cli(ctx, "port-forward", "add", "tcp", bind, dst))
	defer func() { require(t, "remove forward", r.cli(ctx, "port-forward", "remove", "tcp", bind, dst)) }()
	raw, _ := hex.DecodeString(x.ContentID)
	src := core.S4Source{Dial: func(ctx context.Context, sharing bool) (*core.S4Peer, error) {
		return core.DialS4FileGateOverlay(ctx, bind, gateRelayKey(network, secret), a.ref, b.token, b.sign(a.ref), raw, sharing)
	}}
	p := active(t, src)
	loopbackOnly(t, node.Status(ctx).PID)
	loopbackOnly(t, r.pid)
	p.Close()
	require(t, "overlay download", x.download(ctx, x.cache(t), src, core.S4DownloadOptions{}))
}
