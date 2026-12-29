package bootstrap

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type S2PublishInput struct {
	Access      *v1.ServiceAccess `json:"access,omitempty"`
	Name        string            `json:"name"`
	LocalTarget string            `json:"localTarget"`
}

type S2NetworkStatus struct {
	State    string  `json:"state"`
	RelayURL *string `json:"relayUrl"`
	Reason   string  `json:"reason,omitempty"`
}

type S2ServiceConnection struct {
	GrantID      string `json:"grantId"`
	ResourceRef  string `json:"resourceRef"`
	LocalAddress string `json:"localAddress"`
	Path         string `json:"path"`
	HardExp      string `json:"hardExp"`
}

type publishedGate struct {
	runtime     *core.TCPGate
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
	overlay     *core.OverlayGateListener
	virtualIP   netip.Addr
	tier        *core.EasyTier
	stopOverlay func()
}

type s2ServiceWithdrawal struct {
	cache     string
	client    *core.S2Client
	deviceRef string
	resources []string
}

func (session *s2Session) serviceWithdrawal() *s2ServiceWithdrawal {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.ctx.Err() != nil || session.registration.State != "registered" ||
		len(session.gates)+len(session.closing) == 0 {
		return nil
	}
	resources := make([]string, 0, len(session.gates)+len(session.closing))
	for resource := range session.closing {
		resources = append(resources, resource)
	}
	for resource := range session.gates {
		if _, closing := session.closing[resource]; !closing {
			resources = append(resources, resource)
		}
	}
	return &s2ServiceWithdrawal{cache: session.fileCacheDir, client: session.client, deviceRef: session.registration.DeviceRef, resources: resources}
}

func (gate *publishedGate) close() {
	gate.cancel()
	<-gate.done
	gate.closeOverlay()
	if gate.overlay != nil {
		_ = gate.overlay.Close()
	}
}

func (gate *publishedGate) closeOverlay() {
	if gate.tier != nil {
		if gate.stopOverlay != nil {
			gate.stopOverlay()
			gate.stopOverlay = nil
		}
		_ = gate.tier.Close()
		gate.tier = nil
	}
}

func (session *s2Session) stopNetworking() {
	if err := session.stopMesh(); err != nil {
		reportMeshStop(err)
	}
	session.stopRelay()
	for resource, gate := range session.gates {
		gate.close()
		delete(session.gates, resource)
	}
	session.published.Store(false)
	for grantID := range session.visitors {
		session.closeVisitor(grantID)
	}
	if session.revocations != nil {
		_ = session.revocations.Close()
		session.revocations = nil
	}
}

func (session *s2Session) withdrawServices() {
	for resource := range session.gates {
		session.closing[resource] = struct{}{}
	}
	for resource := range session.closing {
		if err := session.recordWithdrawal(resource); err != nil {
			slog.Warn("未能保存待关闭服务记录")
		}
	}
	session.stopNetworking()
	if session.registration.State != "registered" {
		return
	}
	ctx, cancel := context.WithTimeout(session.ctx, probeTimeout)
	defer cancel()
	for resource := range session.closing {
		if ctx.Err() != nil {
			break
		}
		if session.client.CloseService(ctx, resource) == nil {
			acknowledgeWithdrawal(session.fileCacheDir, session.registration.DeviceRef, resource)
		}
	}
}

func closeVisitorProxy(proxy *core.VisitorProxy) {
	if err := proxy.Close(); err != nil {
		slog.Warn("未能关闭访问代理", "reason", s2Reason(err).String())
	}
}

func (session *s2Session) closeVisitor(grantID string) {
	if proxy := session.visitors[grantID]; proxy != nil {
		closeVisitorProxy(proxy)
		delete(session.visitors, grantID)
	}
}

func (session *s2Session) pruneVisitors(grants []*v1.Grant) {
	active := make(map[string]bool, len(grants))
	now := time.Now()
	for _, grant := range grants {
		active[grant.GetGrantId()] = session.approved(grant, now) == nil
	}
	for grantID := range session.visitors {
		if !active[grantID] {
			session.closeVisitor(grantID)
		}
	}
}

