package core

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type VisitorProxy struct {
	address string
	path    string
	hardExp time.Time
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
}

func (proxy *VisitorProxy) Address() string    { return proxy.address }
func (proxy *VisitorProxy) Path() string       { return proxy.path }
func (proxy *VisitorProxy) HardExp() time.Time { return proxy.hardExp }

func (proxy *VisitorProxy) Closed() bool {
	select {
	case <-proxy.done:
		return true
	default:
		return false
	}
}

func (proxy *VisitorProxy) Close() error {
	proxy.cancel()
	<-proxy.done
	return proxy.err
}

type visitorPermit struct {
	syncer   *RevocationSync
	client   *S2Client
	keys     *PermitKeys
	grant    string
	audience string
	resource string

	mu      sync.Mutex
	compact string
	claims  v1.PermitClaims
}

func (permit *visitorPermit) current(ctx context.Context) (string, v1.PermitClaims, error) {
	if permit.client.AdmissionPaused != nil && permit.client.AdmissionPaused() {
		return "", v1.PermitClaims{}, errRevocationsUnavailable
	}
	permit.mu.Lock()
	defer permit.mu.Unlock()
	now := time.Now()
	if permit.claims.HardExp != 0 && now.Unix() >= permit.claims.HardExp {
		return "", v1.PermitClaims{}, errInvalidPermit
	}
	if now.Unix() < permit.claims.Exp {
		return permit.compact, permit.claims, nil
	}
	compact, err := permit.client.IssuePermit(ctx, permit.grant)
	if err != nil {
		return "", v1.PermitClaims{}, err
	}
	claims, err := permit.keys.verify(compact, permit.audience, permit.resource, time.Now())
	if err != nil || (permit.claims.HardExp != 0 && claims.HardExp != permit.claims.HardExp) {
		return "", v1.PermitClaims{}, errInvalidPermit
	}
	identity, err := currentBusinessIdentity(ctx, permit.client.rpc)
	if err != nil {
		return "", v1.PermitClaims{}, err
	}
	device, err := permit.client.registeredDevice(ctx, claims.VisitorDeviceRef)
	if err != nil || device.GetDeviceRef() != claims.VisitorDeviceRef || claims.GrantID != permit.grant || claims.MXID != identity.MXID || claims.DeviceID != identity.DeviceID || claims.DevicePub != identity.DevicePub {
		return "", v1.PermitClaims{}, errInvalidPermit
	}
	permit.compact = compact
	permit.claims = claims
	return compact, permit.claims, nil
}

type visitorRoute struct {
	permit     *visitorPermit
	dial       func(context.Context) (net.Conn, error)
	overlayKey []byte
	path       string
	lifetime   context.Context
	cancel     context.CancelFunc
	release    func() error
}

func (client *S2Client) visitorAccess(ctx context.Context, resource, grant string) (*visitorPermit, *v1.ServiceEndpoints, error) {
	discovery, err := client.DiscoverService(ctx, resource, grant)
	if err != nil {
		return nil, nil, err
	}
	audience := discovery.GetService().GetProviderDeviceRef()
	if discovery.GetService().GetResourceRef() != resource || !validS2Ref(audience) {
		return nil, nil, &HTTPError{Kind: HTTPInvalidResponse}
	}
	keys, err := client.PermitSigningKeys(ctx)
	if err != nil {
		return nil, nil, err
	}
	permit := &visitorPermit{client: client, keys: keys, grant: grant, audience: audience, resource: resource}
	_, _, err = permit.current(ctx)
	if err != nil {
		return nil, nil, err
	}
	return permit, discovery.GetEndpoints(), nil
}

