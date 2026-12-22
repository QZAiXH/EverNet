//go:build linux && s4webview

package bootstrap

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
)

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
	b, dest, _ := fileTestSession(t, &feedFixture{})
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
			fmt.Fprint(w, fileViewScript)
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
}

const fileViewScript = `
let stage = 'session'
const report = status => { new Image().src = '/result/' + status }
async function exercise() {
  const call = (method, ...args) => window.mygo.call('BootstrapBridge.' + method, ...args)
  const {sessionGeneration: session_generation} = await call('GetSnapshot')
  async function action(name, input = {}) {
    stage = name
    const reply = await call(name, {session_generation, ...input})
    if (!reply.ok) throw Error(reply.reason)
    return reply.value
  }
  const room_id = '!room:test'
  for (const media_kind of ['image', 'file', 'audio']) {
    const {selection_token} = await action('ChooseS4File', {media_kind})
    await action('SendChatAttachment', {media_kind, room_id, selection_token, operation_id:media_kind})
  }
  const {items} = await action('ListAttachmentCards', {room_id})
  const [photo, file, audio] = items
  const source = ({resource_ref, source_id}) => ({resource_ref, source_id})
  async function image(url, success) {
    const img = document.body.appendChild(new Image())
    img.src = url
    try { await img.decode() } catch { if (!success) return; throw Error() }
    if (!success || img.naturalWidth !== 12) throw Error()
  }
  stage = 'thumbnail'
  const bytes = atob(photo.thumbnail_base64.replaceAll('-', '+').replaceAll('_', '/'))
  await image(URL.createObjectURL(new Blob([Uint8Array.from(bytes,c=>c.charCodeAt(0))])),true)
  const {url} = await action('OpenFilePreview',source(photo))
  // A second token avoids the WebKit document's decoded image cache. Both
  // handles must be invalidated by the same source revocation.
  const pending = await action('OpenFilePreview',source(photo))
  stage = 'photo'
  if (!url.startsWith('mygo://localhost/__evernet_preview/')) throw Error()
  await image(url,true)
  const track = await action('OpenFilePreview',source(audio))
  stage = 'audio'
  const player = document.body.appendChild(new Audio(track.url))
  player.controls = true
  await player.play()
  await new Promise((resolve,reject)=>{
    player.ontimeupdate = () => { if (player.currentTime > 0) resolve() }
    player.onerror = reject
  })
  const saved = await action('SaveS4File',source(file))
  if (saved.status !== 'saved') throw Error()
  await action('RevokeChatAttachment',{...source(photo),room_id,event_id:photo.event_id})
  stage = 'revocation'
  document.querySelectorAll('img').forEach(img=>img.remove())
  await image(pending.url,false)
  const {selection_token} = await action('ChooseS4File',{media_kind:'image'})
  stage = 'logout'
  await call('SignOut')
  const stale = await call('SendChatAttachment',{session_generation,selection_token,room_id,media_kind:'image',operation_id:'late'})
  if (stale.reason !== 'stale_session') throw Error()
  const replay = new Audio(track.url)
  await new Promise((resolve,reject)=>{ replay.onerror = resolve; replay.onloadeddata = reject; replay.load() })
}
exercise().then(()=>report('ok'),()=>report(stage))
`
