package main

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
	core "github.com/QZAiXH/EverNet/core/go"
)

const (
	logoutProfile      = "logout-retry"
	pendingCode        = -32014
	profileErrorCode   = -32003
	lockedSignal       = "logout-fresh-host-observed-profile-lock"
	ownerStoppedSignal = "logout-original-helper-reaped"
)

func (s *suite) startLogoutHost(helper string, stderr io.Writer) (*bootstrap.BootstrapBridge, func()) {
	s.profileEnvironment(logoutProfile)
	must(os.Setenv("EVERNET_CONTROL_PLANE_URL", s.control), "set isolated logout control plane")
	return bootstrap.StartWithHelperOptions(s.ctx, helper, core.HelperOptions{
		RequestTimeout: 25 * time.Second, ShutdownTimeout: 8 * time.Second, FixtureStderr: stderr,
	})
}

func (s *suite) awaitLogoutProbe(bridge *bootstrap.BootstrapBridge) bootstrap.Snapshot {
	deadline := time.Now().Add(20 * time.Second)
	for {
		snapshot := bridge.GetSnapshot()
		if !snapshot.Checking {
			return snapshot
		}
		check(time.Now().Before(deadline), "desktop logout probe timed out")
		time.Sleep(25 * time.Millisecond)
	}
}

func hasRPCCode(err error, code int) bool {
	var rpc *core.HelperRPCError
	return errors.As(err, &rpc) && rpc.Code == code
}

func (s *suite) awaitLogoutSignal(name string) {
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, err := os.Stat(filepath.Join(s.root, name))
		if err == nil {
			return
		}
		check(errors.Is(err, os.ErrNotExist) && time.Now().Before(deadline), "logout fixture signal missing: "+name)
		time.Sleep(25 * time.Millisecond)
	}
}

func (s *suite) logoutCleanup() {
	profile := filepath.Join(s.root, logoutProfile, "profiles", logoutProfile)
	metadata := filepath.Join(profile, "profile-meta.json")
	marker := filepath.Join(profile, ".logout-pending")
	blockCleanup := func() {
		must(os.Remove(metadata), "remove synthetic profile metadata")
		must(os.Mkdir(metadata, 0700), "obstruct synthetic metadata removal")
	}
	user, password := "s1_"+strings.ToLower(rand.Text()), rand.Text()
	s.remember(password)
	target := s.helper(logoutProfile)
	defer target.helper.Close()
	identity := s.authenticate(target, "register", user, password, "")
	credentials := s.probe("credentials", fields{"profiles": []string{logoutProfile}})
	must(target.helper.Close(), "close login Helper before starting desktop")

	executable, err := os.Executable()
	must(err, "find isolated logout test driver")
	must(os.Setenv("EVERNET_VERIFY_LOGOUT_RELAY", "1"), "enable isolated notification loss")
	defer os.Unsetenv("EVERNET_VERIFY_LOGOUT_RELAY")
	bridge, stop := s.startLogoutHost(executable, s.captureStderr())
	defer stop()
	snapshot := s.awaitLogoutProbe(bridge)
	check(snapshot.Account != nil && snapshot.Account.DeviceID == identity.DeviceID, "logout host did not restore its device")
	blockCleanup()
	check(hasRPCCode(bridge.SignOut(), pendingCode), "first SignOut did not report incomplete local cleanup")
	_, err = os.Stat(marker)
	must(err, "first SignOut did not persist the logout marker")
	s.revoked(credentials.AccessTokens[0])
	_, err = os.Stat(filepath.Join(s.root, "logout-notification-dropped"))
	must(err, "relay did not drop the original session termination")

	deadline := time.Now().Add(20 * time.Second)
	for {
		bridge.Retry()
		snapshot = s.awaitLogoutProbe(bridge)
		_, err = os.Stat(filepath.Join(s.root, "logout-restore-failed"))
		if err == nil && snapshot.LocalCore == core.StatusHealthy && snapshot.Account == nil {
			break
		}
		check(time.Now().Before(deadline), "replacement did not report pending cleanup during restore")
		time.Sleep(25 * time.Millisecond)
	}
	for range 2 {
		check(hasRPCCode(bridge.SignOut(), pendingCode), "replacement SignOut did not retry incomplete cleanup")
	}
	must(os.Remove(metadata), "unblock replacement cleanup")
	must(bridge.SignOut(), "replacement SignOut did not confirm cleanup")
	stop()
	must(os.Unsetenv("EVERNET_VERIFY_LOGOUT_RELAY"), "disable isolated notification loss")
	s.assertCleared(target)
	passed("desktop retried cleanup after dropping the termination notification and replacing the Helper")

	target = s.helper(logoutProfile)
	defer target.helper.Close()
	s.authenticate(target, "login", user, password, "")
	credentials = s.probe("credentials", fields{"profiles": []string{logoutProfile}})
	blockCleanup()
	s.reject(target, "auth.logout", nil, pendingCode)
	_, err = os.Stat(marker)
	must(err, "original Helper did not persist the pending logout marker")
	s.revoked(credentials.AccessTokens[0])

	fresh := exec.CommandContext(s.ctx, executable, "logout-fresh-host")
	fresh.Stderr = s.captureStderr()
	must(fresh.Start(), "start fresh desktop process while original Helper owns the Profile")
	defer func() {
		if fresh.ProcessState == nil {
			_ = fresh.Process.Kill()
			_ = fresh.Wait()
		}
	}()
	s.awaitLogoutSignal(lockedSignal)
	check(target.helper.Close() != nil && target.helper.Reaped(), "original cleanup Helper did not exit with a pending error")
	_, err = os.Stat(marker)
	must(err, "durable logout marker did not survive Helper exit")
	must(os.WriteFile(filepath.Join(s.root, ownerStoppedSignal), nil, 0600), "signal original helper exit")
	must(fresh.Wait(), "fresh desktop process did not retry durable logout cleanup")
	s.assertCleared(target)
	s.report["logoutCleanupRetry"] = fields{
		"lostTerminationNotification":       true,
		"replacementRestoreReportedPending": true,
		"freshHostProcess":                  true,
		"failedSignOutRetriesPerHost":       2,
		"freshHostRetriedProfileLock":       true,
		"remoteSessionsRevoked":             true,
		"localCleanupConfirmed":             true,
	}
	passed("fresh desktop retried logout after the original Helper released its lock")
}

