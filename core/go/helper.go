package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
)

const (
	maxIPCFrameBytes        = 256 * 1024
	maxOrderedNotifications = 256
	ipcVersion              = "0.2.0"
	pingMethod              = "system.ping"
	capabilityMethod        = "system.capabilities"
	shutdownMethod          = "system.shutdown"
)

var (
	ErrHelperStart    = errors.New("could not start Matrix helper")
	ErrHelperExited   = errors.New("Matrix helper exited")
	ErrHelperClosed   = errors.New("Matrix helper is closing")
	ErrHelperProtocol = errors.New("invalid Matrix helper reply")
	ErrHelperWrite    = errors.New("Matrix helper stdin write failed")
	ErrHelperReap     = errors.New("Matrix helper did not finish cleanup before deadline")
)

// HelperOptions bounds each request and each shutdown phase.
// Nonpositive durations use two seconds per request and one second per shutdown phase.
type HelperOptions struct {
	// ResolvePath runs once per launch attempt when no explicit path is supplied.
	ResolvePath     func() (string, error)
	Events          *DiagnosticEvents
	RequestTimeout  time.Duration
	ShutdownTimeout time.Duration
	// FixtureStderr captures unsanitized diagnostic bytes for isolated tests.
	FixtureStderr io.Writer
}

type PingResult struct {
	Pong               bool   `json:"pong"`
	Version            string `json:"version"`
	IPCProtocolVersion string `json:"ipcProtocolVersion"`
	ProcessingMicros   uint64 `json:"processingMicros"`
}

type HelperCapabilities struct {
	MatrixEngine       string   `json:"matrixEngine"`
	IPCProtocolVersion string   `json:"ipcProtocolVersion"`
	Methods            []string `json:"methods"`
	BusinessMethods    []string `json:"businessMethods,omitempty"`
	MessagingMethods   []string `json:"messagingMethods,omitempty"`
	SQLCipherVersion   string   `json:"sqlcipherVersion"`
	SecretStore        string   `json:"secretStore"`
	FileMethods        []string `json:"fileMethods,omitempty"`
}

var helperBusinessMethods = []string{businessGetPublicKey, businessSignRegistration, businessSign}

var s4HelperMethods = []string{
	"file.get_encryption_key", "file.sign_encryption_key_binding", "file.verify_peer_device_binding",
	"file.unwrap_key_envelope", "file.put_transfer", "file.get_transfer", "file.list_transfers",
	"file.delete_transfer", "file.put_cache", "file.touch_cache", "file.list_cache", "file.delete_cache",
	"file.put_key", "file.get_key", "file.revoke_key", "file.put_revocation_state",
	"file.get_revocation_state", "file.put_policy", "file.get_policy",
}

type HelperNotification struct {
	Method string
	Params json.RawMessage
}

type HelperRPCError struct {
	Code int
}

func (err *HelperRPCError) Error() string { return fmt.Sprintf("Matrix RPC failed (%d)", err.Code) }

var helperMethods = []string{
	pingMethod, capabilityMethod, shutdownMethod,
	"auth.probe_homeserver", "auth.restore_session", "auth.login", "auth.register", "auth.logout",
	"session.status", "devices.list", "devices.confirm_password", "devices.delete", "devices.retry_delete",
	"verification.request_self", "verification.accept", "verification.start_sas",
	"verification.confirm_sas", "verification.mismatch_sas", "verification.cancel",
	"recovery.setup", "recovery.reset_key", "recovery.claim_one_time_key",
	"recovery.recover_with_key", "recovery.reset_identity",
}

