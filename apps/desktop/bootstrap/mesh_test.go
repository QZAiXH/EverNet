package bootstrap

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type missingMeshDevice struct{}

func (missingMeshDevice) Open(context.Context) (core.TunDriver, bool, error) {
	return nil, false, fmt.Errorf("device: %w", core.ErrMeshDevice)
}

func TestDesktopMesh(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux test certificate pool")
	}
	if os.Getenv("EVERNET_TEST_MESH_SESSION") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDesktopMesh$")
		cmd.Env = append(os.Environ(), "EVERNET_TEST_MESH_SESSION=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	public, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	pub := encode(public)
	binding := &v1.S4FileEncryptionKeyBinding{DeviceId: "fixture", DeviceRef: "fixture", Mxid: "@fixture:matrix.example", DevicePub: pub, DeviceAgePub: pub}
	access := &v1.ServiceAccess{Protocol: "TCP+UDP", Ports: []uint32{25565, 25566}}
	deadlineAt := time.Now().Truncate(time.Second).Add(time.Minute)
	var revoked atomic.Bool
	feed := &feedFixture{binding: binding, permitPub: pub, handle: func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/v1/s2/grants":
			state := "APPROVED"
			if revoked.Load() {
				state = "REVOKED"
			}
			fmt.Fprintf(w, `{"grants":[
 {"grantId":"grant","visitorDeviceRef":"fixture","sourceId":"source","resourceRef":"game","access":{"protocol":"TCP+UDP","ports":[25565,25566]},"state":"GRANT_STATE_%s","hardExp":"%s"},
 {"grantId":"sibling","visitorDeviceRef":"other","sourceId":"sibling","resourceRef":"game","access":{"protocol":"TCP","ports":[25565]},"state":"GRANT_STATE_APPROVED","hardExp":"%s"},
 {"grantId":"expired","visitorDeviceRef":"fixture","sourceId":"expired","resourceRef":"game","access":{"protocol":"UDP","ports":[25566]},"state":"GRANT_STATE_APPROVED","hardExp":"2000-01-01T00:00:00Z"}
 ]}`, state, deadlineAt.Format(time.RFC3339), deadlineAt.Format(time.RFC3339))
			return true
		case "/v1/s2/services/game:discover":
			if r.URL.Query().Get("grantId") != "grant" {
				t.Error("attempted discovery outside approved device or deadline")
			}
			fmt.Fprint(w, `{"service":{"providerDeviceRef":"fixture","resourceRef":"game"}}`)
			return true
		case "/v1/s2/permits":
			header := encode([]byte(`{"typ":"evernet-permit-v1","alg":"Ed25519","kid":"key"}`))
			payload, err := json.Marshal(v1.PermitClaims{GrantID: "grant", VisitorDeviceRef: "fixture", Access: access, PermitID: "permit", SourceID: "source",
				MXID: binding.Mxid, DeviceID: "fixture", DevicePub: pub, Issuer: "https://" + r.Host, Aud: "fixture", ResourceRef: "game", StateVersion: "0", Exp: deadlineAt.Unix(), HardExp: deadlineAt.Unix()})
			if err != nil {
				t.Error(err)
			}
			unsigned := header + "." + encode(payload)
			fmt.Fprintf(w, `{"permit":"%s.%s"}`, unsigned, encode(ed25519.Sign(key, []byte(unsigned))))
			return true
		}

		if r.URL.Path != "/v1/s2/services" {
			return false
		}
		var body struct{ Access *v1.ServiceAccess }
		if json.NewDecoder(r.Body).Decode(&body) != nil || !body.Access.Allows("UDP", 25566) || !body.Access.Allows("TCP", 25565) || body.Access.Allows("TCP", 25567) {
			t.Error("incorrect publication scope")
		}
		fmt.Fprint(w, `{"service":{"name":"Game","providerDeviceRef":"fixture","resourceRef":"game","access":{"protocol":"TCP+UDP","ports":[25565,25566]}}}`)
		return true
	}}
	b, _, _ := fileTestSession(t, feed)
	scope := json.RawMessage(`{"session_generation":1}`)
	if !b.GetS4TransferSnapshot(scope).OK || !b.GetS2Registration().OK {
		t.Fatal("registration")
	}

	result := b.PublishService(S2PublishInput{Name: "Game", LocalTarget: "127.0.0.1:25565", Access: access})
	if !result.OK || !result.Value.Access.Includes(access) {
		t.Fatal(result)
	}
	for _, call := range []func(json.RawMessage) S2Result[MeshStatus]{b.GetSystemMesh, b.SetSystemMesh} {
		if got := call([]byte(`{"session_generation":2}`)); got.Reason != "stale_session" {
			t.Fatal(got)
		}
	}
	if got := b.GetSystemMesh(scope); !got.OK || got.Value.State != "off" {
		t.Fatal(got)
	}
	adapter := core.NewMemoryMeshAdapter()
	b.s2.meshAdapter = adapter
	enable := json.RawMessage(`{"session_generation":1,"enabled":true}`)
	SetSystemMeshPaused(b, true)
	if got := b.SetSystemMesh(enable); got.OK || got.Reason != "REASON_UNAVAILABLE" {
		t.Fatal("activation while locked", got)
	}
	SetSystemMeshPaused(b, false)
	b.s2.meshAdapter = missingMeshDevice{}
	if got := b.SetSystemMesh(enable); !got.OK {
		t.Fatal(got)
	}
	select {
	case <-b.s2.mesh.done:
	case <-time.After(3 * time.Second):
		t.Fatal("device failure timed out")
	}
	if got := b.GetSystemMesh(scope); !got.OK || got.Value.State != "failed" || got.Value.Detail != "mesh_device" {
		t.Fatalf("missing device: %+v", got.Value)
	}
	b.s2.meshAdapter = adapter
	if got := b.SetSystemMesh(enable); !got.OK || got.Value.State != "starting" {
		t.Fatal(got)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := b.GetSystemMesh(scope)
		if got.OK && got.Value.State == "on" && got.Value.DNS {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("start: %+v %s", got.Value, got.Reason)
		}
		time.Sleep(time.Millisecond)
	}
	if !b.ListGrants("").OK {
		t.Fatal("list grants")
	}
	waitForAddress := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			got := b.GetSystemMesh(scope)
			if !got.OK {
				t.Fatal(got)
			}
			addr, ok := got.Value.Addresses["grant"]
			if ok == want {
				if ok && (!strings.HasPrefix(addr.IP, "100.118.") || addr.Hostname != "svc-source.evernet.internal" || !addr.Access.Includes(access) || addr.Access.Allows("TCP", 25567)) {
					t.Fatal(addr)
				}
				if len(got.Value.Addresses) > 1 {
					t.Fatal("unexpected grant")
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("want mapping %t, got %+v", want, got.Value)
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitForAddress(true)
	for _, id := range []string{"expired", "sibling"} {
		if got := b.ConnectService(id); got.OK || got.Reason == "REASON_UNAVAILABLE" {
			t.Fatal(got)
		}
	}
	SetSystemMeshPaused(b, true)
	if got := b.GetSystemMesh(scope); !got.OK || got.Value.State != "paused" {
		t.Fatal(got)
	}
	SetSystemMeshPaused(b, false)
	waitForAddress(true)
	revoked.Store(true)
	if got := b.ConnectService("grant"); got.Reason != "REASON_GRANT_REVOKED" {
		t.Fatal(got)
	}
	if !b.ListGrants("").OK {
		t.Fatal("revocation")
	}
	waitForAddress(false)
	if got := b.SetSystemMesh([]byte(`{"session_generation":1,"enabled":false}`)); !got.OK || got.Value.State != "off" {
		t.Fatal(got)
	}
	adapter = core.NewMemoryMeshAdapter()
	b.s2.meshAdapter = adapter
	if !b.SetSystemMesh(enable).OK {
		t.Fatal("restart")
	}
	deadline = time.Now().Add(3 * time.Second)
	for b.GetSystemMesh(scope).Value.State != "on" {
		if time.Now().After(deadline) {
			t.Fatal("restart timeout")
		}
		time.Sleep(time.Millisecond)
	}
	b.mu.Lock()
	account := *b.account
	account.VerificationState = "unverified"
	b.setAccountLocked(&matrixAccount{Account: account, Generation: 1})
	b.mu.Unlock()
	b.s2Sessions.Wait()
	if _, err := adapter.Host.Read(make([]byte, 1500)); err == nil {
		t.Fatal("driver survived loss of verification")
	}
	if got := b.GetSystemMesh(scope); got.Reason != "stale_session" {
		t.Fatal(got)
	}
}
