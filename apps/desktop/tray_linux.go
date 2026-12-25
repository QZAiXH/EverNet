package main

import (
	"context"
	"time"

	"github.com/godbus/dbus/v5"
)

const watcher = "org.kde.StatusNotifierWatcher"
const watcherPath dbus.ObjectPath = "/StatusNotifierWatcher"

// Subscribe before the first probe so a shell restart cannot be missed.
// A watcher can own its name even without a panel registered to display items.
func watchTray(ctx context.Context, changed func(bool)) {
	bus, err := dbus.ConnectSessionBus()
	if err != nil {
		changed(false)
		return
	}
	defer bus.Close()
	signals := make(chan *dbus.Signal, 16)
	bus.Signal(signals)
	defer bus.RemoveSignal(signals)
	for _, rule := range [][]dbus.MatchOption{
		{dbus.WithMatchSender("org.freedesktop.DBus"), dbus.WithMatchInterface("org.freedesktop.DBus"), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, watcher)},
		{dbus.WithMatchSender(watcher), dbus.WithMatchObjectPath(watcherPath), dbus.WithMatchInterface(watcher), dbus.WithMatchMember("StatusNotifierHostRegistered")},
		{dbus.WithMatchSender(watcher), dbus.WithMatchObjectPath(watcherPath), dbus.WithMatchInterface(watcher), dbus.WithMatchMember("StatusNotifierHostUnregistered")},
		{dbus.WithMatchSender(watcher), dbus.WithMatchObjectPath(watcherPath), dbus.WithMatchInterface("org.freedesktop.DBus.Properties"), dbus.WithMatchMember("PropertiesChanged"), dbus.WithMatchArg(0, watcher)},
	} {
		if err := bus.AddMatchSignalContext(ctx, rule...); err != nil {
			changed(false)
			return
		}
	}
	changed(trayRegistered(ctx, bus))
	for {
		select {
		case <-ctx.Done():
			return
		case signal, ok := <-signals:
			if !ok {
				changed(false)
				return
			}
			// D-Bus also delivers unicast signals like our own NameAcquired.
			if signal.Name == "org.freedesktop.DBus.NameOwnerChanged" || signal.Path == watcherPath {
				changed(trayRegistered(ctx, bus))
			}
		}
	}
}

func trayRegistered(ctx context.Context, bus *dbus.Conn) bool {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	var value dbus.Variant
	call := bus.Object(watcher, watcherPath).CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", dbus.FlagNoAutoStart, watcher, "IsStatusNotifierHostRegistered")
	return call.Store(&value) == nil && value.Value() == true
}
