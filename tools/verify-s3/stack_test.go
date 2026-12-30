package verifys3

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var (
	enabled     = flag.Bool("verify-s3", false, "run against a new isolated Compose project and Keychain")
	serverDir   = flag.String("verify-s3-server", "", "EverNet-server checkout")
	image       = flag.String("verify-s3-image", "", "local immutable control-plane image ID")
	entry       = flag.String("verify-s3-entry", "", "release Matrix entry executable for the container architecture")
	helper      = flag.String("verify-s3-helper", "", "native verify-s1 Helper with the S3 SDK probe")
	imageID     = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	pgVersion   = regexp.MustCompile(`^19[0-9]{4}$`)
	composeName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)
	liveRuns    atomic.Uint64
)

type object = map[string]any

func TestMain(tests *testing.M) {
	if len(os.Args) >= 4 && os.Args[1] == "-s3-launch" && (os.Args[2] == "test" || os.Args[2] == "helper") {
		registerS3Process(os.Args[2], os.Args[3])
		_ = syscall.Exec(os.Args[3], os.Args[3:], os.Environ())
		os.Exit(126)
	}
	flag.Parse()
	if *enabled {
		filter, _, _ := strings.Cut(flag.Lookup("test.run").Value.String(), "/")
		pattern, err := regexp.Compile(filter)
		if err != nil || !slices.ContainsFunc([]string{"TestS3Live", "TestS3ServerAndLegacy", "TestS3Native"}, pattern.MatchString) {
			_, _ = fmt.Fprintln(os.Stderr, "verify-s3 selected no known live verification entry")
			os.Exit(1)
		}
	}
	code := tests.Run()
	if code == 0 && *enabled && liveRuns.Load() == 0 {
		_, _ = fmt.Fprintln(os.Stderr, "verify-s3 ran no live verification entry")
		code = 1
	}
	os.Exit(code)
}

func require(t *testing.T, step string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s (%T)", step, err)
	}
}

func check(t *testing.T, ok bool, step string) {
	t.Helper()
	if !ok {
		t.Fatal(step)
	}
}

func text(value any) string {
	result, _ := value.(string)
	return result
}

func fields(value any) object {
	result, _ := value.(map[string]any)
	return result
}

func array(value any) []any {
	result, _ := value.([]any)
	return result
}

func randomHex(size int) string {
	return hex.EncodeToString(randomBytes(size))
}

func randomBytes(size int) []byte {
	result := make([]byte, size)
	rand.Read(result)
	return result
}

func overlayEnv(values map[string]string) []string {
	env := make([]string, 0, len(os.Environ())+len(values))
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if _, replaced := values[name]; !replaced {
			env = append(env, entry)
		}
	}
	for name, value := range values {
		env = append(env, name+"="+value)
	}
	return env
}

func fixtureContext(t *testing.T, timeout time.Duration) context.Context {
	t.Helper()
	if deadline, ok := t.Deadline(); ok {
		remaining := time.Until(deadline)
		timeout = min(timeout, remaining-min(2*time.Minute, remaining/4))
	}
	interrupt, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(interrupt, timeout)
	t.Cleanup(func() {
		if ctx.Err() != nil {
			t.Errorf("fixture context ended (%v)", ctx.Err())
		}
		cancel()
		stop()
	})
	return ctx
}

func trackChildren(t *testing.T, env map[string]string, binary string) string {
	t.Helper()
	tracker, err := os.Executable()
	require(t, "locate child tracker", err)
	root, err := os.MkdirTemp("/tmp", "evernet-s3-tracked-")
	require(t, "create private verification process directory", err)
	run := randomHex(16)
	ledger := filepath.Join(root, "processes")
	t.Cleanup(func() {
		delete(env, "TMPDIR")
		if reapTrackedChildren(t, ledger, run, binary) {
			removeFixtureRoot(t, root)
		} else {
			t.Errorf("could not prove child cleanup, retained private fixture at %s", root)
		}
	})
	scratch := filepath.Join(root, "work")
	require(t, "create private child fixture root", os.Mkdir(scratch, 0700))
	require(t, "create private verification process ledger", os.WriteFile(ledger, nil, 0600))
	launcher := filepath.Join(root, "launch")
	wrapper := filepath.Join(root, "evernet-matrix-helper")
	require(t, "stage child test launcher", os.WriteFile(launcher, []byte(`#!/bin/sh
set -eu
exec "$EVERNET_S3_TRACKER" -s3-launch test "$@"
`), 0700))
	require(t, "stage tracked Helper launcher", os.WriteFile(wrapper, []byte(`#!/bin/sh
set -eu
exec "$EVERNET_S3_TRACKER" -s3-launch helper "$EVERNET_S3_TRACKED_HELPER" "$@"
`), 0700))
	env["EVERNET_S3_RUN"], env["EVERNET_S3_TRACKER"] = run, tracker
	env["TMPDIR"], env["EVERNET_S3_PID_LEDGER"] = scratch, ledger
	env["EVERNET_S3_TRACKED_HELPER"], env["EVERNET_S3_TEST_LAUNCHER"] = binary, launcher
	return wrapper
}

