package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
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

// S4MerkleProof proves one 16 KiB leaf against a file's SHA-256 Merkle root.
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
	if index < 0 || index >= len(t.leaves) {
		return S4MerkleProof{}, errS4InvalidProof
	}
	p := S4MerkleProof{Leaf: append([]byte(nil), t.blocks[index]...), Index: index}
	levelIndex := index
	for level := 0; level < len(t.levels)-1; level++ {
		sibling := levelIndex ^ 1
		if sibling >= len(t.levels[level]) {
			sibling = levelIndex
		}
		p.Siblings = append(p.Siblings, t.levels[level][sibling])
		levelIndex /= 2
	}
	return p, nil
}
func BuildS4MerkleTree(data []byte) (*S4MerkleTree, error) {
	if len(data) == 0 {
		return nil, errors.New("empty ciphertext")
	}
	leaves := make([][32]byte, 0, (len(data)+s4MerkleBlockSize-1)/s4MerkleBlockSize)
	blocks := make([][]byte, 0, cap(leaves))
	for off := 0; off < len(data); off += s4MerkleBlockSize {
		end := min(off+s4MerkleBlockSize, len(data))
		block := append([]byte(nil), data[off:end]...)
		blocks = append(blocks, block)
		leaves = append(leaves, sha256.Sum256(block))
	}
	levels := [][][32]byte{leaves}
	for len(levels[len(levels)-1]) > 1 {
		prev := levels[len(levels)-1]
		next := make([][32]byte, 0, (len(prev)+1)/2)
		for i := 0; i < len(prev); i += 2 {
			right := prev[i]
			if i+1 < len(prev) {
				right = prev[i+1]
			}
			b := make([]byte, 0, 64)
			b = append(b, prev[i][:]...)
			b = append(b, right[:]...)
			next = append(next, sha256.Sum256(b))
		}
		levels = append(levels, next)
	}
	return &S4MerkleTree{leaves: leaves, blocks: blocks, levels: levels}, nil
}
func VerifyS4MerkleProof(root [32]byte, p S4MerkleProof) bool {
	if len(p.Leaf) == 0 || len(p.Siblings) == 0 && p.Index < 0 {
		return false
	}
	current := sha256.Sum256(p.Leaf)
	index := p.Index
	for _, s := range p.Siblings {
		b := make([]byte, 0, 64)
		if index&1 == 0 {
			b = append(b, current[:]...)
			b = append(b, s[:]...)
		} else {
			b = append(b, s[:]...)
			b = append(b, current[:]...)
		}
		current = sha256.Sum256(b)
		index /= 2
	}
	return current == root
}

// EncryptS4Blob writes age-encrypted content with mode 0600. The optional passphrase is for the caller's key-management layer.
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
	password := s4DefaultPassphrase(passphrase)
	recipient, err := age.NewScryptRecipient(password)
	if err != nil {
		return "", err
	}
	w, err := age.Encrypt(f, recipient)
	if err != nil {
		return "", err
	}
	if _, err = io.Copy(w, plaintext); err != nil {
		w.Close()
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
	identity, err := age.NewScryptIdentity(s4DefaultPassphrase(passphrase))
	if err != nil {
		return nil, err
	}
	r, err := age.Decrypt(f, identity)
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
	Now             func() time.Time
}
type S4FileGate struct {
	cfg    S4FileGateConfig
	mu     sync.Mutex
	active map[io.Closer]struct{}
}

func NewS4FileGate(cfg S4FileGateConfig) *S4FileGate {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &S4FileGate{cfg: cfg, active: make(map[io.Closer]struct{})}
}
func (g *S4FileGate) Admit(ctx context.Context, conn io.Closer, token string, nonce, handshakeInfohash []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	permit, err := verifyS4Permit(g.cfg.PermitPublicKey, token)
	if err != nil {
		return err
	}
	if permit.HardExp.Before(g.cfg.Now()) {
		return errors.New("S4 permit expired")
	}
	if len(nonce) != 32 || len(handshakeInfohash) != 20 {
		return errors.New("invalid S4 gate proof")
	}
	want := sha256.Sum256([]byte(permit.ContentID))
	if !bytes.Equal(handshakeInfohash, want[:20]) {
		return errors.New("S4 handshake infohash mismatch")
	}
	g.mu.Lock()
	g.active[conn] = struct{}{}
	g.mu.Unlock()
	return nil
}
func (g *S4FileGate) RevokeAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for c := range g.active {
		_ = c.Close()
		delete(g.active, c)
	}
}
func verifyS4Permit(pub ed25519.PublicKey, token string) (S4Permit, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return S4Permit{}, errors.New("invalid S4 permit")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return S4Permit{}, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !ed25519.Verify(pub, payload, sig) {
		return S4Permit{}, errors.New("invalid S4 permit signature")
	}
	fields := strings.Split(string(payload), "\n")
	if len(fields) != 2 {
		return S4Permit{}, errors.New("invalid S4 permit claims")
	}
	expiry, err := time.Parse(time.RFC3339Nano, fields[1])
	if err != nil || fields[0] == "" {
		return S4Permit{}, errors.New("invalid S4 permit expiry")
	}
	return S4Permit{ContentID: fields[0], HardExp: expiry}, nil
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

func NewS4RevocationSynchronizer(cfg S4RevocationConfig) *S4RevocationSynchronizer {
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = 30 * time.Second
	}
	return &S4RevocationSynchronizer{staleAfter: cfg.StaleAfter, last: time.Now(), active: make(map[string]map[io.Closer]struct{})}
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

var _ = fmt.Sprintf
var _ = v1.S4BlockSize

// S4TorrentClientConfig returns a private, P2P-only configuration. All discovery
// and NAT traversal paths are disabled. Callers supply peers through the file gate.
func S4TorrentClientConfig(dataDir string) torrent.ClientConfig {
	return torrent.ClientConfig{
		DataDir: dataDir, NoDHT: true, DisableTrackers: true, DisablePEX: true,
		DisableUTP: true, DisableTCP: false, NoDefaultPortForwarding: true,
		DialForPeerConns: true, DisableIPv6: true,
	}
}
