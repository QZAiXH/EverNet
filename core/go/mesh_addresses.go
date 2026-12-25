package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
)

// MeshAddressStore is private to one profile and control-plane origin.
// Reserve atomically claims an unused address, returning true for an
// existing claim by the same source digest and false for a collision.
// Keep claims across logout, revocation, and restart. They convey no access.
type MeshAddressStore interface {
	Reserve(ctx context.Context, ip netip.Addr, owner [sha256.Size]byte) (bool, error)
}

// MeshAddressDirectory stores immutable reservations in a private profile
// directory. Only the main process needs this path.
type MeshAddressDirectory string

func (dir MeshAddressDirectory) Reserve(ctx context.Context, ip netip.Addr, owner [sha256.Size]byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if dir == "" {
		return false, errors.New("mesh profile directory required")
	}
	path := filepath.Join(string(dir), ip.String())
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(string(dir), 0700); err != nil {
			return false, err
		}
		if err := dir.publish(path, owner[:]); err != nil && !errors.Is(err, os.ErrExist) {
			return false, err
		}
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return false, err
	}
	if len(data) != len(owner) {
		return false, errors.New("invalid mesh address reservation")
	}
	return bytes.Equal(data, owner[:]), nil
}

// Publish only a complete record. Link never overwrites a concurrent claim.
func (dir MeshAddressDirectory) publish(path string, owner []byte) error {
	f, err := os.CreateTemp(string(dir), ".claim-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(owner); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}

func reserveMeshIP(ctx context.Context, store MeshAddressStore, source string) (netip.Addr, error) {
	subnet := netip.MustParsePrefix(MeshRoute)
	network := binary.BigEndian.Uint32(subnet.Addr().AsSlice())
	broadcast := network | (^uint32(0) >> subnet.Bits())
	// Network, TUN host and resolver precede the pool. Broadcast ends it.
	first := binary.BigEndian.Uint32(meshDNSIP.Next().AsSlice())
	count := broadcast - first
	digest := sha256.Sum256([]byte(source))
	start := uint32(binary.BigEndian.Uint16(digest[:]))
	for offset := uint32(0); offset < count; offset++ {
		var raw [4]byte
		binary.BigEndian.PutUint32(raw[:], first+(start+offset)%count)
		ip := netip.AddrFrom4(raw)
		ok, err := store.Reserve(ctx, ip, digest)
		if err != nil {
			return netip.Addr{}, err
		}
		if ok {
			return ip, nil
		}
	}
	return netip.Addr{}, errors.New("mesh address pool exhausted")
}