func removeFixtureRoot(t *testing.T, root string) {
	t.Helper()
	keys := 0
	err := filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err == nil && strings.Contains(entry.Name(), ".keychain") {
			keys++
		}
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		t.Error("cannot inspect isolated Keychain directory")
	}
	if os.RemoveAll(root) != nil {
		t.Error("could not remove isolated fixture directory")
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Error("isolated Keychain or temporary files survived cleanup")
	} else {
		t.Logf("scenario=%s private directory removed Keychain files before=%d remaining=0", safeTestName(t.Name()), keys)
	}
}

type trackedChild struct {
	start, role string
}

func trackedChildren(ledger, run string) (map[int]trackedChild, map[string]int, bool) {
	raw, err := os.ReadFile(ledger)
	if err != nil || run == "" || len(raw) > 0 && raw[len(raw)-1] != '\n' {
		return nil, nil, false
	}
	children := make(map[int]trackedChild)
	counts := make(map[string]int)
	for line := range strings.SplitSeq(string(raw), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, " ")
		if len(parts) != 4 || parts[0] != run || len(parts[1]) < 26 || filepath.Base(parts[1]) != parts[1] {
			return nil, nil, false
		}
		role := parts[2]
		pid, err := strconv.Atoi(parts[3])
		if err != nil || pid <= 1 || pid > 1<<31-1 || pid == os.Getpid() || (role != "test" && role != "host" && role != "helper") {
			return nil, nil, false
		}
		children[pid] = trackedChild{start: parts[1], role: role}
		counts[role]++
	}
	return children, counts, true
}

func (child trackedChild) stop(ledger, run, binary string, pid int) bool {
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	defer process.Release()
	file, err := os.Open(ledger + "." + child.start)
	if err != nil {
		return false
	}
	defer file.Close()
	wire, err := io.ReadAll(io.LimitReader(file, 512))
	name, ok := strings.CutPrefix(string(wire), run+" "+child.role+" ")
	if err != nil || !ok || !(child.role == "helper" && name == filepath.Base(binary) || child.role == "host" && name == "desktop.test" ||
		child.role == "test" && (name == "data.test" || name == "s2.test" || name == "matrix-entry.test" || name == "desktop.test" || name == "legacy.test")) {
		return false
	}
	lock := syscall.Flock_t{Type: syscall.F_RDLCK}
	if syscall.FcntlFlock(file.Fd(), syscall.F_GETLK, &lock) != nil || lock.Type != syscall.F_WRLCK || int(lock.Pid) != pid {
		return false
	}
	return process.Kill() == nil
}

func reapTrackedChildren(t *testing.T, ledger, run, binary string) bool {
	t.Helper()
	children, counts, valid := trackedChildren(ledger, run)
	if !valid {
		t.Error("invalid or foreign verification process ledger")
		return false
	}
	remaining := func() int {
		for pid := range children {
			if syscall.Kill(pid, 0) == syscall.ESRCH {
				delete(children, pid)
			}
		}
		return len(children)
	}
	wait := func() {
		deadline := time.Now().Add(5 * time.Second)
		for remaining() != 0 && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
	}
	wait()
	fallback, unverified := len(children), 0
	for pid, child := range children {
		if !child.stop(ledger, run, binary, pid) {
			unverified++
		}
	}
	wait()
	t.Logf("scenario=%s tracked child tests=%d hosts=%d Helpers=%d fallback=%d remaining=%d unverified=%d",
		safeTestName(t.Name()), counts["test"], counts["host"], counts["helper"], fallback, len(children), unverified)
	if fallback != 0 || len(children) != 0 {
		t.Error("tracked verification processes did not exit normally")
	}
	return unverified == 0 && len(children) == 0
}

func childCommand(ctx context.Context, executable string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, executable, args...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	command.WaitDelay = 5 * time.Second
	return command
}

func TestS3ChildCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	command := childCommand(ctx, "/bin/sh", "-c", `sleep 60 &
printf '%s\n' "$!"
wait`)
	stream, err := command.StdoutPipe()
	require(t, "open child readiness pipe", err)
	require(t, "start a process group with a child", command.Start())
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Wait()
		}
	})
	line, err := bufio.NewReader(stream).ReadString('\n')
	require(t, "read descendant readiness", err)
	descendant, err := strconv.Atoi(strings.TrimSpace(line))
	require(t, "read descendant PID", err)
	check(t, descendant > 1 && descendant != command.Process.Pid, "readiness did not identify the spawned descendant")
	group, err := syscall.Getpgid(descendant)
	require(t, "read descendant process group", err)
	check(t, group == command.Process.Pid, "descendant did not inherit the fixture process group")
	cancel()
	check(t, command.Wait() != nil, "child process did not terminate on context cancellation")
	eventually(t, t.Context(), "descendant was still running after cancellation", 5*time.Second, func() bool {
		probe := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(descendant))
		raw, err := probe.Output()
		return (err != nil && syscall.Kill(descendant, 0) == syscall.ESRCH) ||
			strings.HasPrefix(strings.TrimSpace(string(raw)), "Z")
	})
}

