package core

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func (c *S4Chat) issueDownloadPermit(ctx context.Context, index chatIndex) (string, error) {
	client := c.session.client
	if index.Manifest != nil {
		var reply v1.IssueFilePermitResponse
		err := client.signed(ctx, "POST", "/v1/s4/filePermits", &v1.IssueFilePermitRequest{GrantId: index.Access.GrantID}, &reply)
		return reply.FilePermit, err
	}
	issued, err := client.IssueChatAttachmentPermit(ctx, index.Attachment.Source, index.Attachment.Secret)
	return issued.GetFilePermit(), err
}

// Only transient failures can restart a private transfer. The parent context
// carries the original grant deadline through every retry and backoff.
func waitPrivateReconnect(ctx context.Context, err error, delay *time.Duration) bool {
	var failure *HTTPError
	var network net.Error
	if errors.As(err, &failure) {
		if failure.Kind != HTTPNetwork && failure.Kind != HTTPTimeout && failure.StatusCode != 503 && failure.StatusCode != 502 && failure.StatusCode != 504 {
			return false
		}
	} else if !errors.As(err, &network) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(*delay):
		*delay = min((*delay)*2, 15*time.Second)
		return true
	}
}

func (c *S4Chat) download(ctx context.Context, row chatRow) (transferStage, error) {
	index, key, err := c.load(ctx, row.S4SourceRef)
	if err != nil {
		return stageAuthorization, err
	}
	defer clear(key)
	reconnect := time.Second
	if index.Manifest != nil {
		if index.Access.GrantID == "" || index.expired() || index.HardExp == 0 {
			return stageAuthorization, errS4PermitRevoked
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Unix(index.HardExp, 0))
		defer cancel()
		for {
			err := c.verifyManifest(ctx, index.Manifest)
			if err == nil {
				break
			}
			if !waitPrivateReconnect(ctx, err, &reconnect) {
				return stageAuthorization, err
			}
		}
	}
	a := index.Attachment
	if row.Content != a.Content || row.Total != a.CipherSize {
		return stageVerification, errS4Content
	}
	client := c.session.client
	var offline bytes.Buffer
	for {
		if ctx.Err() != nil {
			return stageTransport, ctx.Err()
		}
		if c.sourceRevoked(row.S4SourceRef, a.Content) || index.expired() {
			return stageAuthorization, errS4PermitRevoked
		}
		token, err := c.issueDownloadPermit(ctx, index)
		if err != nil {
			if index.Manifest != nil && waitPrivateReconnect(ctx, err, &reconnect) {
				continue
			}
			var failure *HTTPError
			if errors.As(err, &failure) {
				switch failure.Reason {
				case "REASON_GRANT_REVOKED":
					err = errors.Join(err, c.revokeGrant(c.ctx, row.S4SourceRef, a.Content, index.Access.GrantID))
				case "REASON_SOURCE_REVOKED", "REASON_FILE_CLOSED":
					err = errors.Join(err, c.tombstone(c.ctx, row.S4SourceRef, a.Content))
				}
			}
			return stageAuthorization, err
		}

		claims, err := VerifyS4Permit(c.cfg.PermitKey, token)
		if err != nil {
			return stageAuthorization, err
		}
		device, err := client.registeredDevice(ctx, claims.VisitorDeviceRef)
		if err != nil {
			return stageAuthorization, err
		}
		if claims.PermitID == "" || claims.Aud != "file:"+row.ResourceRef || claims.Issuer == "" || claims.ContentID != a.Content || claims.ResourceRef != row.ResourceRef || claims.SourceID != a.Source || claims.MXID != device.Mxid || claims.DeviceID != device.DeviceId || claims.DevicePub != device.DevicePub || claims.Exp <= time.Now().Unix() {
			return stageAuthorization, errS4PermitRevoked
		}
		if index.Manifest != nil && (claims.GrantID != index.Access.GrantID || claims.VisitorDeviceRef != index.Access.Visitor || claims.HardExp != index.HardExp) {
			return stageAuthorization, errS4PermitRevoked
		}
		if index.Access.PermitID != claims.PermitID || index.HardExp == 0 || claims.HardExp < index.HardExp {
			index.Access.PermitID = claims.PermitID
			if index.HardExp == 0 || claims.HardExp < index.HardExp {
				index.HardExp = claims.HardExp
			}
			if err := c.updateIndex(ctx, index, key); err != nil {
				return stageSave, err
			}
		}
		expiry := time.Unix(min(index.HardExp, claims.Exp), 0)
		attempt, cancel := context.WithDeadline(ctx, expiry)
		data, digest, stage, err := c.fetch(attempt, row, token, &offline)
		expired := attempt.Err() == context.DeadlineExceeded
		cancel()
		if expired {
			continue
		}
		if err != nil {
			if index.Manifest != nil && (stage == stageTransport || stage == stageAuthorization) && waitPrivateReconnect(ctx, err, &reconnect) {
				continue
			}
			return stage, err
		}
		if _, err := verifyChatData(a, data, key, digest); err != nil {
			return stageVerification, err
		}
		if ctx.Err() != nil || time.Now().Unix() >= index.HardExp || c.sourceRevoked(row.S4SourceRef, a.Content) {
			return stageAuthorization, errS4PermitRevoked
		}
		if err := c.cache(ctx, a, data); err != nil {
			return stageSave, err
		}
		index.CipherDigest = digest
		if err := c.updateIndex(ctx, index, key); err != nil {
			return stageSave, err
		}
		return stageSave, os.RemoveAll(c.path(row.ID + ".partial"))
	}
}

