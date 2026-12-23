package core

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func (c *S4Chat) download(ctx context.Context, row chatRow) (string, error) {
	index, key, err := c.load(ctx, row.S4SourceRef)
	if err != nil {
		return "authorization", err
	}
	a := index.Attachment
	if row.Content != a.Content || row.Total != a.CipherSize {
		return "verification", errS4Content
	}
	client := c.session.client
	for {
		if ctx.Err() != nil {
			return "transport", ctx.Err()
		}
		if c.sourceRevoked(row.S4SourceRef, a.Content) || index.HardExp != 0 && time.Now().Unix() >= index.HardExp {
			return "authorization", errS4PermitRevoked
		}
		issued, err := client.IssueChatAttachmentPermit(ctx, a.Source, a.Secret)
		if err != nil {
			var failure *HTTPError
			if errors.As(err, &failure) && failure.Reason == "REASON_SOURCE_REVOKED" {
				err = errors.Join(err, c.tombstone(ctx, row.S4SourceRef, a.Content))
			}
			return "authorization", err
		}
		token := issued.FilePermit
		claims, err := VerifyS4Permit(c.cfg.PermitKey, token)
		if err != nil {
			return "authorization", err
		}
		device, err := client.registeredDevice(ctx, claims.VisitorDeviceRef)
		if err != nil {
			return "authorization", err
		}
		if claims.PermitID == "" || claims.Aud != "file:"+row.ResourceRef || claims.Issuer == "" || claims.ContentID != a.Content || claims.ResourceRef != row.ResourceRef || claims.SourceID != a.Source || claims.MXID != device.Mxid || claims.DeviceID != device.DeviceId || claims.DevicePub != device.DevicePub || claims.Exp <= time.Now().Unix() {
			return "authorization", errS4PermitRevoked
		}
		if index.HardExp == 0 || claims.HardExp < index.HardExp {
			index.HardExp = claims.HardExp
			if err := c.updateIndex(index, key); err != nil {
				return "save", err
			}
		}
		expiry := time.Unix(min(index.HardExp, claims.Exp), 0)
		attempt, cancel := context.WithDeadline(ctx, expiry)
		data, digest, stage, err := c.fetch(attempt, row, token)
		expired := attempt.Err() == context.DeadlineExceeded
		cancel()
		if expired {
			continue
		}
		if err != nil {
			return stage, err
		}
		if _, err := verifyChatData(a, data, key, digest); err != nil {
			return "verification", err
		}
		if ctx.Err() != nil || time.Now().Unix() >= index.HardExp {
			return "authorization", errS4PermitRevoked
		}
		if err := c.cache(ctx, a, data); err != nil {
			return "save", err
		}
		index.CipherDigest = digest
		if err := c.updateIndex(index, key); err != nil {
			return "save", err
		}
		return "save", os.RemoveAll(c.path(row.ID + ".partial"))
	}
}

func (c *S4Chat) updateIndex(index chatIndex, key []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revoked[chatRef(index.Attachment.Source)] {
		return errS4PermitRevoked
	}
	return c.storeIndex(index, key)
}

