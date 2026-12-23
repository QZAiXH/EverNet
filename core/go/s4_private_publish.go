package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

// The publisher keeps a version key independent of individual delivery sources.
func publisherRef(resource string) S4SourceRef {
	return S4SourceRef{resource, "publisher-" + strings.TrimPrefix(resource, "priv:")}
}

// PublishPrivateFileFromPath also accepts the client-generated version from the desktop bridge.
func (c *S4Chat) PublishPrivateFileFromPath(ctx context.Context, path string, target S4PrivateFileTarget, version ...string) (S4PrivateFileCard, error) {
	ctx, done := c.request(ctx)
	defer done()
	var empty S4PrivateFileCard
	if !filepath.IsAbs(path) || !target.valid() || len(version) > 1 || c.cfg.Publish == nil {
		return empty, errInvalidS3Input
	}
	resource := "priv:" + uuid.NewString()
	if len(version) == 1 {
		resource = version[0]
	}
	if !privateResource(resource) {
		return empty, errInvalidS3Input
	}
	client := c.session.client
	if err := client.EnsureFileEncryptionKeyBound(ctx); err != nil {
		return empty, err
	}
	device, err := client.registeredDevice(ctx, "")
	if err != nil {
		return empty, err
	}
	b, fingerprint, err := c.verifiedBinding(ctx, device.DeviceRef)
	if err != nil {
		return empty, err
	}
	if b.Mxid != device.Mxid || b.DeviceId != device.DeviceId || b.DevicePub != device.DevicePub {
		return empty, fileDenial(v1.Reason_REASON_FILE_BINDING_PROOF_INVALID)
	}
	plain, err := os.ReadFile(path)
	if err != nil {
		return empty, err
	}
	a, err := describeAttachment("file", filepath.Base(path), plain)
	if err != nil {
		clear(plain)
		return empty, err
	}
	data, key, err := EncryptS4Content(plain)
	clear(plain)
	if err != nil {
		return empty, err
	}
	defer clear(key)
	content, err := c.registerCiphertext(ctx, data)
	if err != nil {
		return empty, err
	}
	m := &v1.S4PrivateFileManifest{
		ResourceRef: resource, ContentId: content.ContentId, PlaintextSha256: a.Digest, PlaintextSize: uint64(a.Size), CiphertextSize: content.CiphertextSize,
		Filename: a.Filename, MimeType: a.MIME, OriginMxid: b.Mxid, OriginDeviceRef: b.DeviceRef,
		OriginDevicePub: b.DevicePub, OriginMasterKeyFingerprint: fingerprint, PublishedAt: time.Now().Unix(),
	}
	m.Signature, err = signBusiness(ctx, client.rpc, S4FileState{
		"purpose": "file_manifest", "resource_ref": resource, "content_id": m.ContentId, "plaintext_sha256": m.PlaintextSha256, "plaintext_size": m.PlaintextSize,
		"ciphertext_size": m.CiphertextSize, "filename": m.Filename, "mime_type": m.MimeType, "origin_mxid": m.OriginMxid, "origin_device_ref": m.OriginDeviceRef,
		"origin_master_key_fingerprint": fingerprint, "published_at": m.PublishedAt,
	})
	if err != nil {
		return empty, err
	}
	if !validManifestSignature(m) {
		return empty, fileDenial(v1.Reason_REASON_FILE_MANIFEST_INVALID)
	}
	index := privateIndex(m, publisherRef(resource).SourceID)
	index.Target = target
	index.CipherDigest = content.CiphertextSha256
	if err := c.cache(ctx, index.Attachment, data); err != nil {
		return empty, err
	}
	c.mu.Lock()
	err = c.savePrivateLocked(ctx, index, key)
	c.mu.Unlock()
	if err != nil {
		return empty, err
	}
	var reply v1.PublishPrivateFileResponse
	req := &v1.PublishPrivateFileRequest{Manifest: m, SpaceId: target.SpaceID}
	if err := client.signed(ctx, "POST", privateFilesPath, req, &reply); err != nil {
		return empty, err
	}
	if !proto.Equal(reply.Manifest, m) {
		return empty, fileDenial(v1.Reason_REASON_FILE_MANIFEST_INVALID)
	}
	if err := c.publishAttachment(ctx, m.ContentId, "", data); err != nil {
		return empty, err
	}
	return c.CreateFileSource(ctx, resource, target)
}

