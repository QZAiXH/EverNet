//go:build !unix

package core_test

import "testing"

// Wait and the child's exit status verify reaping on platforms without signal 0.
func assertReaped(*testing.T, int) {}

func checkHelperProcessFailures(*testing.T, string) {}

func runUnixHelperFixture(string) (int, bool) { return 0, false }
