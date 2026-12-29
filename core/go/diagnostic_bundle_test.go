package core

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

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

func TestPersistentDiagnosticBundle(t *testing.T) {
	root := t.TempDir()
	var events DiagnosticEvents
	if err := events.Start(root, "default"); err != nil {
		t.Fatal(err)
	}
	events.Host("secret-token")
	events.Probe("request", time.Now(), &HelperRPCError{Code: -32123})
	events.Stop()
	// Simulate a profile last used by a different release.
	path := filepath.Join(root, "logs", "default", "host.log")
	history, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	current := []byte(`"app":"` + DesktopVersion + `"`)
	previous := []byte(`"app":"1.2~rc1+build.3-1"`)
	history = bytes.Replace(history, current, previous, 1)
	if err := os.WriteFile(path, history, 0600); err != nil {
		t.Fatal(err)
	}
	var restarted DiagnosticEvents
	if err := restarted.Start(root, "default"); err != nil {
		t.Fatal(err)
	}
	data, err := restarted.Bundle(DiagnosticState{})
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(archive.File) != 5 || len(data) >= 5<<20 {
		t.Fatalf("bad bundle: %v", err)
	}
	for _, file := range archive.File {
		body, err := fs.ReadFile(archive, file.Name)
		if err != nil || len(body) > 512<<10 || bytes.Contains(body, []byte("secret-token")) {
			t.Fatalf("unsafe %s", file.Name)
		}
		if file.Name == "summary.json" && !bytes.Contains(body, []byte(`"probeCode":-32123`)) {
			t.Fatalf("summary %s", body)
		}
		if file.Name == "host.log" && (!bytes.Contains(body, previous) || !bytes.Contains(body, current) || bytes.Contains(body, []byte("desktop_log"))) {
			t.Fatalf("missing version history: %s", body)
		}
		if file.Name == "host.log" && (!bytes.Contains(body, []byte("probe_homeserver")) || bytes.Contains(body, []byte(`"previous_crash":true`))) {
			t.Fatalf("history %s", body)
		}
	}
}
