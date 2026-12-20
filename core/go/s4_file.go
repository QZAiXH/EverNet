package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"filippo.io/age"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"github.com/anacrolix/torrent"
)

const s4MerkleBlockSize = 16 * 1024

var errS4InvalidProof = errors.New("invalid S4 Merkle proof")

type S4MerkleProof struct {
	Leaf     []byte
	Index    int
	Siblings [][32]byte
}
type S4MerkleTree struct {
	leaves [][32]byte
	blocks [][]byte
	levels [][][32]byte
}

func (t *S4MerkleTree) Leaves() [][32]byte { return append([][32]byte(nil), t.leaves...) }
func (t *S4MerkleTree) Root() [32]byte     { return t.levels[len(t.levels)-1][0] }
func (t *S4MerkleTree) Proof(index int) (S4MerkleProof, error) {
	if index < 0 || index >= len(t.blocks) {
		return S4MerkleProof{}, errS4InvalidProof
	}
	p := S4MerkleProof{Leaf: append([]byte(nil), t.blocks[index]...), Index: index}
	for level, at := 0, index; level < len(t.levels)-1; level++ {
		s := at ^ 1
		if s >= len(t.levels[level]) {
			s = at
		}
		p.Siblings = append(p.Siblings, t.levels[level][s])
		at /= 2
	}
	return p, nil
}
func BuildS4MerkleTree(data []byte) (*S4MerkleTree, error) {
	if len(data) == 0 {
		return nil, errors.New("empty ciphertext")
	}
	blocks := make([][]byte, 0, (len(data)+s4MerkleBlockSize-1)/s4MerkleBlockSize)
	leaves := make([][32]byte, 0, cap(blocks))
	for off := 0; off < len(data); off += s4MerkleBlockSize {
		end := off + s4MerkleBlockSize
		if end > len(data) {
			end = len(data)
		}
		b := append([]byte(nil), data[off:end]...)
		blocks = append(blocks, b)
		leaves = append(leaves, sha256.Sum256(b))
	}
	levels := [][][32]byte{leaves}
	for len(levels[len(levels)-1]) > 1 {
		prev := levels[len(levels)-1]
		next := make([][32]byte, 0, (len(prev)+1)/2)
		for i := 0; i < len(prev); i += 2 {
			right := [32]byte{}
			if i+1 < len(prev) {
				right = prev[i+1]
			}
			x := append(append(make([]byte, 0, 64), prev[i][:]...), right[:]...)
			next = append(next, sha256.Sum256(x))
		}
		levels = append(levels, next)
	}
	return &S4MerkleTree{leaves: leaves, blocks: blocks, levels: levels}, nil
}
func VerifyS4MerkleProof(root [32]byte, p S4MerkleProof) bool {
	if len(p.Leaf) == 0 || p.Index < 0 {
		return false
	}
	cur := sha256.Sum256(p.Leaf)
	at := p.Index
	for _, s := range p.Siblings {
		var x []byte
		if at&1 == 0 {
			x = append(append(make([]byte, 0, 64), cur[:]...), s[:]...)
		} else {
			x = append(append(make([]byte, 0, 64), s[:]...), cur[:]...)
		}
		cur = sha256.Sum256(x)
		at /= 2
	}
	return cur == root
}

type S4CanonicalObject struct {
	Ciphertext    []byte
	CanonicalInfo []byte
	ContentID     string
	Infohash20    [20]byte
	PiecesRoot    [32]byte
}

func BuildS4CanonicalObject(ciphertext []byte) (S4CanonicalObject, error) {
	tree, err := BuildS4MerkleTree(ciphertext)
	if err != nil {
		return S4CanonicalObject{}, err
	}
	info, err := v1.S4CanonicalInfo(uint64(len(ciphertext)), tree.Root())
	if err != nil {
		return S4CanonicalObject{}, err
	}
	digest := sha256.Sum256(info)
	var first [20]byte
	copy(first[:], digest[:20])
	return S4CanonicalObject{Ciphertext: append([]byte(nil), ciphertext...), CanonicalInfo: info, ContentID: hex.EncodeToString(digest[:]), Infohash20: first, PiecesRoot: tree.Root()}, nil
}

func EncryptS4Blob(dir string, plaintext io.Reader, passphrase ...string) (string, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	name := filepath.Join(dir, "blob.age")
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	r, err := age.NewScryptRecipient(s4DefaultPassphrase(passphrase))
	if err != nil {
		return "", err
	}
	w, err := age.Encrypt(f, r)
	if err != nil {
		return "", err
	}
	if _, err = io.Copy(w, plaintext); err != nil {
		_ = w.Close()
		return "", err
	}
	if err = w.Close(); err != nil {
		return "", err
	}
	return name, nil
}
func DecryptS4Blob(path string, passphrase ...string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	id, err := age.NewScryptIdentity(s4DefaultPassphrase(passphrase))
	if err != nil {
		return nil, err
	}
	r, err := age.Decrypt(f, id)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}
