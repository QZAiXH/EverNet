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
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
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

func (t *S4MerkleTree) Root() [32]byte { return t.levels[len(t.levels)-1][0] }

func (t *S4MerkleTree) Proof(index int) (S4MerkleProof, error) {
	if index < 0 || index >= len(t.blocks) {
		return S4MerkleProof{}, errS4InvalidProof
	}
	p := S4MerkleProof{Leaf: append([]byte(nil), t.blocks[index]...), Index: index}
	for level, at := 0, index; level < len(t.levels)-1; level++ {
		s := at ^ 1
		if s >= len(t.levels[level]) {
			p.Siblings = append(p.Siblings, s4Zero(level))
			at /= 2
			continue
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
	return buildS4MerkleTreeFromLeaves(context.Background(), leaves, blocks)
}

// Verification only needs the root and can omit the block copies used by Proof.
func buildS4MerkleTreeFromLeaves(ctx context.Context, leaves [][32]byte, blocks [][]byte) (*S4MerkleTree, error) {
	levels := [][][32]byte{leaves}
	for len(levels[len(levels)-1]) > 1 {
		prev := levels[len(levels)-1]
		next := make([][32]byte, 0, (len(prev)+1)/2)
		for i := 0; i < len(prev); i += 2 {
			if ctx.Err() != nil {
				return nil, context.Cause(ctx)
			}
			right := s4Zero(len(levels) - 1)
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
	return at == 0 && cur == root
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
	BlockStore      S4BlockStore
	Scheduler       *S4GateUploadScheduler
}

type S4FileConnection struct {
	roomID                                                                         string
	recordedSeq                                                                    uint64
	PermitID, SourceID, GrantID, VisitorDeviceRef, ContentID, ResourceRef, SpaceID string
	StateVersion                                                                   uint64
	HardExp                                                                        time.Time
	conn                                                                           io.Closer
	release                                                                        func()
	releaseOnce                                                                    sync.Once
	stopTimer                                                                      func()
	closed                                                                         bool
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
	if cfg.Scheduler == nil {
		cfg.Scheduler = new(S4GateUploadScheduler)
	}
	return &S4FileGate{cfg: cfg}
}

func (g *S4FileGate) AdmitFile(ctx context.Context, conn io.Closer, token string, popSignature, nonce, handshake []byte, grantID, visitorDeviceRef string) (*S4FileConnection, []byte, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	default:
	}
	claims, err := VerifyS4Permit(g.cfg.PermitPublicKey, token)
	if err != nil || g.cfg.PermitIssuer == "" || claims.Issuer == "" || claims.Issuer != g.cfg.PermitIssuer || claims.Aud == "" || claims.Aud != "file:"+claims.ResourceRef || (g.cfg.PermitAudience != "" && claims.Aud != g.cfg.PermitAudience) || claims.Exp <= g.cfg.Now().Unix() {
		return nil, nil, errors.New("S4 permit expired, issuer, or audience mismatch")
	}
	if (grantID != "" && grantID != claims.GrantID) || (visitorDeviceRef != "" && visitorDeviceRef != claims.VisitorDeviceRef) {
		return nil, nil, errors.New("S4 identity mismatch")
	}
	if len(popSignature) != ed25519.SignatureSize || len(nonce) != 32 {
		return nil, nil, errors.New("invalid S4 file_pop")
	}
	public, ok := decodeS4DevicePublic(claims.DevicePub)
	if !ok || g.cfg.SeederRef == "" || !ed25519.Verify(public, v1.S4FilePoPSigningText(g.cfg.SeederRef, claims.ContentID, claims.ResourceRef, array32(nonce), token), popSignature) {
		return nil, nil, errors.New("invalid S4 file_pop")
	}
	if err := ValidateS4ContentID(handshake, claims.ContentID); err != nil {
		return nil, nil, err
	}
	if len(g.cfg.ContentIDs) > 0 && !hasS4Content(g.cfg.ContentIDs, claims.ContentID) || g.cfg.BlockStore != nil && !g.cfg.BlockStore.Has(claims.ContentID) {
		return nil, nil, errS4Content
	}
	stateVersion, ok := parseS2Cursor(claims.StateVersion)
	if !ok {
		return nil, nil, errors.New("invalid S4 state_version")
	}
	flow := &S4FileConnection{ResourceRef: claims.ResourceRef, PermitID: claims.PermitID, SourceID: claims.SourceID, GrantID: claims.GrantID, VisitorDeviceRef: claims.VisitorDeviceRef, ContentID: claims.ContentID, StateVersion: stateVersion, HardExp: time.Unix(claims.HardExp, 0), conn: conn}
	if g.cfg.Synchronizer == nil {
		return nil, nil, errS4RevocationsUnavailable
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

var errS4Content = errors.New("S4 content mismatch or unavailable")

func ValidateS4ContentID(raw []byte, id string) error {
	if len(raw) != 32 || hex.EncodeToString(raw) != id {
		return errS4Content
	}
	return nil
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
	if err != nil || len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return out, errors.New("invalid S4 permit signature")
	}
	var header v1.PermitProtectedHeader
	if json.Unmarshal(h, &header) != nil || header.Typ != v1.S4FilePermitType || header.Alg != "Ed25519" {
		return out, errors.New("invalid S4 permit header")
	}
	if err = json.Unmarshal(p, &out); err != nil || strings.TrimSpace(out.VisitorDeviceRef) == "" || out.ContentID == "" || out.HardExp < out.Exp {
		return out, errors.New("invalid S4 permit claims")
	}
	return out, nil
}

type S4RevocationEvent struct {
	Domain, SourceKind, ResourceRef, SpaceID string
	Reason                                   v1.Reason
	ContentID                                string
	Cursor                                   uint64 `json:"cursor,string"`
	PermitID                                 string
	SourceID                                 string
	GrantID                                  string
	VisitorDeviceRef                         string
}

func (g *S4FileGate) ServeDirect(ctx context.Context, listener net.Listener, certificate tls.Certificate) error {
	if listener == nil || g == nil || g.cfg.BlockStore == nil {
		return errors.New("S4 direct gate requires a block store")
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
	if listener == nil || tier == nil || g == nil || g.cfg.BlockStore == nil || !slices.Contains(tier.config.Gates, listener) {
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

// Revocation must interrupt scheduler waits as well as network I/O.
type s4FlowCloser struct {
	io.Closer
	cancel context.CancelFunc
}

func (c s4FlowCloser) Close() error {
	c.cancel()
	return c.Closer.Close()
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
	var prefix [5]byte
	reject := func(status byte) { conn.Write([]byte{status}) }
	if _, err := io.ReadFull(conn, prefix[:]); err != nil || string(prefix[:4]) != "ENF1" || prefix[4] > 1 {
		reject(1)
		return
	}
	permit, pop, err := readGateProof(conn)
	if err != nil {
		reject(1)
		return
	}
	var id [32]byte
	if _, err = io.ReadFull(conn, id[:]); err != nil {
		reject(2)
		return
	}
	auth, cancel := context.WithDeadline(ctx, deadline)
	service, stop := context.WithCancel(ctx)
	defer stop()
	flow, _, err := g.AdmitFile(auth, s4FlowCloser{raw, stop}, permit, pop, seederNonce[:], id[:], "", "")
	cancel()
	if err != nil {
		switch {
		case errors.Is(err, errS4Content):
			reject(2)
		case errors.Is(err, errS4PermitRevoked), errors.Is(err, errS4RevocationsUnavailable), errors.Is(err, context.DeadlineExceeded):
			reject(3)
		default:
			reject(1)
		}
		return
	}
	defer flow.release()
	store := g.cfg.BlockStore
	hdr := make([]byte, 14)
	if store.IsPartial(flow.ContentID) {
		hdr[1] = 1
	}
	binary.BigEndian.PutUint64(hdr[2:], store.Size(flow.ContentID))
	binary.BigEndian.PutUint32(hdr[10:], s4MerkleBlockSize)
	if _, err = conn.Write(hdr); err != nil {
		return
	}
	_ = raw.SetDeadline(time.Time{})
	g.serveBlocks(service, conn, flow.ContentID, prefix[4] == 1)
}

// age accepts X25519 identities as Bech32 strings. The envelope stores the raw scalar.
func s4Identity(key []byte) (*age.X25519Identity, error) {
	if len(key) != 32 {
		return nil, errors.New("invalid S4 file key")
	}
	return age.ParseX25519Identity(strings.ToUpper(s4Bech32("age-secret-key-", key)))
}

func s4Bech32(hrp string, key []byte) string {
	const alphabet = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	words := base32.NewEncoding(alphabet).WithPadding(base32.NoPadding).EncodeToString(key)
	check := uint32(1)
	step := func(v byte) {
		top := check >> 25
		check = (check&0x1ffffff)<<5 ^ uint32(v)
		for i, g := range []uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3} {
			if top&(1<<i) != 0 {
				check ^= g
			}
		}
	}
	for i := range hrp {
		step(hrp[i] >> 5)
	}
	step(0)
	for i := range hrp {
		step(hrp[i] & 31)
	}
	for i := range words {
		step(byte(strings.IndexByte(alphabet, words[i])))
	}
	for range 6 {
		step(0)
	}
	check ^= 1
	for i := 25; i >= 0; i -= 5 {
		words += string(alphabet[(check>>i)&31])
	}
	return hrp + "1" + words
}

func EncryptS4Content(plain []byte) (ciphertext, key []byte, err error) {
	key = make([]byte, 32)
	if _, err = rand.Read(key); err != nil {
		return nil, nil, err
	}
	id, err := s4Identity(key)
	if err != nil {
		return nil, nil, err
	}
	var out bytes.Buffer
	w, err := age.Encrypt(&out, id.Recipient())
	if err != nil {
		return nil, nil, err
	}
	if _, err = w.Write(plain); err != nil {
		return nil, nil, err
	}
	if err = w.Close(); err != nil {
		return nil, nil, err
	}
	return out.Bytes(), key, nil
}

func DecryptS4Content(ciphertext, key []byte) ([]byte, error) {
	id, err := s4Identity(key)
	if err != nil {
		return nil, err
	}
	r, err := age.Decrypt(bytes.NewReader(ciphertext), id)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func s4Zero(level int) (z [32]byte) {
	for range level {
		z = sha256.Sum256(append(z[:], z[:]...))
	}
	return z
}
