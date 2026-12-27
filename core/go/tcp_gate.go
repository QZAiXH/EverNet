package core

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const (
	gateHandshakeTimeout = 5 * time.Second
	gateAllowed          = 1
)

type TCPGate struct {
	state    NetworkRevocations
	keys     *PermitKeys
	resource string
	target   string
	access   *v1.ServiceAccess
	slots    chan struct{}
}

type OverlayGateListener struct {
	listener *net.TCPListener
	mu       sync.Mutex
	users    int
	serving  bool
	closed   bool
}

func ListenOverlayGate() (*OverlayGateListener, error) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	return &OverlayGateListener{listener: listener}, nil
}

func (gate *OverlayGateListener) Close() error {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.users != 0 {
		return errors.New("EasyTier is still using this Gate listener")
	}
	gate.closed = true
	return gate.listener.Close()
}

func (gate *OverlayGateListener) Port() uint16 {
	return uint16(gate.listener.Addr().(*net.TCPAddr).Port)
}

func (gate *OverlayGateListener) retain() bool {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.closed {
		return false
	}
	gate.users++
	return true
}

func (gate *OverlayGateListener) release() {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.users--
}

func NewTCPGate(state NetworkRevocations, keys *PermitKeys, resource, localTarget string) (*TCPGate, error) {
	if state == nil || state == (*RevocationSync)(nil) || keys == nil || !validS2Ref(resource) || !loopbackEndpoint(localTarget) {
		return nil, errors.New("S2 Gate requires revocation state, Permit keys, a service and a loopback TCP target")
	}
	return &TCPGate{state: state, keys: keys, resource: resource, target: localTarget}, nil
}

// NewServiceGate pins the loopback host and published ports. localTarget
// selects the default port for the original single-port TCP proxy.
func NewServiceGate(state NetworkRevocations, keys *PermitKeys, resource, localTarget string, access *v1.ServiceAccess) (*TCPGate, error) {
	gate, err := NewTCPGate(state, keys, resource, localTarget)
	if err != nil {
		return nil, err
	}
	endpoint, _ := netip.ParseAddrPort(localTarget)
	// IsLoopback covers the entire IPv4 /8, including its directed broadcast.
	if endpoint.Addr().Unmap() == netip.AddrFrom4([4]byte{127, 255, 255, 255}) {
		return nil, errors.New("broadcast service target")
	}
	if access.Validate() != nil || !slices.Contains(access.Ports, uint32(endpoint.Port())) {
		return nil, errors.New("invalid service access or default port")
	}
	// Bound simultaneous handshakes and relays across both listeners.
	gate.slots = make(chan struct{}, 128)
	gate.access = &v1.ServiceAccess{Protocol: access.Protocol, Ports: slices.Clone(access.Ports)}
	return gate, nil
}

func loopbackEndpoint(address string) bool {
	endpoint, err := netip.ParseAddrPort(address)
	return err == nil && endpoint.Port() != 0 && endpoint.Addr().IsLoopback()
}

func (gate *TCPGate) ServeOverlay(ctx context.Context, listener *OverlayGateListener, tier *EasyTier) error {
	if listener == nil || listener.listener == nil || listener.listener.Addr().String() == gate.target ||
		tier == nil || !slices.Contains(tier.config.Gates, listener) {
		return errors.New("EasyTier requires a dedicated Gate listener")
	}
	listener.mu.Lock()
	if listener.closed || listener.serving {
		listener.mu.Unlock()
		return errors.New("EasyTier Gate listener is closed or already serving")
	}
	listener.serving = true
	listener.mu.Unlock()
	defer func() {
		listener.mu.Lock()
		defer listener.mu.Unlock()
		listener.serving = false
		listener.listener.SetDeadline(time.Time{})
	}()
	key := tier.gateKey()
	return serveTCP(ctx, listener.listener, func() { listener.listener.SetDeadline(time.Now()) },
		func(ctx context.Context, raw net.Conn) { gate.handle(ctx, raw, nil, key, (&net.Dialer{}).DialContext) })
}

func (gate *TCPGate) ServeDirect(ctx context.Context, listener net.Listener, certificate tls.Certificate) error {
	if _, err := GateTLSFingerprint(certificate); err != nil {
		return err
	}
	config := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}, SessionTicketsDisabled: true}
	defer listener.Close()
	return serveTCP(ctx, listener, func() { listener.Close() },
		func(ctx context.Context, raw net.Conn) {
			gate.handle(ctx, raw, config, nil, (&net.Dialer{}).DialContext)
		})
}

func NewGateCertificate() (tls.Certificate, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial, NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: private}, nil
}

func GateTLSFingerprint(certificate tls.Certificate) (string, error) {
	if len(certificate.Certificate) == 0 {
		return "", errors.New("missing Gate TLS certificate")
	}
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		return "", err
	}
	return s2Digest(leaf.RawSubjectPublicKeyInfo), nil
}

