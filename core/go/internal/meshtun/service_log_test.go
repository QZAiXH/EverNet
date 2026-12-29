//go:build linux || darwin || windows

package meshtun

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
)

type failingServiceLog struct{ calls atomic.Int32 }

func (s *failingServiceLog) Record(e diaglog.Event) error {
	s.calls.Add(1)
	if e.Stage == "startup_cleanup" {
		return nil
	}
	return errors.New("private-path/token")
}

func TestServiceLogFallback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		openErr error
		id      uint32
		message string
	}{
		{"open", errors.New("private-path/token"), 1, "service_log_open_failed"},
		{"record", nil, 2, "service_log_record_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var store failingServiceLog
			var count atomic.Int32
			reported := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			done := make(chan struct{})
			go func() {
				defer close(done)
				emit := serviceReporter(&store, tc.openErr, func(id uint32, message string) {
					if id != tc.id || message != tc.message {
						t.Errorf("unexpected event %d %q", id, message)
					}
					if count.Add(1) == 1 {
						close(reported)
					}
					<-release // Even a stalled event log must allow recovery to run.
				})
				var wg sync.WaitGroup
				for range 32 {
					wg.Go(func() { emit.start("service") })
				}
				wg.Wait()
				emit.start("startup_cleanup")
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("recovery blocked")
			}
			select {
			case <-reported:
			case <-time.After(2 * time.Second):
				t.Fatal("missing fallback")
			}
			if count.Load() != 1 {
				t.Fatal("repeated fallback", count.Load())
			}
			if tc.openErr != nil && store.calls.Load() != 0 {
				t.Fatal("used failed store")
			}
			if tc.openErr == nil && store.calls.Load() != 33 {
				t.Fatal("disabled subsequent writes")
			}
		})
	}
}
