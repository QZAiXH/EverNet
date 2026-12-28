package bootstrap

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	core "github.com/QZAiXH/EverNet/core/go"
)

// LoadDesktopConfig overlays user settings on the installed defaults.
// StartWithS2 applies the control-plane environment override at probe startup.
func LoadDesktopConfig(installDir string) (S2Config, error) {
	var cfg S2Config
	fields := map[string]*string{
		"control_plane_url":       &cfg.origin,
		"easytier_network_name":   &cfg.NetworkName,
		"easytier_network_secret": &cfg.NetworkSecret,
		"easytier_relay":          &cfg.Relay,
		"s2_direct_listen_ip":     &cfg.DirectListenIP,
	}
	for _, dir := range []string{installDir, desktopDataDir()} {
		if dir == "" {
			continue
		}
		path := filepath.Join(dir, "config.json")
		if err := overlayConfig(path, fields); err != nil {
			return S2Config{}, err
		}
	}
	for key, dst := range fields {
		if key == "control_plane_url" {
			continue
		}
		if value, ok := os.LookupEnv("EVERNET_" + strings.ToUpper(key)); ok {
			*dst = value
		}
	}
	return cfg, nil
}

// Only absent files and omitted keys inherit defaults. Never echo file contents
// or unrecognized keys in startup errors, since they may contain credentials.
func overlayConfig(path string, fields map[string]*string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var values map[string]string
	if !utf8.Valid(data) || json.Unmarshal(data, &values) != nil || values == nil {
		return fmt.Errorf("%s: expected a JSON object with string values", path)
	}
	for key, value := range values {
		dst, ok := fields[key]
		if !ok {
			return fmt.Errorf("%s: unknown configuration field", path)
		}
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s: %s must not be blank", path, key)
		}
		if key == "control_plane_url" {
			if err := core.ValidateBootstrapURL(value); err != nil {
				return fmt.Errorf("%s: %s: %w", path, key, err)
			}
		}
		*dst = value
	}
	return nil
}
