package verifys2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const tcpWait = 6 * time.Second

type echoTarget struct {
	address  string
	accepted atomic.Uint64
}

func startEcho(t *testing.T, ctx context.Context) *echoTarget {
	t.Helper()
	listener := listenTCP(t)
	ctx, cancel := context.WithCancel(ctx)
	target := &echoTarget{address: listener.Addr().String()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var flows sync.WaitGroup
		defer flows.Wait()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			target.accepted.Add(1)
			flows.Go(func() {
				defer conn.Close()
				stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
				defer stop()
				_, _ = io.Copy(conn, conn)
			})
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		<-done
	})
	return target
}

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
	listener := listenTCP(t)
	address := "tcp://" + listener.Addr().String()
	require(t, "release relay listen address", listener.Close())
	dir, err := os.MkdirTemp("", "evernet-s2-relay-")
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

type dataPath struct {
	name      string
	endpoints *v1.ServiceEndpoints
	a, b      *core.EasyTier
	provider  *core.EasyTier
	relay     *relayProcess
	relayKey  []byte
	stopRelay func()
	target    *echoTarget
	audience  string
}

func startDataPath(t *testing.T, ctx context.Context, name, bundle string, gateClient *core.S2Client,
	deviceRef string, publish func(*v1.ServiceEndpoints, uint32) string) (*dataPath, string) {
	t.Helper()
	path := &dataPath{name: name, target: startEcho(t, ctx), audience: deviceRef}
	keys, err := gateClient.PermitSigningKeys(ctx)
	require(t, "fetch Gate Permit signing keys", err)
	var serve func(context.Context, *core.TCPGate) error
	if name == "direct" {
		listener := listenTCP(t)
		cert, err := core.NewGateCertificate()
		require(t, "issue direct Gate certificate", err)
		pin, err := core.GateTLSFingerprint(cert)
		require(t, "compute direct Gate TLS pin", err)
		path.endpoints = &v1.ServiceEndpoints{Direct: &v1.DirectServiceEndpoint{GateAddress: listener.Addr().String(), TlsSpkiSha256: pin}}
		serve = func(ctx context.Context, gate *core.TCPGate) error { return gate.ServeDirect(ctx, listener, cert) }
	} else {
		listener, err := core.ListenOverlayGate()
		require(t, "listen on the dedicated overlay Gate", err)
		t.Cleanup(func() { require(t, "close overlay Gate listener", listener.Close()) })
		network, secret := "evernet-s2-"+encode(randomBytes(12)), encode(randomBytes(32))
		path.relay = newRelay(t, bundle, network, secret)
		path.relayKey = gateRelayKey(network, secret)
		config := core.EasyTierConfig{
			CorePath: filepath.Join(bundle, "easytier-core"), CLIPath: filepath.Join(bundle, "easytier-cli"),
			NetworkName: network, NetworkSecret: secret, Relay: path.relay.address,
			VirtualIPv4: "198.18.77.2/24", Gates: []*core.OverlayGateListener{listener},
		}
		path.provider = startTier(t, ctx, config)
		config.Gates = nil
		config.VirtualIPv4 = "198.18.77.3/24"
		path.a = startTier(t, ctx, config)
		config.VirtualIPv4 = "198.18.77.4/24"
		path.b = startTier(t, ctx, config)
		path.stopRelay = path.relay.start(t, ctx)
		path.waitForRelay(t, ctx)
		endpoint := net.JoinHostPort("198.18.77.2", strconv.Itoa(int(listener.Port())))
		path.endpoints = &v1.ServiceEndpoints{EasyTierGateAddress: &endpoint}
		serve = func(ctx context.Context, gate *core.TCPGate) error {
			return gate.ServeOverlay(ctx, listener, path.provider)
		}
	}
	resource := publish(path.endpoints, uint32(netip.MustParseAddrPort(path.target.address).Port()))
	state, err := gateClient.StartRevocationSync(ctx, deviceRef)
	require(t, "start Gate revocation sync", err)
	t.Cleanup(func() { require(t, "stop Gate revocation sync", state.Close()) })
	gate, err := core.NewTCPGate(state, keys, resource, path.target.address)
	require(t, "construct production TCP Gate", err)
	gateCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- serve(gateCtx, gate) }()
	t.Cleanup(func() {
		cancel()
		require(t, "stop TCP Gate", <-done)
	})
	return path, resource
}

