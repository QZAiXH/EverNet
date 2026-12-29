package meshtun

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const wintunSHA256 = "e5da8447dc2c320edc0fc52fa01885c103de8c118481f683643cacc3220dafce"

func privileged(sid *windows.SID) bool {
	return sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid)
}

// Accept only conventional file ACEs. Unknown grant types and NULL DACLs
// cannot establish that unprivileged users have at most read/execute access.
func protected(sd *windows.SECURITY_DESCRIPTOR) bool {
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !privileged(owner) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	const readOnly = windows.FILE_GENERIC_READ | windows.FILE_GENERIC_EXECUTE | windows.GENERIC_READ | windows.GENERIC_EXECUTE
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil {
			return false
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		if ace.Mask&^readOnly != 0 && !privileged((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
			return false
		}
	}
	return true
}

func safePath(path string, directory bool) bool {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attr, err := windows.GetFileAttributes(p)
	if err != nil || attr&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (attr&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory {
		return false
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	return err == nil && protected(sd)
}

func installDir() (string, error) {
	root, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return "", ErrInstall
	}
	dir := filepath.Join(root, "EverNet")
	exe, err := os.Executable()
	if err != nil || !strings.EqualFold(exe, filepath.Join(dir, "evernet-tun-helper.exe")) || !safePath(dir, true) || !safePath(exe, false) {
		return "", ErrInstall
	}
	return dir, nil
}

func loadWintun(emit reporter) (*windows.DLL, error) {
	start := time.Now()
	f, err := verifyWintun()
	emit.result("wintun_verify", start, err)
	if err != nil {
		return nil, ErrInstall
	}
	defer f.Close()
	start = time.Now()
	module, err := windows.LoadLibraryEx(f.Name(), 0, windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	emit.result("wintun_load", start, err)
	if err != nil {
		return nil, ErrInstall
	}
	return &windows.DLL{Name: f.Name(), Handle: module}, nil
}

func verifyWintun() (*os.File, error) {
	dir, err := installDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "wintun.dll")
	if !safePath(path, false) {
		return nil, ErrInstall
	}
	// Keep the verified image open without write/delete sharing through LoadLibraryEx.
	name, _ := windows.UTF16PtrFromString(path)
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)
	digest := sha256.New()
	if _, err := io.Copy(digest, f); err != nil {
		f.Close()
		return nil, err
	}
	if hex.EncodeToString(digest.Sum(nil)) != wintunSHA256 {
		f.Close()
		return nil, ErrInstall
	}
	return f, nil
}