func TestS3TrackedChildExit(t *testing.T) {
	var scratch string
	t.Run("launch", func(t *testing.T) {
		env := map[string]string{}
		trackChildren(t, env, "")
		scratch = env["TMPDIR"]
		for _, status := range []int{0, 7} {
			child := childCommand(t.Context(), env["EVERNET_S3_TEST_LAUNCHER"], "/bin/sh", "-c", "exit "+strconv.Itoa(status))
			child.Env = overlayEnv(env)
			require(t, "start tracked child", child.Start())
			err := child.Wait()
			check(t, (err == nil) == (status == 0) && child.ProcessState.ExitCode() == status, "launcher changed the child exit status")
			wire, err := os.ReadFile(env["EVERNET_S3_PID_LEDGER"])
			require(t, "read child process ledger", err)
			check(t, strings.HasSuffix(string(wire), "test "+strconv.Itoa(child.Process.Pid)+"\n"), "launcher did not preserve the tracked child PID")
			records := strings.Split(strings.TrimSpace(string(wire)), "\n")
			current := strings.Fields(records[len(records)-1])
			check(t, len(current) == 4 && current[0] == env["EVERNET_S3_RUN"] && current[1] != "",
				"child record lacks private run and process launch identity")
			if len(records) > 1 {
				check(t, strings.Fields(records[0])[1] != current[1], "two launches share a process identity")
			}
		}
	})
	if scratch != "" {
		_, err := os.Stat(scratch)
		check(t, os.IsNotExist(err), "tracked child work directory survived cleanup")
	}
}

func TestS3TrackedChildOwnership(t *testing.T) {
	const binary = "/bin/sh"
	first, second := map[string]string{}, map[string]string{}
	firstWrapper := trackChildren(t, first, binary)
	secondWrapper := trackChildren(t, second, binary)
	launch := func(wrapper string, env map[string]string) (*exec.Cmd, trackedChild, io.WriteCloser) {
		t.Helper()
		child := childCommand(t.Context(), wrapper, "-c", `printf 'ready\n'; read -r finish || exit 0`)
		child.Env = overlayEnv(env)
		input, err := child.StdinPipe()
		require(t, "open tracked fixture input", err)
		output, err := child.StdoutPipe()
		require(t, "open tracked fixture output", err)
		require(t, "start tracked fixture", child.Start())
		t.Cleanup(func() {
			_ = input.Close()
			if child.ProcessState == nil {
				_ = child.Wait()
			}
		})
		line, err := bufio.NewReader(output).ReadString('\n')
		require(t, "wait for actual process after exec", err)
		check(t, line == "ready\n", "tracked child never reached its executable")
		entries, _, ok := trackedChildren(env["EVERNET_S3_PID_LEDGER"], env["EVERNET_S3_RUN"])
		record := entries[child.Process.Pid]
		check(t, ok && record.role == "helper", "live launch was not recorded")
		return child, record, input
	}
	previous, stale, input := launch(firstWrapper, first)
	require(t, "release earlier launch", input.Close())
	require(t, "earlier launch did not exit normally", previous.Wait())
	current, own, _ := launch(firstWrapper, first)
	other, foreign, otherInput := launch(secondWrapper, second)
	ledger, run := first["EVERNET_S3_PID_LEDGER"], first["EVERNET_S3_RUN"]
	otherLedger, otherRun := second["EVERNET_S3_PID_LEDGER"], second["EVERNET_S3_RUN"]
	check(t, run != otherRun, "two private verification runs share an identity")
	t.Run("stale_ledger", func(t *testing.T) {
		_, _, ok := trackedChildren(ledger, otherRun)
		check(t, !ok, "an earlier run's ledger was accepted")
		check(t, !stale.stop(ledger, run, binary, current.Process.Pid), "expired launch was able to signal a reused PID")
	})
	t.Run("same_name_different_run", func(t *testing.T) {
		check(t, !foreign.stop(otherLedger, run, binary, other.Process.Pid), "foreign run accepted the current identity")
		check(t, !own.stop(ledger, run, binary, other.Process.Pid), "live record matched the wrong process")
		check(t, !own.stop(ledger, run, "/bin/other", current.Process.Pid), "wrong executable was accepted")
		require(t, "release independent child", otherInput.Close())
		require(t, "same-name child did not exit normally", other.Wait())
	})
	t.Run("owned_survivor", func(t *testing.T) {
		check(t, own.stop(ledger, run, binary, current.Process.Pid), "could not stop the proven surviving process")
		check(t, current.Wait() != nil && current.ProcessState.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL,
			"the live fixture did not receive the fallback signal")
	})
}