// Helper supervises one bundled Matrix helper for the lifetime of its host context.
// Requests and Close can run concurrently.
type Helper struct {
	process *os.Process
	stdin   *os.File
	stdout  *os.File
	stderr  *os.File
	options HelperOptions

	outbox           chan helperRequest
	stopped          chan struct{} // Published with the first terminal IPC error.
	done             chan struct{} // Closed after Wait and all pipe workers finish.
	abandon          chan struct{} // Cancels any probes still pending after the drain deadline.
	stopErr          error         // Published by stopped.
	waitErr          error         // Published by done.
	closeErr         error         // Published by closeOnce.
	stopOnce         sync.Once
	killOnce         sync.Once
	closeOnce        sync.Once
	processMu        sync.Mutex
	waiting          bool // Group signaling is disabled before the only reaper enters cmd.Wait.
	exited           bool
	mu               sync.Mutex
	closing          bool
	drained          chan struct{} // Set at Close and closed when pending becomes empty.
	id               uint64        // Largest allocated request ID, guarded by mu.
	pending          map[uint64]chan helperReply
	logs             helperLogRing
	notifications    []HelperNotification
	pendingOrdered   int
	droppedOrdered   uint64
	notificationWake chan struct{}
	onNotification   func(HelperNotification)
}

type helperRequest struct {
	ctx     context.Context
	abandon <-chan struct{}
	frame   []byte
	written chan<- struct{}
}

type helperReply struct {
	Version string            `json:"jsonrpc"`
	ID      uint64            `json:"-"`
	Result  json.RawMessage   `json:"result"`
	Error   *helperReplyError `json:"-"`
}

type helperReplyError struct {
	Code    *int    `json:"code"`
	Message *string `json:"message"`
}