func (s *suite) freshLogoutHost() {
	bridge, stop := s.startLogoutHost(os.Getenv("EVERNET_VERIFY_HELPER"), os.Stderr)
	defer stop()
	snapshot := s.awaitLogoutProbe(bridge)
	check(snapshot.LocalCore == core.StatusHealthy && snapshot.Account == nil, "fresh host restored a logged-out account")
	for range 2 {
		check(hasRPCCode(bridge.SignOut(), profileErrorCode), "fresh host SignOut succeeded without access to the locked Profile")
	}
	must(os.WriteFile(filepath.Join(s.root, lockedSignal), nil, 0600), "signal fresh host observed the Profile lock")
	s.awaitLogoutSignal(ownerStoppedSignal)
	for range 2 {
		check(hasRPCCode(bridge.SignOut(), pendingCode), "fresh host SignOut did not retry incomplete cleanup")
	}
	metadata := filepath.Join(s.root, logoutProfile, "profiles", logoutProfile, "profile-meta.json")
	must(os.Remove(metadata), "unblock fresh host cleanup")
	must(bridge.SignOut(), "fresh host SignOut did not confirm cleanup")
}

func logoutRelay() int {
	root := os.Getenv("EVERNET_VERIFY_ROOT")
	dropped := filepath.Join(root, "logout-notification-dropped")
	if !filepath.IsAbs(root) || os.Getenv("EVERNET_PROFILE_ID") != logoutProfile {
		return 1
	}
	_, statErr := os.Stat(dropped)
	replacement := statErr == nil
	child := exec.Command(os.Getenv("EVERNET_VERIFY_HELPER"))
	child.Env = append(os.Environ(), "EVERNET_HELPER_PARENT_PID="+strconv.Itoa(os.Getpid()))
	child.Stdin, child.Stderr = os.Stdin, os.Stderr
	stdout, err := child.StdoutPipe()
	if err != nil || child.Start() != nil {
		return 1
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	reader := bufio.NewReader(stdout)
	lostTermination := false
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return 0
		}
		var frame struct {
			Method string
			Params struct{ LoggedOut bool }
			Error  struct{ Code int }
		}
		_ = json.Unmarshal(line, &frame)
		if !replacement && frame.Method == "event.session_changed" && frame.Params.LoggedOut {
			if os.WriteFile(dropped, nil, 0600) != nil {
				return 1
			}
			lostTermination = true
			continue
		}
		if _, err := os.Stdout.Write(line); err != nil {
			return 1
		}
		if lostTermination && frame.Error.Code != 0 {
			return 0
		}
		if replacement && frame.Error.Code == pendingCode {
			if os.WriteFile(filepath.Join(root, "logout-restore-failed"), nil, 0600) != nil {
				return 1
			}
		}
	}
}