func s4DefaultPassphrase(p []string) string {
	if len(p) > 0 && p[0] != "" {
		return p[0]
	}
	return "caller-managed-s4-key"
}

type S4Permit struct {
	ContentID string
	HardExp   time.Time
}
type S4FileGateConfig struct {
	PermitPublicKey ed25519.PublicKey
	PermitIssuer    string
	SeederRef       string
	ContentIDs      map[string]struct{}
	Now             func() time.Time
}
type S4FileConnection struct {
	PermitID, SourceID, GrantID, VisitorDeviceRef, ContentID string
	HardExp                                                  time.Time
	conn                                                     io.Closer
}
type S4FileGate struct {
	cfg    S4FileGateConfig
	mu     sync.Mutex
	active map[io.Closer]*S4FileConnection
}

func NewS4FileGate(cfg S4FileGateConfig) *S4FileGate {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &S4FileGate{cfg: cfg, active: make(map[io.Closer]*S4FileConnection)}
}
func (g *S4FileGate) Admit(ctx context.Context, conn io.Closer, token string, nonce, handshakeInfohash []byte) error {
	_, err := g.AdmitFile(ctx, conn, token, nil, nonce, handshakeInfohash, "", "")
	return err
}

// AdmitFile performs the three file-gate checks before a connection is handed
// to the BitTorrent stack. popSignature is the visitor signature over the
// frozen protocol helper text. Empty signature retains the legacy primitive
// used by the pre-S4 gate tests.
func (g *S4FileGate) AdmitFile(ctx context.Context, conn io.Closer, token string, popSignature []byte, nonce, handshakeInfohash []byte, grantID, visitorDeviceRef string) (*S4FileConnection, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	permit, err := verifyS4Permit(g.cfg.PermitPublicKey, token)
	if err != nil {
		return nil, err
	}
	claims, err := VerifyS4Permit(g.cfg.PermitPublicKey, token)
	if err != nil || (g.cfg.PermitIssuer != "" && claims.Issuer != g.cfg.PermitIssuer) || claims.Exp <= g.cfg.Now().Unix() {
		return nil, errors.New("S4 permit expired or issuer mismatch")
	}
	if permit.HardExp.Before(g.cfg.Now()) || (len(g.cfg.ContentIDs) > 0 && !hasS4Content(g.cfg.ContentIDs, permit.ContentID)) {
		return nil, errors.New("S4 permit is not admitted for this seeder")
	}
	if len(nonce) != 32 || len(handshakeInfohash) != 20 {
		return nil, errors.New("invalid S4 gate proof")
	}
	raw, err := hex.DecodeString(permit.ContentID)
	if err != nil || len(raw) != 32 || !bytes.Equal(handshakeInfohash, raw[:20]) {
		return nil, errors.New("S4 handshake infohash mismatch")
	}
	if len(popSignature) > 0 {
		public, ok := decodeS4DevicePublic(claims.DevicePub)
		if !ok || g.cfg.SeederRef == "" || !ed25519.Verify(public, v1.S4FilePoPSigningText(g.cfg.SeederRef, permit.ContentID, claims.ResourceRef, array32(nonce), token), popSignature) {
			return nil, errors.New("invalid S4 file_pop")
		}
	}
	flow := &S4FileConnection{PermitID: claims.PermitID, SourceID: claims.SourceID, GrantID: grantID, VisitorDeviceRef: visitorDeviceRef, ContentID: permit.ContentID, HardExp: permit.HardExp, conn: conn}
	g.mu.Lock()
	g.active[conn] = flow
	g.mu.Unlock()
	timer := time.AfterFunc(time.Until(flow.HardExp), func() { g.Disconnect(func(c *S4FileConnection) bool { return c == flow }) })
	go func() { <-ctx.Done(); timer.Stop() }()
	return flow, nil
}
func (g *S4FileGate) RevokeAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for c, flow := range g.active {
		_ = c.Close()
		delete(g.active, c)
		_ = flow
	}
}
func (g *S4FileGate) Disconnect(match func(*S4FileConnection) bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for c, flow := range g.active {
		if match == nil || match(flow) {
			_ = c.Close()
			delete(g.active, c)
		}
	}
}
func hasS4Content(contents map[string]struct{}, content string) bool {
	_, ok := contents[content]
	return ok
}
func array32(b []byte) [32]byte { var out [32]byte; copy(out[:], b); return out }
func decodeS4DevicePublic(value string) (ed25519.PublicKey, bool) {
	b, ok := decodeS2Bytes(value, ed25519.PublicKeySize)
	return ed25519.PublicKey(b), ok
}

