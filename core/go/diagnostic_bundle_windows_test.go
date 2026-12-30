package core

import (
	"archive/zip"
	"bytes"
	"io/fs"
	"testing"
)

func TestServiceDiagnosticsWithoutProfileStore(t *testing.T) {
	var events DiagnosticEvents
	if err := events.Start(t.TempDir(), "../unsafe"); err == nil {
		t.Fatal("accepted invalid profile")
	}
	events.Mesh("mesh_denied")
	data, err := events.Bundle(DiagnosticState{})
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	log, err := fs.ReadFile(archive, "system-mesh.log")
	if err != nil || len(log) > 512<<10 || !bytes.Contains(log, []byte("mesh_denied")) {
		t.Fatalf("lost fallback records: %v", err)
	}
	if !bytes.Contains(log, []byte(`"comp":"service"`)) && !bytes.Contains(log, []byte(`"op":"service_log"`)) {
		t.Fatal("missing service records or degradation marker")
	}
}