func (path *dataPath) waitForRelay(t *testing.T, ctx context.Context) {
	t.Helper()
	eventually(t, ctx, 20*time.Second, "Provider, A and B connected to the private relay", func() error {
		for index, tier := range []*core.EasyTier{path.provider, path.a, path.b} {
			status := tier.Status(ctx)
			if !status.Ready || !status.RelayConnected || status.Relay != path.relay.address {
				return fmt.Errorf("node %d ready=%t, connected=%t: %s", index, status.Ready, status.RelayConnected, status.Error)
			}
		}
		return nil
	})
}

func (path *dataPath) verifyRelay(t *testing.T, ctx context.Context, proxy *core.VisitorProxy) {
	t.Helper()
	path.stopRelay()
	expectProxyDenial(t, proxy, tcpWait+time.Second)
	path.stopRelay = path.relay.start(t, ctx)
	path.waitForRelay(t, ctx)
	conn := waitForEcho(t, ctx, proxy)
	_ = conn.Close()
	t.Logf("PASS real TCP via %s through %s; relay stopped and access failed; relay restarted and access recovered",
		path.endpoints.GetEasyTierGateAddress(), path.relay.address)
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

func openEcho(ctx context.Context, proxy *core.VisitorProxy) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: tcpWait}).DialContext(ctx, "tcp", proxy.Address())
	if err != nil {
		return nil, err
	}
	if err := echo(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func waitForEcho(t *testing.T, ctx context.Context, proxy *core.VisitorProxy) net.Conn {
	t.Helper()
	var conn net.Conn
	eventually(t, ctx, 20*time.Second, "echo through the production VisitorProxy and Gate", func() error {
		var err error
		conn, err = openEcho(ctx, proxy)
		return err
	})
	return conn
}

func requireEcho(t *testing.T, ctx context.Context, proxy *core.VisitorProxy) net.Conn {
	t.Helper()
	conn, err := openEcho(ctx, proxy)
	require(t, "new TCP connection echoes bytes", err)
	return conn
}

func echo(conn net.Conn) error {
	payload := randomBytes(4096)
	if err := conn.SetDeadline(time.Now().Add(tcpWait)); err != nil {
		return err
	}
	if _, err := conn.Write(payload); err != nil {
		return err
	}
	result := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, result); err != nil {
		return err
	}
	if !bytes.Equal(payload, result) {
		return errors.New("echo payload mismatch")
	}
	return conn.SetDeadline(time.Time{})
}

func closedByPeer(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)
}

func expectClose(t *testing.T, conn net.Conn, deadline time.Time) time.Time {
	t.Helper()
	require(t, "bound the TCP disconnect observation", conn.SetReadDeadline(deadline))
	var data [1]byte
	count, err := conn.Read(data[:])
	at := time.Now()
	if count != 0 || !closedByPeer(err) {
		t.Fatalf("expected peer disconnect, got %d bytes and %v", count, err)
	}
	if at.After(deadline) {
		t.Fatalf("peer disconnect observed %s after the deadline", at.Sub(deadline))
	}
	return at
}

func expectProxyDenial(t *testing.T, proxy *core.VisitorProxy, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	conn, err := net.DialTimeout("tcp", proxy.Address(), within)
	require(t, "connect to the still-listening VisitorProxy for the denied flow", err)
	defer conn.Close()
	require(t, "bound denied TCP write", conn.SetWriteDeadline(deadline))
	if _, err := conn.Write(randomBytes(64)); err != nil && !closedByPeer(err) && !errors.Is(err, syscall.EPIPE) {
		require(t, "send denied TCP payload", err)
	}
	expectClose(t, conn, deadline)
}