func (client *S2Client) openVisitorRoute(ctx context.Context, resource, grant string, easyTier *EasyTier, selection serviceSelection) (*visitorRoute, error) {
	permit, endpoints, err := client.visitorAccess(ctx, resource, grant)
	if err != nil {
		return nil, err
	}
	claims := permit.claims
	var dial func(context.Context) (net.Conn, error)
	var overlayKey []byte
	var releaseForward func() error
	path := "direct"
	subscriptionCtx := ctx
	if selection == (serviceSelection{}) {
		if claims.Access.Protocol == "UDP" {
			return nil, errInvalidPermit
		}
	} else {
		if !claims.Access.Allows(selection.protocol(), uint32(selection.port())) {
			return nil, errInvalidPermit
		}

		// A mesh flow may be the first user of the shared feed. Device
		// invalidation and S2Client.Close own its lifetime across flows.
		subscriptionCtx = context.WithoutCancel(ctx)
	}
	permit.syncer, err = client.startRevocationSync(ctx, subscriptionCtx, claims.VisitorDeviceRef)
	if err != nil {
		return nil, err
	}
	wait, stop := context.WithTimeout(ctx, client.plane.timeout)
	defer stop()
	if err = permit.syncer.awaitProof(wait); err != nil {
		return nil, err
	}
	if easyTier == nil {
		direct := endpoints.GetDirect()
		config, err := pinnedGateTLS(direct.GetTlsSpkiSha256())
		if err != nil {
			return nil, err
		}
		address := direct.GetGateAddress()
		host, port, err := net.SplitHostPort(address)
		if err != nil || host == "" || port == "" {
			return nil, errors.New("invalid S2 direct Gate address")
		}
		dial = func(ctx context.Context) (net.Conn, error) {
			return (&tls.Dialer{Config: config}).DialContext(ctx, "tcp", address)
		}
	} else {
		path = "easytier"
		address, err := overlayAddress(endpoints.GetEasyTierGateAddress())
		if err != nil {
			return nil, err
		}
		bind, release, err := easyTier.forwardGate(ctx, address)
		if err != nil {
			return nil, err
		}
		releaseForward = release
		dial = func(ctx context.Context) (net.Conn, error) { return easyTier.dialGate(ctx, address, bind) }
		overlayKey = easyTier.gateKey()
	}
	hardExp := time.Unix(claims.HardExp, 0)
	lifetime, cancel := context.WithDeadline(ctx, hardExp)
	flow := &gateFlow{cancel: cancel}
	if err := permit.syncer.admit(ctx, claims, flow); err != nil {
		cancel()
		if releaseForward != nil {
			err = errors.Join(err, releaseForward())
		}
		return nil, err
	}

	release := func() error {
		cancel()
		permit.syncer.remove(flow)
		if releaseForward != nil {
			return releaseForward()
		}
		return nil
	}
	return &visitorRoute{permit: permit, dial: dial, overlayKey: overlayKey, path: path, lifetime: lifetime, cancel: cancel, release: release}, nil
}

func (client *S2Client) OpenVisitorProxy(ctx context.Context, resource, grant string, easyTier *EasyTier) (*VisitorProxy, error) {
	return client.openVisitorProxy(ctx, resource, grant, easyTier, serviceSelection{})
}

// OpenVisitorProxyForPort binds the selected TCP port into each proof, including
// when an approval excludes the publisher's default loopback target.
func (client *S2Client) OpenVisitorProxyForPort(ctx context.Context, resource, grant string, easyTier *EasyTier, port uint16) (*VisitorProxy, error) {
	selection := serviceSelection{6}
	binary.BigEndian.PutUint16(selection[1:], port)
	return client.openVisitorProxy(ctx, resource, grant, easyTier, selection)
}

func (client *S2Client) openVisitorProxy(ctx context.Context, resource, grant string, easyTier *EasyTier, selection serviceSelection) (*VisitorProxy, error) {
	route, err := client.openVisitorRoute(ctx, resource, grant, easyTier, selection)
	if err != nil {
		return nil, err
	}
	lifetime := route.lifetime

	listener, err := (&net.ListenConfig{}).Listen(lifetime, "tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, errors.Join(err, route.release())
	}
	proxy := &VisitorProxy{address: listener.Addr().String(), path: route.path, hardExp: time.Unix(route.permit.claims.HardExp, 0), cancel: route.cancel, done: make(chan struct{})}
	go func() {
		defer close(proxy.done)
		defer listener.Close()
		defer func() { proxy.err = errors.Join(proxy.err, route.release()) }()
		proxy.err = serveTCP(lifetime, listener, func() { listener.Close() }, func(ctx context.Context, local net.Conn) {
			proxyVisitorConn(ctx, local, route.dial, route.overlayKey, route.permit, selection)
		})
	}()
	return proxy, nil
}

