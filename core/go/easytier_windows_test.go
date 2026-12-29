package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func requireTierACL(t *testing.T, h windows.Handle) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 1 {
		t.Fatal("expected one private ACE", err)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(acl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || !user.User.Sid.Equals((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
		t.Fatal("expected access for the current user only")
	}
}

func TestEasyTierWindowsLifecycle(t *testing.T) {
	core, cli := easyTierTestPair(t)
	if ready := os.Getenv("EVERNET_TIER_READY"); ready != "" {
		tier, err := StartEasyTier(t.Context(), EasyTierConfig{
			CorePath: core, CLIPath: cli, NetworkName: "evernet-test", NetworkSecret: "fixture",
			VirtualIPv4: "198.18.11.2/24", Relay: "tcp://127.0.0.1:23443",
		})
		if err != nil {
			t.Fatal(err)
		}
		defer tier.Close()
		waitEasyTierTest(t, 15*time.Second, func() bool { return tier.Status(t.Context()).Ready })
		_, pipe := tier.managementEndpoint()
		handle, err := windows.CreateFile(windows.StringToUTF16Ptr(`\\.\pipe\`+pipe), windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(handle)
		requireTierACL(t, handle)
		status := tier.Status(t.Context())
		if !status.Ready {
			t.Fatal("second management connection failed")
		}
		if err := os.WriteFile(ready, []byte(fmt.Sprintf("%d\n%s", status.PID, tier.dir)), 0600); err != nil {
			t.Fatal(err)
		}
		// Hold a CLI invocation open while the host is killed. This also
		// exercises the restricted stdout handle inheritance path.
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestEasyTierPendingCLI$")
		cmd.Dir, cmd.Env = tier.dir, easyTierEnv()
		data, err := tierJobOutput(t.Context(), cmd, true)
		t.Fatalf("pending CLI returned early: %v\ncli: %s", err, strings.ReplaceAll(string(data), "\n", "\ncli: "))
	}
	root := t.TempDir()
	t.Setenv("TMP", root)
	t.Setenv("TEMP", root)
	ready := filepath.Join(root, "ready")
	ctx, killHost := context.WithCancel(t.Context())
	defer killHost()
	parent := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEasyTierWindowsLifecycle$")
	parent.Env = append(os.Environ(), "EVERNET_TIER_READY="+ready)
	output := make(chan []byte, 1)
	go func() {
		data, err := parent.CombinedOutput()
		output <- fmt.Appendf(data, "\n%v", err)
	}()
	var pid int
	var dir string
	waitEasyTierTest(t, 25*time.Second, func() bool {
		select {
		case data := <-output:
			t.Fatalf("host: %s", strings.ReplaceAll(string(data), "\n", "\nhost: "))
		default:
		}
		b, err := os.ReadFile(ready)
		if err != nil {
			return false
		}
		id, path, ok := strings.Cut(string(b), "\n")
		pid, err = strconv.Atoi(id)
		dir = path
		return ok && err == nil && dir != ""
	})
	if err := RecoverEasyTier(); err != nil {
		t.Fatal(err)
	}
	cfg, err := filepath.Glob(filepath.Join(dir, "network-*.toml"))
	if err != nil || len(cfg) != 1 {
		t.Fatal("active configuration lost", err)
	}
	file, err := os.Open(cfg[0])
	if err != nil {
		t.Fatal(err)
	}
	requireTierACL(t, windows.Handle(file.Fd()))
	file.Close()
	child, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(child)
	if state, err := windows.WaitForSingleObject(child, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatal("core exited early", err)
	}
	var cliPID int
	waitEasyTierTest(t, 10*time.Second, func() bool {
		data, err := os.ReadFile(ready + ".cli")
		if err != nil {
			return false
		}
		cliPID, err = strconv.Atoi(string(data))
		return err == nil
	})
	pending, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(cliPID))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(pending)
	if state, err := windows.WaitForSingleObject(pending, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatal("CLI exited early", err)
	}
	killHost()
	<-output
	if state, err := windows.WaitForSingleObject(pending, 5000); err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatal("orphaned CLI", err)
	}
	if state, err := windows.WaitForSingleObject(child, 5000); err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatal("orphaned core", err)
	}
	for range 2 {
		if err := RecoverEasyTier(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale configuration", err)
	}
}

func TestEasyTierWindowsRecoveryReportsOwnerAccessError(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMP", root)
	t.Setenv("TEMP", root)
	denied := filepath.Join(root, tierPrefix+"denied")
	stale := filepath.Join(root, tierPrefix+"stale")
	// OWNER RIGHTS removes the owner's implicit READ_CONTROL. Keep file
	// operations available so the directory and its marker remain visible.
	sd, err := windows.SecurityDescriptorFromString("D:P(D;;RC;;;OW)(A;;FA;;;OW)")
	if err != nil {
		t.Fatal(err)
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	if err := windows.CreateDirectory(windows.StringToUTF16Ptr(denied), &sa); err != nil {
		t.Fatal(err)
	}
	// RemoveAll opens the directory with READ_CONTROL on Windows.
	t.Cleanup(func() {
		if err := os.Remove(filepath.Join(denied, tierMarker)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
		if err := os.Remove(denied); err != nil {
			t.Error(err)
		}
	})
	if err := os.Mkdir(stale, 0700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{denied, stale} {
		if err := os.WriteFile(filepath.Join(dir, tierMarker), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := windows.GetNamedSecurityInfo(denied, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("expected owner read to be denied, got %v", err)
	}
	if err := RecoverEasyTier(); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("lost owner inspection failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(denied, tierMarker)); err != nil {
		t.Fatal("removed an unverified directory", err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("skipped the next stale directory", err)
	}
}

func TestEasyTierWindowsRecoveryReportsMarkerErrors(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMP", root)
	t.Setenv("TEMP", root)
	denied := filepath.Join(root, tierPrefix+"denied")
	missing := filepath.Join(root, tierPrefix+"missing")
	nonregular := filepath.Join(root, tierPrefix+"nonregular")
	stale := filepath.Join(root, tierPrefix+"stale")
	for _, dir := range []string{denied, missing, nonregular, stale} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{denied, stale} {
		if err := os.WriteFile(filepath.Join(dir, tierMarker), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(nonregular, tierMarker), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(denied, "network-stale.toml")
	if err := os.WriteFile(config, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	err := recoverEasyTier(func(path string) (os.FileInfo, error) {
		if path == filepath.Join(denied, tierMarker) {
			return nil, &os.PathError{Op: "lstat", Path: path, Err: windows.ERROR_ACCESS_DENIED}
		}
		return os.Lstat(path)
	})
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("expected marker access error, got %v", err)
	}
	if _, err := os.Stat(config); err != nil {
		t.Fatal("configuration removed without verifying ownership", err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("recovery stopped before cleaning the next stale directory", err)
	}
	if err := RecoverEasyTier(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{missing, nonregular} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatal("removed directory without a regular marker", err)
		}
	}
}

func TestEasyTierWindowsRecoveryRetriesLockedConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMP", root)
	t.Setenv("TEMP", root)
	dir, cleanup, err := newTierDirectory()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "network-locked.toml")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(t.Context())
	tier := &EasyTier{ctx: ctx, cancel: cancel, dir: dir, cleanup: cleanup}
	closeErr := tier.Close()
	if closeErr == nil {
		t.Fatal("cleanup succeeded while configuration was locked")
	}
	if err := tier.Close(); err != closeErr {
		t.Fatalf("second Close returned %v, want original error %v", err, closeErr)
	}
	if err := RecoverEasyTier(); err == nil {
		t.Fatal("lost recovery marker while configuration was locked")
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := RecoverEasyTier(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("retry left a stale directory", err)
	}
}

func TestEasyTierPendingCLI(t *testing.T) {
	ready := os.Getenv("EVERNET_TIER_READY")
	if ready == "" {
		t.Skip("invoked by the lifecycle test")
	}
	if err := os.WriteFile(ready+".cli", []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute)
}

func TestEasyTierWindowsJobOutput(t *testing.T) {
	if os.Getenv("EVERNET_JOB_OUTPUT") == "1" {
		fmt.Fprintln(os.Stdout, "stdout")
		fmt.Fprintln(os.Stderr, "stderr")
		os.Exit(0)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestEasyTierWindowsJobOutput$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(easyTierEnv(), "EVERNET_JOB_OUTPUT=1")
	data, err := tierJobOutput(t.Context(), cmd, true)
	if err != nil || string(data) != "stdout\nstderr\n" {
		t.Fatalf("child: %v\nchild: %s", err, strings.ReplaceAll(string(data), "\n", "\nchild: "))
	}
}
