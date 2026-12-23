//go:build linux && s4webview

package bootstrap

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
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

func TestS4WebView(t *testing.T) {
	script, err := os.ReadFile(os.Args[0] + ".js")
	if err != nil {
		t.Fatal(err)
	}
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
	choices := []string{"picture.png", "sample.txt", "sound.wav", "music.wav", "large.wav", "unused.png"}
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
		case "/audit/image", "/audit/file", "/audit/audio":
			if err := auditWebKitFiles(photo); err != nil {
				t.Error(r.URL.Path, err)
				w.WriteHeader(500)
				return
			}
			t.Log(r.URL.Path, "WebKitWebProcess fd scan passed")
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
		mygo.App.WhenReady(func() {
			mygo.NewWindow(mygo.WindowOptions{Title: "S4a", URL: "mygo://localhost/", Width: 640, Height: 480, Page: mygo.PageOptions{Autoplay: mygo.AutoplayAllow}})
		})
		return mygo.App.Run()
	}
	select {
	case stage := <-result:
		if stage != "ok" {
			t.Error("WebView failed at", stage)
		}
	case <-time.After(25 * time.Second):
		t.Error("WebView timeout")
	}
	mygo.App.Quit()
	<-finished
	if data, err := os.ReadFile(dest); err != nil || string(data) != "file contents" {
		t.Error("verified export", err)
	}

	if data, err := os.ReadFile(dest + ".wav"); err != nil || !bytes.Equal(data, large) {
		t.Error("oversized export", err)
	}
}

// Inspect open descriptors, including already unlinked temporary files.
func auditWebKitFiles(photo []byte) error {
	processes, err := filepath.Glob("/proc/[0-9]*/exe")
	if err != nil {
		return err
	}
	found := false
	for _, exe := range processes {
		target, err := os.Readlink(exe)
		if err != nil || filepath.Base(target) != "WebKitWebProcess" {
			continue
		}
		proc := filepath.Dir(exe)
		status, err := os.ReadFile(filepath.Join(proc, "status"))
		if err != nil {
			return err
		}
		if !bytes.Contains(status, fmt.Appendf(nil, "PPid:\t%d\n", os.Getpid())) {
			continue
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
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			var header [64]byte
			n, err := file.Read(header[:])
			file.Close()
			if err != nil {
				return err
			}
			if bytes.HasPrefix(header[:n], photo[:32]) || (n >= 12 && string(header[:4]) == "RIFF" && string(header[8:12]) == "WAVE") {
				return fmt.Errorf("plaintext on fd %s", entry.Name())
			}
		}
		found = true
	}
	if !found {
		return fmt.Errorf("no child WebKitWebProcess to inspect")
	}
	return nil
}
