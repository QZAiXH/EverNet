package verifys2

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

type observedGateListener struct {
	net.Listener
	latest atomic.Pointer[observedGateFlow]
}

type observedGateFlow struct {
	net.Conn
	closed atomic.Int64
}

func (listener *observedGateListener) Accept() (net.Conn, error) {
	conn, err := listener.Listener.Accept()
	if err != nil {
		return nil, err
	}
	flow := &observedGateFlow{Conn: conn}
	listener.latest.Store(flow)
	return flow, nil
}

func (flow *observedGateFlow) Close() error {
	flow.closed.CompareAndSwap(0, time.Now().UnixNano())
	return flow.Conn.Close()
}

type issuedPermitMonitor struct {
	http.ResponseWriter
	ledger *sync.Map
	wire   bytes.Buffer
}

func (monitor *issuedPermitMonitor) Unwrap() http.ResponseWriter { return monitor.ResponseWriter }

func (monitor *issuedPermitMonitor) Write(wire []byte) (int, error) {
	if monitor.wire.Len()+len(wire) <= 16<<10 {
		_, _ = monitor.wire.Write(wire)
		var result v1.IssuePermitResponse
		if protojson.Unmarshal(monitor.wire.Bytes(), &result) == nil {
			parts := strings.Split(result.GetPermit(), ".")
			if len(parts) == 3 {
				payload, err := base64.RawURLEncoding.DecodeString(parts[1])
				var claims v1.PermitClaims
				if err == nil && json.Unmarshal(payload, &claims) == nil && claims.PermitID != "" {
					monitor.ledger.Store(digest([]byte(result.GetPermit())), claims)
				}
			}
		}
	}
	return monitor.ResponseWriter.Write(wire)
}

func verifyOrdinaryLegacyTCP(t *testing.T, ctx context.Context, matrix *matrixServer, origin, space string,
	owner, guest *deviceSigner, roots map[string]string, assertEcho func()) {
	t.Helper()
	call := func(actor *deviceSigner, method, path, generation string, body map[string]any) map[string]any {
		t.Helper()
		var wire []byte
		if body != nil {
			var err error
			wire, err = json.Marshal(body)
			require(t, "encode Matrix membership probe", err)
		}
		req, err := http.NewRequestWithContext(ctx, method, matrix.base+path, bytes.NewReader(wire))
		require(t, "construct real Matrix membership probe", err)
		req.Header.Set("Authorization", "Bearer "+actor.Token)
		req.Header.Set("Content-Type", "application/json")
		if generation != "" {
			req.Header.Set("EverNet-Room-Generation", generation)
		}
		resp, err := matrix.http.Do(req)
		require(t, "send real Matrix membership probe", err)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("N1 ordinary room write HTTP=%d", resp.StatusCode)
		}
		var value map[string]any
		require(t, "decode real Matrix membership result", json.NewDecoder(resp.Body).Decode(&value))
		return value
	}
	const prefix = "/_matrix/client/v3"
	controlPath := "/v1/s2/spaces/" + space
	for _, associated := range []bool{false, true} {
		setup := map[string]any{}
		if associated {
			var prepared struct{ RoomCreationCredential string }
			require(t, "decode signed binding credential", json.Unmarshal(
				s3HTTP(t, s3Signed(t, ctx, origin, owner, http.MethodPost, controlPath+"/rooms:prepare", []byte("{}"))), &prepared))
			setup = map[string]any{"org.evernet.space_id": space, "org.evernet.owner_credential": prepared.RoomCreationCredential}
		}
		created := call(owner, http.MethodPost, prefix+"/createRoom", "", setup)
		room, _ := created["room_id"].(string)
		roomRoute := prefix + "/rooms/" + url.PathEscape(room)
		admission := "/_evernet/matrix/v1/rooms/" + url.PathEscape(room) + "/admission"
		binding := ""
		if associated {
			bind, err := json.Marshal(map[string]any{"matrixRoomId": room, "roomCreationCredential": setup["org.evernet.owner_credential"],
				"creationReceipt": created["org.evernet.creation_receipt"]})
			require(t, "encode signed binding proof", err)
			var bound struct{ Room struct{ BindingID string } }
			require(t, "decode signed associated room", json.Unmarshal(
				s3HTTP(t, s3Signed(t, ctx, origin, owner, http.MethodPost, controlPath+"/rooms", bind)), &bound))
			binding = bound.Room.BindingID
			if binding == "" {
				t.Fatal("N1 real TCP did not bind the associated room")
			}
		}
		withBinding := func(body map[string]any) map[string]any {
			if binding != "" {
				body["org.evernet.binding_id"] = binding
			}
			return body
		}
		for _, kind := range []string{"leave", "kick"} {
			before := call(owner, http.MethodGet, admission, "", nil)
			generation, _ := before["generation"].(string)
			invite := call(owner, http.MethodPost, roomRoute+"/invite", generation, withBinding(map[string]any{
				"user_id": guest.MXID, "org.evernet.invite_roots": map[string]string{"inviter": roots[owner.MXID], "invitee": roots[guest.MXID]},
			}))
			call(guest, http.MethodPost, prefix+"/join/"+url.PathEscape(room), generation,
				withBinding(map[string]any{"org.evernet.membership_event_id": invite["invite_event_id"]}))
			joined := call(guest, http.MethodGet, admission, "", nil)
			generation, _ = joined["generation"].(string)
			member := joined["joined"].(map[string]any)[guest.MXID].(map[string]any)
			actor := guest
			body := withBinding(map[string]any{"org.evernet.membership_event_id": member["join_event_id"]})
			if kind == "kick" {
				actor = owner
				body["user_id"] = guest.MXID
			}
			call(actor, http.MethodPost, roomRoute+"/"+kind, generation, body)
			after := call(owner, http.MethodGet, admission, "", nil)
			if after["generation"] == generation || after["joined"].(map[string]any)[guest.MXID] != nil {
				t.Fatal("N1 ordinary room exit did not change the selected membership")
			}
			assertEcho()
			t.Logf("N1 room associated=%t operation=%s space and independent streams echo=true", associated, kind)
		}
		if associated {
			path := controlPath + "/rooms/" + encode([]byte(room)) + "?bindingId=" + url.QueryEscape(binding)
			s3HTTP(t, s3Signed(t, ctx, origin, owner, http.MethodDelete, path, nil))
			assertEcho()
		}
	}
}