// StartHelper launches the supplied executable path with private standard streams.
// The caller owns the bundled path and must keep hostCtx alive for the helper session.
func StartHelper(hostCtx context.Context, path string, opts HelperOptions) (*Helper, error) {
	started := time.Now()
	var attempt uint64
	if opts.Events != nil {
		attempt = opts.Events.helperAttempts.Add(1)
	}
	report := func(stage, kind string, cause error) {
		event := measured("helper", stage, started, cause)
		event.ErrKind = kind
		event.Attempt = attempt
		opts.Events.record("host", event)
	}
	if err := hostCtx.Err(); err != nil {
		report("spawn", "canceled", err)
		return nil, err
	}
	if path == "" && opts.ResolvePath != nil {
		var err error
		path, err = opts.ResolvePath()
		if err != nil {
			report("path", "helper_path_missing", err)
			return nil, ErrHelperStart
		}
	}
	if path == "" {
		report("path", "helper_path_missing", ErrHelperStart)
		return nil, ErrHelperStart
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		report("path", "helper_path_missing", err)
		return nil, ErrHelperStart
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 2 * time.Second
	}
	if opts.ShutdownTimeout <= 0 {
		opts.ShutdownTimeout = time.Second
	}

	cmd := exec.Command(absolute)
	cmd.Env = append(cmd.Environ(), "EVERNET_HELPER_PARENT_PID="+strconv.Itoa(os.Getpid()))
	setHelperProcessGroup(cmd)
	// Own the parent pipe ends so Wait can reap without closing unread output.
	var parentEnds, childEnds [3]*os.File
	for index := range parentEnds {
		reader, writer, err := os.Pipe()
		if err != nil {
			report("pipe", "pipe_create_error", err)
			for _, pipe := range parentEnds[:index] {
				_ = pipe.Close()
			}
			return nil, ErrHelperStart
		}
		parent, child := reader, writer
		if index == 0 {
			parent, child = writer, reader
		}
		defer child.Close()
		parentEnds[index], childEnds[index] = parent, child
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = childEnds[0], childEnds[1], childEnds[2]
	if err := cmd.Start(); err != nil {
		report("spawn", "spawn_error", err)
		for _, pipe := range parentEnds {
			_ = pipe.Close()
		}
		return nil, ErrHelperStart
	}

	report("spawn", "", nil)
	h := &Helper{
		process: cmd.Process, stdin: parentEnds[0], stdout: parentEnds[1], stderr: parentEnds[2], options: opts,
		outbox: make(chan helperRequest), stopped: make(chan struct{}), done: make(chan struct{}),
		abandon: make(chan struct{}), pending: make(map[uint64]chan helperReply),
		notificationWake: make(chan struct{}, 1),
	}
	go h.deliverNotifications()
	var workers sync.WaitGroup
	workers.Go(h.writeRequests)
	workers.Go(func() { h.readReplies(parentEnds[1]) })
	workers.Go(func() { h.readLogs(parentEnds[2]) })
	stopWatching := context.AfterFunc(hostCtx, func() { _ = h.Close() })
	go func() {
		err := h.waitProcess(cmd)
		h.mu.Lock()
		closing := h.closing
		h.mu.Unlock()
		event := measured("helper", "exit", started, err)
		event.Attempt = attempt
		if cmd.ProcessState != nil {
			code := cmd.ProcessState.ExitCode()
			event.ExitCode = &code
		}
		if !closing {
			event.Outcome = "error"
			event.ErrKind = "unexpected_exit"
		}
		opts.Events.record("host", event)
		_ = h.stdin.Close()
		workersDone := make(chan struct{})
		go func() {
			workers.Wait()
			close(workersDone)
		}()
		timer := time.NewTimer(h.options.ShutdownTimeout)
		defer timer.Stop()
		select {
		case <-workersDone:
		case <-timer.C:
			// The direct process has been reaped. A descendant may still own the writer ends.
			h.closeReaders()
			<-workersDone
		}
		stopWatching()
		if errors.Is(h.stopErr, ErrHelperProtocol) {
			h.waitErr = ErrHelperProtocol
		} else if err != nil {
			h.waitErr = ErrHelperExited
		} else if errors.Is(h.stopErr, ErrHelperWrite) {
			h.waitErr = ErrHelperWrite
		}
		close(h.done)
	}()
	return h, nil
}

// PID is for the native host; the diagnostic report excludes process identifiers.
func (h *Helper) PID() int { return h.process.Pid }

func (h *Helper) Ping(ctx context.Context) (result PingResult, err error) {
	started := time.Now()
	defer func() { h.options.Events.helperProbe("ping", rustProbe(started, err), result.IPCProtocolVersion, "") }()
	if err := h.probe(ctx, pingMethod, &result); err != nil {
		return PingResult{}, err
	}
	if !result.Pong || result.Version == "" || result.IPCProtocolVersion != ipcVersion {
		return PingResult{}, ErrHelperProtocol
	}
	return result, nil
}

func (h *Helper) Capabilities(ctx context.Context) (result HelperCapabilities, err error) {
	started := time.Now()
	defer func() {
		h.options.Events.helperProbe("capabilities", rustProbe(started, err), result.IPCProtocolVersion, result.SecretStore)
	}()
	if err := h.probe(ctx, capabilityMethod, &result); err != nil {
		return HelperCapabilities{}, err
	}
	if result.IPCProtocolVersion != ipcVersion || result.MatrixEngine != "matrix-sdk-0.20.0" ||
		!slices.Equal(result.Methods, helperMethods) || result.SQLCipherVersion == "" ||
		(len(result.BusinessMethods) != 0 && !slices.Equal(result.BusinessMethods, helperBusinessMethods)) ||
		!slices.Contains([]string{"macos-keychain", "windows-dpapi", "linux-secret-service", "unsupported", "linux-fixture-vault"}, result.SecretStore) ||
		(len(result.FileMethods) != 0 && !slices.Equal(result.FileMethods, s4HelperMethods)) {
		return HelperCapabilities{}, ErrHelperProtocol
	}
	return result, nil
}

func (h *Helper) probe(ctx context.Context, method string, result any) error {
	ctx, cancel := context.WithTimeout(ctx, h.options.RequestTimeout)
	defer cancel()
	return h.call(ctx, method, nil, result, nil)
}

func (h *Helper) Call(ctx context.Context, method string, params any, result any) error {
	if method == shutdownMethod || (!slices.Contains(helperMethods, method) &&
		!slices.Contains(helperBusinessMethods, method) && !slices.Contains(s3HelperMethods, method) && !slices.Contains(s4HelperMethods, method)) {
		return ErrHelperProtocol
	}
	if _, set := ctx.Deadline(); !set {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.options.RequestTimeout)
		defer cancel()
	}
	return h.call(ctx, method, params, result, nil)
}

