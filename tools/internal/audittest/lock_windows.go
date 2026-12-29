// Package audittest exercises the live profile audits shared by S4 and S5.
package audittest

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func CheckLockedProfile(t *testing.T, scan func(string, [][]byte) error) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "profiles", "alice")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".profile.lock")
	lock, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	if err := windows.LockFileEx(windows.Handle(lock.Fd()), flags, 0, 0xffffffff, 0xffffffff, &windows.Overlapped{}); err != nil {
		t.Fatal(err)
	}
	if err := scan(root, nil); err != nil {
		t.Fatalf("live profile with empty lock: %v", err)
	}
	sibling := path + ".bak"
	if err := os.WriteFile(sibling, []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := scan(root, nil); err != nil {
		t.Fatalf("ordinary file beside lock: %v", err)
	}
	if err := os.WriteFile(sibling, []byte(`{"access_token":"fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if scan(root, nil) == nil {
		t.Fatal("missed plaintext next to the active lock")
	}
	if err := os.Remove(sibling); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.WriteString("x"); err != nil {
		t.Fatal(err)
	}
	if scan(root, nil) == nil {
		t.Fatal("accepted a nonempty profile lock")
	}
	if err := windows.UnlockFileEx(windows.Handle(lock.Fd()), 0, 0xffffffff, 0xffffffff, &windows.Overlapped{}); err != nil {
		t.Fatal(err)
	}
	if scan(root, nil) == nil {
		t.Fatal("accepted a nonempty profile lock after release")
	}
}