func TestS3TrackedChildHost(t *testing.T) {
	if os.Getenv("EVERNET_VERIFY_S3_CHILD") == "1" && filepath.Base(os.Args[0]) == "desktop.test" {
		_, _ = fmt.Fprintln(os.Stdout, "ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	env := map[string]string{"EVERNET_VERIFY_S3_CHILD": "1"}
	trackChildren(t, env, "")
	executable, err := os.Executable()
	require(t, "resolve child identity test", err)
	host := filepath.Join(env["TMPDIR"], "desktop.test")
	require(t, "stage host identity test", os.Symlink(executable, host))
	child := childCommand(t.Context(), host, "-test.run=^TestS3TrackedChildHost$")
	child.Env = overlayEnv(env)
	input, err := child.StdinPipe()
	require(t, "open host input", err)
	output, err := child.StdoutPipe()
	require(t, "open host output", err)
	require(t, "launch independent host", child.Start())
	defer func() {
		_ = input.Close()
		if child.ProcessState == nil {
			_ = child.Wait()
		}
	}()
	line, err := bufio.NewReader(output).ReadString('\n')
	require(t, "wait for host registration", err)
	check(t, line == "ready\n", "host never reached its own entry point")
	ledger, run := env["EVERNET_S3_PID_LEDGER"], env["EVERNET_S3_RUN"]
	children, counts, ok := trackedChildren(ledger, run)
	check(t, ok && len(children) == 1 && counts["host"] == 1, "host did not register its own launch")
	check(t, children[child.Process.Pid].stop(ledger, run, "", child.Process.Pid), "host lock was not owned by the live host")
	check(t, child.Wait() != nil, "host ignored its fallback signal")
	if *desktopDir != "" {
		t.Run("compile_desktop", func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "desktop.test")
			build(t, t.Context(), *desktopDir, "test", "-mod=readonly", "-overlay", nativeTrackerOverlay(t, *desktopDir),
				"-tags", "verify_s3_desktop", "-c", "-o", target, "./apps/desktop")
			program, err := os.ReadFile(target)
			require(t, "read compiled desktop test", err)
			check(t, bytes.Contains(program, []byte("EVERNET_S3_PID_LEDGER")), "desktop build omitted its process registration")
		})
	}
}

type stack struct {
	project, matrix, control string
	container                string
	ca, postgres             string
	env                      map[string]string
	compose                  []string
	offline                  atomic.Bool
	native                   *matrixTap
}

func (stack *stack) docker(ctx context.Context, args ...string) (string, error) {
	command := childCommand(ctx, "docker", args...)
	command.Env = overlayEnv(stack.env)
	result, err := command.Output()
	return strings.TrimSpace(string(result)), err
}

func (stack *stack) run(t *testing.T, ctx context.Context, args ...string) string {
	t.Helper()
	result, err := stack.docker(ctx, append(slices.Clone(stack.compose), args...)...)
	require(t, "Compose "+args[0]+" failed", err)
	return result
}

func (stack *stack) psql(t *testing.T, ctx context.Context, sql, variable string) string {
	t.Helper()
	args := append(slices.Clone(stack.compose), "exec", "-T", "postgres",
		"psql", "-U", "postgres", "-d", "evernet", "-Atq", "-v", "ON_ERROR_STOP=1", "-v", variable)
	command := childCommand(ctx, "docker", args...)
	command.Env = overlayEnv(stack.env)
	command.Stdin = strings.NewReader(sql + "\n")
	output, err := command.Output()
	require(t, "update isolated PostgreSQL fixture", err)
	return strings.TrimSpace(string(output))
}

func (stack *stack) endpoint(t *testing.T, ctx context.Context, service, port string) string {
	t.Helper()
	address := stack.run(t, ctx, "port", service, port)
	host, _, err := net.SplitHostPort(address)
	check(t, err == nil && host == "127.0.0.1", "expected a published loopback endpoint")
	return "http://" + address
}

func isolatedMatrixBindings(published, hostPort, sockets string) bool {
	type binding struct{ HostIP, HostPort string }
	var ports map[string][]binding
	number, err := strconv.ParseUint(hostPort, 10, 16)
	if err != nil || number == 0 || json.Unmarshal([]byte(published), &ports) != nil ||
		!slices.Equal(ports["8008/tcp"], []binding{{"127.0.0.1", hostPort}}) {
		return false
	}
	for endpoint, bindings := range ports {
		if endpoint != "8008/tcp" && len(bindings) != 0 {
			return false
		}
	}
	tables, entries, upstreams := 0, 0, 0
	for line := range strings.SplitSeq(strings.TrimSpace(sockets), "\n") {
		row := strings.Fields(line)
		if len(row) < 4 {
			return false
		}
		if row[0] == "sl" && row[1] == "local_address" && row[3] == "st" {
			tables++
			continue
		}
		address, port, ok := strings.Cut(row[1], ":")
		ip, ipErr := hex.DecodeString(address)
		number, portErr := strconv.ParseUint(port, 16, 16)
		state, stateErr := strconv.ParseUint(row[3], 16, 8)
		if !ok || ipErr != nil || portErr != nil || stateErr != nil || state == 0 || state > 0x0c || len(port) != 4 || len(row[3]) != 2 ||
			tables != 1 && tables != 2 || tables == 1 && len(ip) != 4 || tables == 2 && len(ip) != 16 {
			return false
		}
		if state != 0x0a {
			continue
		}
		switch number {
		case 8008:
			if !net.IP(ip).IsUnspecified() {
				return false
			}
			entries++
		case 8009:
			if address != "0100007F" {
				return false
			}
			upstreams++
		case 8448:
			return false
		default:
			if address != "0B00007F" {
				return false
			}
		}
	}
	return tables == 2 && entries == 1 && upstreams == 1
}

