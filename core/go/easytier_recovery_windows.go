package core

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

func startTierChild(cmd *exec.Cmd) (func() error, func() error, error) {
	return startTierJob(cmd, nil, false)
}

// Each invocation has its own job so a timed-out CLI can be terminated
// independently. The last handle is owned exclusively by this supervisor.
func startTierJob(cmd *exec.Cmd, stdout *os.File, combined bool) (func() error, func() error, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, nil, err
	}
	if err := launchTierInJob(cmd, job, stdout, combined); err != nil {
		return nil, nil, errors.Join(err, windows.CloseHandle(job))
	}
	stop := sync.OnceValue(func() error { return windows.CloseHandle(job) })
	wait := func() error {
		state, err := cmd.Process.Wait()
		cmd.ProcessState = state
		if err == nil && !state.Success() {
			err = &exec.ExitError{ProcessState: state}
		}
		return errors.Join(err, stop())
	}
	return wait, stop, nil
}

func tierCLIOutput(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	return tierJobOutput(ctx, cmd, false)
}

// Only self-invoking tests request combined output. CLI stdout is JSON.
func tierJobOutput(ctx context.Context, cmd *exec.Cmd, combined bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	wait, stop, err := startTierJob(cmd, writer, combined)
	writer.Close()
	if err != nil {
		return nil, err
	}
	cancel := context.AfterFunc(ctx, func() {
		if err := stop(); err != nil {
			reader.Close()
		}
	})
	defer cancel()
	data, readErr := io.ReadAll(reader)
	if readErr != nil {
		if err := stop(); err != nil {
			return nil, errors.Join(readErr, err)
		}
	}
	return data, errors.Join(readErr, wait(), ctx.Err())
}

// PROC_THREAD_ATTRIBUTE_JOB_LIST assigns the process at creation, including
// when the host dies before CreateProcess returns.
func launchTierInJob(cmd *exec.Cmd, job windows.Handle, stdout *os.File, combined bool) error {
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return err
	}
	var startup windows.StartupInfoEx
	count := uint32(1)
	if stdout != nil {
		count++
	}
	attrs, err := windows.NewProcThreadAttributeList(count)
	if err != nil {
		return err
	}
	defer attrs.Delete()
	const procThreadAttributeJobList = 0x0002000d
	if err := attrs.Update(procThreadAttributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return err
	}
	if stdout != nil {
		null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer null.Close()
		handles := [2]windows.Handle{windows.Handle(stdout.Fd()), windows.Handle(null.Fd())}
		for _, handle := range handles {
			if err := windows.SetHandleInformation(handle, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
				return err
			}
		}
		if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), unsafe.Sizeof(handles)); err != nil {
			return err
		}
		startup.Flags = windows.STARTF_USESTDHANDLES
		startup.StdInput = handles[1]
		startup.StdOutput = handles[0]
		startup.StdErr = handles[1]
		if combined {
			startup.StdErr = startup.StdOutput
		}
	}
	startup.Cb = uint32(unsafe.Sizeof(startup))
	startup.ProcThreadAttributeList = attrs.List()
	path, err := windows.UTF16PtrFromString(cmd.Path)
	if err != nil {
		return err
	}
	args, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(cmd.Args))
	if err != nil {
		return err
	}
	dir, err := windows.UTF16PtrFromString(cmd.Dir)
	if err != nil {
		return err
	}
	env := utf16.Encode([]rune(strings.Join(cmd.Env, "\x00") + "\x00\x00"))
	var pi windows.ProcessInformation
	const flags = windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_NO_WINDOW | windows.CREATE_UNICODE_ENVIRONMENT
	if err := windows.CreateProcess(path, args, nil, nil, stdout != nil, flags, &env[0], dir, &startup.StartupInfo, &pi); err != nil {
		return err
	}
	defer windows.CloseHandle(pi.Thread)
	defer windows.CloseHandle(pi.Process)
	cmd.Process, err = os.FindProcess(int(pi.ProcessId))
	return err
}

const tierPrefix = "evernet-easytier-"
const tierMarker = ".evernet-owner"

func lockTierDirectory(dir string, disposition uint32) (func() error, error) {
	marker := filepath.Join(dir, tierMarker)
	name, err := windows.UTF16PtrFromString(marker)
	if err != nil {
		return nil, err
	}
	lock, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_DELETE, nil, disposition, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	return func() error {
		// Keep the marker until every sensitive file has been removed. A
		// sharing violation or crash must leave the directory discoverable.
		entries, err := os.ReadDir(dir)
		if err == nil {
			for _, entry := range entries {
				if entry.Name() != tierMarker {
					err = errors.Join(err, os.RemoveAll(filepath.Join(dir, entry.Name())))
				}
			}
		}
		if err == nil {
			err = os.Remove(marker)
		}
		if err = errors.Join(err, windows.CloseHandle(lock)); err != nil {
			return err
		}
		return os.Remove(dir)
	}, nil
}

func newTierDirectory() (string, func() error, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", nil, err
	}
	sid := user.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")")
	if err != nil {
		return "", nil, err
	}
	dir := filepath.Join(os.TempDir(), tierPrefix+rand.Text())
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return "", nil, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	if err := windows.CreateDirectory(path, &sa); err != nil {
		return "", nil, err
	}
	cleanup, err := lockTierDirectory(dir, windows.CREATE_NEW)
	if err != nil {
		return "", nil, errors.Join(err, os.Remove(dir))
	}
	return dir, cleanup, nil
}

func ownedTierDirectory(dir string, sid *windows.SID) (bool, error) {
	attrs, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(dir))
	if err != nil || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false, err
	}
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return false, err
	}
	if owner == nil {
		return false, windows.ERROR_INVALID_OWNER
	}
	return owner.Equals(sid), nil
}

func RecoverEasyTier() error {
	return recoverEasyTier(os.Lstat)
}

func recoverEasyTier(lstat func(string) (os.FileInfo, error)) error {
	root := os.TempDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	var failures error
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), tierPrefix) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		owned, err := ownedTierDirectory(dir, user.User.Sid)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = errors.Join(failures, &os.PathError{Op: "inspect", Path: dir, Err: err})
		}
		if !owned {
			continue
		}
		marker, err := lstat(filepath.Join(dir, tierMarker))
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				failures = errors.Join(failures, err)
			}
			continue
		}
		if !marker.Mode().IsRegular() {
			continue
		}
		cleanup, err := lockTierDirectory(dir, windows.OPEN_EXISTING)
		if err == nil {
			failures = errors.Join(failures, cleanup())
		} else if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, os.ErrNotExist) {
			failures = errors.Join(failures, err)
		}
	}
	return failures
}
