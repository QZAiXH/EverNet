//go:build !linux && !darwin && !windows

package core

import (
	"context"
	"errors"
	"os/exec"
)

func RecoverEasyTier() error                          { return nil }
func newTierDirectory() (string, func() error, error) { return "", nil, errors.ErrUnsupported }
func startTierChild(*exec.Cmd) (func() error, func() error, error) {
	return nil, nil, errors.ErrUnsupported
}

func tierCLIOutput(_ context.Context, cmd *exec.Cmd) ([]byte, error) { return cmd.Output() }
