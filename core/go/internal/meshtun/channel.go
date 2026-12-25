package meshtun

import (
	"encoding/binary"
	"errors"
	"io"
)

const (
	Route  = "100.118.0.0/16"
	Host   = "100.118.0.1"
	DNS    = "100.118.0.2"
	Domain = "evernet.internal"
	MTU    = 65535
)

var (
	ErrCancelled = errors.New("mesh_elevation_cancelled")
	ErrDenied    = errors.New("mesh_permission_denied")
	ErrDevice    = errors.New("mesh_device_unavailable")
	ErrInstall   = errors.New("mesh_helper_untrusted_or_missing")
	ErrSetup     = errors.New("mesh_setup_failed")
	ErrBusy      = errors.New("mesh_already_active")
)

// The stack uses a single writer and a single reader on a full duplex stream.
type packets struct{ io.ReadWriteCloser }

func (p packets) Read(buf []byte) (int, error) {
	var header [2]byte
	if _, err := io.ReadFull(p.ReadWriteCloser, header[:]); err != nil {
		return 0, err
	}
	size := int(binary.BigEndian.Uint16(header[:]))
	if size < 20 || size > len(buf) {
		return 0, ErrSetup
	}
	n, err := io.ReadFull(p.ReadWriteCloser, buf[:size])
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (p packets) Write(buf []byte) (int, error) {
	if len(buf) < 20 || len(buf) > MTU {
		return 0, ErrSetup
	}
	var header [2]byte
	binary.BigEndian.PutUint16(header[:], uint16(len(buf)))
	if _, err := p.ReadWriteCloser.Write(header[:]); err != nil {
		return 0, err
	}
	return p.ReadWriteCloser.Write(buf)
}
