//go:build unix

package core_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

const fixtureMode = "EVERNET_TICKET02_STREAM_FIXTURE="

func runUnixHelperFixture(mode string) (int, bool) {
	switch mode {
	case "rust_helper_parent":
		input := os.NewFile(3, "helper-stdin")
		output := os.NewFile(4, "helper-stdout")
		child := exec.Command(os.Getenv("EVERNET_TICKET02_RUST_BINARY"))
		child.Env = append(child.Environ(), "EVERNET_HELPER_PARENT_PID="+strconv.Itoa(os.Getpid()))
		child.Stdin, child.Stdout = input, output
		if err := child.Start(); err != nil {
			return 1, true
		}
		_ = input.Close()
		_ = output.Close()
		fmt.Println(child.Process.Pid)
		if err := child.Wait(); err != nil {
			return 1, true
		}
		return 0, true
	case "inherited_pipes", "escaped_pipes", "exited_leader":
		return serveWithGrandchild(mode), true
	case "hold_pipes":
		time.Sleep(15 * time.Second)
		return 0, true
	default:
		return 0, false
	}
}

func serveWithGrandchild(mode string) int {
	binary, err := os.Executable()
	if err != nil {
		return 1
	}
	grandchild := exec.Command(binary)
	grandchild.Env = append(os.Environ(), fixtureMode+"hold_pipes")
	grandchild.Stdin, grandchild.Stdout, grandchild.Stderr = os.Stdin, os.Stdout, os.Stderr
	if mode == "escaped_pipes" {
		grandchild.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if err := grandchild.Start(); err != nil {
		return 1
	}
	reader := bufio.NewScanner(os.Stdin)
	for reader.Scan() {
		var request struct {
			ID     uint64 `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(reader.Bytes(), &request) != nil {
			return 1
		}
		switch {
		case request.Method == "system.ping":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%d,"result":{"pong":true,"version":"%d","ipcProtocolVersion":"0.1.0"}}`+"\n", request.ID, grandchild.Process.Pid)
		case request.Method == "system.shutdown" && mode == "exited_leader":
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%d,"result":{"shutdown":true}}`+"\n", request.ID)
			return 0
		}
	}
	_ = grandchild.Wait()
	return 0
}

func TestHelperCloseBoundsInheritedPipeCleanup(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"inherited_pipes", "escaped_pipes", "exited_leader"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("EVERNET_TICKET02_STREAM_FIXTURE", mode)
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			var wantClose error = core.ErrHelperExited
			if mode == "exited_leader" {
				wantClose = nil
			}
			helper := startRustHelper(t, binary, core.HelperOptions{ShutdownTimeout: 500 * time.Millisecond})
			ping, err := helper.Ping(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(ping.Version)
			if err != nil || pid <= 1 {
				t.Fatalf("invalid fixture PID: %+v", ping)
			}
			cleanupChild := true
			t.Cleanup(func() {
				if cleanupChild {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			group, err := syscall.Getpgid(pid)
			if err != nil || (group == helper.PID()) != (mode != "escaped_pipes") {
				t.Fatalf("grandchild group = %d, helper = %d, error = %v", group, helper.PID(), err)
			}
			closed := make(chan error, 1)
			go func() { closed <- helper.Close() }()
			select {
			case err := <-closed:
				if !errors.Is(err, wantClose) {
					t.Fatalf("Close with inherited pipes = %v", err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("Close blocked on descendant pipe descriptors")
			}
			waitForExit(t, helper, wantClose)
			if mode == "escaped_pipes" {
				if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
					t.Fatalf("out-of-group fixture failed to hold pipes open: %v", err)
				}
			}
			waitForOrphanExit(t, pid)
			cleanupChild = false
		})
	}
}

func checkMismatchedHelperParent(t *testing.T, binary string) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary)
	cmd.Env = append(cmd.Environ(), "EVERNET_HELPER_PARENT_PID="+strconv.Itoa(os.Getpid()+1))
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	// Wait keeps the write end open until the child has exited.
	if err := cmd.Run(); err != nil {
		t.Fatalf("helper did not reject mismatched parent PID: %v", err)
	}
}

func checkHelperSurvivesStartingThreadExit(t *testing.T, binary string) {
	// A preexisting environment value must be overridden by StartHelper.
	t.Setenv("EVERNET_HELPER_PARENT_PID", "1")
	type startup struct {
		helper     *core.Helper
		thread     string
		mainThread bool
		err        error
	}
	ready := make(chan startup, 1)
	releaseMain := make(chan struct{})
	defer close(releaseMain)
	start := func() {
		runtime.LockOSThread()
		result := startup{}
		if runtime.GOOS == "linux" {
			result.thread, result.err = os.Readlink("/proc/thread-self")
			if result.err == nil && filepath.Base(result.thread) == strconv.Itoa(os.Getpid()) {
				// Go cannot retire the process's initial thread. Keep it reserved
				// while a different, disposable locked thread starts the helper.
				ready <- startup{mainThread: true}
				<-releaseMain
				runtime.UnlockOSThread()
				return
			}
		}
		if result.err == nil {
			result.helper, result.err = core.StartHelper(t.Context(), binary, core.HelperOptions{})
		}
		if result.err == nil {
			// Confirm startup has finished before this goroutine exits without unlocking.
			_, result.err = result.helper.Ping(t.Context())
		}
		ready <- result
	}

	var result startup
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	for {
		go start()
		select {
		case result = <-ready:
		case <-deadline.C:
			t.Fatal("helper did not start on the locked thread")
		}
		if !result.mainThread {
			break
		}
	}
	if result.helper != nil {
		t.Cleanup(func() { _ = result.helper.Close() })
	}
	if result.err != nil {
		t.Fatal(result.err)
	}
	if result.thread != "" {
		waitForProcessFixture(t, "locked startup thread was not destroyed", func() bool {
			_, err := os.Stat(filepath.Join("/proc", result.thread))
			return errors.Is(err, os.ErrNotExist)
		})
	}
	if ping, err := result.helper.Ping(t.Context()); err != nil || !ping.Pong {
		t.Fatalf("helper lost its live host after thread exit: %+v, %v", ping, err)
	}
	if err := result.helper.Close(); err != nil {
		t.Fatal(err)
	}
	waitForExit(t, result.helper, nil)
}

func checkRealHelperParentDeath(t *testing.T, binary string) {
	input, keepOpen, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer keepOpen.Close()
	output, childOutput, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	defer childOutput.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parent := exec.CommandContext(ctx, self)
	parent.Env = append(os.Environ(), fixtureMode+"rust_helper_parent", "EVERNET_TICKET02_RUST_BINARY="+binary)
	parent.ExtraFiles = []*os.File{input, childOutput}
	identity, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = parent.Process.Kill()
		if parent.ProcessState == nil {
			_ = parent.Wait()
		}
	}()
	_ = input.Close()
	_ = childOutput.Close()
	var pid int
	if _, err := fmt.Fscan(identity, &pid); err != nil || pid <= 1 {
		t.Fatalf("parent failed to report helper PID: %d, %v", pid, err)
	}
	orphanExited := false
	defer func() {
		if !orphanExited {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()
	if err := output.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(keepOpen, `{"jsonrpc":"2.0","method":"system.ping","id":1}`); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(output)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line, `"pong":true`) {
		t.Fatalf("real Rust helper did not answer: %q, %v", line, err)
	}
	if err := parent.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := parent.Wait(); err == nil || parent.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected SIGKILL for intermediate parent: %v", err)
	}
	// The test still holds keepOpen, so helper stdin cannot see EOF.
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("helper did not stop after its parent's death: %v", err)
	}
	waitForOrphanExit(t, pid)
	orphanExited = true
}

func waitForOrphanExit(t *testing.T, pid int) {
	t.Helper()
	waitForProcessFixture(t, fmt.Sprintf("PID %d is still running", pid), func() bool {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if runtime.GOOS == "linux" {
			// The test cannot reap an orphan. Some container PID 1 processes
			// leave exited descendants as zombies even after their FDs are gone.
			stat, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			_, fields, _ := strings.Cut(string(stat), ") ")
			return strings.HasPrefix(fields, "Z ") || strings.HasPrefix(fields, "X ")
		}
		return false
	})
}

func waitForProcessFixture(t *testing.T, failure string, ready func() bool) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal(failure)
		}
	}
}