// OnNotification registers a serial callback that may make RPC calls.
// The queue keeps the latest pending session, device and backup state per method.
// Other notifications are delivered in order, with up to 256 waiting behind the
// callback. Further arrivals of those notifications are dropped while full.
func (h *Helper) OnNotification(handler func(HelperNotification)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onNotification = handler
}

// DroppedNotifications reports notifications discarded because the queue was full.
func (h *Helper) DroppedNotifications() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.droppedOrdered
}

func (h *Helper) deliverNotifications() {
	for {
		select {
		case <-h.stopped:
			return
		case <-h.notificationWake:
		}
		for {
			h.mu.Lock()
			if h.closing || len(h.notifications) == 0 {
				h.mu.Unlock()
				break
			}
			notification := h.notifications[0]
			h.notifications = slices.Delete(h.notifications, 0, 1)
			if !replaceableNotification(notification.Method) {
				h.pendingOrdered--
			}
			handler := h.onNotification
			h.mu.Unlock()
			if handler != nil {
				handler(notification)
			}
		}
	}
}

func replaceableNotification(method string) bool {
	switch method {
	case "event.session_changed", "event.devices_changed", "event.backup_state_changed":
		return true
	default:
		return false
	}
}

func (h *Helper) queueNotification(notification HelperNotification) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing || h.onNotification == nil {
		return
	}
	select {
	case <-h.stopped:
		return
	default:
	}
	if replaceableNotification(notification.Method) {
		index := slices.IndexFunc(h.notifications, func(pending HelperNotification) bool {
			return pending.Method == notification.Method
		})
		if index >= 0 {
			h.notifications = slices.Delete(h.notifications, index, index+1)
		}
	} else {
		if h.pendingOrdered == maxOrderedNotifications {
			h.droppedOrdered++
			return
		}
		h.pendingOrdered++
	}
	h.notifications = append(h.notifications, notification)
	select {
	case h.notificationWake <- struct{}{}:
	default:
	}
}

func (h *Helper) call(ctx context.Context, method string, params, result any, written chan<- struct{}) error {
	received := make(chan helperReply, 1)
	var abandon <-chan struct{}
	h.mu.Lock()
	if method != shutdownMethod {
		if h.closing {
			h.mu.Unlock()
			return ErrHelperClosed
		}
		abandon = h.abandon
	}
	if err := ctx.Err(); err != nil {
		h.mu.Unlock()
		return err
	}
	h.id++
	id := h.id
	h.pending[id] = received
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.pending, id)
		select {
		case reply := <-received:
			clear(reply.Result)
		default:
		}
		if h.drained != nil && len(h.pending) == 0 {
			close(h.drained)
			h.drained = nil
		}
		h.mu.Unlock()
	}()

	frame, err := json.Marshal(struct {
		Version string `json:"jsonrpc"`
		Method  string `json:"method"`
		ID      uint64 `json:"id"`
		Params  any    `json:"params,omitempty"`
	}{"2.0", method, id, params})
	if err != nil || len(frame) >= maxIPCFrameBytes {
		clear(frame)
		return ErrHelperProtocol
	}
	frame = append(frame, '\n')
	defer func() { clear(frame) }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-abandon:
		return ErrHelperClosed
	case <-h.stopped:
		return h.stopErr
	case h.outbox <- helperRequest{ctx: ctx, abandon: abandon, frame: frame, written: written}:
		frame = nil
	}

	var reply helperReply
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-abandon:
		return ErrHelperClosed
	case reply = <-received:
	case <-h.stopped:
		// The shutdown reply may already be buffered when stdout reaches EOF.
		select {
		case reply = <-received:
		default:
			return h.stopErr
		}
	}
	if reply.Error != nil {
		if method == pingMethod || method == capabilityMethod || method == shutdownMethod {
			return fmt.Errorf("%w: JSON-RPC error %d", ErrHelperProtocol, *reply.Error.Code)
		}
		return &HelperRPCError{Code: *reply.Error.Code}
	}
	defer clear(reply.Result)
	if result != nil && json.Unmarshal(reply.Result, result) != nil {
		return ErrHelperProtocol
	}
	return nil
}

