package core

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
)

const helperLogCapacity = 32

// HelperLog contains only a recognized event or the fixed redaction marker.
type HelperLog struct {
	Event string `json:"event"`
}

type helperLogRing struct {
	entries [helperLogCapacity]HelperLog
	next    int
	count   int
}

// Logs returns a snapshot of the most recent sanitized events, oldest first.
func (h *Helper) Logs() []HelperLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	log := &h.logs
	result := make([]HelperLog, log.count)
	first := (log.next + len(log.entries) - log.count) % len(log.entries)
	for i := range result {
		result[i] = log.entries[(first+i)%len(log.entries)]
	}
	return result
}

func (h *Helper) readLogs(stderr *os.File) {
	defer stderr.Close()
	var source io.Reader = stderr
	if h.options.FixtureStderr != nil {
		source = io.TeeReader(stderr, h.options.FixtureStderr)
	}
	reader := bufio.NewReaderSize(source, 4096)
	discarding := false
	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			discarding = true
			continue
		}
		if discarding || len(line) > 0 {
			entry := HelperLog{Event: "log_redacted"}
			if !discarding {
				var wire HelperLog
				if json.Unmarshal(line, &wire) == nil {
					switch wire.Event {
					case "started", "stdin_closed", "shutdown", "frame_too_large", "io_error", "parent_watch_error":
						entry = wire
					}
				}
			}
			h.mu.Lock()
			log := &h.logs
			log.entries[log.next] = entry
			log.next = (log.next + 1) % len(log.entries)
			log.count = min(log.count+1, len(log.entries))
			h.mu.Unlock()
			discarding = false
		}
		if err != nil {
			return
		}
	}
}