func (c *S4Chat) fetch(ctx context.Context, row chatRow, token string) ([]byte, string, string, error) {
	client := c.session.client
	var cache bytes.Buffer
	hit := false
	if row.Total <= chatCacheLimit {
		err := client.GetOfflineCache(ctx, row.Content, token, row.Total, &cache)
		hit = err == nil
		var status *HTTPError
		if errors.As(err, &status) && (status.StatusCode == 401 || status.StatusCode == 403) {
			return nil, "", "authorization", err
		}
	}
	if err := client.EnsureFileEncryptionKeyBound(ctx); err != nil {
		return nil, "", "authorization", err
	}
	// The frozen Matrix event carries the info hash, while discovery supplies
	// the independently registered ciphertext SHA-256 even with zero seeders.
	req := &v1.DiscoverFileSeedersRequest{ContentId: row.Content, FilePermit: token}
	page, err := client.DiscoverFileSeeders(ctx, req)
	if err != nil {
		return nil, "", "transport", err
	}
	content := page.Content
	if content.GetContentId() != row.Content || content.CiphertextSize != uint64(row.Total) || content.ValidateCanonicalInfo() != nil {
		return nil, "", "verification", errS4Content
	}
	if hit {
		return cache.Bytes(), content.CiphertextSha256, "", nil
	}
	root, _ := decodeS2Bytes(content.PiecesRoot, 32)
	digest, _ := decodeS2Bytes(content.CiphertextSha256, 32)
	blocks, err := OpenS4Blocks(c.path(row.ID+".partial"), content.CiphertextSize, [32]byte(root))
	if err != nil {
		return nil, "", "save", err
	}
	d := S4FileDownloader{Blocks: blocks, SHA256: [32]byte(digest)}
	opt := S4DownloadOptions{progress: func() error { return c.checkpoint(ctx, row, blocks) }}
	for {
		sources := make([]S4Source, 0, len(page.Seeders))
		for _, seed := range page.Seeders {
			if seed.GetEndpoints() == nil {
				continue
			}
			sources = append(sources, c.peerSource(seed, row, token))
		}
		data, err := d.Download(ctx, sources, opt)
		if saveErr := c.checkpoint(ctx, row, blocks); saveErr != nil {
			return nil, "", "save", saveErr
		}
		if err == nil {
			return data, content.CiphertextSha256, "", nil
		}
		if blocks.complete() {
			return nil, "", "verification", err
		}
		if page.NextCursor == "" || page.NextCursor == req.Cursor {
			return nil, "", "transport", err
		}
		req.Cursor = page.NextCursor
		page, err = client.DiscoverFileSeeders(ctx, req)
		if err != nil {
			return nil, "", "transport", err
		}
	}
}

func (c *S4Chat) peerSource(seed *v1.S4Seeder, row chatRow, token string) S4Source {
	return S4Source{Partial: seed.Partial, Dial: func(ctx context.Context, sharing bool) (*S4Peer, error) {
		sign := func(nonce [32]byte) ([]byte, error) {
			signature, err := signBusiness(ctx, c.session.client.rpc, map[string]string{
				"purpose": "file_pop", "seeder_device_ref": seed.SeederDeviceRef, "content_id": row.Content,
				"resource_ref": row.ResourceRef, "challenge_nonce": s2Base64(nonce[:]), "permit_sha256": s2Digest([]byte(token)),
			})
			if err != nil {
				return nil, err
			}
			raw, _ := decodeS2Bytes(signature, 64)
			return raw, nil
		}
		raw, _ := hex.DecodeString(row.Content)
		ep := seed.Endpoints
		if validS4DirectAddress(ep.GetDirectAddress()) {
			peer, err := DialS4FileGateDirect(ctx, ep.DirectAddress, ep.DirectSpkiSha256, token, sign, raw, sharing)
			if err == nil || c.cfg.Tier == nil || ep.OverlayAddress == "" {
				return peer, err
			}
		}
		if c.cfg.Tier == nil || ep.GetOverlayAddress() == "" {
			return nil, errInvalidS3Input
		}
		return DialS4FileGateViaEasyTier(ctx, c.cfg.Tier, ep.OverlayAddress, seed.SeederDeviceRef, token, sign, raw, sharing)
	}}
}

func (c *S4Chat) checkpoint(ctx context.Context, row chatRow, b *S4Blocks) error {
	row.recordPieces(b.Bitfield(row.Content))
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.tasks[row.ID]
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if t == nil || t.row.Status != "active" {
		return context.Canceled
	}
	if t.row.Completed == row.Completed && t.row.Field == row.Field {
		return nil
	}
	if err := c.file(ctx, "put_transfer", row, nil); err != nil {
		return err
	}
	t.row = row
	c.notifyLocked()
	return nil
}
