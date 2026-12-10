package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
	core "github.com/QZAiXH/EverNet/core/go"
)

type diskScan struct {
	Files         int `json:"nonemptyFiles"`
	Bytes         int `json:"rawBytes"`
	Databases     int `json:"nonemptySqlcipherDatabases"`
	Sidecars      int `json:"nonemptySidecars"`
	PlaintextHits int `json:"plaintextHits"`
}

func (s *suite) rememberRegistrationToken(token string) {
	check(token != "", "missing synthetic registration token")
	if len(token) >= 16 {
		s.remember(token)
		return
	}
	encoded, err := json.Marshal(token)
	must(err, "encode short registration scan sample")
	s.shortRegistrationToken = regexp.MustCompile(`"(?:registrationToken|registration_token|token)"\s*:\s*` + regexp.QuoteMeta(string(encoded)))
	control := append([]byte(`{"registrationToken": `), encoded...)
	check(s.shortRegistrationToken.Match(control), "short registration token scan positive control failed")
}

func needles(samples [][]byte) [][]byte {
	seen := make(map[string]struct{})
	var unique [][]byte
	for _, sample := range samples {
		for _, variant := range []string{
			string(sample), hex.EncodeToString(sample), strings.ToUpper(hex.EncodeToString(sample)),
			base64.StdEncoding.EncodeToString(sample), base64.RawStdEncoding.EncodeToString(sample),
			base64.URLEncoding.EncodeToString(sample), base64.RawURLEncoding.EncodeToString(sample),
		} {
			if _, found := seen[variant]; !found {
				unique = append(unique, []byte(variant))
				seen[variant] = struct{}{}
			}
		}
	}
	return unique
}

func countHits(data []byte, patterns [][]byte) int {
	hits := 0
	for _, pattern := range patterns {
		hits += bytes.Count(data, pattern)
	}
	return hits
}

func (result *diskScan) add(raw []byte, patterns [][]byte) {
	if len(raw) == 0 {
		return
	}
	result.Files++
	result.Bytes += len(raw)
	result.PlaintextHits += countHits(raw, patterns)
}

func scanTree(root string, patterns [][]byte) (diskScan, error) {
	var result diskScan
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() {
			return errors.New("unexpected non-regular file")
		}
		raw, err := os.ReadFile(path)
		if err != nil || len(raw) == 0 {
			return err
		}
		result.add(raw, patterns)
		switch {
		case strings.HasSuffix(path, ".sqlite3"):
			if len(raw) < 4096 || bytes.HasPrefix(raw, []byte("SQLite format 3\x00")) {
				return errors.New("unencrypted or unpopulated database")
			}
			result.Databases++
		case strings.HasSuffix(path, ".sqlite3-wal"), strings.HasSuffix(path, ".sqlite3-shm"),
			strings.HasSuffix(path, ".sqlite3-journal"):
			result.Sidecars++
		}
		return nil
	})
	return result, err
}

func (s *suite) scanStderr() diskScan {
	patterns := needles(s.samples)
	var result diskScan
	for _, stream := range s.stderr {
		s.scanDiagnosticBytes(&result, stream.Bytes(), patterns)
	}
	for _, name := range []string{"keychain-preflight.stderr", "keychain-reopen.stderr"} {
		raw, err := os.ReadFile(filepath.Join(s.root, name))
		must(err, "read raw preflight stderr")
		s.scanDiagnosticBytes(&result, raw, patterns)
	}
	check(result.Files > 0 && result.PlaintextHits == 0, "raw stderr scan failed")
	return result
}

func (s *suite) scanDiagnosticBytes(result *diskScan, raw []byte, patterns [][]byte) {
	result.add(raw, patterns)
	if s.shortRegistrationToken != nil {
		result.PlaintextHits += len(s.shortRegistrationToken.FindAllIndex(raw, -1))
	}
}

func (s *suite) scanKeychains(patterns [][]byte) diskScan {
	var result diskScan
	for _, name := range []string{"fixture.keychain", "control.keychain"} {
		before := result.Files
		for _, suffix := range []string{"", "-db"} {
			path := filepath.Join(s.root, name+suffix)
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			check(err == nil && info.Mode().IsRegular(), "unexpected temporary native Keychain path")
			raw, err := os.ReadFile(path)
			must(err, "read temporary native Keychain")
			result.add(raw, patterns)
		}
		check(result.Files > before, "missing nonempty temporary native Keychain")
	}
	check(result.PlaintextHits == 0, "temporary native Keychain contained sensitive plaintext")
	return result
}

