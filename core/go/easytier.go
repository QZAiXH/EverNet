package core

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
)

type EasyTierConfig struct {
	Events        *DiagnosticEvents
	CorePath      string
	CLIPath       string
	NetworkName   string
	NetworkSecret string
	VirtualIPv4   string
	Relay         string
	Gates         []*OverlayGateListener
}

type EasyTierStatus struct {
	Running        bool
	Ready          bool
	RelayConnected bool
	PID            int
	Relay          string
	Error          string
}

type EasyTier struct {
	ctx     context.Context
	cancel  context.CancelFunc
	config  EasyTierConfig
	dir     string
	cleanup func() error

	mu       sync.Mutex
	child    *easyTierChild
	forwards map[string]netip.AddrPort
	closed   bool
	closeErr error
}

type easyTierChild struct {
	cmd  *exec.Cmd
	stop func() error
	done chan struct{}
	err  error
}

const easyTierManagementSocket = "management.sock"

func (tier *EasyTier) managementEndpoint() (string, string) {
	if runtime.GOOS == "windows" {
		return "--rpc-portal-pipe", filepath.Base(tier.dir)
	}
	return "--rpc-portal-unix", easyTierManagementSocket
}

func StartEasyTier(ctx context.Context, config EasyTierConfig) (*EasyTier, error) {
	started := time.Now()
	if err := validateTierConfig(&config); err != nil {
		config.Events.tierResult("validate", started, err, nil)
		return nil, err
	}
	return startEasyTier(ctx, config)
}

func validateTierConfig(config *EasyTierConfig) error {
	if !validS2Ref(config.NetworkName) || config.NetworkSecret == "" ||
		!utf8.ValidString(config.NetworkSecret) || strings.ContainsRune(config.NetworkSecret, 0) {
		return errors.New("EasyTier requires a named private network and its secret")
	}
	ip, err := netip.ParsePrefix(config.VirtualIPv4)
	if err != nil || !ip.Addr().Is4() || !ip.Addr().IsGlobalUnicast() {
		return errors.New("invalid EasyTier virtual IPv4 prefix")
	}
	if config.Relay, err = validateEasyTierRelay(config.Relay); err != nil {
		return err
	}
	config.Gates = slices.Clone(config.Gates)
	for _, gate := range config.Gates {
		if gate == nil || gate.listener == nil {
			return errors.New("invalid EasyTier Gate listener")
		}
	}
	return nil
}

