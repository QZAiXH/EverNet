package core

import (
	"context"
	"errors"
	"os"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type S4FileGrant struct {
	S4SourceRef
	GrantID          string `json:"grant_id"`
	VisitorDeviceRef string `json:"visitor_device_ref"`
	Status           string `json:"status"`
	HardExp          *int64 `json:"hard_exp"`
}

const (
	pendingGrant  = v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_PENDING
	approvedGrant = v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_APPROVED
	expiredGrant  = v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_EXPIRED
	revokedGrant  = v1.S4FileGrantStatus_S4_FILE_GRANT_STATUS_REVOKED
)

func grantView(g *v1.S4FileGrant) (S4FileGrant, error) {
	var empty S4FileGrant
	if !validS2Ref(g.GetGrantId()) || !validS2Ref(g.VisitorDeviceRef) || !validContentID(g.ContentId) || g.HardExp < 0 {
		return empty, ErrHelperProtocol
	}
	view := S4FileGrant{S4SourceRef: S4SourceRef{g.ResourceRef, g.SourceId}, GrantID: g.GrantId, VisitorDeviceRef: g.VisitorDeviceRef}
	if !view.S4SourceRef.privateSource() {
		return empty, ErrHelperProtocol
	}
	if g.HardExp != 0 {
		deadline := g.HardExp
		view.HardExp = &deadline
	}
	switch g.Status {
	case pendingGrant:
		if g.HardExp != 0 {
			return empty, ErrHelperProtocol
		}
		view.Status = "pending"
	case approvedGrant, expiredGrant:
		if g.HardExp == 0 {
			return empty, ErrHelperProtocol
		}
		view.Status = "approved"
		if g.Status == expiredGrant || time.Now().Unix() >= g.HardExp {
			view.Status = "expired"
		}
	case revokedGrant:
		view.Status = "revoked"
	default:
		return empty, ErrHelperProtocol
	}
	return view, nil
}

func (c *S4Chat) RequestFileGrant(ctx context.Context, ref S4SourceRef) (S4FileGrant, error) {
	ctx, done := c.request(ctx)
	defer done()
	var empty S4FileGrant
	if !ref.privateSource() {
		return empty, errInvalidS3Input
	}
	client := c.session.client
	if err := client.EnsureFileEncryptionKeyBound(ctx); err != nil {
		return empty, err
	}
	var response v1.RequestFileGrantResponse
	if err := client.signed(ctx, "POST", fileGrantsPath, &v1.RequestFileGrantRequest{SourceId: ref.SourceID}, &response); err != nil {
		return empty, err
	}
	device, err := client.registeredDevice(ctx, "")
	if err != nil {
		return empty, err
	}
	g := response.Grant
	if g.GetVisitorDeviceRef() != device.DeviceRef || g.ResourceRef != ref.ResourceRef || g.SourceId != ref.SourceID {
		return empty, ErrHelperProtocol
	}
	return c.acceptGrant(ctx, g, device.DeviceRef)
}

func (c *S4Chat) ListFileGrants(ctx context.Context, resource string, q S3PageRequest) (S3Page[S4FileGrant], error) {
	ctx, done := c.request(ctx)
	defer done()
	var empty S3Page[S4FileGrant]
	if !privateResource(resource) {
		return empty, errInvalidS3Input
	}
	var response v1.ListFileGrantsResponse
	if err := c.privatePage(ctx, privateFilesPath+"/"+resource+"/grants", q, &response); err != nil {
		return empty, err
	}
	device, err := c.session.client.registeredDevice(ctx, "")
	if err != nil {
		return empty, err
	}
	page := S3Page[S4FileGrant]{Items: make([]S4FileGrant, 0, len(response.Grants))}
	if response.NextCursor != "" {
		page.NextCursor = &response.NextCursor
	}
	for _, g := range response.Grants {
		if g.GetResourceRef() != resource {
			return empty, ErrHelperProtocol
		}
		view, err := c.acceptGrant(ctx, g, device.DeviceRef)
		if err != nil {
			return empty, err
		}
		page.Items = append(page.Items, view)
	}
	return page, nil
}

func (c *S4Chat) acceptGrant(ctx context.Context, g *v1.S4FileGrant, device string) (S4FileGrant, error) {
	view, err := grantView(g)
	if err != nil {
		return S4FileGrant{}, err
	}
	ref := view.S4SourceRef
	c.mu.Lock()
	listing := c.listings[ref]
	previous := c.grants[g.GrantId]
	c.mu.Unlock()
	if previous != nil && (previous.SourceId != g.SourceId || previous.ResourceRef != g.ResourceRef ||
		previous.ContentId != g.ContentId || previous.VisitorDeviceRef != g.VisitorDeviceRef) {
		return S4FileGrant{}, ErrHelperProtocol
	}
	if device == g.VisitorDeviceRef {
		access := privateAccess{SpaceID: listing.GetSource().GetSpaceId(), GrantID: g.GrantId, Visitor: device, Recipient: g.VisitorDeviceAgePub}
		var row struct{ Revoked bool }
		if err := c.file(ctx, "get_key", ref, &row); err != nil {
			return S4FileGrant{}, err
		}
		if row.Revoked || view.Status == "revoked" || c.sourceRevoked(ref, g.ContentId) || c.cfg.Sync.fileAccessRevoked(ref, g.ContentId, access) {
			// A listing can contain a revoked predecessor alongside the current grant.
			if err := c.revokeGrant(ctx, ref, g.ContentId, g.GrantId); err != nil {
				return S4FileGrant{}, err
			}
			view.Status = "revoked"
		} else if view.Status == "approved" && listing != nil {
			if err := c.receivePrivateKey(ctx, listing, g, access); err != nil {
				return S4FileGrant{}, err
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	g.KeyEnvelope = ""
	c.grants[g.GrantId] = g
	if device == g.VisitorDeviceRef && c.revoked[ref] {
		view.Status = "revoked"
	}
	return view, nil
}

func (c *S4Chat) receivePrivateKey(ctx context.Context, entry *v1.S4FileListing, g *v1.S4FileGrant, access privateAccess) error {
	m := entry.Manifest
	if m.ContentId != g.ContentId || entry.Source.GetVisitorDeviceRef() != "" && entry.Source.GetVisitorDeviceRef() != access.Visitor {
		return ErrHelperProtocol
	}
	if err := c.verifyManifest(ctx, m); err != nil {
		return err
	}
	ref := S4SourceRef{g.ResourceRef, g.SourceId}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revoked[ref] || c.cfg.Sync.fileAccessRevoked(ref, g.ContentId, access) {
		return errS4PermitRevoked
	}
	old, oldKey, err := c.load(ctx, ref)
	clear(oldKey)
	if err == nil {
		if old.Manifest.GetSignature() != m.Signature || old.Access.Visitor != access.Visitor || old.Access.Recipient != access.Recipient {
			return errS4PermitRevoked
		}
		if c.unresolved[ref] {
			c.track(old)
		}
		if old.Access.GrantID == access.GrantID {
			if old.HardExp != g.HardExp {
				return errS4PermitRevoked
			}
			return nil
		}
		// Only natural expiry permits a new, independently unwrapped grant.
		if !old.expired() || c.cfg.Sync.fileAccessRevoked(ref, g.ContentId, old.Access) {
			return errS4PermitRevoked
		}
	} else if !errors.Is(err, errS4PermitRevoked) && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if g.KeyEnvelope == "" || g.HardExp <= time.Now().Unix() {
		return ErrHelperProtocol
	}
	binding := S4FileState{
		"v": 1, "grant_id": g.GrantId, "source_id": g.SourceId, "resource_ref": g.ResourceRef,
		"content_id": g.ContentId, "visitor_device_ref": g.VisitorDeviceRef,
		"visitor_device_age_pub": g.VisitorDeviceAgePub,
	}
	var result struct {
		Key string `json:"file_key"`
	}
	if err := c.file(ctx, "unwrap_key_envelope", S4FileState{"context": binding, "key_envelope": g.KeyEnvelope}, &result); err != nil {
		return err
	}
	key, ok := decodeS2Bytes(result.Key, 32)
	if !ok {
		return ErrHelperProtocol
	}
	defer clear(key)
	index := privateIndex(m, ref.SourceID)
	// A completed download keeps its verified digest across grants for this manifest.
	index.CipherDigest = old.CipherDigest
	index.Access = access
	index.HardExp = g.HardExp
	return c.publishBoundIndexLocked(ctx, index, key)
}

func privateIndex(m *v1.S4PrivateFileManifest, source string) chatIndex {
	kind := "file"
	if safeChatMIME("image", m.MimeType) {
		kind = "image"
	}
	a := chatAttachment{
		Kind: kind, Source: source, Content: m.ContentId, Filename: m.Filename, MIME: m.MimeType,
		Size: int64(m.PlaintextSize), CipherSize: int64(m.CiphertextSize), Digest: m.PlaintextSha256,
	}
	return chatIndex{Manifest: m, Attachment: a}
}

func (c *S4Chat) publishBoundIndexLocked(ctx context.Context, index chatIndex, key []byte) error {
	ref := index.ref()
	if c.revoked[ref] || c.cfg.Sync.fileAccessRevoked(ref, index.Attachment.Content, index.Access) {
		return errS4PermitRevoked
	}
	var row s4FileKeyRow
	if err := c.file(ctx, "get_key", ref, &row); err != nil {
		return err
	}
	if row.Revoked {
		return errS4PermitRevoked
	}
	encoded := s2Base64(key)
	if row.Key != "" && (row.Key != encoded || row.Content != index.Attachment.Content) {
		return ErrHelperProtocol
	}
	// Stage both versions in one atomic rename before committing the key.
	// Readers select by the SQL binding, including after a crash or lost reply.
	if row.Key != "" {
		previous, k, err := readChatIndex(c.cfg.CacheDir, ref, row)
		clear(k)
		if err != nil {
			return err
		}
		index.Previous = &previous
	}
	if err := c.storeIndex(index, key); err != nil {
		return err
	}
	if err := c.putBoundKey(ctx, index, key); err != nil {
		// Never use the predecessor to decide a grant-specific tombstone
		// while the transaction outcome is unknown.
		c.unresolved[ref] = true
		delete(c.access, ref)
		return errors.Join(err, c.reconcileBindingLocked(context.WithoutCancel(ctx), ref))
	}
	c.track(index)
	return nil
}

func (c *S4Chat) revokeGrant(ctx context.Context, ref S4SourceRef, content, grant string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.reconcileBindingLocked(ctx, ref); err != nil {
		return err
	}
	if grant == "" || c.access[ref].GrantID != grant {
		return nil
	}
	return c.tombstoneLocked(ctx, ref, content)
}

func (c *S4Chat) reconcileBindingLocked(ctx context.Context, ref S4SourceRef) error {
	if !c.unresolved[ref] {
		return nil
	}
	var row s4FileKeyRow
	if err := c.file(ctx, "get_key", ref, &row); err != nil {
		return err
	}
	if row.Key == "" || row.Revoked {
		return c.removeIndexLocked(ref)
	}
	committed, key, err := readChatIndex(c.cfg.CacheDir, ref, row)
	clear(key)
	if err != nil {
		return err
	}
	c.track(committed)
	return nil
}

func (c *S4Chat) putBoundKey(ctx context.Context, index chatIndex, key []byte) error {
	return c.file(ctx, "put_key", index.boundKey(key), nil)
}

func (index chatIndex) boundAccess() map[string]string {
	ref := index.ref()
	access := map[string]string{"permit_id": index.Access.PermitID}
	if ref.isChat() {
		access["room_id"] = index.Room
		access["recorded_seq"] = formatRevocationCursor(index.Access.RecordedSeq)
	} else {
		grant, space := index.Access.GrantID, index.Access.SpaceID
		if grant == "" && index.Target.valid() {
			// Publisher keys predate visitor grants. Bind to the local publisher
			// identity, which never represents a visitor authorization.
			grant, space = publisherRef(ref.ResourceRef).SourceID, index.Target.SpaceID
		}
		access["grant_id"], access["space_id"] = grant, space
	}
	return access
}

func (index chatIndex) boundKey(key []byte) S4FileState {
	ref := index.ref()
	return S4FileState{
		"access":       index.boundAccess(),
		"resource_ref": ref.ResourceRef, "source_id": ref.SourceID,
		"content_id": index.Attachment.Content, "age_key": s2Base64(key),
	}
}
