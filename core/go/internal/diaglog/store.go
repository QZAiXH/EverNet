package diaglog

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	MaxFileBytes   = 1 << 20
	MaxTailBytes   = 512 << 10
	MaxBatchEvents = 64
)

var ErrUnsafe = errors.New("unsafe diagnostic log")
var components = []string{"host", "rust-helper", "easytier", "system-mesh"}

type Store struct {
	mu      sync.Mutex
	dir     string
	service bool
	gen     uint64
}

func Open(dataDir, profile string) (*Store, error) {
	if dataDir == "" || profile == "" || len(profile) > 128 || strings.Trim(profile, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" || !filepath.IsLocal(profile) {
		return nil, ErrUnsafe
	}
	dir, err := prepareDir(dataDir, profile)
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, gen: uint64(time.Now().UnixMilli())}
	// The session boundary is independent of the account-scoped upload consent marker.
	previous, readErr := readLogs(dir, "host", false)
	var last Line
	if len(previous) > 0 {
		previous = bytes.TrimSpace(previous)
		if json.Unmarshal(previous[bytes.LastIndexByte(previous, '\n')+1:], &last) == nil {
			s.gen = max(s.gen, last.Gen+1)
		}
	}
	crashed := last.Gen != 0
	// Cancellation callbacks may finish after the host has recorded shutdown.
	for raw := range bytes.SplitSeq(previous, []byte{'\n'}) {
		if bytes.Contains(raw, []byte(`"stage":"shutdown"`)) {
			var line Line
			if json.Unmarshal(raw, &line) == nil && line.Gen == last.Gen && line.Op == "session" {
				crashed = false
			}
		}
	}
	reason := "first_launch"
	if crashed {
		reason = "crash_restart"
	} else if last.Gen != 0 {
		reason = "clean_restart"
	} else if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		reason = "unknown"
	}
	for _, comp := range components {
		header := Line{Comp: comp, App: AppVersion(), OS: runtime.GOOS, Arch: runtime.GOARCH, PreviousCrash: &crashed, StartupReason: reason}
		if reason == "unknown" {
			header.PreviousCrash = nil
		}
		if err := s.append(header, Event{Op: "session", Stage: "startup", Outcome: "ok"}); err != nil {
			return nil, err
		}
	}
	if readErr != nil && (len(previous) > 0 || !errors.Is(readErr, os.ErrNotExist)) {
		if err := s.Write("host", readFailure("desktop_log", readErr)); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func OpenService() (*Store, error) {
	dir, err := serviceDir(true)
	if err != nil {
		return nil, err
	}
	return &Store{dir: dir, service: true, gen: uint64(time.Now().UnixMilli())}, nil
}

func (s *Store) Record(event Event) error { return s.Write("service", event) }

// Write validates the entire batch before opening a file. A batch stays
// together across rotation and shares one checked file handle.
func (s *Store) Write(component string, events ...Event) error {
	if s.service && component != "service" || !s.service && !slices.Contains(components, component) {
		return ErrUnsafe
	}
	if len(events) == 0 || len(events) > MaxBatchEvents {
		return ErrUnsafe
	}
	for _, event := range events {
		if !event.Valid() {
			return ErrUnsafe
		}
	}
	return s.append(Line{Comp: component}, events...)
}

func (s *Store) append(line Line, events ...Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	line.Gen = s.gen
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	for _, event := range events {
		line.Event = event
		line.TS = time.Now().UTC()
		if err := encoder.Encode(line); err != nil {
			return err
		}
	}
	data := buf.Bytes()
	if len(data) > MaxFileBytes {
		return ErrUnsafe
	}
	path := filepath.Join(s.dir, line.Comp+".log")
	file, err := openFile(path, s.service, true)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return errors.Join(err, file.Close())
	}
	// A power loss can leave a partial JSON record. Keep the next header
	// independently parseable without rewriting the interrupted generation.
	if events[0].Stage == "startup" && info.Size() > 0 {
		var last [1]byte
		if _, err = file.ReadAt(last[:], info.Size()-1); err != nil {
			return errors.Join(err, file.Close())
		}
		if last[0] != '\n' {
			data = append([]byte{'\n'}, data...)
		}
	}
	if info.Size()+int64(len(data)) > MaxFileBytes {
		if err = file.Close(); err != nil {
			return err
		}
		if err = rotate(path, s.service); err != nil {
			return err
		}
		data = bytes.TrimPrefix(data, []byte{'\n'})
		file, err = openFile(path, s.service, true)
		if err != nil {
			return err
		}
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}

// Revalidate even private files. Re-encoding drops any injected fields.
func readLogs(dir, component string, service bool) ([]byte, error) {
	var out bytes.Buffer
	var failure error
	for _, suffix := range []string{".log.1", ".log"} {
		file, err := openFile(filepath.Join(dir, component+suffix), service, false)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) || suffix == ".log" && failure == nil {
				failure = err
			}
			continue
		}
		data, err := io.ReadAll(io.LimitReader(file, MaxFileBytes+1))
		if err = errors.Join(err, file.Close()); err != nil {
			failure = err
		}
		if !service && len(bytes.TrimSpace(data)) == 0 && failure == nil {
			failure = ErrUnsafe
		}
		if len(data) > MaxFileBytes {
			failure = ErrUnsafe
			continue
		}
		for raw := range bytes.SplitSeq(data, []byte{'\n'}) {
			if len(raw) == 0 {
				continue
			}
			var line Line
			if len(raw) > 4096 || json.Unmarshal(raw, &line) != nil || !line.valid(component) {
				failure = ErrUnsafe
				continue
			}
			line.TS = line.TS.UTC()
			if err := json.NewEncoder(&out).Encode(line); err != nil {
				failure = ErrUnsafe
			}
		}
	}
	return tail(out.Bytes(), MaxTailBytes), failure
}

