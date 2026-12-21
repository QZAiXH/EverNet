package core

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type S4BlockStore interface {
	Has(string) bool
	Size(string) uint64
	IsPartial(string) bool
	Bitfield(string) []byte
	ReadBlock(string, uint32) (S4MerkleProof, bool)
	SubscribeHave(string) (<-chan uint32, func())
}

// S4Blocks holds one canonical object. A download stays private until registration.
type S4Blocks struct {
	id, dir      string
	root         [32]byte
	size         uint64
	count        uint32
	mu           sync.RWMutex
	proofs       map[uint32]S4MerkleProof
	subs         map[chan uint32]bool
	shared, full bool
}

func blockCount(size uint64) uint32 {
	return uint32((size + s4MerkleBlockSize - 1) / s4MerkleBlockSize)
}

func OpenS4Blocks(dir string, size uint64, root [32]byte) (*S4Blocks, error) {
	info, err := v1.S4CanonicalInfo(size, root)
	if err != nil || size > uint64(^uint32(0))*s4MerkleBlockSize {
		return nil, errS4Content
	}
	hash := sha256.Sum256(info)
	b := &S4Blocks{id: hex.EncodeToString(hash[:]), size: size, root: root, count: blockCount(size), proofs: make(map[uint32]S4MerkleProof), subs: make(map[chan uint32]bool)}
	if dir == "" {
		return b, nil
	}
	path := filepath.Join(dir, b.id)
	if err = os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		n, err := strconv.ParseUint(e.Name(), 10, 32)
		if err != nil || n >= uint64(b.count) || !e.Type().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(path, e.Name()))
		if err != nil {
			return nil, err
		}
		p := S4MerkleProof{Index: int(n)}
		for range bits.Len32(b.count - 1) {
			if len(raw) < 32 {
				break
			}
			p.Siblings = append(p.Siblings, [32]byte(raw))
			raw = raw[32:]
		}
		p.Leaf = raw
		if err = b.Put(p); err != nil && !errors.Is(err, errS4InvalidProof) {
			return nil, err
		}
	}
	b.dir = path
	return b, nil
}

func NewS4Seed(data []byte) (*S4Blocks, error) {
	tree, err := BuildS4MerkleTree(data)
	if err != nil {
		return nil, err
	}
	b, err := OpenS4Blocks("", uint64(len(data)), tree.Root())
	if err != nil {
		return nil, err
	}
	for i := range tree.blocks {
		p, _ := tree.Proof(i)
		b.proofs[uint32(i)] = p
	}
	b.full, b.shared = true, true
	return b, nil
}

func (b *S4Blocks) ContentID() string { return b.id }

func (b *S4Blocks) Size(id string) uint64 {
	if id != b.id {
		return 0
	}
	return b.size
}

func (b *S4Blocks) Has(id string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.shared && b.id == id && len(b.proofs) > 0
}

func (b *S4Blocks) IsPartial(id string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return id != b.id || !b.full
}

func (b *S4Blocks) Bitfield(id string) []byte {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if id != b.id {
		return nil
	}
	out := make([]byte, (uint64(b.count)+7)/8)
	for i := range b.proofs {
		out[i/8] |= 0x80 >> (i % 8)
	}
	return out
}

func cloneProof(p S4MerkleProof) S4MerkleProof {
	p.Leaf = slices.Clone(p.Leaf)
	p.Siblings = slices.Clone(p.Siblings)
	return p
}

func (b *S4Blocks) ReadBlock(id string, i uint32) (S4MerkleProof, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if id != b.id {
		return S4MerkleProof{}, false
	}
	p, ok := b.proofs[i]
	return cloneProof(p), ok
}

func (b *S4Blocks) SubscribeHave(id string) (<-chan uint32, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Put emits once per previously missing block, even if the reader stalls.
	ch := make(chan uint32, int(b.count)-len(b.proofs))
	if id == b.id {
		b.subs[ch] = true
	} else {
		close(ch)
	}
	return ch, func() { b.mu.Lock(); defer b.mu.Unlock(); delete(b.subs, ch) }
}

func (b *S4Blocks) Put(p S4MerkleProof) error {
	if p.Index < 0 || uint64(p.Index) >= uint64(b.count) || uint64(len(p.Leaf)) != min(uint64(s4MerkleBlockSize), b.size-uint64(p.Index)*s4MerkleBlockSize) || len(p.Siblings) != bits.Len32(b.count-1) || !VerifyS4MerkleProof(b.root, p) {
		return errS4InvalidProof
	}
	i := uint32(p.Index)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.proofs[i]; ok {
		return nil
	}
	if b.dir != "" {
		var raw []byte
		for _, s := range p.Siblings {
			raw = append(raw, s[:]...)
		}
		f, err := os.CreateTemp(b.dir, ".block-")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, err = f.Write(append(raw, p.Leaf...))
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if err = os.Rename(f.Name(), filepath.Join(b.dir, strconv.Itoa(p.Index))); err != nil {
			return err
		}
	}
	b.proofs[i] = cloneProof(p)
	for ch := range b.subs {
		ch <- i
	}
	return nil
}

func (b *S4Blocks) firstVerified() (uint32, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for i := range b.proofs {
		return i, true
	}
	return 0, false
}

func (b *S4Blocks) verified(i uint32) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	_, ok := b.proofs[i]
	return ok
}

func (b *S4Blocks) complete() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.proofs) == int(b.count)
}
