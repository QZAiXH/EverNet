package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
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

// Called under the session lock before publication is possible. Bind each
// request to the registered device, including automatic S3 registration.
func (s *s2Session) replayWithdrawals(device string) {
	if device == "" || s.fileCacheDir == "" || s.replayed == device {
		return
	}
	dir := s.fileCacheDir + ".withdrawals"
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("未能读取待关闭服务记录")
		return
	}
	complete := true
	for _, entry := range entries {
		if s.ctx.Err() != nil {
			return
		}
		if !entry.Type().IsRegular() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		var item pendingWithdrawal
		if err != nil || json.Unmarshal(data, &item) != nil || item.DeviceRef == "" || item.ResourceRef == "" {
			slog.Warn("未能读取待关闭服务记录")
			complete = false
			continue
		}
		if item.DeviceRef != device ||
			path != withdrawalPath(s.fileCacheDir, device, item.ResourceRef) || s.gates[item.ResourceRef] != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		send, err := s.client.PrepareServiceClosures(ctx, device, []string{item.ResourceRef})
		acknowledged := err == nil && send != nil && send() == nil
		cancel()
		if acknowledged {
			acknowledgeWithdrawal(s.fileCacheDir, device, item.ResourceRef)
		} else {
			slog.Warn("上次的联机服务暂未确认关闭")
		}
	}
	if complete {
		s.replayed = device
	}
}