func (session *s2Session) approved(grant *v1.Grant, now time.Time) error {
	switch {
	case grant.GetVisitorDeviceRef() != session.registration.DeviceRef:
		return s2Failure(v1.Reason_REASON_FORBIDDEN)
	case grant.GetState() == v1.GrantState_GRANT_STATE_REVOKED:
		return s2Failure(v1.Reason_REASON_GRANT_REVOKED)
	case grant.GetState() == v1.GrantState_GRANT_STATE_PENDING:
		return s2Failure(v1.Reason_REASON_GRANT_PENDING)
	case grant.GetState() != v1.GrantState_GRANT_STATE_APPROVED || !grant.GetHardExp().AsTime().After(now):
		return s2Failure(v1.Reason_REASON_GRANT_EXPIRED)
	}
	return nil
}

func (b *BootstrapBridge) ConnectService(grantID string) S2Result[S2ServiceConnection] {
	return s2Call(b, true, func(session *s2Session) (S2ServiceConnection, error) {
		reply, err := session.client.ListGrants(session.ctx, "")
		if err != nil {
			return S2ServiceConnection{}, err
		}
		session.pruneVisitors(reply.GetGrants())
		for _, grant := range reply.GetGrants() {
			if grant.GetGrantId() == grantID {
				return session.connect(grant)
			}
		}
		return S2ServiceConnection{}, s2Failure(v1.Reason_REASON_NOT_FOUND)
	})
}

func (session *s2Session) connect(grant *v1.Grant) (S2ServiceConnection, error) {
	if err := session.approved(grant, time.Now()); err != nil {
		return S2ServiceConnection{}, err
	}
	if grant.Access.Validate() != nil || grant.Access.Protocol == "UDP" {
		return S2ServiceConnection{}, s2Failure(v1.Reason_REASON_FORBIDDEN)
	}
	if err := session.ensureRelay(); err != nil {
		return S2ServiceConnection{}, err
	}
	_, err := session.ensureRevocations(session.registration.DeviceRef)
	if err != nil {
		return S2ServiceConnection{}, err
	}
	grantID, resource := grant.GetGrantId(), grant.GetResourceRef()
	proxy := session.visitors[grantID]
	path := "direct"
	if session.tier != nil {
		path = "relay"
	}
	if proxy != nil && (proxy.Closed() || !proxy.HardExp().After(time.Now()) || (proxy.Path() == "easytier") != (path == "relay")) {
		session.closeVisitor(grantID)
		proxy = nil
	}
	if proxy == nil {
		var err error
		proxy, err = session.client.OpenVisitorProxyForPort(session.ctx, resource, grantID, session.tier, uint16(grant.Access.Ports[0]))
		if err != nil {
			return S2ServiceConnection{}, err
		}
		if proxy.HardExp().After(grant.HardExp.AsTime()) {
			closeVisitorProxy(proxy)
			return S2ServiceConnection{}, s2Failure(v1.Reason_REASON_GRANT_EXPIRED)
		}
		session.visitors[grantID] = proxy
	}
	return S2ServiceConnection{
		GrantID: grantID, ResourceRef: resource, LocalAddress: proxy.Address(), Path: path,
		HardExp: proxy.HardExp().UTC().Format(time.RFC3339),
	}, nil
}

func (b *BootstrapBridge) DisconnectService(grantID string) S2Result[any] {
	return s2Call(b, true, func(session *s2Session) (any, error) {
		session.closeVisitor(grantID)
		return nil, nil
	})
}

func (b *BootstrapBridge) PublishService(input S2PublishInput) S2Result[S2Service] {
	return s2Call(b, true, func(session *s2Session) (S2Service, error) {
		return session.publish(input)
	})
}

