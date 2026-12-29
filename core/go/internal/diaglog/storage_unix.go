//go:build !windows

package diaglog

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func serviceDir(bool) (string, error) { return "", errors.ErrUnsupported }

func prepareDir(dataDir, profile string) (string, error) {
	root, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	dir := filepath.Join(root, "logs", profile)
	fd, err := privateDir(dir, true)
	if err != nil {
		return "", err
	}
	return dir, unix.Close(fd)
}

// Anchor every operation to the data directory. Never follow a substituted
// logs/, profile directory or final log link, even during rotation.
func privateDir(dir string, create bool) (int, error) {
	logs := filepath.Dir(dir)
	const flags = unix.O_DIRECTORY | unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(filepath.Dir(logs), flags, 0)
	if err != nil {
		return -1, err
	}
	for _, part := range []string{"logs", filepath.Base(dir)} {
		if create {
			if err = unix.Mkdirat(fd, part, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
				unix.Close(fd)
				return -1, err
			}
		}
		next, err := unix.Openat(fd, part, flags, 0)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
		var stat unix.Stat_t
		if err = unix.Fstat(fd, &stat); err != nil || stat.Uid != uint32(os.Geteuid()) || stat.Mode&07777 != 0700 {
			unix.Close(fd)
			return -1, ErrUnsafe
		}
	}
	return fd, nil
}

func openFile(path string, service, appendMode bool) (*os.File, error) {
	fd, err := privateDir(filepath.Dir(path), false)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	flags := unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	if appendMode {
		flags |= unix.O_CREAT | unix.O_RDWR | unix.O_APPEND
	}
	file, err := unix.Openat(fd, filepath.Base(path), flags, 0600)
	if err != nil {
		return nil, err
	}
	var stat unix.Stat_t
	if err = unix.Fstat(file, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 || stat.Uid != uint32(os.Geteuid()) || stat.Mode&07777 != 0600 {
		unix.Close(file)
		return nil, ErrUnsafe
	}
	return os.NewFile(uintptr(file), path), nil
}

func rotate(path string, service bool) error {
	fd, err := privateDir(filepath.Dir(path), false)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	name := filepath.Base(path)
	return unix.Renameat(fd, name, fd, name+".1")
}