func (stack *stack) verifyMatrixIsolation(t *testing.T, ctx context.Context) {
	t.Helper()
	container := stack.run(t, ctx, "ps", "-q", "synapse")
	check(t, containerID.MatchString(container), "expected one isolated Synapse container")
	const format = `{{index .Config.Labels "com.docker.compose.project"}} {{index .Config.Labels "com.docker.compose.service"}} {{.State.Running}} {{json .NetworkSettings.Ports}}`
	metadata, err := stack.docker(ctx, "container", "inspect", "--format", format, container)
	require(t, "inspect isolated Matrix publications", err)
	ports, ok := strings.CutPrefix(metadata, stack.project+" synapse true ")
	check(t, ok, "Matrix container does not belong to the running project")
	tables := stack.run(t, ctx, "exec", "-T", "synapse", "cat", "/proc/net/tcp", "/proc/net/tcp6")
	check(t, isolatedMatrixBindings(ports, strings.TrimPrefix(stack.matrix, "http://127.0.0.1:"), tables),
		"cannot prove the Matrix entry is the sole publication and Synapse is loopback-only")
	status := stack.run(t, ctx, "exec", "-T", "synapse", "curl", "--noproxy", "*", "-sS", "-m", "3",
		"-o", "/dev/null", "-w", "%{http_code}", "http://127.0.0.1:8009/health")
	check(t, status == "200", "private Synapse health did not return HTTP 200")
	// Use Synapse's curl from the scratch control plane's network namespace.
	probeImage, err := stack.docker(ctx, "container", "inspect", "--format", "{{.Image}}", container)
	require(t, "resolve local Synapse probe image", err)
	status, err = stack.docker(ctx, "run", "--rm", "--pull", "never", "--network", "container:"+stack.container,
		"--entrypoint", "curl", probeImage, "--noproxy", "*", "-sS", "-m", "3",
		"-o", "/dev/null", "-w", "%{http_code}", "http://synapse:8008/health")
	require(t, "probe Matrix gateway from control-plane network", err)
	check(t, status == "200", "Matrix gateway health did not return HTTP 200")
	matrixRequest(t, ctx, stack.matrix, http.MethodPost, "/health", "", nil, http.StatusForbidden)
	t.Log("Matrix deployment published=8008 loopback-only upstream=127.0.0.1:8009 federation listeners=0 project health=ok reachable POST health=403")
}

func TestS3MatrixIsolation(t *testing.T) {
	const published = `{"8008/tcp":[{"HostIp":"127.0.0.1","HostPort":"41000"}],"8448/tcp":null}`
	const header = "sl local_address rem_address st tx_queue rx_queue\n"
	const upstream = "0: 0100007F:1F49 00000000:0000 0A 00000000:00000000\n"
	const entry = "0: 00000000000000000000000000000000:1F48 00000000000000000000000000000000:0000 0A 00000000:00000000\n"
	const tables = header + upstream + header + entry
	for _, test := range []struct {
		name, ports, sockets string
		want                 bool
	}{
		{"isolated", published, tables, true},
		{"ipv4_entry", published, header + upstream + "1: 00000000:1F48 00000000:0000 0A 0\n" + header, true},
		{"docker_dns", published, header + "1: 0B00007F:AC28 00000000:0000 0A 0\n" + upstream + header + entry, true},
		{"upstream_wildcard", published, strings.Replace(tables, "0100007F", "00000000", 1), false},
		{"extra_upstream", published, tables + strings.Replace(entry, "1F48", "1F49", 1), false},
		{"federation_listener", published, tables + strings.Replace(entry, "1F48", "2100", 1), false},
		{"unexpected_listener", published, tables + strings.Replace(entry, "1F48", "2101", 1), false},
		{"unknown_state", published, tables + strings.Replace(entry, " 0A ", " FF ", 1), false},
		{"missing_upstream", published, header + header + entry, false},
		{"no_listener", published, strings.ReplaceAll(tables, " 0A ", " 01 "), false},
		{"missing_ipv6_table", published, header + upstream, false},
		{"unrecognized_table", published, tables + "unknown\n", false},
		{"extra_publication", strings.Replace(published, "null", `[{"HostIp":"127.0.0.1","HostPort":"41001"}]`, 1), tables, false},
		{"external_interface", strings.Replace(published, "127.0.0.1", "0.0.0.0", 1), tables, false},
		{"different_port", strings.Replace(published, "41000", "41001", 1), tables, false},
		{"unknown_publication", `{}`, tables, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			check(t, isolatedMatrixBindings(test.ports, "41000", test.sockets) == test.want, "unexpected Matrix binding result")
		})
	}
}

