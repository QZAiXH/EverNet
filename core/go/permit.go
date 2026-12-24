package core

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const (
	permitType     = "evernet-permit-v1"
	maxPermitBytes = 16 * 1024
)

var (
	errInvalidPermit   = errors.New("invalid S2 Permit")
	permitHeaderFields = []string{"typ", "alg", "kid"}
	permitClaimFields  = []string{"grant_id", "visitor_device_ref", "access", "permit_id", "mxid", "device_id", "device_pub", "resource_ref", "source_id", "issuer", "aud", "exp", "hard_exp", "state_version"}
)

type PermitKeys struct {
	issuer string
	keys   map[string]ed25519.PublicKey
}

func newPermitKeys(response *v1.GetPermitSigningKeysResponse) (*PermitKeys, error) {
	if response.GetIssuer() == "" || len(response.GetKeys()) == 0 {
		return nil, errors.New("missing S2 Permit issuer or keys")
	}
	keys := make(map[string]ed25519.PublicKey)
	for _, key := range response.GetKeys() {
		public, ok := decodeS2Bytes(key.GetPublicKey(), ed25519.PublicKeySize)
		if !ok || key.GetAlg() != "Ed25519" || key.GetKid() == "" || keys[key.GetKid()] != nil {
			return nil, errors.New("invalid S2 Permit signing key")
		}
		keys[key.GetKid()] = public
	}
	return &PermitKeys{issuer: response.GetIssuer(), keys: keys}, nil
}

func (keys *PermitKeys) verify(compact, audience, resource string, now time.Time) (v1.PermitClaims, error) {
	var claims v1.PermitClaims
	if len(compact) > maxPermitBytes {
		return claims, errInvalidPermit
	}
	headerText, rest, found := strings.Cut(compact, ".")
	payloadText, signatureText, signed := strings.Cut(rest, ".")
	if !found || !signed {
		return claims, errInvalidPermit
	}
	headerBytes, headerOK := decodeS2Bytes(headerText, -1)
	payloadBytes, payloadOK := decodeS2Bytes(payloadText, -1)
	signature, signatureOK := decodeS2Bytes(signatureText, ed25519.SignatureSize)
	var header v1.PermitProtectedHeader
	if !headerOK || !payloadOK || !signatureOK ||
		decodePermitObject(headerBytes, &header, permitHeaderFields) != nil ||
		header.Typ != permitType || header.Alg != "Ed25519" {
		return claims, errInvalidPermit
	}
	public := keys.keys[header.Kid]
	if public == nil || !ed25519.Verify(public, []byte(compact[:len(headerText)+1+len(payloadText)]), signature) ||
		decodePermitObject(payloadBytes, &claims, permitClaimFields) != nil {
		return v1.PermitClaims{}, errInvalidPermit
	}
	_, validCursor := parseS2Cursor(claims.StateVersion)
	_, validDevice := decodeS2Bytes(claims.DevicePub, ed25519.PublicKeySize)
	if !validS2Ref(claims.GrantID) || !validS2Ref(claims.VisitorDeviceRef) || claims.Access.Validate() != nil || !validCursor || !validDevice || claims.PermitID == "" || claims.MXID == "" || claims.DeviceID == "" ||
		claims.SourceID == "" || claims.Issuer != keys.issuer || claims.Aud != audience || claims.ResourceRef != resource ||
		claims.Exp <= now.Unix() || claims.Exp > claims.HardExp {
		return v1.PermitClaims{}, errInvalidPermit
	}
	return claims, nil
}

func decodePermitObject(data []byte, target any, fields []string) error {
	if !utf8.Valid(data) {
		return errInvalidPermit
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return errInvalidPermit
	}
	seen := make(map[string]bool, len(fields))
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok || seen[name] || !slices.Contains(fields, name) {
			return errInvalidPermit
		}
		seen[name] = true
		var raw json.RawMessage
		if decoder.Decode(&raw) != nil || bytes.Equal(raw, []byte("null")) || name == "access" && decodePermitObject(raw, &v1.ServiceAccess{}, []string{"protocol", "ports"}) != nil {
			return errInvalidPermit
		}
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') || len(seen) != len(fields) {
		return errInvalidPermit
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errInvalidPermit
	}
	return json.Unmarshal(data, target)
}

func parseS2Cursor(text string) (uint64, bool) {
	cursor, err := strconv.ParseUint(text, 10, 64)
	return cursor, err == nil && strconv.FormatUint(cursor, 10) == text
}

func decodeS2Bytes(text string, size int) ([]byte, bool) {
	data, err := base64.RawURLEncoding.DecodeString(text)
	return data, err == nil && (size < 0 || len(data) == size) && s2Base64(data) == text
}

func s2Base64(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

func s2Digest(data []byte) string {
	hash := sha256.Sum256(data)
	return s2Base64(hash[:])
}

func s2Nonce() [32]byte {
	var nonce [32]byte
	rand.Read(nonce[:])
	return nonce
}

func tcpPoPMessage(audience, resource, nonce, permitHash string) []byte {
	return []byte("evernet.s2.tcp-pop.v1\n" + s2Base64([]byte(audience)) + "\n" +
		s2Base64([]byte(resource)) + "\n" + nonce + "\n" + permitHash + "\n")
}