func proxyVisitorConn(ctx context.Context, local net.Conn, dial func(context.Context) (net.Conn, error),
	overlayKey []byte, permit *visitorPermit, selection serviceSelection) {
	deadline := time.Now().Add(gateHandshakeTimeout)
	handshake, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	compact, claims, err := permit.current(handshake)
	if err != nil {
		return
	}
	flow := &gateFlow{cancel: func() { local.Close() }}
	if permit.syncer.admit(handshake, claims, flow) != nil {
		return
	}
	defer permit.syncer.remove(flow)
	remote, err := dial(handshake)
	if err != nil {
		return
	}
	defer remote.Close()
	stopClosing := context.AfterFunc(ctx, func() { remote.SetDeadline(time.Now()); remote.Close() })
	defer stopClosing()
	remote.SetDeadline(deadline)
	if err := proveService(handshake, remote, permit.client.rpc, compact, permit.audience, permit.resource, overlayKey, selection); err != nil {
		return
	}
	remote.SetDeadline(time.Time{})
	relayTCP(local, remote)
}

func pinnedGateTLS(fingerprint string) (*tls.Config, error) {
	pin, ok := decodeS2Bytes(fingerprint, 32)
	if !ok {
		return nil, errors.New("invalid S2 Gate TLS fingerprint")
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) != 0 {
				actual := sha256.Sum256(state.PeerCertificates[0].RawSubjectPublicKeyInfo)
				if subtle.ConstantTimeCompare(pin, actual[:]) == 1 {
					return nil
				}
			}
			return errors.New("S2 Gate TLS public key mismatch")
		},
	}, nil
}

func proveToGate(ctx context.Context, conn net.Conn, rpc BusinessRPC, compact, audience, resource string, overlayKey []byte) error {
	return proveService(ctx, conn, rpc, compact, audience, resource, overlayKey, serviceSelection{})
}

func proveService(ctx context.Context, conn net.Conn, rpc BusinessRPC, compact, audience, resource string, overlayKey []byte, selection serviceSelection) error {
	var nonce [32]byte
	if _, err := io.ReadFull(conn, nonce[:]); err != nil {
		return err
	}
	if overlayKey != nil {
		visitorNonce := s2Nonce()
		if _, err := conn.Write(visitorNonce[:]); err != nil {
			return err
		}
		var actual [sha256.Size]byte
		if _, err := io.ReadFull(conn, actual[:]); err != nil {
			return err
		}
		expected := gateOverlayProof(overlayKey, nonce, visitorNonce, audience, resource)
		if !hmac.Equal(expected, actual[:]) {
			return errors.New("S2 EasyTier Gate authentication failed")
		}
	}
	if selection != (serviceSelection{}) {
		if _, err := conn.Write(append([]byte{0, 0}, selection[:]...)); err != nil {
			return err
		}
		nonce = selection.challenge(nonce)
	}
	signature, err := signBusiness(ctx, rpc, tcpProofRequest{
		Purpose: "tcp_pop", Audience: audience, ResourceRef: resource,
		ChallengeNonce: s2Base64(nonce[:]), PermitSHA256: s2Digest([]byte(compact)),
	})
	if err != nil {
		return err
	}
	rawSignature, _ := decodeS2Bytes(signature, ed25519.SignatureSize)
	if err := writeGateProof(conn, compact, rawSignature); err != nil {
		return err
	}
	var status [1]byte
	if _, err := io.ReadFull(conn, status[:]); err != nil {
		return err
	}
	if status[0] != gateAllowed {
		return errInvalidPermit
	}
	return nil
}

