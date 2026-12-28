package main

import (
	"context"
	_ "embed"
	"log"
	"os"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
	"github.com/egoist/mygo"
)

var hostState = mygo.NewEvent[bootstrap.HostState]("host:state")

// MountainMark from web/src/ui.tsx, rendered as a black template.
//
//go:embed tray.png
var trayIcon []byte

func desktopTrayOptions(platform string, menu *mygo.Menu) mygo.TrayOptions {
	options := mygo.TrayOptions{ID: "evernet", Title: "EverNet", ToolTip: "EverNet", Menu: menu}
	if platform == "windows" {
		options.Icon = trayIcon
		options.IconIsTemplate = true
	}
	return options
}

type nativeHost struct {
	window           *mygo.Window
	ctx              context.Context
	exiting          atomic.Bool
	battery, metered atomic.Bool
	loopDone         <-chan struct{}
}

func (p *nativeHost) Listen(events bootstrap.HostEvents) {
	// S4 samples while holding its policy lock. Cache native reads on
	// the UI thread so shutdown can join workers without a UI round trip.
	sample := func() {
		p.battery.Store(mygo.Power.IsOnBattery())
		p.metered.Store(mygo.Network.Status().Metered)
	}
	sample()
	off := []func(){
		mygo.Power.OnSuspend(events.Suspend),
		mygo.Power.OnResume(func() { sample(); events.Resume() }),
		mygo.Network.OnChanged(func(s mygo.NetworkStatus) { p.metered.Store(s.Metered); events.NetworkChanged(s.Online) }),
		mygo.Power.OnLockScreen(events.LockScreen),
		mygo.Power.OnUnlockScreen(events.UnlockScreen),
	}
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
		for _, remove := range off {
			remove()
		}
	})
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				mygo.RunOnMain(func() {
					if p.ctx.Err() == nil && !p.exiting.Load() {
						p.battery.Store(mygo.Power.IsOnBattery())
					}
				})
			}
		}
	}()

	mygo.App.OnSecondInstance(func([]string, string) { events.Activate() })
	mygo.App.OnActivate(func(bool) { events.Activate() })
	p.window.OnClose(func(e *mygo.CloseEvent) {
		if !p.exiting.Load() && events.Close() {
			e.PreventDefault()
		}
	})
	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		if e.SessionEnding {
			p.exiting.Store(true)
			events.EndSession()
			return
		}
		if !p.exiting.Load() && events.Quit() {
			e.PreventDefault()
		}
	})
	mygo.App.OnWindowAllClosed(func() {
		if !p.exiting.Load() {
			events.EndSession()
		}
	})

	open := func(*mygo.MenuItem, *mygo.Window) { events.Activate() }
	quit := func(*mygo.MenuItem, *mygo.Window) { mygo.App.Quit() }
	if runtime.GOOS == "linux" {
		mygo.App.SetMenu(mygo.NewMenu([]*mygo.MenuItem{
			{Label: "EverNet", Submenu: []*mygo.MenuItem{{Label: "退出 EverNet", Accelerator: "Ctrl+Q", Click: quit}}},
		}))
	}
	menu := mygo.NewMenu([]*mygo.MenuItem{{Label: "打开 EverNet", Click: open}, {Label: "退出 EverNet", Click: quit}})
	tray, err := mygo.NewTray(desktopTrayOptions(runtime.GOOS, menu))
	if err != nil {
		events.TrayChanged(false)
		return
	}
	tray.OnClick(events.Activate)
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) { tray.Destroy() })
	go watchTray(p.ctx, func(available bool) {
		mygo.RunOnMain(func() {
			if p.ctx.Err() == nil && !p.exiting.Load() {
				events.TrayChanged(available)
			}
		})
	})
}

func (p *nativeHost) IsOnBattery() bool { return p.battery.Load() }
func (p *nativeHost) Metered() bool     { return p.metered.Load() }
func (p *nativeHost) Hide()             { p.window.Hide() }
func (p *nativeHost) Minimize() {
	p.window.ShowInactive()
	p.window.Minimize()
}
func (p *nativeHost) Focus() {
	p.window.Show()
	if p.window.IsMinimized() {
		p.window.Restore()
	}
	p.window.Focus()
}
func (p *nativeHost) Notify(state bootstrap.HostState) {
	if err := hostState.Emit(p.window, state); err != nil {
		log.Print("无法发送桌面状态更新")
	}
}
func (p *nativeHost) Exit(force bool) {
	if force {
		os.Exit(1)
	}
	if !p.exiting.Swap(true) {
		mygo.App.Quit()
	}
	<-p.loopDone
}
