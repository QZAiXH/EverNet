package meshtun

import (
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
)

type service struct{}

// Attach the helper itself before spawning any children. Windows places each
// child in the job atomically at creation. Keep the sole non-inheritable
// handle until process exit: closing it here would kill the service itself.
func bindServiceJob() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, windows.CurrentProcess())
	}
	if err != nil {
		windows.CloseHandle(job)
	}
	return err
}

func Run(args []string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if len(args) != 0 || err != nil || !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return ErrDenied
	}
	return svc.Run(serviceName, service{})
}

func reportServiceLogFailure(id uint32, message string) {
	log, err := eventlog.Open(serviceName)
	if err != nil {
		return
	}
	defer log.Close()
	// This is the final best-effort sink. Never recurse into the file logger.
	if err := log.Error(id, message); err != nil {
		return
	}
}

func (service) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (specific bool, exit uint32) {
	status <- svc.Status{State: svc.StartPending, WaitHint: 30000}
	// A missing log must never prevent boot recovery. SCM also receives
	// a distinct nonzero exit code for every fatal startup stage.
	store, openErr := diaglog.OpenService()
	emit := serviceReporter(store, openErr, reportServiceLogFailure)
	started := emit.start("service")
	defer func() {
		if emit != nil {
			code := int(exit)
			event := diaglog.Event{Op: "mesh", Stage: "service", Outcome: "ok", ExitCode: &code, DurMS: time.Since(started).Milliseconds()}
			if exit != 0 {
				event.Outcome = "error"
				event.ErrKind = "setup"
			}
			emit(event)
		}
	}()
	start := time.Now()
	err := bindServiceJob()
	emit.result("job", start, err)
	if err != nil {
		return true, 5
	}
	start = emit.start("startup_cleanup")
	err = cleanup()
	emit.result("startup_cleanup", start, err)
	if err != nil {
		return true, 2
	}
	start = time.Now()
	h, err := createPipe()
	emit.result("pipe", start, err)
	if err != nil {
		return true, 1
	}
	pipe := os.NewFile(uintptr(h), pipeName)
	defer pipe.Close()

	ctx, cancel := context.WithCancel(WithDiagnostics(context.Background(), emit))
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- listen(ctx, h, pipe) }()
	running := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	status <- running
	for {
		select {
		case err := <-done:
			emit.result("pipe", started, err)
			return true, 3
		case req := <-requests:
			switch req.Cmd {
			case svc.Interrogate:
				status <- running
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending, WaitHint: 30000}
				cancel()
				<-done
				start = emit.start("shutdown_cleanup")
				err = cleanup()
				emit.result("shutdown_cleanup", start, err)
				if err != nil {
					return true, 4
				}
				return false, 0
			}
		}
	}
}

func createPipe() (windows.Handle, error) {
	// Interactive users can read and write data but cannot create instances
	// (FILE_APPEND_DATA aliases FILE_CREATE_PIPE_INSTANCE).
	sd, err := windows.SecurityDescriptorFromString("O:SYD:P(A;;GA;;;SY)(A;;0x12008b;;;IU)")
	if err != nil {
		return 0, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	name, _ := windows.UTF16PtrFromString(pipeName)
	return windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 128<<10, 128<<10, 0, &sa)
}

func listen(ctx context.Context, h windows.Handle, pipe *os.File) error {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(event)
	for ctx.Err() == nil {
		// Low bit suppresses a completion packet for this operation on Go's IOCP.
		ov := windows.Overlapped{HEvent: event | 1}
		err := windows.ConnectNamedPipe(h, &ov)
		if err == windows.ERROR_IO_PENDING {
			stop := context.AfterFunc(ctx, func() { windows.CancelIoEx(h, &ov) })
			var n uint32
			err = windows.GetOverlappedResult(h, &ov, &n, true)
			stop()
		}
		if err == nil || err == windows.ERROR_PIPE_CONNECTED {
			if err := serveClient(ctx, h, pipe); err != nil {
				return err
			}
		} else if err != windows.ERROR_NO_DATA {
			return err
		}
		if err := windows.DisconnectNamedPipe(h); err != nil && err != windows.ERROR_PIPE_NOT_CONNECTED {
			return err
		}
	}
	return ctx.Err()
}

var impersonate = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateNamedPipeClient")

// Read the security context of the last pipe message on this OS thread.
// Never perform file or network operations under the caller's token.
func sameUser(pipe windows.Handle, sid *windows.SID) bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ok, _, _ := impersonate.Call(uintptr(pipe))
	if ok == 0 {
		return false
	}
	defer func() {
		if windows.RevertToSelf() != nil {
			os.Exit(1)
		}
	}()
	user, err := windows.GetCurrentThreadToken().GetTokenUser()
	return err == nil && user.User.Sid.Equals(sid)
}

func authorize(pipe windows.Handle, hello []byte) (windows.Handle, error) {
	var pid uint32
	if windows.GetNamedPipeClientProcessId(pipe, &pid) != nil || pid == 0 || pid != binary.LittleEndian.Uint32(hello[1:]) {
		return 0, ErrDenied
	}
	process, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, ErrDenied
	}
	if err := verifyClient(pipe, process, pid, binary.LittleEndian.Uint64(hello[5:])); err != nil {
		windows.CloseHandle(process)
		return 0, err
	}
	return process, nil
}

