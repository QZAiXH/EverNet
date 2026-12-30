//go:build !windows

package main

func checkDesktopPrivilege() error { return nil }
