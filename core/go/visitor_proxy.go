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
	"sync"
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
	if err != nil || device.GetDeviceRef() != claims.VisitorDeviceRef || claims.GrantID != permit.grant || claims.Access.Protocol == "UDP" || claims.MXID != identity.MXID || claims.DeviceID != identity.DeviceID || claims.DevicePub != identity.DevicePub {
		return "", v1.PermitClaims{}, errInvalidPermit
	}
	permit.compact = compact
	permit.claims = claims
	return compact, permit.claims, nil
}

func (client *S2Client) OpenVisitorProxy(ctx context.Context, resource, grant string, easyTier *EasyTier) (*VisitorProxy, error) {
	discovery, err := client.DiscoverService(ctx, resource, grant)
	if err != nil {
		return nil, err
	}
	audience := discovery.GetService().GetProviderDeviceRef()
	if discovery.GetService().GetResourceRef() != resource || !validS2Ref(audience) {
		return nil, &HTTPError{Kind: HTTPInvalidResponse}
	}
	endpoints := discovery.GetEndpoints()
	var dial func(context.Context) (net.Conn, error)
	var overlayKey []byte
	var releaseForward func() error
	path := "direct"
	keys, err := client.PermitSigningKeys(ctx)
	if err != nil {
		return nil, err
	}
	permit := &visitorPermit{client: client, keys: keys, grant: grant, audience: audience, resource: resource}
	_, claims, err := permit.current(ctx)
	if err != nil {
		return nil, err
	}
	permit.syncer, err = client.StartRevocationSync(ctx, claims.VisitorDeviceRef)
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
	listener, err := (&net.ListenConfig{}).Listen(lifetime, "tcp4", "127.0.0.1:0")
	if err != nil {
		cancel()
		permit.syncer.remove(flow)
		if releaseForward != nil {
			err = errors.Join(err, releaseForward())
		}
		return nil, err
	}
	proxy := &VisitorProxy{address: listener.Addr().String(), path: path, hardExp: hardExp, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(proxy.done)
		defer permit.syncer.remove(flow)
		defer listener.Close()
		defer cancel()
		if releaseForward != nil {
			defer func() {
				proxy.err = errors.Join(proxy.err, releaseForward())
			}()
		}
		proxy.err = serveTCP(lifetime, listener, func() { listener.Close() }, func(ctx context.Context, local net.Conn) {
			proxyVisitorConn(ctx, local, dial, overlayKey, permit)
		})
	}()
	return proxy, nil
}

func proxyVisitorConn(ctx context.Context, local net.Conn, dial func(context.Context) (net.Conn, error),
	overlayKey []byte, permit *visitorPermit) {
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
	if err := proveToGate(handshake, remote, permit.client.rpc, compact, permit.audience, permit.resource, overlayKey); err != nil {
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
