package core

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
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
	batch := make([]diaglog.Event, 0, diaglog.MaxBatchEvents)
	discarding := false
	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			discarding = true
			continue
		}
		if discarding || len(line) > 0 {
			if discarding {
				line = nil
			}
			event := diaglog.RustEvent(line)
			batch = append(batch, event)
			entry := HelperLog{Event: event.Op}
			if event.Op == "stderr" {
				entry.Event = event.Stage
			}
			h.mu.Lock()
			log := &h.logs
			log.entries[log.next] = entry
			log.next = (log.next + 1) % len(log.entries)
			log.count = min(log.count+1, len(log.entries))
			h.mu.Unlock()
			discarding = false
			// Persist complete buffered lines together so file opens cannot
			// stall the helper on every stderr write. Never wait for more input.
			buffered, _ := reader.Peek(reader.Buffered())
			if len(batch) == cap(batch) || !bytes.ContainsRune(buffered, '\n') {
				h.options.Events.record("rust-helper", batch...)
				batch = batch[:0]
			}
		}
		if err != nil {
			return
		}
	}
}