func (h *Helper) writeRequests() {
	for {
		select {
		case <-h.stopped:
			return
		case request := <-h.outbox:
			select {
			case <-request.abandon:
				clear(request.frame)
				continue
			default:
			}
			if request.ctx.Err() != nil {
				clear(request.frame)
				continue
			}
			_, err := h.stdin.Write(request.frame)
			clear(request.frame)
			if err != nil {
				if !errors.Is(err, os.ErrClosed) {
					h.stop(ErrHelperWrite)
				}
				return
			}
			if request.written != nil {
				close(request.written)
			}
		}
	}
}

func (h *Helper) readReplies(stdout *os.File) {
	defer stdout.Close()
	reader := bufio.NewReaderSize(stdout, maxIPCFrameBytes+1)
	for {
		frame, err := reader.ReadSlice('\n')
		if len(frame) == 0 && errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) {
			h.stop(ErrHelperExited)
			return
		}
		var envelope struct {
			helperReply
			RawID    json.RawMessage `json:"id"`
			Method   json.RawMessage `json:"method"`
			Params   json.RawMessage `json:"params"`
			RawError json.RawMessage `json:"error"`
		}
		if err != nil || len(frame) > maxIPCFrameBytes || json.Unmarshal(frame, &envelope) != nil || envelope.Version != "2.0" {
			clear(frame)
			h.stop(ErrHelperProtocol)
			h.kill()
			return
		}
		clear(frame)
		reply := envelope.helperReply
		var method string
		if envelope.RawID == nil && len(reply.Result) == 0 && envelope.RawError == nil &&
			json.Unmarshal(envelope.Method, &method) == nil && strings.HasPrefix(method, "event.") {
			h.queueNotification(HelperNotification{Method: method, Params: envelope.Params})
			continue
		}
		if json.Unmarshal(envelope.RawID, &reply.ID) != nil || envelope.Method != nil || reply.ID == 0 ||
			(reply.Result == nil) == (envelope.RawError == nil) ||
			(envelope.RawError != nil && (json.Unmarshal(envelope.RawError, &reply.Error) != nil ||
				reply.Error == nil || reply.Error.Code == nil || reply.Error.Message == nil)) {
			clear(reply.Result)
			h.stop(ErrHelperProtocol)
			h.kill()
			return
		}
		h.mu.Lock()
		if reply.ID > h.id {
			h.mu.Unlock()
			clear(reply.Result)
			h.stop(ErrHelperProtocol)
			h.kill()
			return
		}
		if received := h.pending[reply.ID]; received != nil {
			select {
			case received <- reply:
				reply.Result = nil
			default:
			}
		}
		h.mu.Unlock()
		clear(reply.Result)
	}
}

func (h *Helper) stop(err error) {
	h.stopOnce.Do(func() {
		h.mu.Lock()
		h.notifications = nil
		h.pendingOrdered = 0
		h.stopErr = err
		close(h.stopped)
		h.mu.Unlock()
	})
}

