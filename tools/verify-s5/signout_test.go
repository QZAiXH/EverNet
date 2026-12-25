package verifys5

import (
	"bufio"
	"context"
	"io"
	"testing"
	"time"
)

// Only the control plane's admin URL passes through this listener inside
// the isolated network. Forward the signed path, headers and body intact.
// The pipe carries synchronization signals only, never credentials.
const adminObserver = `
import http.client
import http.server
import json
import select
import sys

class Observer(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def forward(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if self.command == "POST" and json.loads(body).get("logout_devices"):
            print("pending", flush=True)
            if sys.stdin.readline().strip() != "release":
                self.send_error(503)
                return
        upstream = http.client.HTTPConnection("127.0.0.1", 8008, timeout=4)
        try:
            upstream.request(self.command, self.path, body, dict(self.headers))
            response = upstream.getresponse()
            data = response.read()
            self.send_response(response.status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        finally:
            upstream.close()

    do_GET = do_POST = forward

with http.server.HTTPServer(("", 18081), Observer) as server:
    print("ready", flush=True)
    while server in select.select([server, sys.stdin], [], [])[0]:
        server.handle_request()
`

type signoutObserver struct {
	pending chan struct{}
	input   io.WriteCloser
}

func (o *signoutObserver) release() error {
	_, err := io.WriteString(o.input, "release\n")
	return err
}

func (s *liveStack) observeSignout(t *testing.T) *signoutObserver {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cmd := s.composeCommand(ctx, "exec", "-T", "synapse", "python", "-c", adminObserver)
	in, err := cmd.StdinPipe()
	require(t, "observer input", err)
	out, err := cmd.StdoutPipe()
	require(t, "observer output", err)
	require(t, "launch sign-out observer", cmd.Start())
	observer := &signoutObserver{pending: make(chan struct{}, 1), input: in}
	ready := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		lines := bufio.NewScanner(out)
		for lines.Scan() {
			switch lines.Text() {
			case "ready":
				ready <- struct{}{}
			case "pending":
				observer.pending <- struct{}{}
			}
		}
		done <- lines.Err()
	}()
	t.Cleanup(func() {
		if err := in.Close(); err != nil {
			t.Error(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			cancel()
			t.Error("observer failed to stop")
		}
		require(t, "reap observer", cmd.Wait())
	})
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("observer not ready")
	}
	return observer
}
