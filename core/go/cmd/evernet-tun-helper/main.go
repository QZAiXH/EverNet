//go:build linux || darwin || windows

package main

import (
	"os"

	"github.com/QZAiXH/EverNet/core/go/internal/meshtun"
)

func main() {
	if meshtun.Run(os.Args[1:]) != nil {
		os.Exit(1)
	}
}