func validManifestSignature(m *v1.S4PrivateFileManifest) bool {
	pub, ok := decodeS2Bytes(m.OriginDevicePub, 32)
	sig, valid := decodeS2Bytes(m.Signature, 64)
	return ok && valid && ed25519.Verify(pub, v1.S4FileManifestSigningText(m), sig)
}

func (c *S4Chat) publisher(ctx context.Context, ref S4SourceRef) (chatIndex, []byte, error) {
	if !ref.private() {
		return chatIndex{}, nil, errInvalidS3Input
	}
	index, key, err := c.load(ctx, ref)
	if err != nil {
		return chatIndex{}, nil, err
	}
	device, err := c.session.client.registeredDevice(ctx, "")
	if err != nil {
		clear(key)
		return chatIndex{}, nil, err
	}
	m := index.Manifest
	if m == nil || index.Access.GrantID != "" || device.DeviceRef != m.OriginDeviceRef ||
		device.DevicePub != m.OriginDevicePub || device.Mxid != m.OriginMxid || !validManifestSignature(m) {
		clear(key)
		return chatIndex{}, nil, fileDenial(v1.Reason_REASON_FORBIDDEN)
	}
	return index, key, nil
}

func (c *S4Chat) CreateFileSource(ctx context.Context, resource string, target S4PrivateFileTarget) (S4PrivateFileCard, error) {
	ctx, done := c.request(ctx)
	defer done()
	var empty S4PrivateFileCard
	index, key, err := c.publisher(ctx, publisherRef(resource))
	if err != nil {
		return empty, err
	}
	defer clear(key)
	if !target.valid() || index.Target.SpaceID != target.SpaceID {
		return empty, errInvalidS3Input
	}
	req := &v1.CreateFileSourceRequest{ResourceRef: resource}
	if target.SpaceID != "" {
		req.Target = &v1.CreateFileSourceRequest_SpaceId{SpaceId: target.SpaceID}
	} else {
		req.Target = &v1.CreateFileSourceRequest_VisitorDeviceRef{VisitorDeviceRef: target.VisitorDeviceRef}
	}
	var reply v1.CreateFileSourceResponse
	if err := c.session.client.signed(ctx, "POST", fileSourcesPath, req, &reply); err != nil {
		return empty, err
	}
	s := reply.Source
	if s.GetResourceRef() != resource || !validS2Ref(s.SourceId) || len(s.SourceId) > 128 ||
		s.SourceId == publisherRef(resource).SourceID || s.GetSpaceId() != target.SpaceID ||
		s.GetVisitorDeviceRef() != target.VisitorDeviceRef {
		return empty, ErrHelperProtocol
	}
	index.Attachment.Source = s.SourceId
	index.Target = target
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.savePrivateLocked(ctx, index, key); err != nil {
		return empty, err
	}
	c.listings[index.ref()] = &v1.S4FileListing{Manifest: index.Manifest, Source: s}
	return privateCard(index.Manifest, s), nil
}

func sealFileKey(g *v1.S4FileGrant, recipient string, key []byte) (string, error) {
	raw, ok := decodeS2Bytes(recipient, 32)
	if !ok {
		return "", fileDenial(v1.Reason_REASON_FILE_BINDING_PROOF_INVALID)
	}
	pub, err := age.ParseX25519Recipient(s4Bech32("age", raw))
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(v1.S4KeyEnvelopePayload{
		Version: 1, GrantID: g.GrantId, SourceID: g.SourceId, ResourceRef: g.ResourceRef,
		ContentID: g.ContentId, VisitorDeviceRef: g.VisitorDeviceRef, VisitorDeviceAgePub: recipient,
		FileKey: s2Base64(key),
	})
	if err != nil {
		return "", err
	}
	defer clear(payload)
	var buf bytes.Buffer
	writer, err := age.Encrypt(&buf, pub)
	if err != nil {
		return "", err
	}
	if _, err := writer.Write(payload); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	return s2Base64(buf.Bytes()), nil
}