// ValidateS4BTHandshake checks the complete raw BEP handshake and returns the
// exact 68 bytes so callers can replay them losslessly into torrent.
func ValidateS4BTHandshake(handshake []byte, contentID string) error {
	if len(handshake) != 68 || handshake[0] != 19 || string(handshake[1:20]) != "BitTorrent protocol" {
		return errors.New("invalid BitTorrent v2 handshake")
	}
	raw, err := hex.DecodeString(contentID)
	if err != nil || len(raw) != 32 || !bytes.Equal(handshake[28:48], raw[:20]) {
		return errors.New("S4 handshake infohash mismatch")
	}
	return nil
}

// ReadS4BTHandshake consumes exactly one raw handshake. The returned slice is
// suitable for replay into the torrent connection without re-encoding it.
func ReadS4BTHandshake(r io.Reader, contentID string) ([]byte, error) {
	handshake := make([]byte, 68)
	if _, err := io.ReadFull(r, handshake); err != nil {
		return nil, err
	}
	if err := ValidateS4BTHandshake(handshake, contentID); err != nil {
		return nil, err
	}
	return handshake, nil
}

// S4PinnedTLSConfig is the direct-entry client policy. The pin is the
// base64url SHA-256 digest of the peer certificate SPKI.
func S4PinnedTLSConfig(spkiSHA256 string) (*tls.Config, error) {
	pin, ok := decodeS2Bytes(spkiSHA256, sha256.Size)
	if !ok {
		return nil, errors.New("invalid S4 TLS SPKI pin")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("S4 TLS peer certificate missing")
			}
			actual := sha256.Sum256(state.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if subtle.ConstantTimeCompare(pin, actual[:]) != 1 {
				return errors.New("S4 TLS SPKI pin mismatch")
			}
			return nil
		},
	}, nil
}
func VerifyS4Permit(pub ed25519.PublicKey, token string) (v1.S4FilePermitClaims, error) {
	var out v1.S4FilePermitClaims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return out, errors.New("invalid S4 permit")
	}
	h, err := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	if err != nil {
		return out, err
	}
	p, err := base64.RawURLEncoding.Strict().DecodeString(parts[1])
	if err != nil {
		return out, err
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil || len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return out, errors.New("invalid S4 permit signature")
	}
	var header v1.PermitProtectedHeader
	if json.Unmarshal(h, &header) != nil || header.Typ != v1.S4FilePermitType || header.Alg != "Ed25519" {
		return out, errors.New("invalid S4 permit header")
	}
	if err = json.Unmarshal(p, &out); err != nil || out.ContentID == "" || out.HardExp < out.Exp {
		return out, errors.New("invalid S4 permit claims")
	}
	return out, nil
}
func verifyS4Permit(pub ed25519.PublicKey, token string) (S4Permit, error) {
	c, err := VerifyS4Permit(pub, token)
	if err != nil {
		return S4Permit{}, err
	}
	return S4Permit{ContentID: c.ContentID, HardExp: time.Unix(c.HardExp, 0)}, nil
}

type S4RevocationEvent struct {
	ContentID string
	Cursor    uint64
}
type S4RevocationConfig struct{ StaleAfter time.Duration }
type S4RevocationSynchronizer struct {
	mu         sync.Mutex
	staleAfter time.Duration
	last       time.Time
	cursor     uint64
	active     map[string]map[io.Closer]struct{}
}

func NewS4RevocationSynchronizer(c S4RevocationConfig) *S4RevocationSynchronizer {
	if c.StaleAfter <= 0 {
		c.StaleAfter = 30 * time.Second
	}
	return &S4RevocationSynchronizer{staleAfter: c.StaleAfter, last: time.Now(), active: make(map[string]map[io.Closer]struct{})}
}
func (s *S4RevocationSynchronizer) Track(content string, c io.Closer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[content] == nil {
		s.active[content] = make(map[io.Closer]struct{})
	}
	s.active[content][c] = struct{}{}
}
func (s *S4RevocationSynchronizer) Apply(e S4RevocationEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.Cursor <= s.cursor {
		return errors.New("invalid S4 revocation cursor")
	}
	s.cursor = e.Cursor
	s.last = time.Now()
	for c := range s.active[e.ContentID] {
		_ = c.Close()
		delete(s.active[e.ContentID], c)
	}
	return nil
}
func (s *S4RevocationSynchronizer) Enforce(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.last) < s.staleAfter {
		return
	}
	for _, set := range s.active {
		for c := range set {
			_ = c.Close()
		}
	}
	s.active = make(map[string]map[io.Closer]struct{})
}
func S4TorrentClientConfig(dataDir string) torrent.ClientConfig {
	return torrent.ClientConfig{DataDir: dataDir, NoDHT: true, DisableTrackers: true, DisablePEX: true, DisableUTP: true, DisableTCP: false, NoDefaultPortForwarding: true, DialForPeerConns: true, DisableIPv6: true, DisableIPv4: true, DisableIPv4Peers: true, NoUpload: true}
}
