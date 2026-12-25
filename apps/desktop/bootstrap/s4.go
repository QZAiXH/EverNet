package bootstrap

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/egoist/mygo"
)

type desktopFiles struct {
	init       sync.Mutex
	open       func(context.Context) (*fileService, error)
	service    *fileService
	mu         sync.Mutex
	selections map[string]fileSelection
	previews   map[string]filePreview
}

type fileSelection struct {
	path, kind string
	info       os.FileInfo
}

func chooseNativeFile() (string, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Title: "选择附件"})
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

func saveNativeFile() (string, error) {
	return mygo.Dialog.Save(mygo.SaveDialogOptions{Title: "另存为"})
}

const invalidFileInput = s2Failure(v1.Reason_REASON_INVALID_REQUEST)

func (b *BootstrapBridge) fileDeviceLocked() string {
	if b.s2 == nil || b.account == nil || b.account.VerificationState != "verified" || b.account.DeviceID != b.s2.matrixID {
		return ""
	}
	return b.account.DeviceID
}

func fileCall[I s3Scoped](b *BootstrapBridge, raw json.RawMessage, call func(context.Context, *desktopFiles, I) (any, error)) S2Result[any] {
	result := desktopS3Call(b, raw, func(ctx context.Context, generation uint64, in I) core.S3Result[any] {
		b.mu.Lock()
		session := b.s3
		device := b.fileDeviceLocked()
		if b.host.admissionPaused() || b.host.draining.Load() || session == nil || session.generation != generation || ctx.Err() != nil || device == "" {
			b.mu.Unlock()
			return core.S3Result[any]{Reason: "stale_session"}
		}
		b.mu.Unlock()
		value, err := call(ctx, &session.files, in)
		b.mu.Lock()
		current := b.s3 == session && b.fileDeviceLocked() == device
		b.mu.Unlock()
		if !current || ctx.Err() != nil {
			return core.S3Result[any]{Reason: "stale_session"}
		}
		if err != nil {
			failure := core.S3Result[any]{Reason: s2Reason(err).String()}
			if core.IsS4PermitRevoked(err) {
				failure.Reason = v1.Reason_REASON_FILE_CLOSED.String()
			}
			// Only cache clearing returns publishable progress on failure.
			if _, ok := value.(core.S4CacheResult); ok {
				failure.Value = &value
			}
			return failure
		}
		return core.S3Result[any]{OK: true, Value: &value}
	})
	return S2Result[any]{OK: result.OK, Value: result.Value, Reason: result.Reason}
}

type chooseFileInput struct {
	s3Scope
	MediaKind string `json:"media_kind"`
}

func (b *BootstrapBridge) ChooseS4File(raw json.RawMessage) S2Result[any] {
	return fileCall(b, raw, func(ctx context.Context, f *desktopFiles, in chooseFileInput) (any, error) {
		if in.MediaKind != "file" && in.MediaKind != "image" {
			return nil, invalidFileInput
		}
		path, err := b.s4Open()
		if err != nil || path == "" {
			return nil, err
		}
		info, err := os.Stat(path)
		if err != nil || !filepath.IsAbs(path) || !info.Mode().IsRegular() {
			return nil, invalidFileInput
		}
		token := rand.Text()
		f.mu.Lock()
		defer f.mu.Unlock()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if f.selections == nil {
			f.selections = make(map[string]fileSelection)
		}
		f.selections[token] = fileSelection{path, in.MediaKind, info}
		return map[string]any{"selection_token": token, "filename": filepath.Base(path), "size": info.Size()}, nil
	})
}

type sendFileInput struct {
	chooseFileInput
	RoomID         string `json:"room_id"`
	OperationID    string `json:"operation_id"`
	SelectionToken string `json:"selection_token"`
}