func startEasyTier(ctx context.Context, config EasyTierConfig) (*EasyTier, error) {
	started := time.Now()
	dir, cleanup, err := newTierDirectory()
	config.Events.tierResult("directory", started, err, nil)
	if err != nil {
		return nil, err
	}
	for index, gate := range config.Gates {
		if !gate.retain() {
			for _, retained := range config.Gates[:index] {
				retained.release()
			}
			return nil, errors.Join(errors.New("closed EasyTier Gate listener"), cleanup())
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	supervisor := &EasyTier{
		ctx: ctx, cancel: cancel, config: config, dir: dir, cleanup: cleanup, forwards: make(map[string]netip.AddrPort),
	}
	if err := supervisor.startLocked(); err != nil {
		supervisor.Close()
		return nil, err
	}
	go func() {
		<-ctx.Done()
		supervisor.Close()
	}()
	return supervisor, nil
}

func reserveEasyTierListenerAddress() (string, error) {
	// WSL2 mirrored networking can route 127.0.0.1 via loopback0 while EasyTier listens on lo.
	if runtime.GOOS == "linux" {
		if l, err := net.Listen("tcp4", "127.0.0.2:0"); err == nil {
			return l.Addr().String(), l.Close()
		}
	}
	return reserveLoopbackAddress()
}

func reserveLoopbackAddress() (string, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := listener.Addr().String()
	return addr, listener.Close()
}

func validateEasyTierRelay(address string) (string, error) {
	relay, err := url.Parse(address)
	if err != nil || relay.User != nil || relay.Hostname() == "" || !validAuthority(relay) ||
		strings.ContainsAny(address, "?#") || (relay.Path != "" && relay.Path != "/") || relay.Port() == "" {
		return "", errors.New("invalid EasyTier relay endpoint")
	}
	switch relay.Scheme {
	case "tcp", "udp", "quic", "ws", "wss":
		return relay.String(), nil
	}
	return "", errors.New("invalid EasyTier relay transport")
}

func overlayAddress(address string) (netip.AddrPort, error) {
	parsed, err := netip.ParseAddrPort(address)
	if err != nil || !parsed.Addr().Is4() || !parsed.Addr().IsGlobalUnicast() || parsed.Port() == 0 {
		return netip.AddrPort{}, errors.New("invalid EasyTier Gate address")
	}
	return parsed, nil
}

func (tier *EasyTier) configLocked() string {
	var config strings.Builder
	fmt.Fprintf(&config, "ipv4 = %q\nlisteners = []\nstun_servers = []\nstun_servers_v6 = []\nudp_whitelist = [\"0\"]\n",
		tier.config.VirtualIPv4)
	ports := make([]string, 0, len(tier.config.Gates))
	if len(tier.config.Gates) == 0 {
		ports = append(ports, `"0"`)
	}
	for _, gate := range tier.config.Gates {
		ports = append(ports, strconv.Quote(strconv.Itoa(int(gate.Port()))))
	}
	fmt.Fprintf(&config, "tcp_whitelist = [%s]\n", strings.Join(ports, ","))
	fmt.Fprintf(&config, "\n[network_identity]\nnetwork_name = %s\nnetwork_secret = %s\n",
		easyTierTOMLString(tier.config.NetworkName), easyTierTOMLString(tier.config.NetworkSecret))
	fmt.Fprintf(&config, "\n[[peer]]\nuri = %s\n", easyTierTOMLString(tier.config.Relay))
	config.WriteString("\n[flags]\nno_tun = true\nbind_device = false\nuse_smoltcp = true\ndisable_p2p = true\ndisable_udp_hole_punching = true\ndisable_tcp_hole_punching = true\ndisable_upnp = true\nenable_ipv6 = false\naccept_dns = false\nprivate_mode = true\nenable_encryption = true\nencryption_algorithm = \"aes-gcm\"\n")
	for bind, dest := range tier.forwards {
		fmt.Fprintf(&config, "\n[[port_forward]]\nproto = \"tcp\"\nbind_addr = %q\ndst_addr = %q\n", bind, dest.String())
	}
	return config.String()
}

func easyTierTOMLString(value string) string {
	encoded, _ := json.Marshal(value)
	return strings.ReplaceAll(string(encoded), "\x7f", `\u007f`)
}

func (tier *EasyTier) writeConfigLocked() (string, error) {
	file, err := os.CreateTemp(tier.dir, "network-*.toml")
	if err != nil {
		return "", err
	}
	_, writeErr := file.WriteString(tier.configLocked())
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", errors.Join(err, os.Remove(file.Name()))
	}
	return file.Name(), nil
}

func easyTierEnv() []string {
	env := os.Environ()
	return slices.DeleteFunc(env, func(entry string) bool { return strings.HasPrefix(strings.ToUpper(entry), "ET_") })
}

func (tier *EasyTier) startLocked() error {
	events := tier.config.Events
	started := time.Now()
	core, cli, err := verifiedEasyTierPair(tier.config.CorePath, tier.config.CLIPath)
	events.tierResult("verify", started, err, nil)
	if err != nil {
		return err
	}
	tier.config.CorePath, tier.config.CLIPath = core, cli
	started = time.Now()
	configPath, err := tier.writeConfigLocked()
	events.tierResult("config", started, err, nil)
	if err != nil {
		return err
	}
	if err := tier.ctx.Err(); err != nil {
		return errors.Join(err, os.Remove(configPath))
	}
	flag, endpoint := tier.managementEndpoint()
	cmd := exec.Command(tier.config.CorePath, "--config-file", configPath, "--disable-env-parsing",
		flag, endpoint)
	cmd.Dir = tier.dir
	cmd.Env = easyTierEnv()
	started = time.Now()
	events.record("easytier", diaglog.Event{Op: "tier", Stage: "spawn", ArgKind: "private_config", Outcome: "start"})
	wait, stop, err := startTierChild(cmd)
	events.tierCommandResult("spawn", "private_config", started, err, nil)
	if err != nil {
		return errors.Join(err, os.Remove(configPath))
	}
	child := &easyTierChild{cmd: cmd, stop: stop, done: make(chan struct{})}
	tier.child = child
	go func() {
		child.err = wait()
		events.tierResult("exit", started, child.err, cmd.ProcessState)
		if runtime.GOOS == "windows" {
			// stop is a sync.OnceValue on Windows, shared with the natural exit path.
			events.tierResult("job", started, stop(), nil)
		}
		_ = os.Remove(configPath)
		_ = os.Remove(filepath.Join(tier.dir, easyTierManagementSocket))
		close(child.done)
	}()
	return nil
}

func (tier *EasyTier) stopLocked() error {
	child := tier.child
	if child == nil {
		return nil
	}
	select {
	case <-child.done:
		return nil
	default:
	}
	started := time.Now()
	err := child.stop()
	tier.config.Events.tierResult("stop", started, err, nil)
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	select {
	case <-child.done:
		return nil
	case <-time.After(5 * time.Second):
		return errors.New("EasyTier process did not exit after termination")
	}
}

func (tier *EasyTier) runningLocked() bool {
	if tier.closed || tier.child == nil {
		return false
	}
	select {
	case <-tier.child.done:
		return false
	default:
		return true
	}
}

// Reconnect renews the transport while preserving listener and forward addresses.
func (tier *EasyTier) Reconnect() error {
	tier.mu.Lock()
	defer tier.mu.Unlock()
	if tier.closed || tier.ctx.Err() != nil {
		return net.ErrClosed
	}
	return tier.restartForwardsLocked()
}

func (tier *EasyTier) SetRelay(address string) error {
	relay, err := validateEasyTierRelay(address)
	if err != nil {
		return err
	}
	tier.mu.Lock()
	defer tier.mu.Unlock()
	if tier.closed || tier.ctx.Err() != nil {
		return net.ErrClosed
	}
	if relay == tier.config.Relay && tier.runningLocked() {
		return nil
	}
	previous := tier.config.Relay
	if err := tier.stopLocked(); err != nil {
		return err
	}
	tier.config.Relay = relay
	if err := tier.startLocked(); err != nil {
		tier.config.Relay = previous
		return errors.Join(err, tier.startLocked())
	}
	return nil
}

func (tier *EasyTier) Close() error {
	tier.cancel()
	tier.mu.Lock()
	defer tier.mu.Unlock()
	if tier.closed {
		return tier.closeErr
	}
	if err := tier.stopLocked(); err != nil {
		return err
	}
	tier.closed = true
	for _, gate := range tier.config.Gates {
		gate.release()
	}
	started := time.Now()
	tier.closeErr = tier.cleanup()
	tier.config.Events.tierResult("cleanup", started, tier.closeErr, nil)
	return tier.closeErr
}

func (tier *EasyTier) Status(ctx context.Context) EasyTierStatus {
	tier.mu.Lock()
	defer tier.mu.Unlock()
	status := EasyTierStatus{Running: tier.runningLocked(), Relay: tier.config.Relay}
	if !status.Running {
		if !tier.closed && tier.child != nil && tier.child.err != nil {
			status.Error = "EasyTier process exited"
		}
		return status
	}
	status.PID = tier.child.cmd.Process.Pid
	if _, err := tier.cliLocked(ctx, "node", "info"); err != nil {
		status.Error = "EasyTier management endpoint unavailable"
		return status
	}
	status.Ready = true
	output, err := tier.cliLocked(ctx, "connector", "list")
	if err != nil {
		status.Error = "EasyTier connector state unavailable"
		return status
	}
	var connectors []struct {
		URL struct {
			Value string `json:"url"`
		} `json:"url"`
		Status *int `json:"status"`
	}
	if json.Unmarshal(output, &connectors) != nil {
		status.Error = "invalid EasyTier connector state"
		return status
	}
	for _, connector := range connectors {
		if strings.TrimSuffix(connector.URL.Value, "/") == strings.TrimSuffix(status.Relay, "/") &&
			(connector.Status == nil || *connector.Status == 0) {
			status.RelayConnected = true
			break
		}
	}
	return status
}

// Only the fixed command and subcommand select a category. Never record
// command arguments, which can contain relay addresses and local endpoints.
func tierCommandKind(args []string) string {
	if len(args) < 2 {
		return "unknown"
	}
	switch [2]string{args[0], args[1]} {
	case [2]string{"node", "info"}:
		return "node_info"
	case [2]string{"connector", "list"}:
		return "connector_list"
	case [2]string{"route", "list"}:
		return "route_list"
	case [2]string{"port-forward", "add"}:
		return "forward_add"
	case [2]string{"port-forward", "remove"}:
		return "forward_remove"
	}
	return "unknown"
}

func (tier *EasyTier) cliLocked(ctx context.Context, args ...string) ([]byte, error) {
	if !tier.runningLocked() {
		return nil, net.ErrClosed
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	manifest, err := readEasyTierManifest(filepath.Dir(tier.config.CLIPath))
	if err != nil {
		return nil, err
	}
	if err := verifyEasyTierBinary(tier.config.CLIPath, manifest.CLISHA256); err != nil {
		return nil, err
	}
	flag, endpoint := tier.managementEndpoint()
	cmd := exec.CommandContext(ctx, tier.config.CLIPath,
		append([]string{flag, endpoint, "-o", "json"}, args...)...)
	cmd.Dir, cmd.Env = tier.dir, easyTierEnv()
	stage := "unix_socket"
	if runtime.GOOS == "windows" {
		stage = "named_pipe"
	}
	started := time.Now()
	kind := tierCommandKind(args)
	tier.config.Events.record("easytier", diaglog.Event{Op: "tier", Stage: stage, ArgKind: kind, Outcome: "start"})
	output, err := tierCLIOutput(ctx, cmd)
	tier.config.Events.tierCommandResult(stage, kind, started, err, cmd.ProcessState)
	return output, err
}

func (tier *EasyTier) forwardGate(ctx context.Context, destination netip.AddrPort) (string, func() error, error) {
	tier.mu.Lock()
	defer tier.mu.Unlock()
	if !tier.runningLocked() {
		return "", nil, net.ErrClosed
	}
	local, _ := netip.ParsePrefix(tier.config.VirtualIPv4)
	if destination.Addr() == local.Addr() {
		return "", nil, errors.New("EasyTier Visitor requires a remote Gate")
	}
	bind, err := reserveEasyTierListenerAddress()
	if err != nil {
		return "", nil, err
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	// Once sent, the add must finish under the supervisor's bounded CLI
	// timeout. Losing its acknowledgement would require restarting all flows.
	if _, err := tier.cliLocked(tier.ctx, "port-forward", "add", "tcp", bind, destination.String()); err != nil {
		return "", nil, errors.Join(err, tier.restartForwardsLocked())
	}
	if err := ctx.Err(); err != nil {
		return "", nil, errors.Join(err, tier.removeForwardLocked(bind, destination))
	}
	tier.forwards[bind] = destination
	return bind, sync.OnceValue(func() error {
		tier.mu.Lock()
		defer tier.mu.Unlock()
		delete(tier.forwards, bind)
		return tier.removeForwardLocked(bind, destination)
	}), nil
}

func (tier *EasyTier) removeForwardLocked(bind string, destination netip.AddrPort) error {
	if !tier.runningLocked() {
		return nil
	}
	_, err := tier.cliLocked(tier.ctx, "port-forward", "remove", "tcp", bind, destination.String())
	if err == nil {
		return nil
	}
	if restartErr := tier.restartForwardsLocked(); restartErr != nil {
		return errors.Join(err, restartErr)
	}
	return nil
}

func (tier *EasyTier) restartForwardsLocked() error {
	if err := tier.stopLocked(); err != nil {
		return err
	}
	if tier.ctx.Err() != nil {
		return nil
	}
	return tier.startLocked()
}

func (tier *EasyTier) dialGate(ctx context.Context, destination netip.AddrPort, bind string) (net.Conn, error) {
	tier.mu.Lock()
	defer tier.mu.Unlock()
	if tier.forwards[bind] != destination {
		return nil, net.ErrClosed
	}
	if err := tier.checkRouteLocked(ctx, destination.Addr()); err != nil {
		return nil, err
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", bind)
}

func (tier *EasyTier) gateKey() []byte {
	mac := hmac.New(sha256.New, []byte(tier.config.NetworkSecret))
	mac.Write([]byte("evernet.s2.easytier-gate-key.v1\n"))
	mac.Write([]byte(tier.config.NetworkName))
	return mac.Sum(nil)
}

func (tier *EasyTier) checkGateRoute(ctx context.Context, destination netip.AddrPort) error {
	tier.mu.Lock()
	defer tier.mu.Unlock()
	return tier.checkRouteLocked(ctx, destination.Addr())
}

func (tier *EasyTier) checkRouteLocked(ctx context.Context, destination netip.Addr) error {
	output, err := tier.cliLocked(ctx, "route", "list")
	if err != nil {
		return err
	}
	var routes []struct {
		IPv4    string `json:"ipv4"`
		PathLen int    `json:"path_len"`
	}
	if err := json.Unmarshal(output, &routes); err != nil {
		return err
	}
	for _, route := range routes {
		ip, _, _ := strings.Cut(route.IPv4, "/")
		if ip == destination.String() && route.PathLen > 0 {
			return nil
		}
	}
	return errors.New("EasyTier Gate has no overlay route")
}

func (e *DiagnosticEvents) RecoverEasyTier() error {
	started := time.Now()
	err := RecoverEasyTier()
	e.tierResult("recover", started, err, nil)
	return err
}

func (e *DiagnosticEvents) tierResult(stage string, started time.Time, err error, state *os.ProcessState) {
	e.tierCommandResult(stage, "", started, err, state)
}

func (e *DiagnosticEvents) tierCommandResult(stage, kind string, started time.Time, err error, state *os.ProcessState) {
	if e == nil {
		return
	}
	event := measured("tier", stage, started, err)
	event.ArgKind = kind
	if event.ErrKind == "ipc_error" {
		event.ErrKind = "failed"
	}
	if state != nil {
		code := state.ExitCode()
		event.ExitCode = &code
	}
	e.record("easytier", event)
}
