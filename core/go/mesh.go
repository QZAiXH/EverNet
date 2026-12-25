package core

import (
	"context"

	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QZAiXH/EverNet/core/go/internal/meshtun"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const (
	MeshRoute  = meshtun.Route
	MeshHost   = meshtun.Host
	MeshDNS    = meshtun.DNS
	MeshDomain = meshtun.Domain
	MeshMTU    = meshtun.MTU // Local TUN only. Keep IPv4 UDP datagrams intact.
)

var (
	ErrMeshCancelled = meshtun.ErrCancelled
	ErrMeshDenied    = meshtun.ErrDenied
	ErrMeshDevice    = meshtun.ErrDevice
	ErrMeshInstall   = meshtun.ErrInstall
	ErrMeshSetup     = meshtun.ErrSetup
	ErrMeshBusy      = meshtun.ErrBusy
)

// TunDriver transfers one raw IPv4 packet per Read/Write. Close must
// unblock both directions and release the interface, routes and resolver.
type TunDriver interface{ io.ReadWriteCloser }

// MeshSystemAdapter installs MeshHost, MeshRoute and only the MeshDomain
// resolver at MeshDNS. Return dns=false for IP-only operation. Roll back
// partial configuration on failure.
type MeshSystemAdapter interface {
	Open(context.Context) (driver TunDriver, dns bool, err error)
}

type MeshMapping struct {
	IP       netip.Addr
	Hostname string
	HardExp  time.Time
	Access   *v1.ServiceAccess
}

type meshService struct {
	listeners []net.Listener
	ctx       context.Context
	cancel    context.CancelFunc
	claims    v1.PermitClaims
	mapping   MeshMapping
}

type SystemMesh struct {
	paused atomic.Bool
	meshStack
	client   *S2Client
	tier     atomic.Pointer[EasyTier]
	syncer   *RevocationSync
	ctx      context.Context
	cancel   context.CancelFunc
	tun      TunDriver
	dns      bool
	done     chan struct{}
	err      error
	mu       sync.Mutex
	services map[netip.Addr]*meshService
	store    MeshAddressStore
	// Track addresses installed on this stack, including withdrawn addresses.
	owners    map[netip.Addr]string
	addresses map[string]netip.Addr
}

// OpenSystemMesh is opt-in. ctx must span the verified session.
func (client *S2Client) OpenSystemMesh(ctx context.Context, adapter MeshSystemAdapter, tier *EasyTier, store MeshAddressStore) (*SystemMesh, error) {
	if store == nil {
		return nil, errors.New("mesh address store required")
	}
	device, err := client.registeredDevice(ctx, "")
	if err != nil {
		return nil, err
	}
	state, err := client.startRevocationSync(ctx, context.WithoutCancel(ctx), device.DeviceRef)
	if err != nil {
		return nil, err
	}
	wait, stop := context.WithTimeout(ctx, client.plane.timeout)
	defer stop()
	if err = state.awaitProof(wait); err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-state.Done():
			cancel()
		case <-lifetime.Done():
		}
	}()
	tun, dns, err := adapter.Open(lifetime)
	if err != nil {
		cancel()
		return nil, err
	}
	if err = lifetime.Err(); err != nil {
		cancel()
		return nil, errors.Join(err, tun.Close())
	}
	m := &SystemMesh{
		client: client, store: store, syncer: state, ctx: lifetime, cancel: cancel,
		tun: tun, dns: dns, done: make(chan struct{}),
		services: make(map[netip.Addr]*meshService),
		owners:   make(map[netip.Addr]string), addresses: make(map[string]netip.Addr),
	}
	m.SetEasyTier(tier)
	if err = m.start(); err != nil {
		cancel()
		m.shutdown()
		return nil, errors.Join(err, m.err)
	}
	go m.shutdown()
	return m, nil
}

func (m *SystemMesh) DNSAvailable() bool    { return m.dns && m.ctx.Err() == nil }
func (m *SystemMesh) Done() <-chan struct{} { return m.done }
func (m *SystemMesh) Close() error          { m.cancel(); <-m.done; return m.err }

// SetEasyTier switches the transport for new flows on the installed stack.
// Existing flows remain bound to their authenticated connection.
func (m *SystemMesh) SetEasyTier(tier *EasyTier) { m.tier.Store(tier) }

// SetPaused blocks new mappings and service connections while locked.
// Existing flows keep their original deadlines and revocation bindings.
func (m *SystemMesh) SetPaused(paused bool) { m.paused.Store(paused) }

var ErrMeshPaused = errors.New("system mesh paused")

