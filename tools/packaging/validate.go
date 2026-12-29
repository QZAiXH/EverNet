// Validate the staged EasyTier pair against the desktop host's release pins.
package main

import (
	"log"
	"os"

	"github.com/QZAiXH/EverNet/apps/desktop/bootstrap"
	core "github.com/QZAiXH/EverNet/core/go"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "--config" {
		if _, err := bootstrap.LoadDesktopConfig(os.Args[2]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) != 2 {
		log.Fatal("expected an EasyTier bundle path")
	}
	if err := core.ValidateEasyTierBundle(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}
