package bootstrap

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

type hostSecretService struct {
	locked atomic.Bool
	reads  atomic.Int32
}

const collectionPath dbus.ObjectPath = "/org/freedesktop/secrets/collection/login"

func (s *hostSecretService) ReadAlias(string) (dbus.ObjectPath, *dbus.Error) {
	s.reads.Add(1)
	return collectionPath, nil
}
func (s *hostSecretService) GetAll(string) (map[string]dbus.Variant, *dbus.Error) {
	return map[string]dbus.Variant{"Locked": dbus.MakeVariant(s.locked.Load())}, nil
}
func (s *hostSecretService) Get(string, string) (dbus.Variant, *dbus.Error) {

	return dbus.MakeVariant(s.locked.Load()), nil
}
func (s *hostSecretService) SearchItems(map[string]string) ([]dbus.ObjectPath, *dbus.Error) {
	return nil, nil
}

func TestHostHelperCrashRecovery(t *testing.T) {
	helper := os.Getenv("EVERNET_TEST_HELPER_BIN")
	if helper == "" {
		t.Skip("requires the prebuilt production helper")
	}
	if os.Getenv("EVERNET_HOST_SECRET_BUS") != "1" {
		cmd := exec.CommandContext(t.Context(), "dbus-run-session", "--", os.Args[0], "-test.run=^TestHostHelperCrashRecovery$")
		cmd.Env = append(os.Environ(), "EVERNET_HOST_SECRET_BUS=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
		return
	}
	bus, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()
	secrets := new(hostSecretService)
	for iface, path := range map[string]dbus.ObjectPath{
		"org.freedesktop.Secret.Service":    "/org/freedesktop/secrets",
		"org.freedesktop.DBus.Properties":   collectionPath,
		"org.freedesktop.Secret.Collection": collectionPath,
	} {
		if err := bus.Export(secrets, path, iface); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := bus.RequestName("org.freedesktop.secrets", dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("EVERNET_DATA_DIR", dir)
	t.Setenv("EVERNET_PROFILE_ID", "first")
	t.Setenv("EVERNET_CONTROL_PLANE_URL", "http://127.0.0.1:1")
	profile := filepath.Join(dir, "profiles", "first")
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	meta := filepath.Join(profile, "profile-meta.json")
	if err := os.WriteFile(meta, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	secrets.locked.Store(true)
	b, stop := StartWithS2(t.Context(), helper, S2Config{})
	stop = sync.OnceFunc(stop)
	defer stop()
	p := newTestHost()
	AttachHost(b, p, stop, func() {})
	awaitProbe(t, b)
	if b.GetHostState().Keyring != "awaiting_unlock" {
		snap := b.GetSnapshot()
		stop()
		t.Fatalf("helper lock not projected local=%v state=%s alias=%d", snap.LocalCore, snap.SessionState, secrets.reads.Load())
	}
	reads := secrets.reads.Load()
	b.Retry()
	if _, err := os.Stat(meta); err != nil {
		t.Fatal("profile deleted while locked")
	}
	secrets.locked.Store(false)
	p.UnlockScreen()
	deadline := time.After(4 * time.Second)
	for b.GetHostState().Keyring != "ready" {
		select {
		case <-p.changed:
		case <-deadline:
			t.Fatal("unlock timed out")
		}
	}
	if secrets.reads.Load() != reads+1 || b.GetSnapshot().SessionState != "ready" {
		t.Fatal("unexpected keyring retry")
	}
	stop()
	if _, err := os.Stat(meta); err != nil {
		t.Fatal("profile lost on unlock")
	}
	pending := filepath.Join(profile, ".logout-pending")
	if err := os.WriteFile(pending, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		b, stop := StartWithS2(t.Context(), helper, S2Config{})
		snapshot := awaitProbe(t, b)
		stop()
		if snapshot.SessionState != "ready" {
			t.Fatal("cleanup did not finish")
		}
		for _, path := range []string{meta, pending} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("stale logout data")
			}
		}
	}
}
