//go:build darwin && verify_s1_desktop

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/egoist/mygo"
)

func init() {
	launchDesktop = runVerificationDesktop
}

func runVerificationDesktop() error {
	badChannel := errors.New("desktop fixture channel")
	fd, err := strconv.Atoi(os.Getenv("EVERNET_VERIFY_DESKTOP_FD"))
	if err != nil || fd < 3 {
		return badChannel
	}
	file := os.NewFile(uintptr(fd), "desktop fixture")
	conn, err := net.FileConn(file)
	_ = file.Close()
	if err != nil {
		return badChannel
	}
	defer conn.Close()
	if _, ok := conn.(*net.UnixConn); !ok {
		return badChannel
	}

	options := desktopWindowOptions()
	options.Hidden = true
	options.Page.Session = mygo.NewEphemeralSession()
	result := make(chan error, 1)
	err = runWindow(options, func(page *mygo.Page) {
		go func() {
			result <- serveVerificationPage(page, conn)
			mygo.App.Quit()
		}()
	})
	if err != nil {
		return errors.New("desktop fixture startup")
	}
	select {
	case err := <-result:
		return err
	default:
		return errors.New("desktop fixture stopped")
	}
}

func serveVerificationPage(page *mygo.Page, conn net.Conn) error {
	badChannel := errors.New("desktop fixture exchange")
	requests, responses := json.NewDecoder(conn), json.NewEncoder(conn)
	for {
		var script string
		err := requests.Decode(&script)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return badChannel
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		value, err := page.EvalContext(ctx, script)
		cancel()
		if err != nil {
			if err := responses.Encode(map[string]bool{"failed": true}); err != nil {
				return badChannel
			}
			continue
		}
		if err := responses.Encode(map[string]any{"value": value}); err != nil {
			return badChannel
		}
	}
}