func startStack(t *testing.T, ctx context.Context, native bool) *stack {
	liveRuns.Add(1)
	t.Helper()
	check(t, imageID.MatchString(*image), "-verify-s3-image requires a local sha256 image ID")
	check(t, *serverDir != "" && *entry != "" && *helper != "", "set -verify-s3-server, -verify-s3-entry and -verify-s3-helper")
	deploy, err := filepath.Abs(filepath.Join(*serverDir, "deploy"))
	require(t, "resolve deploy directory", err)
	entryPath, err := filepath.Abs(*entry)
	require(t, "resolve Matrix entry executable", err)
	info, err := os.Stat(entryPath)
	require(t, "read Matrix entry executable metadata", err)
	check(t, info.Mode().IsRegular() && info.Mode()&0111 != 0, "expected executable Matrix entry")
	live := &stack{project: "evernet-s3-" + randomHex(10), env: map[string]string{}}
	host := os.Getenv("DOCKER_HOST")
	if host == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		host, err = live.docker(ctx, "context", "inspect", "--format", `{{(index .Endpoints "docker").Host}}`)
		require(t, "resolve local Docker context", err)
	}
	check(t, strings.HasPrefix(host, "unix:///") && !strings.ContainsAny(host, "\r\n"),
		"verify-s3 requires a local Docker Unix socket")
	live.env["DOCKER_HOST"], live.env["DOCKER_CONTEXT"] = host, ""
	_, err = live.docker(ctx, "info", "--format", "{{.ServerVersion}}")
	require(t, "local Docker socket unavailable", err)
	inspected, err := live.docker(ctx, "image", "inspect", *image, "--format", "{{.Id}}")
	require(t, "required control-plane image is unavailable locally", err)
	check(t, inspected == *image, "isolated control-plane image ID differs")

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require(t, "listen for control-plane TLS on loopback", err)
	t.Cleanup(func() { _ = listener.Close() })
	live.control = "https://" + listener.Addr().String()
	scratch := t.TempDir()
	config, err := os.ReadFile(filepath.Join(deploy, "synapse", "homeserver.yaml"))
	require(t, "read published Synapse configuration", err)
	config = append(config, []byte(`
rc_registration: {per_second: 100, burst_count: 100}
rc_login:
  address: {per_second: 1, burst_count: 100}
  account: {per_second: 1, burst_count: 32}
rc_message: {per_second: 100, burst_count: 1000}
rc_invites: {per_room: {per_second: 100, burst_count: 100}, per_user: {per_second: 100, burst_count: 100}}
`)...)
	configPath := filepath.Join(scratch, "homeserver.yaml")
	t.Log("isolated parent Synapse login burst address=100 account=32")
	require(t, "write isolated rate configuration", os.WriteFile(configPath, config, 0644))
	override, err := json.Marshal(object{"services": object{
		"postgres": object{"ports": []object{{"target": 5432, "published": "0", "host_ip": "127.0.0.1", "protocol": "tcp"}}},
		"synapse": object{"volumes": []object{{
			"type": "bind", "source": configPath, "target": "/etc/evernet/synapse/homeserver.yaml", "read_only": true,
		}}},
	}})
	require(t, "encode Compose override", err)
	overridePath := filepath.Join(scratch, "compose.json")
	require(t, "write Compose override", os.WriteFile(overridePath, override, 0600))
	live.compose = []string{"compose", "--env-file", os.DevNull, "-p", live.project,
		"-f", filepath.Join(deploy, "docker-compose.yml"), "-f", filepath.Join(deploy, "docker-compose.release.yml"), "-f", overridePath}
	for name, value := range map[string]string{
		"COMPOSE_PROFILES": "bundled-db", "EVERNET_DATABASE_URL": "", "EVERNET_DB_CA_DIR": "",
		"SYNAPSE_DB_HOST": "", "SYNAPSE_DB_PORT": "", "SYNAPSE_DB_NAME": "", "SYNAPSE_DB_USER": "",
		"SYNAPSE_DB_SSLMODE": "", "SYNAPSE_DB_SSLROOTCERT": "",
		"EVERNET_HTTP_PORT": "0", "SYNAPSE_HTTP_PORT": "0", "SYNAPSE_REGISTRATION_MODE": "open",
		"POSTGRES_PASSWORD": randomHex(24), "EVERNET_DB_PASSWORD": randomHex(24), "SYNAPSE_DB_PASSWORD": randomHex(24),
		"SYNAPSE_REGISTRATION_SHARED_SECRET": "", "EVERNET_CONTROL_PLANE_IMAGE": *image,
		"EVERNET_MATRIX_ENTRY_BINARY": entryPath, "EVERNET_MATRIX_ENTRY_KEY": randomHex(32),
		"EVERNET_DEFAULT_HOMESERVER_URL": "", "EVERNET_S2_ORIGIN": live.control, "EVERNET_S2_SYNAPSE_URL": "http://synapse:8008",
		"EVERNET_S2_SYNAPSE_TOKEN": "", "EVERNET_S2_PERMIT_SEED": base64.RawURLEncoding.EncodeToString(randomBytes(32)),
	} {
		live.env[name] = value
	}
	t.Cleanup(func() { live.cleanup(t) })
	live.run(t, ctx, "up", "-d", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "120", "postgres", "synapse")
	version := live.run(t, ctx, "exec", "-T", "postgres", "psql", "-U", "postgres", "-Atqc", "SHOW server_version_num")
	check(t, pgVersion.MatchString(version), "expected PostgreSQL 19")
	pgEndpoint := strings.TrimPrefix(live.endpoint(t, ctx, "postgres", "5432"), "http://")
	live.postgres = "postgres://postgres:" + live.env["POSTGRES_PASSWORD"] + "@" + pgEndpoint + "/postgres?sslmode=disable"
	live.matrix = live.endpoint(t, ctx, "synapse", "8008")
	reader := registerMatrix(t, ctx, live.matrix, "s3reader"+randomHex(6), randomHex(24))
	live.env["EVERNET_S2_SYNAPSE_TOKEN"] = text(reader["access_token"])
	check(t, live.env["EVERNET_S2_SYNAPSE_TOKEN"] != "", "isolated Matrix read account was not issued a token")
	live.env["EVERNET_DEFAULT_HOMESERVER_URL"] = live.matrix
	if native {
		live.native = startTap(t, live.matrix, live.offline.Load)
		live.env["EVERNET_DEFAULT_HOMESERVER_URL"] = live.native.origin
	}
	live.run(t, ctx, "up", "-d", "--no-build", "--pull", "never", "--wait", "--wait-timeout", "120", "control-plane")
	container := live.run(t, ctx, "ps", "-q", "control-plane")
	actual, err := live.docker(ctx, "container", "inspect", "--format", "{{.Image}}", container)
	require(t, "inspect running control-plane image", err)
	check(t, actual == *image, "running control plane differs from requested image")
	live.container = container
	live.ca = filepath.Join(scratch, "control.pem")
	startControlTLS(t, listener, live.endpoint(t, ctx, "control-plane", "8080"), live.ca)
	live.verifyMatrixIsolation(t, ctx)
	capabilities := matrixRequest(t, ctx, live.matrix, "GET", "/_evernet/matrix/v1/capabilities", "", nil, 200)
	check(t, capabilities["room_admission"] == true && capabilities["transaction_request_binding"] == true,
		"published Matrix entry is missing S3 admission or transaction binding")
	t.Logf("Compose project=%s PostgreSQL=%s control-plane=%s Matrix isolation verified", live.project, version, actual)
	return live
}

