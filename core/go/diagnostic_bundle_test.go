package core

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"sync"
	"testing"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func TestDiagnosticBundleSignedUpload(t *testing.T) {
	rpc := makeTestBusinessRPC("DEVICE", 2)
	var nonces sync.Map
	var events DiagnosticEvents
	for range 80 {
		events.Host("ready")
	}
	events.Host("secret-message")
	data, err := events.Bundle(DiagnosticState{Service: "private-token"})
	if err != nil {
		t.Fatal(err)
	}
	client := newTestS2Client(t, rpc, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(body, data) || r.Method != "POST" || r.URL.RequestURI() != "/v1/s5/diagnostics" || r.ContentLength != int64(len(body)) || r.Header.Get("Content-Type") != "application/zip" {
			t.Error("wrong diagnostic request")
		}
		checkS2RequestSignature(t, r, body, rpc, &nonces)
		z, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			t.Error(err)
			return
		}
		log, err := fs.ReadFile(z, "host.log")
		if err != nil || bytes.Count(log, []byte("\n")) != 64 || bytes.Contains(log, []byte("secret")) {
			t.Error("unsafe or unbounded log")
		}
		summary, err := fs.ReadFile(z, "summary.json")
		if err != nil || bytes.Contains(summary, []byte("private")) {
			t.Error("unsafe summary")
		}
		fmt.Fprint(w, `{"reportId":"report_123","retentionDays":7,"expiresAt":"2027-01-01T00:00:00Z"}`)
	})
	identity := rpc.identity()
	client.identity = identity
	client.registration = &v1.RegisterDeviceResponse{Outcome: &v1.RegisterDeviceResponse_Device{
		Device: &v1.RegisteredDevice{DeviceRef: "fixture", Mxid: identity.MXID, DeviceId: identity.DeviceID, DevicePub: identity.DevicePub},
	}}
	if _, err := client.UploadDiagnosticBundle(t.Context(), data, identity.MXID, "other"); err == nil {
		t.Fatal("accepted changed device")
	}
	if id, err := client.UploadDiagnosticBundle(t.Context(), data, identity.MXID, identity.DeviceID); err != nil || id != "report_123" {
		t.Fatalf("receipt %q %v", id, err)
	}
}
