//go:build !unix

package core

import (
	"os"
	"os/exec"
)

func setHelperProcessGroup(*exec.Cmd) {}

func killHelperProcessGroup(process *os.Process) {
	_ = process.Kill()
}
