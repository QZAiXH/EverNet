package bootstrap

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// The parent cache identity already scopes this outbox by profile, origin,
// account and Matrix device. Replay must also match the registered device.
type pendingWithdrawal struct {
	DeviceRef   string `json:"deviceRef"`
	ResourceRef string `json:"resourceRef"`
}

func withdrawalPath(cache, device, resource string) string {
	id := sha256.Sum256([]byte(device + "\x00" + resource))
	return filepath.Join(cache+".withdrawals", fmt.Sprintf("%x.json", id))
}

// Record at publication, before any potentially blocking teardown. A hard
// exit can then leave the record in place without waiting for disk or RPCs.
func (s *s2Session) recordWithdrawal(resource string) error {
	if s.fileCacheDir == "" || resource == "" || s.registration.DeviceRef == "" {
		return errors.New("missing withdrawal identity")
	}
	entry := pendingWithdrawal{s.registration.DeviceRef, resource}
	path := withdrawalPath(s.fileCacheDir, entry.DeviceRef, resource)
	// Shutdown may revisit a publication already recorded by this session.
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func acknowledgeWithdrawal(cache, device, resource string) {
	if cache == "" {
		return
	}
	if err := os.Remove(withdrawalPath(cache, device, resource)); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("未能清理已关闭服务的本地记录")
	}
}
