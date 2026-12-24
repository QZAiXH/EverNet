package v1

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
)

const (
	S4FilePermitType = "evernet-file-permit-v1"
	S4BlockSize      = 16 * 1024
)

type S4FilePermitClaims struct {
	PermitID         string `json:"permit_id"`
	MXID             string `json:"mxid"`
	DeviceID         string `json:"device_id"`
	DevicePub        string `json:"device_pub"`
	VisitorDeviceRef string `json:"visitor_device_ref"`
	GrantID          string `json:"grant_id,omitempty"`
	ResourceRef      string `json:"resource_ref"`
	ContentID        string `json:"content_id"`
	SourceID         string `json:"source_id"`
	Issuer           string `json:"issuer"`
	Aud              string `json:"aud"`
	Exp              int64  `json:"exp"`
	HardExp          int64  `json:"hard_exp"`
	StateVersion     string `json:"state_version"`
}

type S4KeyEnvelopePayload struct {
	Version             int    `json:"v"`
	GrantID             string `json:"grant_id"`
	SourceID            string `json:"source_id"`
	ResourceRef         string `json:"resource_ref"`
	ContentID           string `json:"content_id"`
	VisitorDeviceRef    string `json:"visitor_device_ref"`
	VisitorDeviceAgePub string `json:"visitor_device_age_pub"`
	FileKey             string `json:"file_key"`
}

func S4PieceLength(ciphertextSize uint64) uint32 {
	switch {
	case ciphertextSize <= 16<<20:
		return 256 << 10
	case ciphertextSize <= 256<<20:
		return 1 << 20
	default:
		return 4 << 20
	}
}

// S4CanonicalInfo bencodes the sole, non-empty file using the pure BEP 52 v2
// file tree. The pieces root is embedded as raw bytes, independent of filename.
func S4CanonicalInfo(ciphertextSize uint64, piecesRoot [32]byte) ([]byte, error) {
	if ciphertextSize == 0 {
		return nil, ErrorReasonFileContentInvalid("empty ciphertext")
	}
	info := []byte("d9:file treed8:blob.aged0:d6:lengthi")
	info = strconv.AppendUint(info, ciphertextSize, 10)
	info = append(info, "e11:pieces root32:"...)
	info = append(info, piecesRoot[:]...)
	info = append(info, "eee12:meta versioni2e4:name8:blob.age12:piece lengthi"...)
	info = strconv.AppendUint(info, uint64(S4PieceLength(ciphertextSize)), 10)
	return append(info, 'e', 'e'), nil
}

func (content *S4FileContent) ValidateCanonicalInfo() error {
	root, ok := s4DecodeB64(content.GetPiecesRoot(), sha256.Size)
	if !ok || content.GetPieceLength() != S4PieceLength(content.GetCiphertextSize()) {
		return ErrorReasonFileContentInvalid("invalid pieces_root or piece_length")
	}
	if _, ok := s4DecodeB64(content.GetCiphertextSha256(), sha256.Size); !ok {
		return ErrorReasonFileContentInvalid("invalid ciphertext_sha256")
	}
	info, err := S4CanonicalInfo(content.GetCiphertextSize(), [32]byte(root))
	if err != nil {
		return err
	}
	digest := sha256.Sum256(info)
	if hex.EncodeToString(digest[:]) != content.GetContentId() {
		return ErrorReasonFileContentInvalid("content_id does not match canonical info")
	}
	return nil
}

// S4OfflineCacheBodyDigest supplies the digest line of the existing EverNet-S2
// proof. For PUT, the caller obtains the digest from the authenticated ticket
// claims, then verifies it against the actual streamed ciphertext separately.
func S4OfflineCacheBodyDigest(method, declaredSHA256 string) (string, error) {
	switch method {
	case http.MethodPut:
		if _, ok := s4DecodeB64(declaredSHA256, sha256.Size); !ok {
			return "", ErrorReasonFileUploadTicketInvalid("invalid declared ciphertext digest")
		}
		return declaredSHA256, nil
	case http.MethodGet:
		return s4Digest(nil), nil
	default:
		return "", ErrorReasonInvalidRequest("invalid offline cache method")
	}
}

// S4FileEncryptionKeySigningText is shared by the Matrix and business Ed25519 signatures.
// The device public key arguments on the wire already carry B64 of the raw keys.
func S4FileEncryptionKeySigningText(audience string, binding *S4FileEncryptionKeyBinding) []byte {
	return s4SigningLines("evernet.s4.file-enc-key.v1", s4Text(audience),
		s4Text(binding.GetMxid()), s4Text(binding.GetDeviceId()), s4Text(binding.GetDeviceRef()),
		binding.GetDevicePub(), binding.GetDeviceAgePub(), strconv.FormatInt(binding.GetBoundAt(), 10))
}

func S4FileManifestSigningText(manifest *S4PrivateFileManifest) []byte {
	return s4SigningLines("evernet.s4.file-manifest.v1", s4Text(manifest.GetResourceRef()),
		s4Text(manifest.GetContentId()), manifest.GetPlaintextSha256(),
		strconv.FormatUint(manifest.GetPlaintextSize(), 10), strconv.FormatUint(manifest.GetCiphertextSize(), 10),
		s4Text(manifest.GetFilename()), s4Text(manifest.GetMimeType()), s4Text(manifest.GetOriginMxid()),
		s4Text(manifest.GetOriginDeviceRef()), manifest.GetOriginMasterKeyFingerprint(),
		strconv.FormatInt(manifest.GetPublishedAt(), 10))
}

func S4FilePoPSigningText(seederRef, contentID, resourceRef string, nonce [32]byte, permit string) []byte {
	return s4SigningLines("evernet.s4.file-pop.v1", s4Text(seederRef), s4Text(contentID), s4Text(resourceRef),
		base64.RawURLEncoding.EncodeToString(nonce[:]), s4Digest([]byte(permit)))
}

func s4Text(value string) string { return base64.RawURLEncoding.EncodeToString([]byte(value)) }

func s4Digest(data []byte) string {
	digest := sha256.Sum256(data)
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func s4DecodeB64(value string, size int) ([]byte, bool) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return decoded, err == nil && len(decoded) == size && base64.RawURLEncoding.EncodeToString(decoded) == value
}

func s4SigningLines(lines ...string) []byte { return []byte(strings.Join(lines, "\n") + "\n") }
