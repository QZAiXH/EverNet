//go:build linux || darwin

package meshtun

import (
	"context"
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

func Run(args []string) error {
	if len(args) == 1 && args[0] == "cleanup" && os.Getuid() == 0 && os.Geteuid() == 0 {
		return cleanup()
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
	return serve(conn.(*net.UnixConn), uid, pid, func() (io.ReadWriteCloser, bool, error) { return configure(uid) })
}