func (c *S4Chat) updateIndex(ctx context.Context, index chatIndex, key []byte) error {
	if c.cfg.Sync != nil && index.ref().isChat() {
		c.cfg.Sync.reset.RLock()
		defer c.cfg.Sync.reset.RUnlock()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.reconcileBindingLocked(ctx, index.ref()); err != nil {
		return err
	}
	if index.ref().isChat() {
		access, ok := c.access[index.ref()]
		if !ok {
			return errS4PermitRevoked
		}
		index.Access.RecordedSeq = access.RecordedSeq
	}
	if c.revoked[index.ref()] || index.Manifest != nil && c.access[index.ref()].GrantID != index.Access.GrantID || c.cfg.Sync.fileAccessRevoked(index.ref(), index.Attachment.Content, index.Access) {
		return errS4PermitRevoked
	}
	if c.access[index.ref()].PermitID != index.Access.PermitID {
		return c.publishBoundIndexLocked(ctx, index, key)
	}
	return c.storeIndex(index, key)
}

func (c *S4Chat) fetch(ctx context.Context, row chatRow, token string, cache *bytes.Buffer) ([]byte, string, transferStage, error) {
	client := c.session.client
	// Keep only the bytes accepted under a validated range. Discovery can
	// also outlive a permit after the last byte has already arrived.
	offset := int64(cache.Len())
	if row.S4SourceRef.isChat() && offset < row.Total {
		err := client.getOfflineCache(ctx, row.Content, token, offset, row.Total, cache, &c.downloadRate)
		if err != nil {
			var status *HTTPError
			if errors.As(err, &status) && (status.StatusCode == 401 || status.StatusCode == 403) {
				return nil, "", stageAuthorization, err
			}
			if ctx.Err() != nil && (status == nil || status.StatusCode == 0) && !errors.Is(err, errS4Content) && int64(cache.Len()) < row.Total {
				return nil, "", stageTransport, ctx.Err()
			}
			*cache = bytes.Buffer{}
		}
	}
	if err := client.EnsureFileEncryptionKeyBound(ctx); err != nil {
		return nil, "", stageAuthorization, err
	}
	// The frozen Matrix event carries the info hash, while discovery supplies
	// the independently registered ciphertext SHA-256 even with zero seeders.
	req := &v1.DiscoverFileSeedersRequest{ContentId: row.Content, FilePermit: token}
	page, err := client.DiscoverFileSeeders(ctx, req)
	if err != nil {
		return nil, "", stageTransport, err
	}
	content := page.Content
	if content.GetContentId() != row.Content || content.CiphertextSize != uint64(row.Total) || content.ValidateCanonicalInfo() != nil {
		return nil, "", stageVerification, errS4Content
	}
	if row.S4SourceRef.isChat() && int64(cache.Len()) == row.Total {
		return cache.Bytes(), content.CiphertextSha256, "", nil
	}
	root, _ := decodeS2Bytes(content.PiecesRoot, 32)
	digest, _ := decodeS2Bytes(content.CiphertextSha256, 32)
	blocks, err := OpenS4Blocks(c.path(row.ID+".partial"), content.CiphertextSize, [32]byte(root))
	if err != nil {
		return nil, "", stageSave, err
	}
	d := S4FileDownloader{Blocks: blocks, SHA256: [32]byte(digest)}
	opt := S4DownloadOptions{rate: &c.downloadRate, progress: func() error { return c.checkpoint(ctx, row, blocks) }}
	c.mu.Lock()
	sharing := c.sharingLocked()
	c.mu.Unlock()
	if sharing {
		var partial *seedLease
		opt.shareVerified = func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if ctx.Err() == nil && c.sharingLocked() && c.leases[row.Content] == nil {
				partial = c.startSeedLocked(row.Content, blocks, true)
			}
		}
		if _, ok := blocks.firstVerified(); ok {
			opt.shareVerified()
		}
		defer func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if partial != nil && c.leases[row.Content] == partial {
				reportTransferError(c.stopSeedLocked(row.Content))
			}
		}()
	}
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
			return nil, "", stageSave, saveErr
		}
		if err == nil {
			return data, content.CiphertextSha256, "", nil
		}
		if blocks.complete() {
			return nil, "", stageVerification, err
		}
		if page.NextCursor == "" || page.NextCursor == req.Cursor {
			return nil, "", stageTransport, err
		}
		req.Cursor = page.NextCursor
		page, err = client.DiscoverFileSeeders(ctx, req)
		if err != nil {
			return nil, "", stageTransport, err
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
