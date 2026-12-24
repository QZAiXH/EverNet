//go:build darwin || linux

package meshtun

import (
	"os"
	"testing"
)

func TestResolverRecovery(t *testing.T) {
	dir := t.TempDir()
	r := resolverLease{dir + "/owner", dir + "/evernet.internal"}
	if err := r.install(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(r.path)
	if err != nil || string(b) != "nameserver 100.118.0.2\n" {
		t.Fatal(string(b), err)
	}
	for range 2 {
		if err := r.remove(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(r.path); !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if err := r.install(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(r.path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.path, b, 0644); err != nil {
		t.Fatal(err)
	}
	if err := r.remove(); err != nil {
		t.Fatal(err)
	}
	if err := r.install(); err == nil {
		t.Fatal("replaced unrelated resolver")
	}
	if _, err := os.Stat(r.path); err != nil {
		t.Fatal("removed unrelated resolver")
	}
}
