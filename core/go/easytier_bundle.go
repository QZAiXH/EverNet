package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

const (
	easyTierBundleManifest        = "evernet-easytier.json"
	easyTierVersion               = "v2.7.1"
	easyTierRevision              = "0d9c52b169dc2112687ddefcf571cd01d383193c"
	easyTierPatchSHA256           = "57ca3aa703e34f42c2ca5bc366df057b1da694797bcd60b52feb542e431cbfdb"
	easyTierManagementPatchSHA256 = "45ab56eca2f924a57fa74fb829c03d2ec48bbe19c027bcc4ab8915da0ef190bf"
)

type easyTierManifest struct {
	Version               string `json:"version"`
	Revision              string `json:"revision"`
	PatchSHA256           string `json:"patch_sha256"`
	ManagementPatchSHA256 string `json:"management_patch_sha256"`
	GOOS                  string `json:"goos"`
	GOARCH                string `json:"goarch"`
	CoreSHA256            string `json:"core_sha256"`
	CLISHA256             string `json:"cli_sha256"`
}

// ValidateEasyTierBundle checks the installed release without starting EasyTier.
func ValidateEasyTierBundle(dir string) error {
	if dir == "" {
		return errors.New("EasyTier bundle directory is required")
	}
	name, _ := easyTierExecutableNames()
	_, _, err := verifiedEasyTierPair(filepath.Join(dir, name), "")
	return err
}

func easyTierExecutableNames() (string, string) {
	coreName, cliName := "easytier-core", "easytier-cli"
	if runtime.GOOS == "windows" {
		coreName += ".exe"
		cliName += ".exe"
	}
	return coreName, cliName
}

func verifiedEasyTierPair(corePath, cliPath string) (string, string, error) {
	var dir string
	switch {
	case corePath != "":
		dir = filepath.Dir(corePath)
	case cliPath != "":
		dir = filepath.Dir(cliPath)
	default:
		app, err := os.Executable()
		if err != nil {
			return "", "", err
		}
		app, err = filepath.EvalSymlinks(app)
		if err != nil {
			return "", "", err
		}
		dir = filepath.Join(filepath.Dir(app), "easytier")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	coreName, cliName := easyTierExecutableNames()
	coreBinary, cliBinary := filepath.Join(dir, coreName), filepath.Join(dir, cliName)
	for _, path := range [][2]string{{corePath, coreBinary}, {cliPath, cliBinary}} {
		if path[0] == "" {
			continue
		}
		supplied, err := filepath.Abs(path[0])
		if err != nil || supplied != path[1] {
			return "", "", errors.New("EasyTier requires the core and CLI from the same EverNet bundle")
		}
	}
	manifest, err := readEasyTierManifest(dir)
	if err != nil {
		return "", "", err
	}
	if err := verifyEasyTierBinary(coreBinary, manifest.CoreSHA256); err != nil {
		return "", "", err
	}
	if err := verifyEasyTierBinary(cliBinary, manifest.CLISHA256); err != nil {
		return "", "", err
	}
	return coreBinary, cliBinary, nil
}

func verifyEasyTierBinary(path, checksum string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0) {
		return fmt.Errorf("invalid EverNet EasyTier executable %s", filepath.Base(path))
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != checksum {
		return fmt.Errorf("EverNet EasyTier checksum mismatch for %s", filepath.Base(path))
	}
	return nil
}

func readEasyTierManifest(dir string) (*easyTierManifest, error) {
	data, err := os.ReadFile(filepath.Join(dir, easyTierBundleManifest))
	if err != nil {
		return nil, fmt.Errorf("read EverNet EasyTier bundle manifest: %w", err)
	}
	var manifest easyTierManifest
	if json.Unmarshal(data, &manifest) != nil || manifest.Version != easyTierVersion ||
		manifest.Revision != easyTierRevision || manifest.PatchSHA256 != easyTierPatchSHA256 ||
		manifest.ManagementPatchSHA256 != easyTierManagementPatchSHA256 ||
		manifest.GOOS != runtime.GOOS || manifest.GOARCH != runtime.GOARCH {
		return nil, errors.New("EverNet EasyTier bundle does not match the pinned release or platform")
	}
	return &manifest, nil
}
