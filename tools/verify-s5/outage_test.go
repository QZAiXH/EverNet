package verifys5

import (
	"net"
	"testing"
	"time"
)

func (f *fixture) failClosed(t *testing.T) {
	owner, guest := f.device(t), f.device(t)
	owner.verify(t, guest)
	guest.verify(t, owner)
	file := share(t, owner, guest, "")
	tcp := publishService(t, owner, false).connect(t, guest, "")
	start := f.outage.interrupt(t, owner)
	deadline := start.Add(35 * time.Second)
	observe := func(c net.Conn) <-chan time.Time {
		require(t, "set disconnect deadline", c.SetReadDeadline(deadline))
		done := make(chan time.Time, 1)
		go func() {
			var b [1]byte
			n, err := c.Read(b[:])
			if n == 0 && remoteDisconnect(err) {
				done <- time.Now()
			}
			close(done)
		}()
		return done
	}
	fileEnd, tcpEnd := observe(file.peer), observe(tcp.conn)
	a, b := <-fileEnd, <-tcpEnd
	for name, end := range map[string]time.Time{"file": a, "tcp": b} {
		if end.Before(start.Add(29*time.Second)) || end.After(deadline) {
			t.Fatalf("%s gate did not disconnect at 30s (elapsed %s)", name, end.Sub(start))
		}
	}
	if a.Sub(b).Abs() > time.Second {
		t.Fatal("gates did not close together")
	}
	t.Logf("provider feed interrupted: file=%s TCP=%s", a.Sub(start), b.Sub(start))
	if tcp.proxy.Closed() {
		t.Fatal("healthy visitor lost its proxy")
	}
	tcp.denied(t)
	// The production seed pool hides blocks until the shared proof is fresh.
	reject(t, file.src, enfContentMismatch)
	f.outage.resume()
	conn := waitForEcho(t, t.Context(), tcp.proxy)
	require(t, "close recovered flow", conn.Close())
	file.checkAccess(t)
}
