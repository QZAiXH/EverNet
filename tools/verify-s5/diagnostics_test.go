package verifys5

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func scanBundle(data []byte, samples [][]byte) error {
	samples = append([][]byte{[]byte("access_token"), []byte("refresh_token")}, samples...)
	check := func(buf []byte) error {
		for _, sample := range samples {
			if len(sample) > 0 && bytes.Contains(buf, sample) {
				return errors.New("diagnostic contains sensitive marker")
			}
		}
		return nil
	}
	if err := check(data); err != nil {
		return err
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	if len(archive.File) != 5 {
		return errors.New("missing diagnostic entries")
	}
	for _, entry := range archive.File {
		r, err := entry.Open()
		if err != nil {
			return err
		}
		buf, err := io.ReadAll(io.LimitReader(r, v1.DiagnosticMaxBytes+1))
		closeErr := r.Close()
		if err != nil || closeErr != nil || len(buf) > v1.DiagnosticMaxBytes {
			return errors.New("invalid diagnostic member")
		}
		if err = check(buf); err != nil {
			return err
		}
	}
	return nil
}

func (d *chatDevice) rejectBundle(t *testing.T, data []byte, authenticated bool, want int) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "POST", d.fixture.origin+v1.DiagnosticUploadPath, bytes.NewReader(data))
	require(t, "diagnostic request", err)
	if authenticated {
		req = d.signedRequest(t, "POST", v1.DiagnosticUploadPath, data)
	}
	req.Header.Set("Content-Type", "application/zip")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	require(t, "diagnostic rejection", err)
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("diagnostic rejection HTTP %d want %d", resp.StatusCode, want)
	}
}

func (s *liveStack) storedBundle(t *testing.T, mxid, report string) []byte {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	id, err := s.compose(ctx, "ps", "-q", "control-plane")
	require(t, "control container", err)
	container := strings.TrimSpace(string(id))
	const dir = "/var/lib/evernet/diagnostics"
	mount, err := exec.CommandContext(ctx, "docker", "inspect", "--format", `{{range .Mounts}}{{if eq .Destination "/var/lib/evernet/diagnostics"}}{{.Type}} {{.Name}}{{end}}{{end}}`, container).Output()
	require(t, "inspect diagnostic mount", err)
	if strings.TrimSpace(string(mount)) != "volume "+s.project+"_diagnostic-data" {
		t.Fatal("diagnostic directory lacks independent project volume")
	}
	source := container + ":" + dir + "/" + digest([]byte(mxid)) + "/" + report + ".zip"
	dest := filepath.Join(t.TempDir(), "stored.zip")
	_, err = exec.CommandContext(ctx, "docker", "cp", source, dest).Output()
	require(t, "copy uploaded report", err)
	data, err := os.ReadFile(dest)
	require(t, "read uploaded report by ID", err)
	return data
}

func (f *fixture) diagnostics(t *testing.T) {
	d := f.device(t)
	events := new(core.DiagnosticEvents)
	require(t, "open diagnostic logs", events.Start(f.root, "diagnostic"))
	samples := append([][]byte{[]byte(d.MXID), []byte(d.Device), []byte(randomHex(24) + ".wav"), []byte(randomHex(32))}, f.samples...)
	for _, sample := range samples {
		events.Host(string(sample))
		events.Helper(string(sample))
		events.EasyTier(string(sample))
		events.Mesh(string(sample))
	}
	events.Host("ready")
	events.Helper("KEYRING_LOCKED")
	data, err := events.Bundle(core.DiagnosticState{LocalCore: core.StatusHealthy, Service: core.StatusHealthy})
	require(t, "export diagnostic bundle", err)
	path := filepath.Join(f.root, "diagnostic.zip")
	require(t, "save diagnostic archive", os.WriteFile(path, data, 0600))
	local, err := os.ReadFile(path)
	require(t, "read local archive", err)
	require(t, "audit local ZIP and members", scanBundle(local, samples))
	d.rejectBundle(t, local, false, int(v1.ErrorReasonDeviceAuthRequired("").Code))
	d.rejectBundle(t, []byte("invalid ZIP"), true, 400)
	d.rejectBundle(t, append(bytes.Clone(local), make([]byte, v1.DiagnosticMaxBytes+1-len(local))...), true, 413)
	seen := map[string]bool{}
	for range 5 {
		report, err := d.client.UploadDiagnosticBundle(t.Context(), local, d.MXID, d.Device)
		require(t, "upload signed ZIP", err)
		if report == "" || seen[report] {
			t.Fatal("missing or duplicate report ID")
		}
		seen[report] = true
		if len(seen) == 1 {
			remote := f.stack.storedBundle(t, d.MXID, report)
			if !bytes.Equal(local, remote) {
				t.Fatal("stored diagnostic bytes differ")
			}
			require(t, "audit stored ZIP and members", scanBundle(remote, samples))
		}
	}
	d.rejectBundle(t, local, true, 429)
}

func TestDiagnosticAudit(t *testing.T) {
	marker := randomHex(32)
	bundle := func(comment, content string) []byte {
		var buf bytes.Buffer
		writer := zip.NewWriter(&buf)
		require(t, "set ZIP comment", writer.SetComment(comment))
		for _, name := range []string{"summary.json", "host.log", "rust-helper.log", "easytier.log", "system-mesh.log"} {
			entry, err := writer.Create(name)
			require(t, "create entry", err)
			_, err = io.WriteString(entry, content)
			require(t, "compress test data", err)
		}
		require(t, "close archive", writer.Close())
		return buf.Bytes()
	}
	samples := [][]byte{[]byte(marker)}
	require(t, "clean archive", scanBundle(bundle("", "ready"), samples))
	root := t.TempDir()
	var events core.DiagnosticEvents
	require(t, "open profile diagnostics", events.Start(root, "default"))
	for _, value := range []string{"/home/private-session", "https://matrix.invalid", "@private:matrix.invalid", "DEVICE-PRIVATE", "private-password", "access_token", "private-service", "private-file.txt", "private-chat", "private error text"} {
		samples = append(samples, []byte(value))
		events.Host(value)
		events.Helper(value)
		events.EasyTier(value)
		events.Mesh(value)
	}
	events.Probe("request", time.Now(), errors.New(marker))
	require(t, "audit persisted log directory", scanPlaintext(root, samples))
	persisted, err := events.Bundle(core.DiagnosticState{})
	require(t, "export persisted logs", err)
	require(t, "audit persistent archive", scanBundle(persisted, samples))
	if scanBundle(bundle(marker, "ready"), samples) == nil {
		t.Fatal("missed raw ZIP comment")
	}
	compressed := bundle("", strings.Repeat(marker, 10))
	if bytes.Contains(compressed, []byte(marker)) || scanBundle(compressed, samples) == nil {
		t.Fatal("compressed member audit ineffective")
	}
	if scanBundle(bundle("", "access_token"), samples) == nil {
		t.Fatal("missed session token field")
	}
}
