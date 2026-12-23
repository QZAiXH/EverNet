//go:build linux && s4webview

package bootstrap

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
)

// From apps/desktop/web, build the production card and test driver alongside
// the test binary: node_modules/.bin/esbuild s4-webview.jsx --bundle --minify --outfile=<binary>.js
// Build with go test -c -tags s4webview and run -test.run=^TestS4WebView$
// in a graphical session. App.Run must execute on the main OS thread.
var runView = make(chan func() error)

func TestMain(m *testing.M) {
	flag.Parse()
	done := make(chan int, 1)
	go func() { done <- m.Run() }()
	for {
		select {
		case code := <-done:
			os.Exit(code)
		case start := <-runView:
			if err := start(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
	}
}

func fileViewSetup(t *testing.T) ([]byte, string) {
	t.Helper()
	script, err := os.ReadFile(os.Args[0] + ".js")
	if err != nil {
		t.Fatal(err)
	}
	storage := t.TempDir()
	t.Setenv("TMPDIR", storage)
	t.Setenv("XDG_CACHE_HOME", storage)
	t.Setenv("XDG_DATA_HOME", storage)
	return script, storage
}

func TestS4WebView(t *testing.T) {
	script, storage := fileViewSetup(t)
	b, dest, photo := fileTestSession(t, &feedFixture{})
	dir := filepath.Dir(dest)
	wave := func(size int) []byte {
		data, err := os.ReadFile(filepath.Join(dir, "sound.wav"))
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, bytes.Repeat([]byte{129}, size-len(data))...)
		binary.LittleEndian.PutUint32(data[4:], uint32(size-8))
		binary.LittleEndian.PutUint32(data[40:], uint32(size-44))
		return data
	}
	large := wave(30<<20 + 1)
	for name, data := range map[string][]byte{"sound.wav": wave(80000), "music.wav": wave(30 << 20), "large.wav": large} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	choices := []string{"picture.png", "sample.txt", "music.wav", "large.wav", "unused.png"}
	b.s4Open = func() (string, error) {
		path := filepath.Join(dir, choices[0])
		choices = choices[1:]
		return path, nil
	}
	saves := []string{dest, dest + ".wav"}
	b.s4Save = func() (string, error) {
		path := saves[0]
		saves = saves[1:]
		return path, nil
	}
	runFileView(t, b, script, photo, storage)
	if data, err := os.ReadFile(dest); err != nil || string(data) != "file contents" {
		t.Error("verified export", err)
	}

	if data, err := os.ReadFile(dest + ".wav"); err != nil || !bytes.Equal(data, large) {
		t.Error("oversized export", err)
	}
}

func runFileView(t *testing.T, b *BootstrapBridge, script, photo []byte, storage string, peers ...any) {
	t.Helper()
	result := make(chan string, 1)
	finished := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", DesktopCSP)
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<!doctype html><body><script src="/app.js"></script></body>`)
		case "/app.js":
			w.Header().Set("Content-Type", "text/javascript")
			w.Write(script)
		case "/audit/recording", "/audit/cancel", "/audit/manual", "/audit/automatic", "/audit/logout", "/audit/image", "/audit/file", "/audit/audio":
			if err := auditWebKitFiles(photo, storage); err != nil {
				t.Error(r.URL.Path, err)
				w.WriteHeader(500)
				return
			}
			t.Log(r.URL.Path, "host and WebKit fd + storage scan passed")
			w.WriteHeader(200)
		default:
			if stage, ok := strings.CutPrefix(r.URL.Path, "/result/"); ok {
				result <- stage
			}
			w.WriteHeader(204)
		}
	})
	runView <- func() error {
		defer close(finished)
		if err := mygo.Protocol.Handle("mygo", WithFilePreviews(b, mux)); err != nil {
			return err
		}
		mygo.Bind(b)
		mygo.Bind(peers...)
		mygo.App.WhenReady(func() {
			window := mygo.NewWindow(mygo.WindowOptions{Title: "S4", URL: "mygo://localhost/", Width: 640, Height: 480, Page: mygo.PageOptions{Autoplay: mygo.AutoplayAllow}})
			window.Page().SetPermissionHandler(DesktopPermission)
		})
		return mygo.App.Run()
	}
	select {
	case stage := <-result:
		if stage != "ok" {
			t.Error("WebView failed at", stage)
		}
	case <-time.After(100 * time.Second):
		t.Error("WebView timeout")
	}
	mygo.App.Quit()
	<-finished
}

// Inspect open descriptors, including already unlinked temporary files.
func auditWebKitFiles(photo []byte, storage string) error {
	processes, err := filepath.Glob("/proc/[0-9]*/exe")
	if err != nil {
		return err
	}
	found := false
	for _, exe := range processes {
		target, err := os.Readlink(exe)
		proc := filepath.Dir(exe)
		if proc != fmt.Sprintf("/proc/%d", os.Getpid()) {
			if err != nil || !strings.HasPrefix(filepath.Base(target), "WebKit") {
				continue
			}
			status, err := os.ReadFile(filepath.Join(proc, "status"))
			if err != nil {
				return err
			}
			if !bytes.Contains(status, fmt.Appendf(nil, "PPid:\t%d\n", os.Getpid())) {
				continue
			}
			found = found || filepath.Base(target) == "WebKitWebProcess"
		}
		dir := filepath.Join(proc, "fd")
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			name, err := os.Readlink(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if strings.Contains(name, "WebKit-Media-") {
				return fmt.Errorf("media tempfile on fd %s", entry.Name())
			}
			if !strings.HasPrefix(name, "/") || strings.HasPrefix(name, "/memfd:") {
				continue
			}
			info, err := os.Stat(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() == 0 {
				continue
			}
			if err := auditVoiceFile(path, photo); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	if !found {
		return fmt.Errorf("no child WebKitWebProcess to inspect")
	}
	return filepath.WalkDir(storage, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		// Known inputs and explicit exports are the only allowed plaintext files.
		switch filepath.Base(path) {
		case "picture.png", "unused.png", "sound.wav", "music.wav", "large.wav", "saved.wav":
			return nil
		}
		return auditVoiceFile(path, photo)
	})
}

// The synthetic stream has amplitude 0.375 (PCM16 LE 00 30).
func auditVoiceFile(path string, photo []byte) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	pcm := bytes.Repeat([]byte{0, 0x30}, 16)
	var buf [65536]byte
	offset := 0
	for {
		n, err := file.Read(buf[offset:])
		data := buf[:offset+n]
		if offset == 0 && (bytes.HasPrefix(data, photo[:32]) || (len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE")) {
			return fmt.Errorf("plaintext media in %s", path)
		}
		if bytes.Contains(data, pcm) || bytes.Contains(data, []byte("ADAAMAAwADAAMAAwADAAMAAw")) {
			return fmt.Errorf("plaintext recording in %s", path)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		offset = copy(buf[:], data[max(0, len(data)-32):])
	}
}
