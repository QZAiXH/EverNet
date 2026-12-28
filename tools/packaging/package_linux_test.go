//go:build amd64

package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestLinuxInstaller(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("requires dpkg-deb")
	}
	cmd := exec.Command("python3", "-B", "-m", "unittest", "test_linux.py")
	if output, err := cmd.CombinedOutput(); err != nil {
		for line := range strings.Lines(string(output)) {
			t.Logf("packaging: %s", strings.TrimSpace(line))
		}
		t.Fatal(err)
	}
}
