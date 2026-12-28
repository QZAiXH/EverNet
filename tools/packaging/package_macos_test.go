package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestMacOSInstaller(t *testing.T) {
	cmd := exec.Command("python3", "-B", "-m", "unittest", "test_macos.py")
	if output, err := cmd.CombinedOutput(); err != nil {
		for line := range strings.Lines(string(output)) {
			t.Logf("macOS packaging: %s", strings.TrimSpace(line))
		}
		t.Fatal(err)
	}
}