func (session *s2Session) publish(input S2PublishInput) (S2Service, error) {
	name := strings.TrimSpace(input.Name)
	target, err := netip.ParseAddrPort(input.LocalTarget)
	if err != nil || target.Port() == 0 || !target.Addr().IsLoopback() ||
		name == "" || len(name) > 200 || strings.ContainsFunc(name, unicode.IsControl) {
		return S2Service{}, s2Failure(v1.Reason_REASON_INVALID_REQUEST)
	}
	access := input.Access
	if access == nil {
		access = &v1.ServiceAccess{Protocol: "TCP", Ports: []uint32{uint32(target.Port())}}
	}
	if access.Validate() != nil || !slices.Contains(access.Ports, uint32(target.Port())) || target.Addr().Unmap() == netip.MustParseAddr("127.255.255.255") {
		return S2Service{}, s2Failure(v1.Reason_REASON_INVALID_REQUEST)
	}
	overlay := session.config.NetworkName != "" && session.config.NetworkSecret != ""
	if session.config.DirectListenIP == "" && (!overlay || session.config.Relay == "") {
		return S2Service{}, s2Failure(v1.Reason_REASON_UNAVAILABLE)
	}
	if err := session.ensureRelay(); err != nil {
		return S2Service{}, err
	}
	keys, err := session.client.PermitSigningKeys(session.ctx)
	if err != nil {
		return S2Service{}, err
	}
	if _, err = session.ensureRevocations(session.registration.DeviceRef); err != nil {
		return S2Service{}, err
	}
	gateCtx, cancel := context.WithCancel(session.ctx)
	gate := &publishedGate{ctx: gateCtx, cancel: cancel, done: make(chan struct{})}
	var listener net.Listener
	var resource string
	var committed bool
	defer func() {
		if !committed {
			if listener != nil {
				_ = listener.Close()
			}
			close(gate.done)
			gate.close()
			if resource != "" && session.ctx.Err() == nil {
				session.closing[resource] = struct{}{}
				_ = session.withdrawService(resource)
			}
		}
	}()
	endpoints := &v1.ServiceEndpoints{}
	var certificate tls.Certificate
	if session.config.DirectListenIP != "" {
		listener, certificate, endpoints.Direct, err = listenDirectGate(gateCtx, session.config.DirectListenIP, target, access.Ports...)
		if err != nil {
			return S2Service{}, err
		}
	}
	if overlay {
		gate.overlay, err = core.ListenOverlayGate()
		if err != nil {
			return S2Service{}, err
		}
		if target.Addr().Unmap() == netip.MustParseAddr("127.0.0.1") && slices.Contains(access.Ports, uint32(gate.overlay.Port())) {
			return S2Service{}, s2Failure(v1.Reason_REASON_UNAVAILABLE)
		}
		gate.virtualIP = overlayIP()
		address := net.JoinHostPort(gate.virtualIP.String(), strconv.Itoa(int(gate.overlay.Port())))
		endpoints.EasyTierGateAddress = &address
		if session.relay != "" {
			gate.tier, err = session.startTier(gateCtx, session.relay, gate.virtualIP, gate.overlay)
			if err != nil {
				return S2Service{}, err
			}
		}
	}
	reply, err := session.client.PublishService(session.ctx, &v1.PublishServiceRequest{Name: name, Endpoints: endpoints, Access: access})
	if err != nil {
		return S2Service{}, err
	}
	service := reply.GetService()
	if service.GetProviderDeviceRef() != session.registration.DeviceRef {
		return S2Service{}, s2Failure(v1.Reason_REASON_UNAVAILABLE)
	}
	resource = service.GetResourceRef()
	if err := session.recordWithdrawal(resource); err != nil {
		return S2Service{}, err
	}
	if !service.Access.Includes(access) || !access.Includes(service.Access) {
		return S2Service{}, s2Failure(v1.Reason_REASON_INVALID_REQUEST)
	}
	gate.runtime, err = core.NewServiceGate(session.revocations, keys, resource, input.LocalTarget, access)
	if err != nil {
		return S2Service{}, err
	}
	if listener == nil {
		close(gate.done)
	} else {
		go func() {
			defer close(gate.done)
			_ = gate.runtime.ServeDirect(gateCtx, listener, certificate)
		}()
	}
	gate.serveOverlay()
	session.gates[resource] = gate
	committed = true
	return serviceView(service, nil), nil
}

