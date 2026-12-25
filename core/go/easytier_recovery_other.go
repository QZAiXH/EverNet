//go:build !linux && !darwin

package core

import (
	"errors"
	"os/exec"
)

func RecoverEasyTier() error                    { return nil }
func newTierDirectory() (string, func(), error) { return "", nil, errors.ErrUnsupported }
func startTierChild(*exec.Cmd) (func(), error)  { return nil, errors.ErrUnsupported }
