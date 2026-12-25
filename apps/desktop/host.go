package main

import (
	"context"
	"log"
	"os"
	"runtime"
	"sync/atomic"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
	"github.com/egoist/mygo"
)

var hostState = mygo.NewEvent[bootstrap.HostState]("host:state")

type nativeHost struct {
	window   *mygo.Window
	ctx      context.Context
	exiting  atomic.Bool
	loopDone <-chan struct{}
}

func (p *nativeHost) Listen(events bootstrap.HostEvents) {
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
	tray, err := mygo.NewTray(mygo.TrayOptions{ID: "evernet", Title: "EverNet", ToolTip: "EverNet", Menu: menu})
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

func (p *nativeHost) Hide() { p.window.Hide() }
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