func listenDirectGate(ctx context.Context, bindIP string, target netip.AddrPort, ports ...uint32) (net.Listener, tls.Certificate, *v1.DirectServiceEndpoint, error) {
	ip, err := netip.ParseAddr(bindIP)
	if err != nil || ip.IsUnspecified() || ip.IsMulticast() {
		return nil, tls.Certificate{}, nil, s2Failure(v1.Reason_REASON_INVALID_REQUEST)
	}
	certificate, err := core.NewGateCertificate()
	if err != nil {
		return nil, tls.Certificate{}, nil, err
	}
	fingerprint, err := core.GateTLSFingerprint(certificate)
	if err != nil {
		return nil, tls.Certificate{}, nil, err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(bindIP, "0"))
	if err != nil {
		return nil, tls.Certificate{}, nil, err
	}
	bound := listener.Addr().(*net.TCPAddr).AddrPort()
	if bound.Addr().Unmap() == target.Addr().Unmap() && (bound.Port() == target.Port() || slices.Contains(ports, uint32(bound.Port()))) {
		_ = listener.Close()
		return nil, tls.Certificate{}, nil, s2Failure(v1.Reason_REASON_UNAVAILABLE)
	}
	return listener, certificate, &v1.DirectServiceEndpoint{GateAddress: bound.String(), TlsSpkiSha256: fingerprint}, nil
}

// The registration owns the stream across service and file lifetimes.
// Caller holds session.mu.
func (session *s2Session) ensureRevocations(ref string) (*core.RevocationSync, error) {
	session.replayWithdrawals(ref)
	if current := session.revocations; current != nil {
		if current.ActiveFor(ref) {
			return current, nil
		}
		session.stopNetworking()
	}
	state, err := session.client.StartRevocationSync(session.ctx, ref)
	if err != nil {
		return nil, err
	}
	session.revocations = state
	return state, nil
}

func (b *BootstrapBridge) CloseService(resourceRef string) S2Result[any] {
	return s2Call(b, true, func(session *s2Session) (any, error) {
		if gate := session.gates[resourceRef]; gate != nil {
			gate.close()
			delete(session.gates, resourceRef)
			session.published.Store(len(session.gates) > 0)
			session.closing[resourceRef] = struct{}{}
		}
		return nil, session.withdrawService(resourceRef)
	})
}

func (session *s2Session) withdrawService(resourceRef string) error {
	err := session.client.CloseService(session.ctx, resourceRef)
	if err == nil {
		delete(session.closing, resourceRef)
		acknowledgeWithdrawal(session.fileCacheDir, session.registration.DeviceRef, resourceRef)
	}
	return err
}

func overlayIP() netip.Addr {
	var ip [4]byte
	rand.Read(ip[1:])
	ip[0] = 10
	ip[3] = 1 + ip[3]%254
	return netip.AddrFrom4(ip)
}

func (session *s2Session) startTier(ctx context.Context, relay string, ip netip.Addr, gates ...*core.OverlayGateListener) (*core.EasyTier, error) {
	tier, err := core.StartEasyTier(ctx, core.EasyTierConfig{
		Events:   session.events,
		CorePath: session.config.CorePath, NetworkName: session.config.NetworkName,
		NetworkSecret: session.config.NetworkSecret, Relay: relay, VirtualIPv4: netip.PrefixFrom(ip, 8).String(), Gates: gates,
	})
	if session.events != nil {
		if err != nil {
			session.events.EasyTier("error")
		} else {
			session.events.EasyTier("ready")
			context.AfterFunc(ctx, func() { session.events.EasyTier("stopped") })
		}
	}
	return tier, err
}

func (gate *publishedGate) serveOverlay() {
	if gate.tier == nil {
		return
	}
	ctx, cancel := context.WithCancel(gate.ctx)
	done := make(chan struct{})
	tier := gate.tier
	go func() {
		defer close(done)
		_ = gate.runtime.ServeOverlay(ctx, gate.overlay, tier)
	}()
	gate.stopOverlay = func() {
		cancel()
		<-done
	}
}