func verifyClient(pipe, process windows.Handle, pid uint32, start uint64) error {
	created, err := creation(process)
	if err != nil || created != start {
		return ErrDenied
	}
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return ErrDenied
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil || !ordinary(token) || !sameUser(pipe, user.User.Sid) {
		return ErrDenied
	}
	var session uint32
	var login windows.Token
	if windows.ProcessIdToSessionId(pid, &session) != nil || session == 0 || windows.WTSQueryUserToken(session, &login) != nil {
		return ErrDenied
	}
	defer login.Close()
	interactive, err := login.GetTokenUser()
	if err != nil || !interactive.User.Sid.Equals(user.User.Sid) {
		return ErrDenied
	}
	dir, err := installDir()
	if err != nil {
		return err
	}
	desktop := filepath.Join(dir, "EverNet.exe")
	var path [32768]uint16
	size := uint32(len(path))
	if windows.QueryFullProcessImageName(process, 0, &path[0], &size) != nil || !strings.EqualFold(windows.UTF16ToString(path[:size]), desktop) {
		return ErrDenied
	}
	if !safePath(desktop, false) {
		return ErrInstall
	}
	if result, err := windows.WaitForSingleObject(process, 0); err != nil || result != uint32(windows.WAIT_TIMEOUT) {
		return ErrDenied
	}
	return nil
}

func serveClient(parent context.Context, h windows.Handle, pipe *os.File) (failure error) {
	emit := diagnostics(parent)
	start := time.Now()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { pipe.SetDeadline(time.Now()); close(interrupted) })
	defer func() {
		if !stop() {
			<-interrupted
		}
	}()
	if err := pipe.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		emit.result("pipe", start, err)
		return
	}
	var hello [13]byte
	if _, err := io.ReadFull(pipe, hello[:]); err != nil {
		emit.result("auth", start, err)
		return
	}
	process, err := authorize(h, hello[:])
	emit.result("auth", start, err)
	if err != nil {
		reply(pipe, false, err)
		return
	}
	defer windows.CloseHandle(process)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for ctx.Err() == nil {
			if result, err := windows.WaitForSingleObject(process, 50); err != nil || result != uint32(windows.WAIT_TIMEOUT) {
				cancel()
				emit.result("parent_exit", start, err)
				return
			}
		}
	}()
	defer func() { cancel(); <-watched }()
	if err := pipe.SetDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		emit.result("pipe", start, err)
		return
	}
	if ctx.Err() != nil {
		return
	}
	switch hello[0] {
	case requestRecover:
		for range 2 {
			begin := time.Now()
			failure = cleanup()
			emit.result("recover", begin, failure)
			if failure == nil {
				break
			}
		}
		reply(pipe, false, failure)
	case requestOpen:
		// The next client byte can only be the acknowledgement. Reading it
		// concurrently also detects a sign-out while the desktop stays alive.
		ack := make(chan bool, 1)
		go func() {
			var b [1]byte
			_, err := io.ReadFull(pipe, b[:])
			valid := err == nil && b[0] == 1
			if !valid {
				cancel()
			}
			ack <- valid
		}()
		begin := emit.start("configure")
		tun, dns, err := configure(ctx)
		emit.result("configure", begin, err)
		if tun != nil {
			defer func() {
				closed := time.Now()
				err := tun.Close()
				emit.result("close", closed, err)
				if err != nil {
					// Retry only this lease before admitting another client.
					failure = cleanupLease(tun.owner)
					emit.result("cleanup", closed, failure)
				}
			}()
		}
		if _, writeErr := pipe.Write([]byte{statusFor(dns, err)}); writeErr != nil {
			cancel()
			emit.result("pipe", begin, writeErr)
		}
		if !<-ack {
			emit.result("pipe", begin, io.ErrUnexpectedEOF)
			return
		}
		if err != nil || ctx.Err() != nil {
			return
		}
		if err := pipe.SetDeadline(time.Time{}); err != nil {
			emit.result("pipe", begin, err)
			return
		}
		channel := packets{pipe}
		relay := emit.start("relay")
		done := make(chan error, 2)
		go func() { done <- forward(tun, channel, true) }()
		go func() { done <- forward(channel, tun, false) }()
		relayErr := <-done
		cancel()
		<-done
		emit.result("relay", relay, relayErr)
	default:
		emit.result("pipe", start, ErrDenied)
		reply(pipe, false, ErrDenied)
	}
	return
}

// DisconnectNamedPipe discards unread bytes. Wait for client acknowledgement
// before disconnecting on recovery and rejection as well as successful opens.
func reply(pipe *os.File, dns bool, err error) bool {
	if _, err := pipe.Write([]byte{statusFor(dns, err)}); err != nil {
		return false
	}
	var ack [1]byte
	_, readErr := io.ReadFull(pipe, ack[:])
	return readErr == nil && ack[0] == 1
}
