package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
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
	PermitAudience  string
	SeederRef       string
	ContentIDs      map[string]struct{}
	Now             func() time.Time
	Synchronizer    *S4RevocationSynchronizer
	RevocationSync  *S4RevocationSynchronizer
	NewTimer        func(time.Duration) *time.Timer
	SeederTarget    string
}
type S4FileConnection struct {
	PermitID, SourceID, GrantID, VisitorDeviceRef, ContentID string
	StateVersion                                             uint64
	HardExp                                                  time.Time
	conn                                                     io.Closer
	release                                                  func()
	releaseOnce                                              sync.Once
	stopTimer                                                func()
	closed                                                   bool
}
type S4FileGate struct {
	cfg S4FileGateConfig
}

func NewS4FileGate(cfg S4FileGateConfig) *S4FileGate {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Synchronizer == nil {
		cfg.Synchronizer = cfg.RevocationSync
	}
	if cfg.NewTimer == nil {
		cfg.NewTimer = time.NewTimer
	}
	return &S4FileGate{cfg: cfg}
}

// AdmitFile performs the three file-gate checks before a connection is handed
// frozen protocol helper text. The complete raw handshake is returned for
// lossless replay into the torrent stack.
func (g *S4FileGate) AdmitFile(ctx context.Context, conn io.Closer, token string, popSignature, nonce, handshake []byte, grantID, visitorDeviceRef string) (*S4FileConnection, []byte, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	default:
	}
	permit, err := verifyS4Permit(g.cfg.PermitPublicKey, token)
	if err != nil {
		return nil, nil, err
	}
	claims, err := VerifyS4Permit(g.cfg.PermitPublicKey, token)
	if err != nil || g.cfg.PermitIssuer == "" || claims.Issuer == "" || claims.Issuer != g.cfg.PermitIssuer || claims.Aud == "" || claims.Aud != "file:"+claims.ResourceRef || (g.cfg.PermitAudience != "" && claims.Aud != g.cfg.PermitAudience) || claims.Exp <= g.cfg.Now().Unix() {
		return nil, nil, errors.New("S4 permit expired, issuer, or audience mismatch")
	}
	if permit.HardExp.Before(g.cfg.Now()) || (len(g.cfg.ContentIDs) > 0 && !hasS4Content(g.cfg.ContentIDs, permit.ContentID)) {
		return nil, nil, errors.New("S4 permit is not admitted for this seeder")
	}
	if len(popSignature) != ed25519.SignatureSize || len(nonce) != 32 {
		return nil, nil, errors.New("invalid S4 file_pop")
	}
	public, ok := decodeS4DevicePublic(claims.DevicePub)
	if !ok || g.cfg.SeederRef == "" || !ed25519.Verify(public, v1.S4FilePoPSigningText(g.cfg.SeederRef, permit.ContentID, claims.ResourceRef, array32(nonce), token), popSignature) {
		return nil, nil, errors.New("invalid S4 file_pop")
	}
	if err := ValidateS4BTHandshake(handshake, permit.ContentID); err != nil {
		return nil, nil, err
	}
	stateVersion, ok := parseS2Cursor(claims.StateVersion)
	if !ok {
		return nil, nil, errors.New("invalid S4 state_version")
	}
	flow := &S4FileConnection{PermitID: claims.PermitID, SourceID: claims.SourceID, GrantID: grantID, VisitorDeviceRef: visitorDeviceRef, ContentID: permit.ContentID, StateVersion: stateVersion, HardExp: permit.HardExp, conn: conn}
	if g.cfg.Synchronizer == nil {
		return nil, nil, errors.New("S4 revocation synchronizer unavailable")
	}
	release, err := g.cfg.Synchronizer.Admit(ctx, flow)
	if err != nil {
		return nil, nil, err
	}
	flow.release = func() { flow.releaseOnce.Do(release) }
	return flow, append([]byte(nil), handshake...), nil
}
func (g *S4FileGate) RevokeAll() {
	if g.cfg.Synchronizer != nil {
		g.cfg.Synchronizer.FailClosed()
	}
}
func (g *S4FileGate) Disconnect(match func(*S4FileConnection) bool) {
	if g.cfg.Synchronizer != nil {
		g.cfg.Synchronizer.Disconnect(match)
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
	ContentID        string
	Cursor           uint64
	PermitID         string
	SourceID         string
	GrantID          string
	VisitorDeviceRef string
}

func S4TorrentClientConfig(dataDir string) torrent.ClientConfig {
	return S4TorrentClientConfigForRole(dataDir, false)
}

// S4TorrentClientConfigForRole keeps discovery disabled while allowing an
// explicit local seeder to upload encrypted pieces.
func S4TorrentClientConfigForRole(dataDir string, seeder bool) torrent.ClientConfig {
	cfg := torrent.ClientConfig{DataDir: dataDir, NoDHT: true, DisableTrackers: true, DisablePEX: true, DisableUTP: true, DisableTCP: false, NoDefaultPortForwarding: true, DialForPeerConns: true, DisableIPv6: true, DisableIPv4: false, DisableIPv4Peers: false, NoUpload: !seeder}
	return cfg
}

// S4FileGateConfig's SeederTarget is the loopback torrent seeder endpoint.
// The gate is the only network-facing component and relays the validated
// handshake unchanged to that endpoint.
func (g *S4FileGate) ServeDirect(ctx context.Context, listener net.Listener, certificate tls.Certificate) error {
	if listener == nil || g == nil || g.cfg.SeederTarget == "" || !loopbackEndpoint(g.cfg.SeederTarget) {
		return errors.New("S4 direct gate requires a loopback seeder target")
	}
	if _, err := GateTLSFingerprint(certificate); err != nil {
		return err
	}
	config := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}, SessionTicketsDisabled: true}
	defer listener.Close()
	return serveTCP(ctx, listener, func() { _ = listener.Close() }, func(hctx context.Context, raw net.Conn) {
		g.handleNetwork(hctx, raw, config, nil)
	})
}

