package bootstrap

import (
	"context"
	"crypto/rand"
	"encoding/json"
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

func fileCall[I s3Scoped](b *BootstrapBridge, raw json.RawMessage, call func(context.Context, *desktopFiles, I) (any, error)) S2Result[any] {
	result := desktopS3Call(b, raw, func(ctx context.Context, generation uint64, in I) core.S3Result[any] {
		b.mu.Lock()
		session := b.s3
		if session == nil || session.generation != generation || ctx.Err() != nil {
			b.mu.Unlock()
			return core.S3Result[any]{Reason: "stale_session"}
		}
		b.mu.Unlock()
		value, err := call(ctx, &session.files, in)
		if core.IsS4PermitRevoked(err) {
			return core.S3Result[any]{Reason: v1.Reason_REASON_FILE_CLOSED.String()}
		}
		if err != nil {
			return core.S3Result[any]{Reason: s2Reason(err).String()}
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
		if in.MediaKind != "file" && in.MediaKind != "audio" && in.MediaKind != "image" {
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

func (b *BootstrapBridge) SendChatAttachment(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, f *desktopFiles, chat *core.S4Chat, in sendFileInput) (any, error) {
		f.mu.Lock()
		selection, ok := f.selections[in.SelectionToken]
		delete(f.selections, in.SelectionToken)
		f.mu.Unlock()
		if !ok || selection.kind != in.MediaKind {
			return nil, invalidFileInput
		}
		info, err := os.Stat(selection.path)
		if err != nil || !os.SameFile(selection.info, info) || selection.info.Size() != info.Size() || !selection.info.ModTime().Equal(info.ModTime()) {
			return nil, invalidFileInput
		}
		return chat.SendChatAttachmentFromPath(ctx, in.RoomID, in.OperationID, in.MediaKind, selection.path)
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
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in fileInput) (any, error) {
		id, err := chat.StartFileDownload(ctx, in.S4SourceRef)
		return map[string]string{"task_id": id}, err
	})
}

type taskInput struct {
	s3Scope
	TaskID string `json:"task_id"`
	Action string `json:"action"`
}

func (b *BootstrapBridge) SetFileTaskAction(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in taskInput) (any, error) {
		return nil, chat.SetFileTaskAction(ctx, in.TaskID, in.Action)
	})
}

// A card can be opened before the ciphertext has reached this device.
// Join the core's task so the capsule can pause or cancel it while waiting.
func readAttachment[T any](ctx context.Context, chat *core.S4Chat, ref core.S4SourceRef, read func() (T, error)) (T, error) {
	value, err := read()
	if !os.IsNotExist(err) {
		return value, err
	}
	if err = downloadForRead(ctx, chat, ref); err != nil {
		return value, err
	}
	return read()
}

func downloadForRead(ctx context.Context, chat *core.S4Chat, ref core.S4SourceRef) error {
	id, err := chat.StartFileDownload(ctx, ref)
	if err != nil {
		return err
	}
	for {
		snapshot, changed := chat.WatchTransfers()
		waiting := false
		for _, task := range snapshot.Tasks {
			if task.ID != id {
				continue
			}
			switch task.Status {
			case "completed":
				return nil
			case "revoked":
				return s2Failure(v1.Reason_REASON_FILE_CLOSED)
			case "active", "queued":
				waiting = true
			case "failed":
				if task.Error != nil && v1.Reason_value[task.Error.Reason] > 0 {
					return s2Failure(v1.Reason_value[task.Error.Reason])
				}
			}
		}
		if !waiting {
			return s2Failure(v1.Reason_REASON_UNAVAILABLE)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (b *BootstrapBridge) SaveS4File(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in fileInput) (any, error) {
		if in.SourceID == "" || in.ResourceRef != "chat:"+in.SourceID {
			return nil, invalidFileInput
		}
		path, err := b.s4Save()
		if err != nil || path == "" {
			return map[string]string{"status": "canceled"}, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return readAttachment(ctx, chat, in.S4SourceRef, func() (map[string]string, error) {
			return map[string]string{"status": "saved"}, chat.SaveFileToPath(ctx, in.S4SourceRef, path)
		})
	})
}
