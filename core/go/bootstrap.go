// Package core supports the EverNet desktop host's controlled bootstrap channel.
package core

import (
	"errors"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

const maxBootstrapURLBytes = 8 * 1024

// ErrInvalidBootstrapURL does not include any part of the rejected URL.
var ErrInvalidBootstrapURL = errors.New("invalid bootstrap URL")

var ErrMissingDefaultHomeserver = errors.New("missing default homeserver")

var bootstrapIDNA = idna.New(idna.MapForLookup(), idna.CheckHyphens(false), idna.BidiRule())

// ValidateBootstrapURL accepts HTTPS or an explicit HTTP loopback endpoint.
func ValidateBootstrapURL(raw string) error {
	_, err := parseBootstrapURL(raw)
	return err
}

func parseBootstrapURL(raw string) (*url.URL, error) {
	if len(raw) > maxBootstrapURLBytes || !utf8.ValidString(raw) ||
		strings.ContainsAny(raw, "?#") || strings.ContainsFunc(raw, unicode.IsSpace) {
		return nil, ErrInvalidBootstrapURL
	}
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.User != nil || endpoint.Opaque != "" || !validAuthority(endpoint) ||
		!utf8.ValidString(endpoint.Path) || strings.ContainsFunc(endpoint.Path, unicode.IsControl) {
		return nil, ErrInvalidBootstrapURL
	}
	switch endpoint.Scheme {
	case "https":
		return endpoint, nil
	case "http":
		// Compare the literal host without resolving DNS or accepting aliases.
		switch strings.ToLower(endpoint.Hostname()) {
		case "localhost", "127.0.0.1":
			return endpoint, nil
		}
	}
	return nil, ErrInvalidBootstrapURL
}

func validAuthority(endpoint *url.URL) bool {
	if strings.HasSuffix(endpoint.Host, ":") {
		return false
	}
	if port := endpoint.Port(); port != "" {
		value, err := strconv.ParseUint(port, 10, 16)
		if err != nil || value == 0 {
			return false
		}
	}
	host := endpoint.Hostname()
	if strings.HasPrefix(endpoint.Host, "[") {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is6() && addr.Zone() == ""
	}
	// DNS names use ASCII labels, including the ASCII form of internationalized names.
	dns := strings.TrimSuffix(host, ".")
	if len(dns) == 0 || len(dns) > 253 {
		return false
	}
	for label := range strings.SplitSeq(dns, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '-') {
				return false
			}
		}
	}
	last := strings.ToLower(dns[strings.LastIndexByte(dns, '.')+1:])
	decimal := strings.Trim(last, "0123456789") == ""
	hexadecimal := strings.HasPrefix(last, "0x") && strings.Trim(last[2:], "0123456789abcdef") == ""
	if decimal || hexadecimal {
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is4()
	}
	canonical, err := bootstrapIDNA.ToASCII(dns)
	return err == nil && strings.EqualFold(canonical, dns)
}

// LoadBootstrapURL reads and validates the saved URL. A missing file means unconfigured.
func LoadBootstrapURL(path string) (string, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxBootstrapURLBytes+1))
	if err != nil {
		return "", err
	}
	value := string(data)
	if err := ValidateBootstrapURL(value); err != nil {
		return "", err
	}
	return value, nil
}

// SaveBootstrapURL atomically replaces the configuration in an existing directory.
func SaveBootstrapURL(path, raw string) error {
	if err := ValidateBootstrapURL(raw); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".bootstrap-url-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(raw)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func LoadCustomHomeserverURL(path string) (string, error) {
	return LoadBootstrapURL(path)
}

func SaveCustomHomeserverURL(path, raw string) error {
	return SaveBootstrapURL(path, raw)
}

func ClearCustomHomeserverURL(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return &os.PathError{Op: "remove", Path: path, Err: errors.New("is a directory")}
	}

	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func ResolveHomeserverURL(defaultURL, customURL string) (string, error) {
	endpoint := customURL
	if endpoint == "" {
		endpoint = defaultURL
	}
	if endpoint == "" {
		return "", ErrMissingDefaultHomeserver
	}
	if err := ValidateBootstrapURL(endpoint); err != nil {
		return "", err
	}
	return endpoint, nil
}
