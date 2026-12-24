package v1_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestS4CryptographicVectors(t *testing.T) {
	var vectors struct {
		CanonicalInfo struct {
			Ciphertext string `json:"ciphertext"`
			Info       string `json:"info_b64"`
			Infohash   string `json:"infohash_20_hex"`
		} `json:"canonical_info"`
		Binding  json.RawMessage `json:"file_enc_key_bind"`
		Manifest json.RawMessage `json:"file_manifest"`
		PoP      struct {
			SeederRef   string `json:"seeder_device_ref"`
			ContentID   string `json:"content_id"`
			ResourceRef string `json:"resource_ref"`
			Nonce       string `json:"challenge_nonce"`
			Permit      string `json:"file_permit"`
			SigningText string `json:"signing_text"`
			Signature   string `json:"signature"`
		} `json:"file_pop"`
		IssuerPublicKey string `json:"file_permit_signing_public_key"`
		Permits         []struct {
			ProtectedHeader json.RawMessage `json:"protected_header"`
			Payload         json.RawMessage `json:"payload"`
			Compact         string          `json:"permit"`
		} `json:"file_permits"`
		Envelope struct {
			Plaintext v1.S4KeyEnvelopePayload `json:"plaintext"`
			JSON      string                  `json:"plaintext_json"`
		} `json:"key_envelope"`
	}
	data, err := os.ReadFile("../../../../testdata/s4-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		t.Fatal(err)
	}
	decode := func(value string, length int) []byte {
		t.Helper()
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
		if err != nil || (length >= 0 && len(decoded) != length) || base64.RawURLEncoding.EncodeToString(decoded) != value {
			t.Fatalf("invalid B64 (%d bytes): %q", length, value)
		}
		return decoded
	}
	marshal := func(value any) []byte {
		t.Helper()
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	unmarshal := protojson.UnmarshalOptions{DiscardUnknown: true}
	var content v1.S4FileContent
	if err := unmarshal.Unmarshal(members["canonical_info"], &content); err != nil {
		t.Fatal(err)
	}
	ciphertext := decode(vectors.CanonicalInfo.Ciphertext, int(content.GetCiphertextSize()))
	leaf := sha256.Sum256(ciphertext)
	root := decode(content.GetPiecesRoot(), sha256.Size)
	if len(ciphertext) >= v1.S4BlockSize || !bytes.Equal(root, leaf[:]) || !bytes.Equal(root, decode(content.GetCiphertextSha256(), sha256.Size)) {
		t.Fatal("small object must use the hash of its exact, unpadded bytes")
	}
	info, err := v1.S4CanonicalInfo(content.GetCiphertextSize(), [32]byte(root))
	if err != nil || !bytes.Equal(info, decode(vectors.CanonicalInfo.Info, -1)) {
		t.Fatalf("canonical info differs: %q, %v", info, err)
	}
	if err := content.ValidateCanonicalInfo(); err != nil {
		t.Fatal(err)
	}
	infohash := sha256.Sum256(info)
	if hex.EncodeToString(infohash[:20]) != vectors.CanonicalInfo.Infohash {
		t.Fatal("handshake infohash does not match the first 20 bytes")
	}
	for _, sample := range []struct {
		size   uint64
		length uint32
	}{
		{16 << 20, 256 << 10}, {16<<20 + 1, 1 << 20}, {256 << 20, 1 << 20}, {256<<20 + 1, 4 << 20},
	} {
		if v1.S4PieceLength(sample.size) != sample.length {
			t.Fatalf("wrong piece length at size %d", sample.size)
		}
	}
	content.PieceLength *= 2
	if err := content.ValidateCanonicalInfo(); !v1.IsReasonFileContentInvalid(err) {
		t.Fatalf("inconsistent piece length was accepted: %v", err)
	}
	for _, sample := range []struct{ method, declared, want string }{
		{http.MethodPut, content.GetCiphertextSha256(), content.GetCiphertextSha256()},
		{http.MethodGet, "", "47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU"},
	} {
		if got, err := v1.S4OfflineCacheBodyDigest(sample.method, sample.declared); err != nil || got != sample.want {
			t.Fatalf("%s digest %q, error %v", sample.method, got, err)
		}
	}
	if _, err := v1.S4OfflineCacheBodyDigest(http.MethodPut, content.GetCiphertextSha256()+"="); !v1.IsReasonFileUploadTicketInvalid(err) {
		t.Fatalf("noncanonical signed digest accepted: %v", err)
	}
	verify := func(text []byte, expected, publicKey, signature string) {
		t.Helper()
		key := ed25519.PublicKey(decode(publicKey, ed25519.PublicKeySize))
		sig := decode(signature, ed25519.SignatureSize)
		if string(text) != expected || !ed25519.Verify(key, text, sig) {
			t.Fatal("signature or canonical text differs from the fixture")
		}
		fields := strings.Split(strings.TrimSuffix(expected, "\n"), "\n")
		for index := range fields {
			original := fields[index]
			fields[index] += "x"
			if ed25519.Verify(key, []byte(strings.Join(fields, "\n")+"\n"), sig) {
				t.Fatalf("tampered line %d verified", index+1)
			}
			fields[index] = original
		}
	}
	var binding v1.S4FileEncryptionKeyBinding
	var bindingVector struct {
		Audience        string `json:"aud"`
		MatrixPublicKey string `json:"matrix_public_key"`
		SigningText     string `json:"signing_text"`
	}
	if err := unmarshal.Unmarshal(vectors.Binding, &binding); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(vectors.Binding, &bindingVector); err != nil {
		t.Fatal(err)
	}
	text := v1.S4FileEncryptionKeySigningText(bindingVector.Audience, &binding)
	verify(text, bindingVector.SigningText, bindingVector.MatrixPublicKey, binding.GetMatrixSignature())
	verify(text, bindingVector.SigningText, binding.GetDevicePub(), binding.GetBusinessSignature())

	var manifest v1.S4PrivateFileManifest
	var manifestVector struct {
		SigningText string `json:"signing_text"`
	}
	if err := unmarshal.Unmarshal(vectors.Manifest, &manifest); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(vectors.Manifest, &manifestVector); err != nil {
		t.Fatal(err)
	}
	verify(v1.S4FileManifestSigningText(&manifest), manifestVector.SigningText, manifest.GetOriginDevicePub(), manifest.GetSignature())
	pop := vectors.PoP
	nonce := [32]byte(decode(pop.Nonce, 32))
	verify(v1.S4FilePoPSigningText(pop.SeederRef, pop.ContentID, pop.ResourceRef, nonce, pop.Permit), pop.SigningText, binding.GetDevicePub(), pop.Signature)

	wantPermits := []struct {
		grantID, resourceRef string
	}{
		{grantID: "grant-a", resourceRef: manifest.GetResourceRef()},
		{grantID: "", resourceRef: "chat:source-a"},
	}
	if len(vectors.Permits) != len(wantPermits) || pop.Permit != vectors.Permits[0].Compact {
		t.Fatal("missing private/chat permit samples or mismatched PoP input")
	}
	for index, sample := range vectors.Permits {
		segments := strings.Split(sample.Compact, ".")
		if len(segments) != 3 {
			t.Fatal("expected compact JWS")
		}
		var header v1.PermitProtectedHeader
		var claims v1.S4FilePermitClaims
		if err := json.Unmarshal(decode(segments[0], -1), &header); err != nil {
			t.Fatal(err)
		}
		payload := decode(segments[1], -1)
		if err := json.Unmarshal(payload, &claims); err != nil {
			t.Fatal(err)
		}
		want := wantPermits[index]
		if claims.VisitorDeviceRef != "device-visitor-b" || claims.GrantID != want.grantID {
			t.Fatalf("permit %d identity = (%q, %q), want (device-visitor-b, %q)", index, claims.VisitorDeviceRef, claims.GrantID, want.grantID)
		}
		encodedClaims := marshal(claims)
		if !bytes.Equal(encodedClaims, payload) {
			t.Fatalf("permit %d claims do not reproduce the signed payload", index)
		}
		if !bytes.Equal(marshal(header), marshal(sample.ProtectedHeader)) || !bytes.Equal(encodedClaims, marshal(sample.Payload)) {
			t.Fatal("serialized Permit header or claims differ from the fixture")
		}
		if want.grantID == "" && claims.ResourceRef != "chat:"+claims.SourceID {
			t.Fatal("chat permit resource does not match its source")
		}
		if header.Typ != v1.S4FilePermitType || header.Alg != "Ed25519" || header.Kid == "" ||
			claims.ResourceRef != want.resourceRef || claims.Aud != "file:"+want.resourceRef || claims.Exp > claims.HardExp ||
			claims.ContentID != content.GetContentId() || claims.StateVersion != "9007199254740993" ||
			!ed25519.Verify(decode(vectors.IssuerPublicKey, 32), []byte(strings.Join(segments[:2], ".")), decode(segments[2], 64)) {
			t.Fatal("invalid file Permit fixture")
		}
	}
	if got := marshal(vectors.Envelope.Plaintext); string(got) != vectors.Envelope.JSON ||
		vectors.Envelope.Plaintext.Version != 1 || vectors.Envelope.Plaintext.ResourceRef != manifest.GetResourceRef() ||
		vectors.Envelope.Plaintext.ContentID != content.GetContentId() || vectors.Envelope.Plaintext.VisitorDeviceRef != binding.GetDeviceRef() {
		t.Fatal("grant context JSON differs from the fixture")
	}
}