func (stack *stack) cleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	if _, err := stack.docker(ctx, append(slices.Clone(stack.compose), "down", "-v", "--remove-orphans", "--timeout", "5")...); err != nil {
		t.Error("isolated Compose cleanup failed")
	}
	stack.checkDockerResources(t, ctx, "label=com.docker.compose.project="+stack.project, false)
}

func (stack *stack) checkDockerResources(t *testing.T, ctx context.Context, label string, remove bool) {
	t.Helper()
	clean := true
	counts := make([]int, 0, 3)
	for _, args := range [][]string{{"ps", "-aq"}, {"network", "ls", "-q"}, {"volume", "ls", "-q"}} {
		query := append(args, "--filter", label)
		result, err := stack.docker(ctx, query...)
		items := strings.Fields(result)
		counts = append(counts, len(items))
		if err == nil && remove && len(items) != 0 {
			removeArgs := []string{args[0], "rm"}
			if args[0] == "ps" {
				removeArgs = []string{"container", "rm", "-f", "-v"}
			}
			_, err = stack.docker(ctx, append(removeArgs, items...)...)
			if err == nil {
				result, err = stack.docker(ctx, query...)
			}
		}
		if err != nil || result != "" {
			clean = false
			t.Errorf("isolated Compose cleanup could not prove %s resources were removed", args[0])
		}
	}
	if clean {
		t.Logf("Docker cleanup verified containers/networks/volumes zero, prior counts=%v", counts)
	}
}

func (stack *stack) trackChildDocker(t *testing.T) {
	t.Helper()
	docker, err := exec.LookPath("docker")
	require(t, "locate local Docker binary for child fixtures", err)
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	require(t, "create private child Docker project ledger", os.WriteFile(projects, nil, 0600))
	wrapper := `#!/bin/sh
set -eu
case "${1:-}" in
  run)
    shift
    exec "$EVERNET_S3_REAL_DOCKER" run --label "$EVERNET_S3_DOCKER_LABEL" "$@"
    ;;
  compose)
    project=
    up=
    previous=
    for part in "$@"; do
      case "$previous" in -p|--project-name) project=$part ;; esac
      case "$part" in up) up=yes ;; esac
      previous=$part
    done
    if [ "$up" = yes ]; then
      case "$project" in ''|*[!a-z0-9_-]*) exit 2 ;; esac
      printf '%s\n' "$project" >> "$EVERNET_S3_CHILD_PROJECTS"
    fi
    ;;
esac
exec "$EVERNET_S3_REAL_DOCKER" "$@"
`
	require(t, "create private child Docker wrapper", os.WriteFile(filepath.Join(dir, "docker"), []byte(wrapper), 0700))
	label := "com.evernet.s3-fixture=" + stack.project
	stack.env["EVERNET_S3_REAL_DOCKER"] = docker
	stack.env["EVERNET_S3_DOCKER_LABEL"] = label
	stack.env["EVERNET_S3_CHILD_PROJECTS"] = projects
	stack.env["PATH"] = dir + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		stack.checkDockerResources(t, ctx, "label="+label, true)
		wire, err := os.ReadFile(projects)
		require(t, "read exact child Docker projects", err)
		seen := make(map[string]bool)
		for _, name := range strings.Fields(string(wire)) {
			if !composeName.MatchString(name) {
				t.Error("unexpected project in child Docker ledger")
				continue
			}
			if name != stack.project && !seen[name] {
				seen[name] = true
				stack.checkDockerResources(t, ctx, "label=com.docker.compose.project="+name, true)
			}
		}
		t.Logf("tracked exact child Compose projects=%d and separately labelled standalone containers", len(seen))
	})
}