func (g *S4FileGate) ServeOverlay(ctx context.Context, listener *OverlayGateListener, tier *EasyTier) error {
	if listener == nil || tier == nil || g == nil || g.cfg.SeederTarget == "" || !loopbackEndpoint(g.cfg.SeederTarget) || !slices.Contains(tier.config.Gates, listener) {
		return errors.New("S4 overlay gate requires a dedicated EasyTier listener")
	}
	listener.mu.Lock()
	if listener.closed || listener.serving {
		listener.mu.Unlock()
		return errors.New("EasyTier Gate listener is closed or already serving")
	}
	listener.serving = true
	listener.mu.Unlock()
	defer func() { listener.mu.Lock(); listener.serving = false; listener.mu.Unlock() }()
	return serveTCP(ctx, listener.listener, func() { _ = listener.listener.Close() }, func(hctx context.Context, raw net.Conn) {
		g.handleNetwork(hctx, raw, nil, tier.gateKey())
	})
}

func (g *S4FileGate) handleNetwork(ctx context.Context, raw net.Conn, tlsConfig *tls.Config, overlayKey []byte) {
	deadline := time.Now().Add(gateHandshakeTimeout)
	_ = raw.SetDeadline(deadline)
	conn := raw
	if tlsConfig != nil {
		tlsConn := tls.Server(raw, tlsConfig)
		if tlsConn.HandshakeContext(ctx) != nil {
			return
		}
		conn = tlsConn
	}
	var seederNonce [32]byte
	if _, err := io.ReadFull(rand.Reader, seederNonce[:]); err != nil {
		return
	}
	if _, err := conn.Write(seederNonce[:]); err != nil {
		return
	}
	if overlayKey != nil {
		var visitor [32]byte
		if _, err := io.ReadFull(conn, visitor[:]); err != nil {
			return
		}
		proof := hmac.New(sha256.New, overlayKey)
		proof.Write([]byte("evernet.s4.easytier-file-gate.v1\n"))
		proof.Write(seederNonce[:])
		proof.Write(visitor[:])
		proof.Write([]byte(g.cfg.SeederRef))
		if _, err := conn.Write(proof.Sum(nil)); err != nil {
			return
		}
	}
	permit, pop, err := readGateProof(conn)
	if err != nil {
		return
	}
	handshake := make([]byte, 68)
	if _, err = io.ReadFull(conn, handshake); err != nil {
		return
	}
	flow, replay, err := g.AdmitFile(ctx, raw, permit, pop, seederNonce[:], handshake, "", "")
	if err != nil {
		return
	}
	defer flow.release()
	target, err := (&net.Dialer{}).DialContext(ctx, "tcp", g.cfg.SeederTarget)
	if err != nil {
		return
	}
	defer target.Close()
	if _, err = target.Write(replay); err != nil {
		return
	}
	_ = raw.SetDeadline(time.Time{})
	relayTCP(conn, target)
}
