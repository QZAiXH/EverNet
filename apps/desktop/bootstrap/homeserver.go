package bootstrap

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	core "github.com/QZAiXH/EverNet/core/go"
)

func desktopProfile() string {
	profile, present := os.LookupEnv("EVERNET_PROFILE_ID")
	if !present {
		profile = "default"
	}
	if profile == "" || len(profile) > 128 || strings.Trim(profile, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
		return ""
	}
	return profile
}

func customHomeserverPath() string {
	profile := desktopProfile()
	if profile == "" {
		return ""
	}
	root := desktopDataDir()
	if root == "" {
		return ""
	}
	return filepath.Join(root, "homeserver-"+profile+".url")
}

func desktopDataDir() string {
	root, present := os.LookupEnv("EVERNET_DATA_DIR")
	if !present {
		if runtime.GOOS == "windows" {
			local := os.Getenv("LOCALAPPDATA")
			if local == "" {
				return ""
			}
			return filepath.Join(local, "EverNet")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		root = filepath.Join(home, ".evernet")
		if runtime.GOOS == "darwin" {
			root = filepath.Join(home, "Library", "Application Support", "EverNet")
		}
	}
	return root
}

func persistCustomHomeserver(path, rawURL string) error {
	if path == "" {
		return errors.New("Homeserver storage unavailable")
	}
	if rawURL == "" {
		return core.ClearCustomHomeserverURL(path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return core.SaveCustomHomeserverURL(path, rawURL)
}
