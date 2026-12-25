package bootstrap

import (
	"context"
	"encoding/json"

	core "github.com/QZAiXH/EverNet/core/go"
	"github.com/egoist/mygo"
)

func DesktopPermission(req mygo.PermissionRequest) bool {
	return req.Origin == "mygo://localhost" && len(req.Permissions) == 1 && req.Permissions[0] == mygo.PermissionMicrophone
}

type beginRecordingInput struct {
	s3Scope
	RoomID string `json:"room_id"`
	MIME   string `json:"mime_type"`
}

type recordingInput struct {
	s3Scope
	ID string `json:"recording_id"`
}

type chunkInput struct {
	recordingInput
	Sequence *int   `json:"sequence"`
	Chunk    string `json:"chunk_base64"`
}

type finishRecordingInput struct {
	recordingInput
	OperationID string `json:"operation_id"`
	Duration    int    `json:"duration_ms"`
}

func (b *BootstrapBridge) BeginAudioRecording(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in beginRecordingInput) (any, error) {
		id, err := chat.BeginAudioRecording(ctx, in.RoomID, in.MIME)
		return map[string]string{"recording_id": id}, err
	})
}

func (b *BootstrapBridge) AppendAudioRecordingChunk(raw json.RawMessage) S2Result[any] {
	defer clear(raw)
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in chunkInput) (any, error) {
		sequence := -1
		if in.Sequence != nil {
			sequence = *in.Sequence
		}
		return nil, chat.AppendAudioRecordingChunk(ctx, in.ID, sequence, in.Chunk)
	})
}

func (b *BootstrapBridge) FinishAudioRecordingAndSend(raw json.RawMessage) S2Result[any] {
	b.host.uploads.Add(1)
	defer b.host.uploads.Add(-1)
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in finishRecordingInput) (any, error) {
		return chat.FinishAudioRecordingAndSend(ctx, in.ID, in.OperationID, in.Duration)
	})
}

func (b *BootstrapBridge) CancelAudioRecording(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in recordingInput) (any, error) {
		return nil, chat.CancelAudioRecording(ctx, in.ID)
	})
}