func (m *SystemMesh) Map(ctx context.Context, source *v1.Source, grant string) (MeshMapping, error) {
	if m.paused.Load() {
		return MeshMapping{}, ErrMeshPaused
	}
	label := source.GetMeshLabel()
	if !validS2Ref(source.GetSourceId()) || label != "svc-"+source.SourceId || len(label) > 63 || strings.Contains(label, "_") || strings.HasSuffix(label, "-") || strings.ToLower(label) != label {
		return MeshMapping{}, errInvalidS2Reference
	}
	request, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(m.ctx, stop)()
	permit, _, err := m.client.visitorAccess(request, source.ResourceRef, grant)
	if err != nil {
		return MeshMapping{}, err
	}
	c := permit.claims
	if c.SourceID != source.SourceId || c.VisitorDeviceRef != m.syncer.DeviceRef() || !source.Access.Includes(c.Access) || (source.Scope.GetVisitorDeviceRef() != "" && source.Scope.GetVisitorDeviceRef() != c.VisitorDeviceRef) {
		return MeshMapping{}, errInvalidPermit
	}
	until := time.Unix(c.HardExp, 0)
	lifetime, cancel := context.WithDeadline(m.ctx, until)
	flow := &gateFlow{cancel: cancel}
	if err = m.syncer.admit(request, c, flow); err != nil {
		cancel()
		return MeshMapping{}, err
	}
	// An admission belongs to the new mapping only after its listeners
	// are ready. Retrying a live grant must preserve established flows.
	installed := false
	defer func() {
		if !installed {
			cancel()
			m.syncer.remove(flow)
		}
	}()
	ip, err := reserveMeshIP(request, m.store, c.SourceID)
	if err != nil {
		return MeshMapping{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := errors.Join(lifetime.Err(), request.Err()); err != nil {
		return MeshMapping{}, err
	}
	if m.paused.Load() {
		return MeshMapping{}, ErrMeshPaused
	}
	if prior, ok := m.addresses[c.SourceID]; ok && prior != ip || m.owners[ip] != "" && m.owners[ip] != c.SourceID {
		return MeshMapping{}, errors.New("inconsistent mesh address reservation")
	}
	if m.owners[ip] == "" {
		if err := m.addIP(ip); err != nil {
			return MeshMapping{}, err
		}
		m.owners[ip] = c.SourceID
		m.addresses[c.SourceID] = ip
	}
	if old := m.services[ip]; old != nil {
		if old.live() && old.claims.GrantID == c.GrantID {
			prior := old.claims
			if prior.Aud != c.Aud || prior.ResourceRef != c.ResourceRef || prior.HardExp != c.HardExp || !prior.Access.Includes(c.Access) || !c.Access.Includes(prior.Access) {
				return MeshMapping{}, errInvalidPermit
			}
			return old.snapshot(), nil
		}
		old.stop()
	}
	service := &meshService{
		ctx: lifetime, cancel: cancel, claims: c,
		mapping: MeshMapping{IP: ip, Hostname: label + "." + MeshDomain, HardExp: until, Access: c.Access},
	}
	if err = m.listen(service); err != nil {
		service.stop()
		return MeshMapping{}, err
	}
	m.services[ip] = service
	installed = true
	context.AfterFunc(lifetime, func() {
		m.syncer.remove(flow)
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.services[ip] == service {
			service.stop()
			delete(m.services, ip)
		}
	})
	return service.snapshot(), nil
}

func (s *meshService) snapshot() MeshMapping {
	result := s.mapping
	result.Access = &v1.ServiceAccess{Protocol: s.claims.Access.Protocol, Ports: append([]uint32(nil), s.claims.Access.Ports...)}
	return result
}

func (s *meshService) live() bool {
	return s != nil && s.ctx.Err() == nil && time.Now().Before(s.mapping.HardExp)
}

func (m *SystemMesh) Lookup(sourceID string) (MeshMapping, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.services[m.addresses[sourceID]]
	if !s.live() {
		return MeshMapping{}, false
	}
	return s.snapshot(), true
}

func (m *SystemMesh) Unmap(sourceID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.services[m.addresses[sourceID]]; s != nil {
		s.cancel()
	}
}

// MemoryMeshAdapter exposes the host side of a single in-memory TUN.
type MemoryMeshAdapter struct {
	Host   TunDriver
	driver TunDriver
	once   sync.Once
}

type memoryTun struct {
	in, out chan []byte
	done    chan struct{}
	close   func()
}

func NewMemoryMeshAdapter() *MemoryMeshAdapter {
	in, out := make(chan []byte, 64), make(chan []byte, 64)
	done := make(chan struct{})
	stop := sync.OnceFunc(func() { close(done) })
	return &MemoryMeshAdapter{Host: &memoryTun{out, in, done, stop}, driver: &memoryTun{in, out, done, stop}}
}
func (a *MemoryMeshAdapter) Open(context.Context) (TunDriver, bool, error) {
	var driver TunDriver
	a.once.Do(func() { driver = a.driver })
	if driver == nil {
		return nil, false, net.ErrClosed
	}
	return driver, true, nil
}
func (t *memoryTun) Close() error { t.close(); return nil }
func (t *memoryTun) Read(p []byte) (int, error) {
	select {
	case <-t.done:
		return 0, net.ErrClosed
	case frame := <-t.in:
		if len(p) < len(frame) {
			return 0, io.ErrShortBuffer
		}
		return copy(p, frame), nil
	}
}
func (t *memoryTun) Write(p []byte) (int, error) {
	select {
	case <-t.done:
		return 0, net.ErrClosed
	case t.out <- append([]byte(nil), p...):
		return len(p), nil
	}
}
