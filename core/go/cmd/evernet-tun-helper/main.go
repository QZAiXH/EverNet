//go:build linux || darwin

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
