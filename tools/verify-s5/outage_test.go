package verifys5

import (
	"net"
	"testing"
	"time"
)

func (f *fixture) failClosed(t *testing.T) {
	owner, guest := f.device(t), f.device(t)
	room, _ := f.spaceRoom(t, guest, owner)
	attachment := f.sendWave(t, guest, owner, room)
	preview := owner.previewAttachment(t, attachment)
	reverse := publishService(t, guest, false)
	proxy := reverse.connect(t, owner, "")
	mesh := openMesh(t, owner, reverse)
	flow := mesh.connect(t, proxy)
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
	fileEnd, tcpEnd, meshEnd := observe(file.peer), observe(tcp.conn), observe(flow.tcp)
	previewEnd := make(chan time.Time, 1)
	go func() {
		select {
		case <-preview.Revoked():
			previewEnd <- time.Now()
		case <-time.After(time.Until(deadline)):
		}
		close(previewEnd)
	}()
	a, b, c, d := <-fileEnd, <-tcpEnd, <-meshEnd, <-previewEnd
	for name, end := range map[string]time.Time{"file": a, "tcp": b, "mesh": c, "chat attachment": d} {
		if end.Before(start.Add(29*time.Second)) || end.After(deadline) {
			t.Fatalf("%s gate did not disconnect at 30s (elapsed %s)", name, end.Sub(start))
		}
	}
	if a.Sub(b).Abs() > time.Second || a.Sub(c).Abs() > time.Second || a.Sub(d).Abs() > time.Second {
		t.Fatal("gates did not close together")
	}
	t.Logf("provider feed interrupted: file=%s TCP=%s mesh=%s chat=%s", a.Sub(start), b.Sub(start), c.Sub(start), d.Sub(start))
	mesh.removed(t, flow)
	// RevocationSync's local admission sentinel is private to core.
	// Match it exactly so unrelated transport or storage failures fail here.
	if _, err := mesh.Map(t.Context(), proxy.metadata, proxy.grant); err == nil || err.Error() != "S2 revocations not caught up" {
		t.Fatalf("expected stale mesh admission denial, got %v", err)
	}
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