func (h *Helper) kill() {
	h.killOnce.Do(func() {
		h.processMu.Lock()
		defer h.processMu.Unlock()
		switch {
		case h.exited:
			return
		case h.waiting:
			// If the exit observer was unavailable, only the managed Process may signal.
			_ = h.process.Kill()
		default:
			killHelperProcessGroup(h.process)
		}
	})
}

func (h *Helper) waitProcess(cmd *exec.Cmd) error {
	exited := observeHelperExit(cmd.Process.Pid)
	h.processMu.Lock()
	if exited {
		// The exited leader still reserves the PGID until cmd.Wait reaps it.
		killHelperProcessGroup(cmd.Process)
	}
	h.waiting, h.exited = true, exited
	h.processMu.Unlock()
	err := cmd.Wait()
	h.processMu.Lock()
	h.exited = true
	h.processMu.Unlock()
	return err
}

func (h *Helper) closeReaders() {
	_ = h.stdout.Close()
	_ = h.stderr.Close()
}

func (h *Helper) drainRequests() {
	h.mu.Lock()
	h.closing = true
	h.notifications = nil
	h.pendingOrdered = 0
	if len(h.pending) == 0 {
		h.mu.Unlock()
		return
	}
	drained := make(chan struct{})
	h.drained = drained
	h.mu.Unlock()

	timer := time.NewTimer(h.options.ShutdownTimeout)
	defer timer.Stop()
	select {
	case <-drained:
	case <-h.stopped:
	case <-timer.C:
	}
}

// Wait reports the process exit after reaping and draining the streams.
func (h *Helper) Wait(ctx context.Context) error {
	select {
	case <-h.done:
		return h.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Reaped reports whether the process has exited and its stream cleanup finished.
func (h *Helper) Reaped() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

// Close drains registered probes, attempts an RPC shutdown and EOF, then
// terminates the process group if needed. All waits have deadlines.
// Concurrent calls wait for the same completed shutdown.
func (h *Helper) Close() error {
	h.closeOnce.Do(func() {
		started := time.Now()
		h.options.Events.record("host", diaglog.Event{Op: "helper", Stage: "close", Outcome: "start"})
		defer func() { h.options.Events.record("host", measured("helper", "close", started, h.closeErr)) }()
		h.drainRequests()
		close(h.abandon)
		ctx, cancel := context.WithTimeout(context.Background(), h.options.ShutdownTimeout)
		var result struct {
			Shutdown bool `json:"shutdown"`
		}
		written := make(chan struct{})
		shutdownErr := h.call(ctx, shutdownMethod, nil, &result, written)
		cancel()
		if shutdownErr == nil && !result.Shutdown {
			shutdownErr = ErrHelperProtocol
		}
		if errors.Is(shutdownErr, ErrHelperProtocol) || errors.Is(shutdownErr, ErrHelperWrite) {
			h.closeErr = shutdownErr
		}
		_ = h.stdin.Close()

		ctx, cancel = context.WithTimeout(context.Background(), h.options.ShutdownTimeout)
		waitErr := h.Wait(ctx)
		cancel()
		if errors.Is(waitErr, context.DeadlineExceeded) {
			h.kill()
			ctx, cancel = context.WithTimeout(context.Background(), 2*h.options.ShutdownTimeout)
			waitErr = h.Wait(ctx)
			cancel()
			if errors.Is(waitErr, context.DeadlineExceeded) {
				h.closeReaders()
				waitErr = ErrHelperReap
			}
		}
		if waitErr == nil && shutdownErr != nil && h.closeErr == nil {
			if errors.Is(shutdownErr, context.DeadlineExceeded) || errors.Is(shutdownErr, context.Canceled) {
				h.closeErr = shutdownErr
			} else {
				select {
				case <-written:
					// An early clean exit after a sent shutdown requires a matching acknowledgment.
					h.closeErr = ErrHelperProtocol
				default:
				}
			}
		}
		h.closeErr = errors.Join(h.closeErr, waitErr)
	})
	return h.closeErr
}