func (c *S4Chat) ApproveFileGrant(ctx context.Context, id, visitor string, hardExp int64) (S4FileGrant, error) {
	ctx, done := c.request(ctx)
	defer done()
	var empty S4FileGrant
	c.mu.Lock()
	g := c.grants[id]
	c.mu.Unlock()
	if g == nil || g.Status != pendingGrant || g.VisitorDeviceRef != visitor || hardExp <= time.Now().Unix() {
		return empty, errInvalidS3Input
	}
	ref := S4SourceRef{g.ResourceRef, g.SourceId}
	index, key, err := c.publisher(ctx, ref)
	if err != nil {
		return empty, err
	}
	defer clear(key)
	if !index.Target.valid() || index.Target.Kind == "direct_file" && index.Target.VisitorDeviceRef != visitor {
		return empty, fileDenial(v1.Reason_REASON_FORBIDDEN)
	}
	if index.Attachment.Content != g.ContentId || c.sourceRevoked(ref, g.ContentId) {
		return empty, errS4PermitRevoked
	}
	b, _, err := c.verifiedBinding(ctx, visitor)
	if err != nil {
		return empty, err
	}
	if g.VisitorDeviceAgePub != b.DeviceAgePub {
		return empty, fileDenial(v1.Reason_REASON_FILE_BINDING_PROOF_INVALID)
	}
	sealed, err := sealFileKey(g, b.DeviceAgePub, key)
	if err != nil {
		return empty, err
	}
	approval := &v1.S4FileGrantApproval{VisitorDeviceAgePub: b.DeviceAgePub, KeyEnvelope: sealed, HardExp: hardExp}
	var reply v1.ApproveFileGrantResponse
	if err := c.session.client.signed(ctx, "POST", fileGrantsPath+"/"+id+":approve", approval, &reply); err != nil {
		return empty, err
	}
	a := reply.Grant
	if a.GetGrantId() != id || a.Status != approvedGrant || a.ResourceRef != g.ResourceRef || a.SourceId != g.SourceId ||
		a.ContentId != g.ContentId || a.VisitorDeviceRef != visitor || a.VisitorDeviceAgePub != b.DeviceAgePub ||
		a.HardExp != hardExp {
		return empty, ErrHelperProtocol
	}
	c.mu.Lock()
	c.grants[id] = a
	c.mu.Unlock()
	return grantView(a)
}

func (c *S4Chat) RevokeFileGrant(ctx context.Context, id string) error {
	ctx, done := c.request(ctx)
	defer done()
	c.mu.Lock()
	g := c.grants[id]
	c.mu.Unlock()
	if g == nil {
		return errS3NotFound
	}
	_, key, err := c.publisher(ctx, publisherRef(g.ResourceRef))
	clear(key)
	if err != nil {
		return err
	}
	if err := c.session.client.signed(ctx, "DELETE", fileGrantsPath+"/"+id, nil, &v1.RevokeFileGrantResponse{}); err != nil {
		return err
	}
	c.mu.Lock()
	delete(c.grants, id)
	c.mu.Unlock()
	return nil
}

func (c *S4Chat) RevokeFileSource(ctx context.Context, ref S4SourceRef) error {
	ctx, done := c.request(ctx)
	defer done()
	if !ref.private() || ref == publisherRef(ref.ResourceRef) {
		return errInvalidS3Input
	}
	index, key, err := c.publisher(ctx, publisherRef(ref.ResourceRef))
	clear(key)
	if err != nil {
		return err
	}
	if err := c.session.client.signed(ctx, "DELETE", fileSourcesPath+"/"+ref.SourceID, nil, &v1.RevokeFileSourceResponse{}); err != nil {
		return err
	}
	return c.tombstone(ctx, ref, index.Attachment.Content)
}

func (c *S4Chat) ClosePrivateFile(ctx context.Context, resource string) error {
	ctx, done := c.request(ctx)
	defer done()
	index, key, err := c.publisher(ctx, publisherRef(resource))
	clear(key)
	if err != nil {
		return err
	}
	if err := c.session.client.signed(ctx, "DELETE", privateFilesPath+"/"+resource, nil, &v1.ClosePrivateFileResponse{}); err != nil {
		return err
	}
	c.mu.Lock()
	var refs []S4SourceRef
	for ref := range c.contents {
		if ref.ResourceRef == resource {
			refs = append(refs, ref)
		}
	}
	c.mu.Unlock()
	for _, ref := range refs {
		err = errors.Join(err, c.tombstone(ctx, ref, index.Attachment.Content))
	}
	return err
}
