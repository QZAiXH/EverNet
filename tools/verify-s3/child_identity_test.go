package verifys3

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func init() {
	if os.Getenv("EVERNET_VERIFY_S3_CHILD") == "1" && filepath.Base(os.Args[0]) == "desktop.test" {
		registerS3Process("host", os.Args[0])
	}
}

func registerS3Process(role, executable string) {
	run, ledger := os.Getenv("EVERNET_S3_RUN"), os.Getenv("EVERNET_S3_PID_LEDGER")
	if run == "" || !filepath.IsAbs(ledger) {
		os.Exit(125)
	}
	start := rand.Text()
	fd, err := syscall.Open(ledger+"."+start, syscall.O_CREAT|syscall.O_EXCL|syscall.O_RDWR, 0600)
	if err != nil || syscall.FcntlFlock(uintptr(fd), syscall.F_SETLK, &syscall.Flock_t{Type: syscall.F_WRLCK}) != nil {
		os.Exit(125)
	}
	identity := run + " " + role + " " + filepath.Base(executable)
	if written, err := syscall.Write(fd, []byte(identity)); err != nil || written != len(identity) {
		os.Exit(125)
	}
	file, err := os.OpenFile(ledger, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		os.Exit(125)
	}
	if _, err := fmt.Fprintf(file, "%s %s %s %d\n", run, start, role, os.Getpid()); err != nil || file.Close() != nil {
		os.Exit(125)
	}
}
