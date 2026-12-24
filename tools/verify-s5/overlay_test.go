package verifys5

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

type relayProcess struct {
	dir, bundle, address string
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
	dir, err := os.MkdirTemp("", "evernet-s5-relay-")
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

func (relay *relayProcess) start(t *testing.T, ctx context.Context) {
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
	done := make(chan struct{})
	var exit error
	go func() {
		exit = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		if ctx.Err() == nil {
			select {
			case <-done:
				t.Errorf("EasyTier relay exited before shutdown: %v", exit)
			default:
			}
		}
		cancel()
		<-done
		if cmd.ProcessState == nil {
			t.Error("EasyTier relay was not reaped")
		}
	})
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

type chatNetwork struct {
	listener      *core.OverlayGateListener
	node, visitor *core.EasyTier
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
	network, secret := "evernet-s5-"+randomHex(6), randomHex(32)
	bundle, err := filepath.Abs(*verifyS5EasyTier)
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
	return chatNetwork{l, node, visitor, dst}
}
