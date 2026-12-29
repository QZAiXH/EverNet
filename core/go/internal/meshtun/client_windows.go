package meshtun

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	serviceName      = "EverNetMeshHelper"
	pipeName         = "\\\\.\\pipe\\EverNetMeshHelper.v1"
	requestRecover   = 1
	requestOpen      = 2
	handshakeTimeout = 20 * time.Second
)

var statuses = [...]error{nil, nil, ErrCancelled, ErrDenied, ErrDevice, ErrInstall, ErrSetup, ErrBusy}

func statusFor(dns bool, err error) byte {
	if err == nil {
		if dns {
			return 1
		}
		return 0
	}
	for i, kind := range statuses {
		if errors.Is(err, kind) {
			return byte(i)
		}
	}
	return 6
}

func decodeStatus(code byte) (bool, error) {
	if int(code) >= len(statuses) {
		return false, ErrSetup
	}
	return code == 1, statuses[code]
}

func CheckDesktopPrivilege() error {
	if !ordinary(windows.GetCurrentProcessToken()) {
		return ErrDenied
	}
	return nil
}

func ordinary(token windows.Token) bool {
	var elevated, n uint32
	return windows.GetTokenInformation(token, windows.TokenElevation, (*byte)(unsafe.Pointer(&elevated)), 4, &n) == nil && elevated == 0
}

func creation(process windows.Handle) (uint64, error) {
	var start, exit, kernel, user windows.Filetime
	err := windows.GetProcessTimes(process, &start, &exit, &kernel, &user)
	return uint64(start.HighDateTime)<<32 | uint64(start.LowDateTime), err
}

// A first-instance pipe alone cannot identify the server when the service is down.
// Require both kernel ownership and the running service's SCM process ID.
func trustedServer(pipe windows.Handle) bool {
	sd, err := windows.GetSecurityInfo(pipe, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || !owner.IsWellKnown(windows.WinLocalSystemSid) {
		return false
	}
	var pid uint32
	if windows.GetNamedPipeServerProcessId(pipe, &pid) != nil || pid == 0 {
		return false
	}
	status, err := serviceStatus()
	return err == nil && status.CurrentState == windows.SERVICE_RUNNING && status.ProcessId == pid
}

func serviceStatus() (windows.SERVICE_STATUS_PROCESS, error) {
	var status windows.SERVICE_STATUS_PROCESS
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return status, err
	}
	defer windows.CloseServiceHandle(scm)
	name, _ := windows.UTF16PtrFromString(serviceName)
	service, err := windows.OpenService(scm, name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return status, err
	}
	defer windows.CloseServiceHandle(service)
	var n uint32
	err = windows.QueryServiceStatusEx(service, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&status)), uint32(unsafe.Sizeof(status)), &n)
	return status, err
}

func dialPipe() (*os.File, error) {
	name, _ := windows.UTF16PtrFromString(pipeName)
	// Never grant an endpoint impersonation rights, even before checking its owner.
	h, err := windows.CreateFile(name, windows.FILE_GENERIC_READ|windows.FILE_WRITE_DATA, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
	switch err {
	case nil:
	case windows.ERROR_PIPE_BUSY:
		return nil, ErrBusy
	case windows.ERROR_ACCESS_DENIED:
		return nil, ErrDenied
	default:
		return nil, ErrInstall
	}
	if !trustedServer(h) {
		windows.CloseHandle(h)
		return nil, ErrDenied
	}
	return os.NewFile(uintptr(h), pipeName), nil
}

// A just-acknowledged request may still be releasing its process handle.
func connect(ctx context.Context, wait time.Duration) (*os.File, error) {
	deadline := time.Now().Add(wait)
	for {
		if ctx.Err() != nil {
			return nil, ErrCancelled
		}
		f, err := dialPipe()
		if err != ErrBusy || time.Now().After(deadline) {
			return f, err
		}
		select {
		case <-ctx.Done():
			return nil, ErrCancelled
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func waitCleanup() error {
	_, _, err := request(context.Background(), requestRecover, handshakeTimeout)
	return err
}

func request(ctx context.Context, op byte, wait time.Duration) (*os.File, bool, error) {
	if !ordinary(windows.GetCurrentProcessToken()) {
		return nil, false, ErrDenied
	}
	if ctx.Err() != nil {
		return nil, false, ErrCancelled
	}
	start, err := creation(windows.CurrentProcess())
	if err != nil {
		return nil, false, ErrDenied
	}
	emit := diagnostics(ctx)
	started := time.Now()
	f, err := connect(ctx, wait)
	emit.result("pipe", started, err)
	if err != nil {
		return nil, false, err
	}
	stop := context.AfterFunc(ctx, func() { f.Close() })

	var hello [13]byte
	hello[0] = op
	binary.LittleEndian.PutUint32(hello[1:], uint32(os.Getpid()))
	binary.LittleEndian.PutUint64(hello[5:], start)
	var status [1]byte
	err = f.SetDeadline(time.Now().Add(handshakeTimeout))
	if err == nil {
		_, err = f.Write(hello[:])
	}
	if err == nil {
		_, err = io.ReadFull(f, status[:])
	}
	if err == nil {
		_, err = f.Write([]byte{1})
	}
	if err == nil {
		err = f.SetDeadline(time.Time{})
	}
	if !stop() || ctx.Err() != nil {
		f.Close()
		if op == requestOpen {
			if cleanupErr := waitCleanup(); cleanupErr != nil {
				return nil, false, errors.Join(ErrCancelled, cleanupErr)
			}
		}
		return nil, false, ErrCancelled
	}
	if err != nil {
		f.Close()
		return nil, false, ErrSetup
	}
	dns, err := decodeStatus(status[0])
	if err != nil || op == requestRecover {
		f.Close()
		return nil, false, err
	}
	return f, dns, nil
}

func recoverMesh(emit reporter) error {
	// Only an unregistered optional service can be skipped. A stopped
	// helper may still own a DNS lease, and a live one can reject the ACL.
	if _, err := serviceStatus(); err == windows.ERROR_SERVICE_DOES_NOT_EXIST {
		return CheckDesktopPrivilege()
	}
	_, _, err := request(WithDiagnostics(context.Background(), emit), requestRecover, 250*time.Millisecond)
	if err == ErrBusy {
		return nil
	}
	return err
}

func openMesh(ctx context.Context) (io.ReadWriteCloser, bool, error) {
	f, dns, err := request(ctx, requestOpen, 250*time.Millisecond)
	if err != nil {
		return nil, false, err
	}
	return &driver{packets{f}, sync.OnceValue(func() error {
		emit := diagnostics(ctx)
		start := time.Now()
		if err := f.Close(); err != nil {
			emit.result("close", start, err)
			return err
		}
		err := waitCleanup()
		emit.result("close", start, err)
		return err
	})}, dns, nil
}

type driver struct {
	packets
	close func() error
}

func (d *driver) Close() error { return d.close() }
