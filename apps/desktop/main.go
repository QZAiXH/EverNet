package main

import (
	"context"
	"embed"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
	"github.com/egoist/mygo"
)

//go:embed fallback/index.html
var fallback embed.FS

const frontendURL = "mygo://localhost/"
const frontendCSP = bootstrap.DesktopCSP

var launchDesktop = run

// A standalone darwin executable needs an embedded usage description before
// granting capture. Cross builds without the native linker fail closed.
var microphoneDeclared = runtime.GOOS != "darwin"

func main() {
	if err := launchDesktop(); err != nil {
		log.Fatal(err)
	}
}

func desktopWindowOptions() mygo.WindowOptions {
	return mygo.WindowOptions{
		Title: "EverNet", URL: frontendURL, Width: 1280, Height: 800,
		MinWidth: 320, MinHeight: 480,
		BackgroundColor: "light-dark(#F4F3EE, #131A19)",
	}
}

func run() error {
	return runWindow(desktopWindowOptions(), nil)
}

func runWindow(options mygo.WindowOptions, onReady func(*mygo.Page)) error {
	return runWindowWithBindings(options, onReady, nil)
}

func runWindowWithBindings(options mygo.WindowOptions, onReady func(*mygo.Page), bindAdditional func(*bootstrap.BootstrapBridge)) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return err
	}
	installDir := filepath.Dir(executable)
	assets, closeAssets := frontendAssets(installDir)
	defer closeAssets()

	mygo.App.SetName("EverNet")
	// Verification windows use private test pipes and run in separate processes.
	interactive := onReady == nil
	if interactive && !mygo.App.RequestSingleInstanceLock() {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridge, shutdown := bootstrap.StartWithS2(ctx, findHelper(installDir), desktopS2Config())
	stop := sync.OnceFunc(shutdown)
	defer stop()
	defer mygo.Power.OnLockScreen(func() { bootstrap.SetSystemMeshPaused(bridge, true) })()
	defer mygo.Power.OnUnlockScreen(func() { bootstrap.SetSystemMeshPaused(bridge, false) })()
	if err := mygo.Protocol.Handle("mygo", bootstrap.WithFilePreviews(bridge, frontendHandler(assets))); err != nil {
		return err
	}
	// MyGo v0.11.1 supplies its own mygo:window chrome controls when creating a page.
	mygo.Bind(bridge)
	if bindAdditional != nil {
		bindAdditional(bridge)
	}
	loopDone := make(chan struct{})
	defer close(loopDone)
	mygo.App.WhenReady(func() {
		window := mygo.NewWindow(options)
		if interactive {
			bootstrap.AttachHost(bridge, &nativeHost{window: window, ctx: ctx, loopDone: loopDone}, stop, cancel)
		}
		page := window.Page()
		page.SetPermissionHandler(func(req mygo.PermissionRequest) bool {
			return microphoneDeclared && bootstrap.DesktopPermission(req)
		})
		page.OnWillNavigate(func(event *mygo.NavigateEvent) {
			if event.URL != frontendURL {
				event.PreventDefault()
			}
		})
		page.SetWindowOpenHandler(func(mygo.WindowOpenRequest) *mygo.WindowOptions { return nil })
		if onReady != nil {
			onReady(page)
		}
	})
	return mygo.App.Run()
}

func desktopS2Config() bootstrap.S2Config {
	bundle := ""
	if os.Getenv("EVERNET_DESKTOP_DEV") == "1" {
		if dir := os.Getenv("EVERNET_EASYTIER_BUNDLE"); dir != "" {
			name := "easytier-core"
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			bundle = filepath.Join(dir, name)
		}
	}
	return bootstrap.S2Config{
		CorePath: bundle, NetworkName: os.Getenv("EVERNET_EASYTIER_NETWORK_NAME"),
		NetworkSecret: os.Getenv("EVERNET_EASYTIER_NETWORK_SECRET"), Relay: os.Getenv("EVERNET_EASYTIER_RELAY"),
		DirectListenIP: os.Getenv("EVERNET_S2_DIRECT_LISTEN_IP"),
	}
}

func findHelper(installDir string) string {
	name := "evernet-matrix-helper"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	for _, dir := range append([]string{installDir}, devPaths("core/rust/target/debug", "../../core/rust/target/debug", ".")...) {
		candidate := filepath.Join(dir, name)
		if info, err := os.Lstat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

func devPaths(relative ...string) []string {
	if os.Getenv("EVERNET_DESKTOP_DEV") != "1" {
		return nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil
	}
	for i, path := range relative {
		relative[i] = filepath.Join(cwd, path)
	}
	return relative
}

func frontendAssets(installDir string) (fs.FS, func()) {
	if installed, err := os.OpenRoot(installDir); err == nil {
		dist, err := installed.OpenRoot(filepath.Join("web", "dist"))
		_ = installed.Close()
		if err == nil {
			if info, err := dist.Stat("index.html"); err == nil && info.Mode().IsRegular() {
				return dist.FS(), func() { _ = dist.Close() }
			}
			_ = dist.Close()
		}
	}
	return openAssets(devPaths("apps/desktop/web/dist", "web/dist")...)
}

func openAssets(candidates ...string) (fs.FS, func()) {
	for _, candidate := range candidates {
		root, err := os.OpenRoot(candidate)
		if err != nil {
			continue
		}
		if info, err := root.Stat("index.html"); err == nil && info.Mode().IsRegular() {
			return root.FS(), func() { _ = root.Close() }
		}
		_ = root.Close()
	}
	assets, _ := fs.Sub(fallback, "fallback")
	return assets, func() {}
}

// frontendHandler serves just the bundle's public entry points from the asset root.
func frontendHandler(assets fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", frontendCSP)
		switch r.URL.Path {
		case "/":
			http.ServeFileFS(w, r, assets, "index.html")
		case "/app.js", "/styles.css", "/theme-init.js":
			http.ServeFileFS(w, r, assets, r.URL.Path[1:])
		default:
			http.NotFound(w, r)
		}
	})
}
