package verifys2

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func gateRelayKey(network, secret string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = io.WriteString(mac, "evernet.s2.easytier-gate-key.v1\n"+network)
	return mac.Sum(nil)
}

func (path *dataPath) gateDialer(t *testing.T, ctx context.Context) (func(context.Context) (net.Conn, error), func()) {
	t.Helper()
	if path.relay == nil {
		endpoint := path.endpoints.GetDirect()
		client := &tls.Dialer{Config: &tls.Config{
			MinVersion:         tls.VersionTLS13,
			InsecureSkipVerify: true,
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) != 1 ||
					digest(state.PeerCertificates[0].RawSubjectPublicKeyInfo) != endpoint.GetTlsSpkiSha256() {
					return errors.New("unexpected direct Gate TLS key")
				}
				return nil
			},
		}}
		return func(ctx context.Context) (net.Conn, error) {
			return client.DialContext(ctx, "tcp", endpoint.GetGateAddress())
		}, func() {}
	}

	listener := listenTCP(t)
	bind, destination := listener.Addr().String(), path.endpoints.GetEasyTierGateAddress()
	require(t, "reserve a loopback forward for the Gate-only probe", listener.Close())
	require(t, "start Gate-only overlay forward", path.relay.cli(ctx, "port-forward", "add", "tcp", bind, destination))
	release := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := path.relay.cli(ctx, "port-forward", "remove", "tcp", bind, destination); err != nil {
			t.Errorf("remove Gate-only overlay forward: %v", err)
		}
	}
	return func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", bind)
	}, release
}

func (path *dataPath) sendGateProof(t *testing.T, conn net.Conn, signer *deviceSigner, permit, resource string) {
	t.Helper()
	providerNonce := make([]byte, 32)
	_, err := io.ReadFull(conn, providerNonce)
	require(t, "receive Gate challenge", err)
	if path.relay != nil {
		visitorNonce := randomBytes(32)
		_, err := conn.Write(visitorNonce)
		require(t, "send overlay challenge", err)
		response := make([]byte, sha256.Size)
		_, err = io.ReadFull(conn, response)
		require(t, "receive authenticated overlay response", err)
		mac := hmac.New(sha256.New, path.relayKey)
		_, _ = io.WriteString(mac, "evernet.s2.easytier-gate.v1\n")
		_, _ = mac.Write(providerNonce)
		_, _ = mac.Write(visitorNonce)
		_, _ = io.WriteString(mac, text(path.audience)+"\n"+text(resource)+"\n")
		if !hmac.Equal(response, mac.Sum(nil)) {
			t.Fatal("Gate-only probe received an invalid overlay response")
		}
	}
	message := []byte("evernet.s2.tcp-pop.v1\n" + text(path.audience) + "\n" + text(resource) + "\n" +
		encode(providerNonce) + "\n" + digest([]byte(permit)) + "\n")
	if len(permit) == 0 || len(permit) > 65535 {
		t.Fatal("invalid test Permit length")
	}
	frame := binary.BigEndian.AppendUint16(nil, uint16(len(permit)))
	frame = append(frame, permit...)
	frame = append(frame, ed25519.Sign(signer.business, message)...)
	_, err = conn.Write(frame)
	require(t, "send a fresh signed proof for the fixed Permit", err)
}