func writeGateProof(writer io.Writer, compact string, signature []byte) error {
	if len(compact) == 0 || len(compact) > maxPermitBytes {
		return errInvalidPermit
	}
	frame := make([]byte, 2, 2+len(compact)+len(signature))
	binary.BigEndian.PutUint16(frame, uint16(len(compact)))
	frame = append(frame, compact...)
	frame = append(frame, signature...)
	_, err := writer.Write(frame)
	return err
}

// DialVisitorService opens one mesh flow to an approved TCP or UDP port.
// ctx governs the flow lifetime. Each UDP Read or Write carries one packet.
// Close the connection when the local flow ends.
func (client *S2Client) DialVisitorService(ctx context.Context, resource, grant, protocol string, port uint16, tier *EasyTier) (net.Conn, error) {
	return client.dialVisitorService(ctx, resource, grant, protocol, port, tier, nil)
}

func (client *S2Client) dialVisitorService(ctx context.Context, resource, grant, protocol string, port uint16, tier *EasyTier, binding *v1.PermitClaims) (net.Conn, error) {
	var selection serviceSelection
	switch protocol {
	case "TCP":
		selection[0] = 6
	case "UDP":
		selection[0] = 17
	default:
		return nil, errInvalidPermit
	}
	binary.BigEndian.PutUint16(selection[1:], port)
	route, err := client.openVisitorRoute(ctx, resource, grant, tier, selection)
	if err != nil {
		return nil, err
	}
	if binding != nil {
		claims := route.permit.claims
		if claims.SourceID != binding.SourceID || claims.Aud != binding.Aud || claims.VisitorDeviceRef != binding.VisitorDeviceRef || claims.HardExp != binding.HardExp {
			return nil, errors.Join(errInvalidPermit, route.release())
		}
	}
	handshake, cancel := context.WithTimeout(route.lifetime, gateHandshakeTimeout)
	defer cancel()
	remote, err := route.dial(handshake)
	if err != nil {
		return nil, errors.Join(err, route.release())
	}
	conn := &visitorConn{Conn: remote, ctx: route.lifetime}
	conn.close = sync.OnceValue(func() error {
		remote.SetDeadline(time.Now())
		// Filter expected mesh socket teardown before joining the independent
		// forward release result. A closed socket can coincide with a failed release.
		err := remote.Close()
		if binding != nil && (errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrDeadlineExceeded) ||
			errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)) {
			err = nil
		}
		return errors.Join(err, route.release())
	})
	context.AfterFunc(route.lifetime, func() { conn.Close() })
	deadline, _ := handshake.Deadline()
	if err := remote.SetDeadline(deadline); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	permit := route.permit
	if err := proveService(handshake, remote, client.rpc, permit.compact, permit.audience, resource, route.overlayKey, selection); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	if err := handshake.Err(); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	if err := remote.SetDeadline(time.Time{}); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	if protocol == "UDP" {
		return &datagramConn{Conn: conn}, nil
	}
	return conn, nil
}

type visitorConn struct {
	net.Conn
	ctx   context.Context
	close func() error
}

func (c *visitorConn) Close() error { return c.close() }

func (c *visitorConn) Read(p []byte) (int, error) {
	if c.ctx.Err() != nil {
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Read(p)
	if c.ctx.Err() != nil {
		return 0, net.ErrClosed
	}
	return n, err
}

func (c *visitorConn) Write(p []byte) (int, error) {
	if c.ctx.Err() != nil {
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

// CloseWrite propagates TCP EOF through TLS or the overlay while keeping
// the authenticated read side alive for a final response.
func (c *visitorConn) CloseWrite() error {
	if c.ctx.Err() != nil {
		return net.ErrClosed
	}
	writer, ok := c.Conn.(interface{ CloseWrite() error })
	if !ok {
		return errors.ErrUnsupported
	}
	return writer.CloseWrite()
}
