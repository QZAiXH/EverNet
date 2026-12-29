package diaglog

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var programData = func() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DONT_VERIFY)
}

func serviceDir(create bool) (string, error) {
	root, err := programData()
	if err != nil {
		return "", err
	}
	sd, err := directorySecurity(true)
	if err != nil {
		return "", err
	}
	return ensureDirectory(filepath.Join(root, "EverNet", "logs"), sd, create)
}

func directorySecurity(service bool) (*windows.SECURITY_DESCRIPTOR, error) {
	if service {
		return windows.SecurityDescriptorFromString("O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FRFX;;;BU)")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	sid := user.User.Sid.String()
	return windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;;FA;;;" + sid + ")")
}

func prepareDir(dataDir, profile string) (string, error) {
	if !filepath.IsLocal(profile) || filepath.Base(profile) != profile || profile == "." || strings.HasSuffix(profile, ".") || strings.HasSuffix(profile, " ") {
		return "", ErrUnsafe
	}
	root, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "logs", profile)
	sd, err := directorySecurity(false)
	if err != nil {
		return "", err
	}
	return ensureDirectory(dir, sd, true)
}

func ensureDirectory(dir string, sd *windows.SECURITY_DESCRIPTOR, create bool) (string, error) {
	h, err := walkDirectory(dir, sd, create)
	if err != nil {
		return "", err
	}
	return dir, windows.CloseHandle(h)
}

// Walk one component at a time. Each lookup is relative to the checked
// directory handle, including creation under a previously missing data root.
func walkDirectory(dir string, sd *windows.SECURITY_DESCRIPTOR, create bool) (windows.Handle, error) {
	volume := filepath.VolumeName(dir)
	if !filepath.IsAbs(dir) || len(volume) != 2 || volume[1] != ':' || dir != filepath.Clean(dir) {
		return 0, ErrUnsafe
	}
	parts := strings.Split(dir[3:], "\\")
	if len(parts) < 2 {
		return 0, ErrUnsafe
	}
	parent, err := openChild(0, "\\??\\"+volume+"\\", nil, false, windows.FILE_READ_ATTRIBUTES, true)
	if err != nil {
		return 0, err
	}
	for i, part := range parts {
		// The two managed directories are logs/profile or EverNet/logs.
		var policy *windows.SECURITY_DESCRIPTOR
		if i >= len(parts)-2 {
			policy = sd
		}
		child, err := openChild(parent, part, policy, create, windows.FILE_READ_ATTRIBUTES, true)
		windows.CloseHandle(parent)
		if err != nil {
			return 0, err
		}
		parent = child
	}
	return parent, nil
}

func openChild(parent windows.Handle, name string, sd *windows.SECURITY_DESCRIPTOR, create bool, access uint32, directory bool) (windows.Handle, error) {
	if parent != 0 && (!filepath.IsLocal(name) || filepath.Base(name) != name || name == ".") {
		return 0, ErrUnsafe
	}
	object, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{RootDirectory: parent, ObjectName: object, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	disposition := uint32(windows.FILE_OPEN)
	if create {
		disposition = windows.FILE_OPEN_IF
		attrs.SecurityDescriptor = sd
	}
	if sd != nil {
		access |= windows.READ_CONTROL
	}
	options := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if directory {
		options |= windows.FILE_DIRECTORY_FILE
	} else {
		options |= windows.FILE_NON_DIRECTORY_FILE
	}
	var h windows.Handle
	var status windows.IO_STATUS_BLOCK
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	err = windows.NtCreateFile(&h, access|windows.SYNCHRONIZE, &attrs, &status, nil, 0, share, disposition, options, 0, 0)
	if err != nil {
		if errors.Is(err, windows.STATUS_NOT_A_DIRECTORY) || errors.Is(err, windows.STATUS_FILE_IS_A_DIRECTORY) {
			return 0, ErrUnsafe
		}
		if code, ok := err.(windows.NTStatus); ok {
			return 0, code.Errno()
		}
		return 0, err
	}
	if err := checkHandle(h, sd, directory); err != nil {
		windows.CloseHandle(h)
		return 0, err
	}
	return h, nil
}

func checkHandle(h windows.Handle, sd *windows.SECURITY_DESCRIPTOR, directory bool) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (!directory && info.NumberOfLinks != 1) {
		return ErrUnsafe
	}
	if sd == nil {
		return nil
	}
	actual, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	if actual == nil || !matchesSecurity(actual, sd) {
		return ErrUnsafe
	}
	return nil
}

