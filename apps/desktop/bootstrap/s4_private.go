package bootstrap

import (
	"context"
	"encoding/json"

	core "github.com/QZAiXH/EverNet/core/go"
)

type privateFileInput struct {
	s3Scope
	ResourceRef string `json:"resource_ref"`
}

type createSourceInput struct {
	privateFileInput
	Target core.S4PrivateFileTarget `json:"target"`
}

type publishPrivateInput struct {
	createSourceInput
	SelectionToken string `json:"selection_token"`
}

func (b *BootstrapBridge) PublishPrivateFile(raw json.RawMessage) S2Result[any] {
	b.host.uploads.Add(1)
	defer b.host.uploads.Add(-1)
	return chatCall(b, raw, func(ctx context.Context, f *desktopFiles, chat *core.S4Chat, in publishPrivateInput) (any, error) {
		path, err := f.takeSelection(in.SelectionToken, "file")
		if err != nil {
			return nil, err
		}
		return chat.PublishPrivateFileFromPath(ctx, path, in.Target, in.ResourceRef)
	})
}

func (b *BootstrapBridge) ClosePrivateFile(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in privateFileInput) (any, error) {
		return nil, chat.ClosePrivateFile(ctx, in.ResourceRef)
	})
}

// Only desktop listings need the verified origin to choose device-specific controls.
type desktopPrivateCard struct {
	core.S4PrivateFileCard
	OriginDeviceRef string `json:"origin_device_ref"`
}

func desktopPrivatePage(page core.S3Page[core.S4PrivateFileCard], err error) (any, error) {
	if err != nil {
		return nil, err
	}
	items := make([]desktopPrivateCard, len(page.Items))
	for i, card := range page.Items {
		items[i] = desktopPrivateCard{card, card.OriginDeviceRef}
	}
	return core.S3Page[desktopPrivateCard]{Items: items, NextCursor: page.NextCursor}, nil
}

type spaceFilesInput struct {
	s3SpaceInput
	core.S3PageRequest
}

func (b *BootstrapBridge) ListSpaceFiles(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in spaceFilesInput) (any, error) {
		return desktopPrivatePage(chat.ListSpaceFiles(ctx, in.SpaceID, in.S3PageRequest))
	})
}

func (b *BootstrapBridge) ListDirectFiles(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in s3PageInput) (any, error) {
		return desktopPrivatePage(chat.ListDirectFiles(ctx, in.S3PageRequest))
	})
}

func (b *BootstrapBridge) CreateFileSource(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in createSourceInput) (any, error) {
		return chat.CreateFileSource(ctx, in.ResourceRef, in.Target)
	})
}

func (b *BootstrapBridge) RevokeFileSource(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in fileInput) (any, error) {
		return nil, chat.RevokeFileSource(ctx, in.S4SourceRef)
	})
}

func (b *BootstrapBridge) RequestFileGrant(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in fileInput) (any, error) {
		return chat.RequestFileGrant(ctx, in.S4SourceRef)
	})
}

type fileGrantsInput struct {
	privateFileInput
	core.S3PageRequest
}

func (b *BootstrapBridge) ListFileGrants(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in fileGrantsInput) (any, error) {
		return chat.ListFileGrants(ctx, in.ResourceRef, in.S3PageRequest)
	})
}

type fileGrantInput struct {
	s3Scope
	GrantID string `json:"grant_id"`
}

type approveFileGrantInput struct {
	fileGrantInput
	VisitorDeviceRef string `json:"visitor_device_ref"`
	HardExp          int64  `json:"hard_exp"`
}

func (b *BootstrapBridge) ApproveFileGrant(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in approveFileGrantInput) (any, error) {
		return chat.ApproveFileGrant(ctx, in.GrantID, in.VisitorDeviceRef, in.HardExp)
	})
}

func (b *BootstrapBridge) RevokeFileGrant(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in fileGrantInput) (any, error) {
		return nil, chat.RevokeFileGrant(ctx, in.GrantID)
	})
}
