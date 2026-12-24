package core

import (
	"context"

	"errors"
	"math"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

const (
	privateFilesPath = "/v1/s4/privateFiles"
	fileSourcesPath  = "/v1/s4/fileSources"
	fileGrantsPath   = "/v1/s4/fileGrants"
)

type S4PrivateFileTarget struct {
	Kind             string `json:"kind"`
	SpaceID          string `json:"space_id,omitempty"`
	VisitorDeviceRef string `json:"visitor_device_ref,omitempty"`
}

type S4PrivateFileCard struct {
	S4SourceRef
	Target          S4PrivateFileTarget `json:"target"`
	Filename        string              `json:"filename"`
	MIMEType        string              `json:"mime_type"`
	PlaintextSize   int64               `json:"plaintext_size"`
	OriginMXID      string              `json:"origin_mxid"`
	OriginDeviceRef string              `json:"-"`
	PublishedAt     int64               `json:"published_at"`
}

type privateAccess struct {
	GrantID, Visitor, Recipient, PermitID, SpaceID string
	RoomID                                         string
	RecordedSeq                                    uint64
}

func privateResource(resource string) bool {
	raw, ok := strings.CutPrefix(resource, "priv:")
	id, err := uuid.Parse(raw)
	return ok && err == nil && id.String() == raw && id != uuid.Nil
}

func (t S4PrivateFileTarget) valid() bool {
	return t.Kind == "space_file" && validS2Ref(t.SpaceID) && t.VisitorDeviceRef == "" ||
		t.Kind == "direct_file" && validS2Ref(t.VisitorDeviceRef) && t.SpaceID == ""
}

func (r S4SourceRef) privateSource() bool {
	return r.private() && r != publisherRef(r.ResourceRef)
}

func privateCard(m *v1.S4PrivateFileManifest, s *v1.S4FileSource) S4PrivateFileCard {
	target := S4PrivateFileTarget{Kind: "direct_file", VisitorDeviceRef: s.GetVisitorDeviceRef()}
	if s.GetSpaceId() != "" {
		target = S4PrivateFileTarget{Kind: "space_file", SpaceID: s.GetSpaceId()}
	}
	return S4PrivateFileCard{
		S4SourceRef: S4SourceRef{m.ResourceRef, s.SourceId}, Target: target, Filename: m.Filename,
		MIMEType: m.MimeType, PlaintextSize: int64(m.PlaintextSize), OriginMXID: m.OriginMxid,
		OriginDeviceRef: m.OriginDeviceRef, PublishedAt: m.PublishedAt,
	}
}

func fileDenial(reason v1.Reason) error {
	return &HTTPError{Kind: HTTPStatus, StatusCode: 403, Reason: reason.String()}
}

func (c *S4Chat) verifiedBinding(ctx context.Context, ref string) (*v1.S4FileEncryptionKeyBinding, string, error) {
	client := c.session.client
	response, err := client.GetDeviceFileEncryptionKey(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	b := response.Binding
	invalid := fileDenial(v1.Reason_REASON_FILE_BINDING_PROOF_INVALID)
	if b == nil || b.DeviceRef != ref || b.BoundAt <= 0 {
		return nil, "", invalid
	}
	proof := S4EncryptionKeyBinding{
		Aud: client.plane.baseURL, DeviceRef: ref, DeviceID: b.DeviceId, MXID: b.Mxid,
		DevicePub: b.DevicePub, DeviceAgePub: b.DeviceAgePub, BoundAt: uint64(b.BoundAt),
		MatrixSignature: b.MatrixSignature, BusinessSignature: b.BusinessSignature,
	}
	var reply struct {
		Verified    bool
		Fingerprint string `json:"master_key_fingerprint"`
	}
	if err := c.file(ctx, "verify_peer_device_binding", proof, &reply); err != nil {
		return nil, "", errors.Join(invalid, err)
	}
	if _, ok := decodeS2Bytes(reply.Fingerprint, 32); !ok || !reply.Verified {
		return nil, "", invalid
	}
	return b, reply.Fingerprint, nil
}

func (c *S4Chat) verifyManifest(ctx context.Context, m *v1.S4PrivateFileManifest) error {
	invalid := fileDenial(v1.Reason_REASON_FILE_MANIFEST_INVALID)
	if !privateResource(m.GetResourceRef()) || !validContentID(m.ContentId) || !validS2Ref(m.OriginDeviceRef) ||
		m.PublishedAt <= 0 || m.CiphertextSize > math.MaxInt64 || m.CiphertextSize <= m.PlaintextSize ||
		m.Filename == "" || len(m.Filename) > 255 || strings.ContainsAny(m.Filename, "/\\") || m.Filename == "." ||
		m.Filename == ".." || m.MimeType == "" || len(m.MimeType) > 255 ||
		strings.IndexFunc(m.Filename+m.MimeType, unicode.IsControl) >= 0 {
		return invalid
	}
	if _, ok := decodeS2Bytes(m.PlaintextSha256, 32); !ok {
		return invalid
	}
	b, fingerprint, err := c.verifiedBinding(ctx, m.OriginDeviceRef)
	if err != nil {
		return err
	}
	if b.Mxid != m.OriginMxid || b.DevicePub != m.OriginDevicePub || fingerprint != m.OriginMasterKeyFingerprint {
		return fileDenial(v1.Reason_REASON_FILE_BINDING_PROOF_INVALID)
	}
	if !validManifestSignature(m) {
		return invalid
	}
	return nil
}

func (c *S4Chat) privatePage(ctx context.Context, path string, q S3PageRequest, out proto.Message) error {
	limit := 50
	if q.Limit != nil {
		limit = *q.Limit
	}
	if limit < 1 || limit > 100 {
		return errInvalidS3Input
	}
	values := url.Values{}
	if q.Cursor != "" {
		values.Set("cursor", q.Cursor)
	}
	for {
		values.Set("limit", strconv.Itoa(limit))
		err := c.session.client.signed(ctx, "GET", s2Query(path, values), nil, out)
		var failure *HTTPError
		if limit == 1 || !errors.As(err, &failure) || failure.Kind != HTTPInvalidResponse || failure.StatusCode != 200 || failure.cause != nil {
			return err
		}
		limit /= 2
	}
}

func (c *S4Chat) ListSpaceFiles(ctx context.Context, space string, q S3PageRequest) (S3Page[S4PrivateFileCard], error) {
	if !validS2Ref(space) {
		return S3Page[S4PrivateFileCard]{}, errInvalidS3Input
	}
	return c.listFiles(ctx, space, q)
}

func (c *S4Chat) ListDirectFiles(ctx context.Context, q S3PageRequest) (S3Page[S4PrivateFileCard], error) {
	return c.listFiles(ctx, "", q)
}

func (c *S4Chat) listFiles(ctx context.Context, space string, q S3PageRequest) (S3Page[S4PrivateFileCard], error) {
	ctx, done := c.request(ctx)
	defer done()
	var empty S3Page[S4PrivateFileCard]
	var files []*v1.S4FileListing
	var next string
	if space == "" {
		var response v1.ListDirectFilesResponse
		if err := c.privatePage(ctx, "/v1/s4/directFiles", q, &response); err != nil {
			return empty, err
		}
		files, next = response.Files, response.NextCursor
	} else {
		var response v1.ListSpaceFilesResponse
		if err := c.privatePage(ctx, "/v1/s4/spaces/"+space+"/files", q, &response); err != nil {
			return empty, err
		}
		files, next = response.Files, response.NextCursor
	}
	page := S3Page[S4PrivateFileCard]{Items: make([]S4PrivateFileCard, 0, len(files))}
	if next != "" {
		page.NextCursor = &next
	}
	for _, entry := range files {
		m, s := entry.GetManifest(), entry.GetSource()
		ref := S4SourceRef{s.GetResourceRef(), s.GetSourceId()}
		if m == nil || !ref.privateSource() || ref.ResourceRef != m.ResourceRef || s.GetSpaceId() != space ||
			space == "" && !validS2Ref(s.GetVisitorDeviceRef()) {
			return empty, fileDenial(v1.Reason_REASON_FILE_MANIFEST_INVALID)
		}
		if err := c.verifyManifest(ctx, m); err != nil {
			return empty, err
		}
		page.Items = append(page.Items, privateCard(m, s))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, card := range page.Items {
		c.listings[card.S4SourceRef] = files[i]
	}
	return page, nil
}