// Compare the owner and every explicit grant. Windows can set extra
// bookkeeping flags on the descriptor when an object is created.
func matchesSecurity(actual, expected *windows.SECURITY_DESCRIPTOR) bool {
	control, _, err := actual.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	owner, _, err := actual.Owner()
	if err != nil || owner == nil {
		return false
	}
	wantOwner, _, err := expected.Owner()
	if err != nil || wantOwner == nil || !owner.Equals(wantOwner) {
		return false
	}
	acl, _, err := actual.DACL()
	if err != nil || acl == nil {
		return false
	}
	want, _, err := expected.DACL()
	if err != nil || want == nil || acl.AceCount != want.AceCount {
		return false
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace, grant *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || windows.GetAce(want, i, &grant) != nil {
			return false
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags != 0 || ace.Mask != grant.Mask {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.Equals((*windows.SID)(unsafe.Pointer(&grant.SidStart))) {
			return false
		}
	}
	return true
}

// The caller owns the directory handle. Both reads and rotation validate
// the same directory chain and use the same policy for each generation.
func openLogDirectory(path string, service bool) (windows.Handle, *windows.SECURITY_DESCRIPTOR, error) {
	dirSecurity, err := directorySecurity(service)
	if err != nil {
		return 0, nil, err
	}
	fileSecurity := dirSecurity
	if service {
		// Users can traverse directories but only read the actual logs.
		fileSecurity, err = windows.SecurityDescriptorFromString("O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;BU)")
		if err != nil {
			return 0, nil, err
		}
	}
	dir, err := walkDirectory(filepath.Dir(path), dirSecurity, false)
	return dir, fileSecurity, err
}

func openFile(path string, service, appendMode bool) (*os.File, error) {
	dir, sd, err := openLogDirectory(path, service)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(dir)
	access := uint32(windows.FILE_GENERIC_READ)
	if appendMode {
		access |= windows.FILE_APPEND_DATA
	}
	h, err := openChild(dir, filepath.Base(path), sd, appendMode, access, false)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// Rename the validated source handle within the same directory. No second
// lookup of the source or its ancestors occurs between validation and rename.
func rotate(path string, service bool) error {
	dir, sd, err := openLogDirectory(path, service)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(dir)
	name := filepath.Base(path)
	source, err := openChild(dir, name, sd, false, windows.FILE_READ_ATTRIBUTES|windows.DELETE, false)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(source)
	backup := name + ".1"
	old, err := openChild(dir, backup, sd, false, windows.FILE_READ_ATTRIBUTES, false)
	if err == nil {
		if err := windows.CloseHandle(old); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// FILE_RENAME_INFORMATION has a byte count and a trailing UTF-16 name.
	var rename struct {
		Replace uint32
		Root    windows.Handle
		Length  uint32
		Name    [windows.MAX_PATH]uint16
	}
	encoded, err := windows.UTF16FromString(backup)
	if err != nil || len(encoded) > len(rename.Name) {
		return ErrUnsafe
	}
	rename.Replace = windows.FILE_RENAME_REPLACE_IF_EXISTS
	rename.Root = dir
	rename.Length = uint32(2 * (len(encoded) - 1))
	copy(rename.Name[:], encoded)
	size := uint32(unsafe.Offsetof(rename.Name)) + rename.Length
	var status windows.IO_STATUS_BLOCK
	return windows.NtSetInformationFile(source, &status, (*byte)(unsafe.Pointer(&rename)), size, windows.FileRenameInformation)
}