func tail(data []byte, limit int) []byte {
	if len(data) <= limit {
		return data
	}
	data = data[len(data)-limit-1:]
	return data[bytes.IndexByte(data, '\n')+1:]
}

func (s *Store) Tail(component string) []byte {
	return s.Snapshot(component, nil)
}

// Snapshot keeps in-memory fallback records and the read-only service source
// available even when opening a private desktop store failed.
func (s *Store) Snapshot(component string, fallback []byte) []byte {
	if !slices.Contains(components, component) || s != nil && s.service {
		return nil
	}
	var data []byte
	var gen uint64
	if s != nil {
		s.mu.Lock()
		var err error
		data, err = readLogs(s.dir, component, false)
		gen = s.gen
		s.mu.Unlock()
		if err != nil {
			fallback = appendReadFailure(fallback, component, gen, "desktop_log", err)
		}
	}
	data = tail(append(data, fallback...), MaxTailBytes)
	if component != "system-mesh" || runtime.GOOS != "windows" {
		return data
	}
	dir, err := serviceDir(false)
	var service []byte
	if err == nil {
		service, err = readLogs(dir, "service", true)
		if len(service) == 0 && err == nil {
			err = os.ErrNotExist
		}
	}
	if err != nil {
		service = appendReadFailure(service, component, gen, "service_log", err)
	}
	// Reserve room for both sources, lending unused space to the other.
	service = tail(service, max(MaxTailBytes/2, MaxTailBytes-len(data)))
	return append(tail(data, MaxTailBytes-len(service)), service...)
}

func readFailure(op string, err error) Event {
	kind := "unreadable"
	if errors.Is(err, os.ErrNotExist) {
		kind = "missing"
	} else if errors.Is(err, ErrUnsafe) {
		kind = "unsafe"
	}
	return Event{Op: op, Stage: "read", Outcome: "error", ErrKind: kind}
}

func appendReadFailure(data []byte, component string, gen uint64, op string, err error) []byte {
	marker := Line{TS: time.Now().UTC(), Comp: component, Gen: gen, Event: readFailure(op, err)}
	raw, _ := json.Marshal(marker)
	return append(append(data, raw...), '\n')
}