func (session *s2Session) stopRelay() {
	if session.tier != nil {
		session.mesh.setTier(nil)
		_ = session.tier.Close()
		session.tier = nil
	}
	for grantID, proxy := range session.visitors {
		if proxy.Path() == "easytier" {
			session.closeVisitor(grantID)
		}
	}
	for _, gate := range session.gates {
		gate.closeOverlay()
	}
	session.relay = ""
}

func (session *s2Session) ensureRelay() error {
	if session.tier == nil && session.config.Relay != "" {
		return session.setRelay(session.config.Relay)
	}
	return nil
}

func (session *s2Session) setRelay(relay string) error {
	if relay == "" {
		session.stopRelay()
		return nil
	}
	endpoint, err := url.Parse(relay)
	if err != nil || endpoint.User != nil || endpoint.Port() == "" || strings.ContainsAny(relay, "?#") ||
		(endpoint.Path != "" && endpoint.Path != "/") || core.ValidateBootstrapURL("https://"+endpoint.Host) != nil {
		return s2Failure(v1.Reason_REASON_INVALID_REQUEST)
	}
	switch endpoint.Scheme {
	case "tcp", "udp", "quic", "ws", "wss":
	default:
		return s2Failure(v1.Reason_REASON_INVALID_REQUEST)
	}
	if session.tier == nil {
		tier, err := session.startTier(session.ctx, relay, overlayIP())
		if err != nil {
			return err
		}
		session.tier = tier
		session.mesh.setTier(tier)
		for _, gate := range session.gates {
			if gate.overlay == nil {
				continue
			}
			gate.tier, err = session.startTier(gate.ctx, relay, gate.virtualIP, gate.overlay)
			if err != nil {
				session.stopRelay()
				return err
			}
			gate.serveOverlay()
		}
	} else {
		tiers := []*core.EasyTier{session.tier}
		for _, gate := range session.gates {
			if gate.tier != nil {
				tiers = append(tiers, gate.tier)
			}
		}
		for index, tier := range tiers {
			if err := tier.SetRelay(relay); err != nil {
				for _, changed := range tiers[:index+1] {
					if changed.SetRelay(session.relay) != nil {
						session.stopRelay()
						break
					}
				}
				return err
			}
		}
	}
	session.relay = relay
	return nil
}

func (session *s2Session) networkStatus() S2NetworkStatus {
	relay := session.config.Relay
	if relay == "" {
		return S2NetworkStatus{State: "offline"}
	}
	if session.ensureRelay() != nil {
		return S2NetworkStatus{State: "error", Reason: v1.Reason_REASON_UNAVAILABLE.String()}
	}
	status := S2NetworkStatus{State: "online", RelayURL: &relay}
	ctx, cancel := context.WithTimeout(session.ctx, probeTimeout)
	defer cancel()
	tiers := []*core.EasyTier{session.tier}
	for _, gate := range session.gates {
		if gate.tier != nil {
			tiers = append(tiers, gate.tier)
		}
	}
	for _, tier := range tiers {
		live := tier.Status(ctx)
		if !live.Running {
			status.State, status.Reason = "error", v1.Reason_REASON_UNAVAILABLE.String()
			return status
		}
		if !live.Ready || !live.RelayConnected {
			status.State = "connecting"
		}
	}
	return status
}

func (b *BootstrapBridge) GetNetworkStatus() S2Result[S2NetworkStatus] {
	return s2Call(b, false, func(session *s2Session) (S2NetworkStatus, error) {
		if session.registration.State != "registered" {
			return S2NetworkStatus{State: "offline"}, nil
		}
		return session.networkStatus(), nil
	})
}

func (b *BootstrapBridge) SetRelay(relayURL *string) S2Result[S2NetworkStatus] {
	return s2Call(b, true, func(session *s2Session) (S2NetworkStatus, error) {
		var relay string
		if relayURL != nil {
			relay = *relayURL
		}
		if err := session.setRelay(relay); err != nil {
			return S2NetworkStatus{}, err
		}
		session.config.Relay = relay
		return session.networkStatus(), nil
	})
}
