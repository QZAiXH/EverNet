//go:build darwin && verify_s2_desktop && !verify_s1_desktop

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/egoist/mygo"
)

func init() {
	launchDesktop = runS2VerificationWindow
}

type s2Evaluation struct {
	Value  any  `json:"value"`
	Failed bool `json:"failed,omitempty"`
}

func runS2VerificationWindow() error {
	if os.Getenv("EVERNET_VERIFY_S2_CHILD") != "1" {
		return errors.New("S2 WebView fixture requires inherited test pipes")
	}
	requests, responses := os.NewFile(3, "S2 test requests"), os.NewFile(4, "S2 test responses")
	defer requests.Close()
	defer responses.Close()
	options := desktopWindowOptions()
	options.Hidden = true
	options.Page.Session = mygo.NewEphemeralSession()
	finished := make(chan error, 1)
	if err := runWindow(options, func(page *mygo.Page) {
		go func() {
			finished <- runS2VerificationPage(page, requests, responses)
			mygo.App.Quit()
		}()
	}); err != nil {
		return err
	}
	select {
	case err := <-finished:
		return err
	default:
		return errors.New("S2 WebView fixture stopped early")
	}
}

func runS2VerificationPage(page *mygo.Page, requests io.Reader, responses io.Writer) error {
	decoder, encoder := json.NewDecoder(requests), json.NewEncoder(responses)
	for {
		var script string
		if err := decoder.Decode(&script); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 55*time.Second)
		value, err := page.EvalContext(ctx, script)
		cancel()
		if err := encoder.Encode(s2Evaluation{Value: value, Failed: err != nil}); err != nil {
			return err
		}
	}
}