func (gate *TCPGate) handle(ctx context.Context, raw net.Conn, config *tls.Config, overlayKey []byte,
	dialTarget func(context.Context, string, string) (net.Conn, error)) {
	if gate.slots != nil {
		select {
		case gate.slots <- struct{}{}:
			defer func() { <-gate.slots }()
		default:
			return
		}
	}
	deadline := time.Now().Add(gateHandshakeTimeout)
	handshake, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	raw.SetDeadline(deadline)

	conn := raw
	if config != nil {
		direct := tls.Server(raw, config)
		if direct.HandshakeContext(handshake) != nil {
			return
		}
		conn = direct
	}
	nonce := s2Nonce()
	if _, err := conn.Write(nonce[:]); err != nil {
		return
	}
	if overlayKey != nil {
		var visitorNonce [32]byte
		if _, err := io.ReadFull(conn, visitorNonce[:]); err != nil {
			return
		}
		proof := gateOverlayProof(overlayKey, nonce, visitorNonce, gate.state.DeviceRef(), gate.resource)
		if _, err := conn.Write(proof); err != nil {
			return
		}
	}
	var length [2]byte
	if _, err := io.ReadFull(conn, length[:]); err != nil {
		return
	}
	endpoint, _ := netip.ParseAddrPort(gate.target)
	protocol, port := "TCP", endpoint.Port()
	if length == [2]byte{} {
		var selection serviceSelection
		if _, err := io.ReadFull(conn, selection[:]); err != nil || gate.access == nil {
			return
		}
		protocol, port = selection.protocol(), selection.port()
		nonce = selection.challenge(nonce)
		if _, err := io.ReadFull(conn, length[:]); err != nil {
			return
		}
	}
	if gate.access != nil && !gate.access.Allows(protocol, uint32(port)) {
		return
	}
	permit, signature, err := readGateProofBody(conn, length)
	if err != nil {
		return
	}
	claims, err := gate.keys.verify(permit, gate.state.DeviceRef(), gate.resource, time.Now())
	if err != nil || !claims.Access.Allows(protocol, uint32(port)) {
		return
	}
	public, _ := decodeS2Bytes(claims.DevicePub, ed25519.PublicKeySize)
	message := tcpPoPMessage(claims.Aud, claims.ResourceRef, s2Base64(nonce[:]), s2Digest([]byte(permit)))
	if !ed25519.Verify(public, message, signature) {
		return
	}

	lifetime, closeFlow := context.WithDeadline(ctx, time.Unix(claims.HardExp, 0))
	defer closeFlow()
	unsubscribe, err := gate.state.SubscribePermit(handshake, claims, func() {
		closeFlow()
		raw.Close()
	})
	if err != nil {
		return
	}
	defer unsubscribe()
	stopClosingRaw := context.AfterFunc(lifetime, func() { raw.Close() })
	defer stopClosingRaw()
	dial, stopDial := context.WithDeadline(lifetime, deadline)
	defer stopDial()
	address := netip.AddrPortFrom(endpoint.Addr(), port)
	target, err := dialTarget(dial, strings.ToLower(protocol), address.String())
	if err != nil {
		return
	}
	defer target.Close()
	stopClosingTarget := context.AfterFunc(lifetime, func() { target.Close() })
	defer stopClosingTarget()
	if dial.Err() != nil {
		return
	}
	if _, err := conn.Write([]byte{gateAllowed}); err != nil {
		return
	}
	raw.SetDeadline(time.Time{})
	if protocol == "UDP" {
		relayDatagrams(lifetime, conn, target)
		return
	}
	relayTCP(conn, target)
}

func gateOverlayProof(key []byte, providerNonce, visitorNonce [32]byte, audience, resource string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("evernet.s2.easytier-gate.v1\n"))
	mac.Write(providerNonce[:])
	mac.Write(visitorNonce[:])
	mac.Write([]byte(s2Base64([]byte(audience)) + "\n" + s2Base64([]byte(resource)) + "\n"))
	return mac.Sum(nil)
}

func readGateProof(reader io.Reader) (string, []byte, error) {
	var length [2]byte
	if _, err := io.ReadFull(reader, length[:]); err != nil {
		return "", nil, err
	}
	return readGateProofBody(reader, length)
}

func readGateProofBody(reader io.Reader, length [2]byte) (string, []byte, error) {
	size := int(binary.BigEndian.Uint16(length[:]))
	if size == 0 || size > maxPermitBytes {
		return "", nil, errInvalidPermit
	}
	body := make([]byte, size+ed25519.SignatureSize)
	if _, err := io.ReadFull(reader, body); err != nil {
		return "", nil, err
	}
	return string(body[:size]), body[size:], nil
}

func serveTCP(ctx context.Context, listener net.Listener, stopAccept func(), handle func(context.Context, net.Conn)) error {
	ctx, cancel := context.WithCancel(ctx)
	var handlers sync.WaitGroup
	defer handlers.Wait()
	defer cancel()
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(stopped); stopAccept() })
	defer func() {
		if !stop() {
			<-stopped
		}
	}()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		handlers.Go(func() {
			defer conn.Close()
			stopClosing := context.AfterFunc(ctx, func() { conn.Close() })
			defer stopClosing()
			handle(ctx, conn)
		})
	}
}

func relayTCP(first, second net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		copyTCP(first, second)
	}()
	copyTCP(second, first)
	<-done
}

func copyTCP(dst, src net.Conn) {
	if _, err := io.Copy(dst, src); err == nil {
		if writer, ok := dst.(interface{ CloseWrite() error }); ok && writer.CloseWrite() == nil {
			return
		}
	}
	src.Close()
	dst.Close()
}
