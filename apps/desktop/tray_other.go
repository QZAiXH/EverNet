//go:build !linux

package main

import "context"

// On macOS a successful NewTray installs a menu bar item.
func watchTray(_ context.Context, changed func(bool)) { changed(true) }
