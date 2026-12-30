//go:build linux || darwin

package meshtun

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"time"
)

func run(path string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	return cmd.Run()
}

const (
	cleanupOK     byte = 1
	cleanupFailed byte = 2
)

func Run(args []string) error {
	if len(args) == 1 && os.Getuid() == 0 && os.Geteuid() == 0 {
		switch args[0] {
		case "cleanup":
			return cleanup()
		case "cleanup-request":
			// launchd inetdCompatibility connects stdout to the accepted socket.
			err := cleanup()
			code := cleanupOK
			if err != nil {
				code = cleanupFailed
			}
			_, writeErr := os.Stdout.Write([]byte{code})
			return errors.Join(err, writeErr)
		}
	}
	if len(args) != 2 || os.Geteuid() != 0 || os.Getuid() != 0 || !permitted(args[0]) {
		return ErrDenied
	}
	uid, err := strconv.Atoi(args[0])
	if err != nil || uid <= 0 {
		return ErrDenied
	}
	pid, err := strconv.Atoi(args[1])
	if err != nil || pid <= 1 {
		return ErrDenied
	}
	conn, err := net.DialTimeout("unix", directory(uid)+"/lease", 3*time.Second)
	if err != nil {
		return err
	}
	return serve(conn.(*net.UnixConn), uid, pid, func(emit reporter) (io.ReadWriteCloser, bool, error) { return configure(uid, emit) })
}
