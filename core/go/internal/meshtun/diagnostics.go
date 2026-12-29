//go:build linux || darwin || windows

package meshtun

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
)

type diagnosticsKey struct{}
type reporter func(diaglog.Event)

// WithDiagnostics scopes desktop events to the profile opening this lease.
func WithDiagnostics(ctx context.Context, emit func(diaglog.Event)) context.Context {
	return context.WithValue(ctx, diagnosticsKey{}, reporter(emit))
}

func diagnostics(ctx context.Context) reporter {
	emit, _ := ctx.Value(diagnosticsKey{}).(reporter)
	return emit
}

func (emit reporter) start(stage string) time.Time {
	if emit != nil {
		emit(diaglog.Event{Op: "mesh", Stage: stage, Outcome: "start"})
	}
	return time.Now()
}

func (emit reporter) result(stage string, start time.Time, err error) {
	if emit == nil {
		return
	}
	event := diaglog.Event{Op: "mesh", Stage: stage, Outcome: "ok", DurMS: time.Since(start).Milliseconds()}
	if err != nil {
		event.Outcome = "error"
		event.ErrKind = errorKind(err)
		var code syscall.Errno
		if errors.As(err, &code) {
			event.SetErrno(code)
		}
	}
	emit(event)
}

func errorKind(err error) string {
	switch {
	case errors.Is(err, ErrCancelled), errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.Is(err, ErrDenied), errors.Is(err, os.ErrPermission):
		return "denied"
	case errors.Is(err, ErrDevice):
		return "device"
	case errors.Is(err, ErrInstall):
		return "install"
	case errors.Is(err, ErrBusy):
		return "busy"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.EPIPE), errors.Is(err, syscall.ECONNRESET):
		return "ipc"
	default:
		return "setup"
	}
}

func Recover() error { return RecoverWithDiagnostics(nil) }

// RecoverWithDiagnostics reports startup cleanup before a lease exists.
func RecoverWithDiagnostics(emit func(diaglog.Event)) error {
	report := reporter(emit)
	start := report.start("recover")
	err := recoverMesh(report)
	report.result("recover", start, err)
	return err
}

func Open(ctx context.Context) (io.ReadWriteCloser, bool, error) {
	emit := diagnostics(ctx)
	start := emit.start("open")
	driver, dns, err := openMesh(ctx)
	emit.result("open", start, err)
	return driver, dns, err
}

// Keep Event Log RPC off the recovery and lease paths. Only fixed codes
// cross this boundary, even when storage errors contain local paths.
func serviceReporter(store interface{ Record(diaglog.Event) error }, openErr error, fallback func(uint32, string)) reporter {
	if openErr != nil {
		go fallback(1, "service_log_open_failed")
		return nil
	}
	var once sync.Once
	return func(event diaglog.Event) {
		if err := store.Record(event); err != nil {
			// Retry file writes normally but bound fallback to one worker per run.
			once.Do(func() { go fallback(2, "service_log_record_failed") })
		}
	}
}