func (s *suite) bridgeDiagnostics(id account) bootstrap.Diagnostics {
	s.profileEnvironment("a")
	must(os.Setenv("EVERNET_CONTROL_PLANE_URL", s.control), "set isolated desktop control plane")
	bridge, stop := bootstrap.StartWithHelperOptions(s.ctx, os.Getenv("EVERNET_VERIFY_HELPER"), core.HelperOptions{
		ShutdownTimeout: 3 * time.Second, FixtureStderr: s.captureStderr(),
	})
	defer stop()
	timeout := time.NewTimer(15 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		snapshot := bridge.GetSnapshot()
		if snapshot.Account != nil && snapshot.ConnectionState == "online" {
			check(snapshot.Account.MXID == id.MXID && snapshot.Account.DeviceID == id.DeviceID,
				"desktop bridge did not restore A")
			return bridge.GetSanitizedDiagnostics()
		}
		select {
		case <-timeout.C:
			panic(failure("desktop bridge did not restore its Keychain session"))
		case <-tick.C:
		}
	}
}

func (s *suite) exitEvidence(a, b *device, aID, bID account) {
	check(len(s.samples) >= 20, "insufficient sensitive samples for plaintext scan")
	patterns := needles(s.samples)
	check(countHits(s.samples[0], patterns) > 0, "positive plaintext scan control failed")
	aReport := core.Diagnose(s.ctx, a.helper, s.control, 5*time.Second)
	bReport := core.Diagnose(s.ctx, b.helper, s.control, 5*time.Second)
	check(aReport.Status == core.StatusHealthy && bReport.Status == core.StatusHealthy,
		"diagnostics must exercise both live processes before exit")
	must(a.helper.Close(), "normal system.shutdown failed")
	var shutdownLogged bool
	for _, log := range a.helper.Logs() {
		shutdownLogged = shutdownLogged || log.Event == "shutdown"
	}
	check(shutdownLogged && a.helper.Reaped(), "normal Helper shutdown was not observed")
	normalKeychains := s.scanKeychains(patterns)
	desktop := s.bridgeDiagnostics(aID)
	process, err := os.FindProcess(b.helper.PID())
	must(err, "find the live Helper process")
	must(process.Kill(), "deliver SIGKILL to the real Helper")
	check(errors.Is(b.helper.Wait(s.ctx), core.ErrHelperExited) && b.helper.Reaped(),
		"SIGKILL did not terminate and reap the Helper")
	killedKeychains := s.scanKeychains(patterns)
	var normalStderr, killedStderr diskScan
	normalStderr.add(a.stderr.Bytes(), patterns)
	killedStderr.add(b.stderr.Bytes(), patterns)
	check(normalStderr.Files == 1 && killedStderr.Files == 1 &&
		normalStderr.PlaintextHits == 0 && killedStderr.PlaintextHits == 0,
		"exit raw Helper stderr scan failed")

	diagnostics := filepath.Join(s.root, "diagnostics")
	must(os.Mkdir(diagnostics, 0700), "create private diagnostics artifact directory")
	for name, record := range map[string]any{
		"normal": fields{"diagnostics": aReport, "helperLogs": a.helper.Logs(), "desktop": desktop},
		"live":   fields{"diagnostics": bReport, "helperLogs": b.helper.Logs()},
		"killed": fields{"diagnostics": core.Diagnose(s.ctx, b.helper, s.control, 5*time.Second),
			"helperLogs": b.helper.Logs()},
	} {
		raw, err := json.Marshal(record)
		must(err, "serialize diagnostics")
		for _, subject := range []string{s.matrix, s.control, aID.MXID, aID.DeviceID, bID.DeviceID,
			"EverNet S1 verification", "Synthetic verification account"} {
			check(!bytes.Contains(raw, []byte(subject)), "diagnostics exposed a deployment or account identifier")
		}
		must(os.WriteFile(filepath.Join(diagnostics, name+".json"), raw, 0600), "write private diagnostics artifact")
	}
	diagnosticScan, err := scanTree(diagnostics, patterns)
	check(err == nil && diagnosticScan.Files == 3 && diagnosticScan.PlaintextHits == 0,
		"diagnostics scan detected sensitive plaintext or missing artifacts")
	output := fields{"diagnostics": diagnosticScan, "sampleValues": len(s.samples),
		"sampleRepresentations": len(patterns), "positiveControl": true,
		"normalShutdownKeychains": normalKeychains, "sigkillKeychains": killedKeychains,
		"normalShutdownRawStderr": normalStderr, "sigkillRawStderr": killedStderr}
	for exit, d := range map[string]*device{"normalShutdown": a, "sigkill": b} {
		result, err := scanTree(filepath.Join(s.root, d.name), patterns)
		check(err == nil && result.Databases >= 2 && result.PlaintextHits == 0,
			"nonempty raw SQLCipher scan failed for "+exit)
		output[exit] = result
	}
	export, err := os.ReadFile(filepath.Join(s.root, "room-key-export.asc"))
	check(err == nil && len(export) > 0 && countHits(export, patterns) == 0, "encrypted export scan failed")
	output["encryptedExportBytes"] = len(export)
	s.report["plaintextScan"] = output
}
