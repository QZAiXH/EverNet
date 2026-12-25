package main

import (
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

type trayProperties struct{ registered atomic.Bool }

func (p *trayProperties) Get(iface, name string) (dbus.Variant, *dbus.Error) {
	if iface != "org.kde.StatusNotifierWatcher" || name != "IsStatusNotifierHostRegistered" {
		return dbus.Variant{}, &dbus.ErrMsgUnknownMethod
	}
	return dbus.MakeVariant(p.registered.Load()), nil
}

func TestStatusNotifierWatcher(t *testing.T) {
	const child = "EVERNET_PRIVATE_TRAY_BUS"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), "dbus-run-session", "--", os.Args[0], "-test.run=^TestStatusNotifierWatcher$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	bus, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()
	states := make(chan bool, 10)
	go watchTray(t.Context(), func(ok bool) { states <- ok })
	expect := func(want bool) {
		t.Helper()
		select {
		case got := <-states:
			if got != want {
				t.Fatalf("tray available=%v want %v", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing tray state %v", want)
		}
	}
	expect(false)
	props := new(trayProperties)
	if err := bus.Export(props, "/StatusNotifierWatcher", "org.freedesktop.DBus.Properties"); err != nil {
		t.Fatal(err)
	}
	const watcher = "org.kde.StatusNotifierWatcher"
	if _, err := bus.RequestName(watcher, dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	expect(false)
	props.registered.Store(true)
	if err := bus.Emit("/StatusNotifierWatcher", watcher+".StatusNotifierHostRegistered"); err != nil {
		t.Fatal(err)
	}
	expect(true)
	if _, err := bus.ReleaseName(watcher); err != nil {
		t.Fatal(err)
	}
	expect(false)
	if _, err := bus.RequestName(watcher, dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	expect(true)
}
