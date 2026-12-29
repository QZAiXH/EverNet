package meshtun

import (
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"syscall"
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

func forward(dst io.Writer, src io.Reader, toHost bool) error {
	buf := make([]byte, MTU)
	for {
		n, err := src.Read(buf)
		if toHost && (err == io.EOF || errors.Is(err, syscall.ECONNRESET)) {
			return nil
		}
		if err != nil {
			return err
		}
		if !localPacket(buf[:n], toHost) {
			continue
		}
		count, err := dst.Write(buf[:n])
		// The desktop closes both halves together. Its socket writer may
		// observe the peer shutdown before the reader sees EOF. The same
		// errno from the device is a relay failure.
		if !toHost && (errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)) {
			return nil
		}
		if err != nil {
			return err
		}
		if count != n {
			return io.ErrShortWrite
		}
	}
}

var (
	localHost = netip.MustParseAddr(Host)
	subnet    = netip.MustParsePrefix(Route)
	broadcast = func() netip.Addr {
		addr := subnet.Masked().Addr().As4()
		mask := uint32(0xffffffff) >> subnet.Bits()
		binary.BigEndian.PutUint32(addr[:], binary.BigEndian.Uint32(addr[:])|mask)
		return netip.AddrFrom4(addr)
	}()
)

// Even the authenticated desktop may only inject local TCP/UDP replies.
func localPacket(b []byte, toHost bool) bool {
	if len(b) < 20 || b[0] != 0x45 || int(b[2])<<8|int(b[3]) != len(b) || b[6]&0xbf != 0 || b[7] != 0 || b[9] != 6 && b[9] != 17 {
		return false
	}
	payload := b[20:]
	if b[9] == 17 {
		if len(payload) < 8 || int(binary.BigEndian.Uint16(payload[4:])) != len(payload) {
			return false
		}
	} else if len(payload) < 20 || payload[12]>>4 < 5 || int(payload[12]>>4)*4 > len(payload) {
		return false
	}
	host := netip.AddrFrom4([4]byte(b[12:16]))
	service := netip.AddrFrom4([4]byte(b[16:20]))
	if toHost {
		host, service = service, host
	}
	return host == localHost && subnet.Contains(service) && service != localHost && service != subnet.Addr() && service != broadcast
}