var testCertificate = sync.OnceValues(func() (tls.Certificate, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	wire, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		return tls.Certificate{}, err
	}
	cert, err := x509.ParseCertificate(wire)
	if err != nil {
		return tls.Certificate{}, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	x509.SetFallbackRoots(pool)
	return tls.Certificate{Certificate: [][]byte{wire}, PrivateKey: private, Leaf: cert}, nil
})

func startControlTLS(t *testing.T, listener net.Listener, upstream, ca string) {
	t.Helper()
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",x509usefallbackroots=1")
	cert, err := testCertificate()
	require(t, "create isolated loopback TLS certificate", err)
	require(t, "write isolated loopback TLS CA", os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: cert.Certificate[0],
	}), 0600))
	target, err := url.Parse(upstream)
	require(t, "parse published control-plane endpoint", err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	transport := &http.Transport{ResponseHeaderTimeout: 30 * time.Second}
	proxy.FlushInterval, proxy.Transport = -1, transport
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	server := &http.Server{Handler: proxy, ReadHeaderTimeout: 5 * time.Second, ErrorLog: proxy.ErrorLog,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}}
	done := make(chan error, 1)
	go func() { done <- server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() {
		_ = server.Close()
		transport.CloseIdleConnections()
		if err := <-done; err != nil && err != http.ErrServerClosed {
			t.Error("control-plane TLS proxy did not shut down cleanly")
		}
	})
}

var matrixHTTP = &http.Client{
	Timeout: 20 * time.Second, Transport: &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func matrixPath(parts ...string) string {
	result := []string{"", "_matrix", "client", "v3"}
	for _, part := range parts {
		result = append(result, url.PathEscape(part))
	}
	return strings.Join(result, "/")
}

func matrixRequest(t *testing.T, ctx context.Context, origin, method, path, token string, body object, want ...int) object {
	t.Helper()
	return matrixGenerationRequest(t, ctx, origin, method, path, token, "", body, want...)
}

func matrixGenerationRequest(t *testing.T, ctx context.Context, origin, method, path, token, generation string, body object, want ...int) object {
	t.Helper()
	var wire []byte
	if body != nil {
		var err error
		wire, err = json.Marshal(body)
		require(t, "encode isolated Matrix request", err)
	}
	return matrixRequestWire(t, ctx, origin, method, path, token, generation, wire, want...)
}

func matrixRawRequest(t *testing.T, ctx context.Context, origin, method, path, token string, wire []byte, want ...int) object {
	t.Helper()
	return matrixRequestWire(t, ctx, origin, method, path, token, "", wire, want...)
}

func matrixRequestWire(t *testing.T, ctx context.Context, origin, method, path, token, generation string, wire []byte, want ...int) object {
	t.Helper()
	_, result := matrixResponse(t, ctx, origin, method, path, token, generation, wire, want...)
	return result
}

func matrixResponse(t *testing.T, ctx context.Context, origin, method, path, token, generation string, wire []byte, want ...int) (int, object) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, method, origin+path, bytes.NewReader(wire))
	require(t, "construct isolated Matrix request", err)
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if generation != "" {
		request.Header.Set("EverNet-Room-Generation", generation)
	}
	response, err := matrixHTTP.Do(request)
	require(t, "send isolated Matrix request", err)
	defer response.Body.Close()
	if !slices.Contains(want, response.StatusCode) {
		t.Fatalf("Matrix %s returned HTTP %d, want %v", method, response.StatusCode, want)
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	require(t, "read Matrix response", err)
	var result object
	require(t, "decode Matrix response", json.Unmarshal(payload, &result))
	return response.StatusCode, result
}

func registerMatrix(t *testing.T, ctx context.Context, origin, username, password string) object {
	t.Helper()
	payload := object{"username": username, "password": password}
	account := matrixRequest(t, ctx, origin, "POST", matrixPath("register"), "", payload, 200, 401)
	if token := text(account["access_token"]); token != "" {
		return account
	}
	check(t, text(account["session"]) != "", "isolated Matrix registration did not provide a session")
	payload["auth"] = object{"type": "m.login.dummy", "session": account["session"]}
	return matrixRequest(t, ctx, origin, "POST", matrixPath("register"), "", payload, 200)
}

func eventually(t *testing.T, ctx context.Context, step string, duration time.Duration, probe func() bool) {
	t.Helper()
	eventuallyObserved(t, ctx, step, duration, probe, func() string { return "" })
}

func eventuallyObserved(t *testing.T, ctx context.Context, step string, duration time.Duration, probe func() bool, last func() string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	for {
		if probe() {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s (context=%v%s)", step, ctx.Err(), last())
		case <-time.After(160 * time.Millisecond):
		}
	}
}