func (f *desktopFiles) takeSelection(token, kind string) (string, error) {
	f.mu.Lock()
	selection, ok := f.selections[token]
	delete(f.selections, token)
	f.mu.Unlock()
	if !ok || selection.kind != kind {
		return "", invalidFileInput
	}
	info, err := os.Stat(selection.path)
	if err != nil || !os.SameFile(selection.info, info) || selection.info.Size() != info.Size() || !selection.info.ModTime().Equal(info.ModTime()) {
		return "", invalidFileInput
	}
	return selection.path, nil
}

func (b *BootstrapBridge) SendChatAttachment(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, f *desktopFiles, chat *core.S4Chat, in sendFileInput) (any, error) {
		path, err := f.takeSelection(in.SelectionToken, in.MediaKind)
		if err != nil {
			return nil, err
		}
		defer b.host.trackUpload()()
		return chat.SendChatAttachmentFromPath(ctx, in.RoomID, in.OperationID, in.MediaKind, path)
	})
}

func (b *BootstrapBridge) ListAttachmentCards(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in s3RoomPageInput) (any, error) {
		return chat.ListAttachmentCards(ctx, in.RoomID, in.S3PageRequest)
	})
}

type fileInput struct {
	s3Scope
	core.S4SourceRef
}

type revokeFileInput struct {
	fileInput
	RoomID  string `json:"room_id"`
	EventID string `json:"event_id"`
}

func (b *BootstrapBridge) RevokeChatAttachment(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in revokeFileInput) (any, error) {
		return nil, chat.RevokeChatAttachment(ctx, in.S4SourceRef, in.RoomID, in.EventID)
	})
}

func (b *BootstrapBridge) StartFileDownload(raw json.RawMessage) S2Result[any] {
	return serviceCall(b, raw, func(s *fileService, _ *desktopFiles, in fileInput) (any, error) {
		if !in.S4SourceRef.Valid() {
			return nil, invalidFileInput
		}
		defer s.trackDownload()()
		id, err := s.chat.StartFileDownload(s.ctx, in.S4SourceRef)
		return map[string]string{"task_id": id}, err
	})
}

type taskInput struct {
	s3Scope
	TaskID string `json:"task_id"`
	Action string `json:"action"`
}

func (b *BootstrapBridge) SetFileTaskAction(raw json.RawMessage) S2Result[any] {
	return serviceCall(b, raw, func(s *fileService, _ *desktopFiles, in taskInput) (any, error) {
		if in.Action == "resume" || in.Action == "retry" {
			defer s.trackDownload()()
		}
		return nil, s.chat.SetFileTaskAction(s.ctx, in.TaskID, in.Action)
	})
}

// A card can be opened before the ciphertext has reached this device.
// Join the core's task so the capsule can pause or cancel it while waiting.
func readAttachment[T any](s *fileService, ref core.S4SourceRef, read func() (T, error)) (T, error) {
	value, err := read()
	if !os.IsNotExist(err) {
		return value, err
	}
	defer s.trackDownload()()
	err = s.chat.WithDownloadedFile(s.ctx, ref, func() error {
		var readErr error
		value, readErr = read()
		return readErr
	})
	if err != nil {
		var failure *core.S4TransferError
		if errors.As(err, &failure) && v1.Reason_value[failure.Reason] > 0 {
			return value, s2Failure(v1.Reason_value[failure.Reason])
		}
	}
	return value, err
}

func (b *BootstrapBridge) SaveS4File(raw json.RawMessage) S2Result[any] {
	return serviceCall(b, raw, func(s *fileService, _ *desktopFiles, in fileInput) (any, error) {
		if !in.S4SourceRef.Valid() {
			return nil, invalidFileInput
		}
		path, err := b.s4Save()
		if err != nil || path == "" {
			return map[string]string{"status": "canceled"}, err
		}
		if s.ctx.Err() != nil {
			return nil, s.ctx.Err()
		}
		return readAttachment(s, in.S4SourceRef, func() (map[string]string, error) {
			return map[string]string{"status": "saved"}, s.chat.SaveFileToPath(s.ctx, in.S4SourceRef, path)
		})
	})
}
