package main

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestWindowsInstaller(t *testing.T) {
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "python"
	}
	cmd := exec.Command(python, "-B", "-m", "unittest", "test_windows.py")
	if output, err := cmd.CombinedOutput(); err != nil {
		for line := range strings.Lines(string(output)) {
			t.Logf("Windows packaging: %s", strings.TrimSpace(line))
		}
		t.Fatal(err)
	}
}
