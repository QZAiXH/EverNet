package bootstrap

import (
	"cmp"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type MeshStatus struct {
	State     string                 `json:"state"`
	DNS       bool                   `json:"dns"`
	Detail    string                 `json:"detail,omitempty"`
	Addresses map[string]MeshAddress `json:"addresses"`
}

type MeshAddress struct {
	SourceID string            `json:"sourceId"`
	IP       string            `json:"ip"`
	Hostname string            `json:"hostname,omitempty"`
	HardExp  string            `json:"hardExp"`
	Access   *v1.ServiceAccess `json:"access"`
}

type mappedGrant struct {
	id      string
	hardExp time.Time
}

// Elevation and permit acquisition must never hold the desktop operation lock.
type desktopMesh struct {
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	updates chan map[string]*v1.Grant
	mu      sync.Mutex
	engine  *core.SystemMesh
	tier    *core.EasyTier
	paused  bool
	mapped  map[string]mappedGrant
	err     error
}

func (m *desktopMesh) setTier(tier *core.EasyTier) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Also remember changes while the privilege prompt is open.
	m.tier = tier
	if m.engine != nil {
		m.engine.SetEasyTier(tier)
	}
}

func (s *s2Session) stopMesh() error {
	m := s.mesh
	if m == nil {
		return nil
	}
	m.cancel()
	<-m.done
	s.mesh = nil
	return m.err
}

func reportMeshStop(err error) {
	reportMeshFailure("系统组网停止时发生异常", err)
}

func reportMeshFailure(message string, err error) {
	// Platform errors may contain private lease paths.
	slog.Warn(message, "type", fmt.Sprintf("%T", err), "reason", s2Reason(err).String())
}

func (s *s2Session) syncMesh(grants []*v1.Grant) {
	m := s.mesh
	if m == nil {
		return
	}
	approved := make(map[string]*v1.Grant)
	now := time.Now()
	for _, g := range grants {
		if s.approved(g, now) == nil && g.Access.Validate() == nil {
			approved[g.SourceId] = g
		}
	}
	// Only the newest complete grant list matters.
	select {
	case <-m.updates:
	default:
	}
	m.updates <- approved
}

func (m *desktopMesh) run(client *core.S2Client, adapter core.MeshSystemAdapter, tier *core.EasyTier, profilePath string) {
	defer close(m.done)
	defer m.cancel()
	engine, err := client.OpenSystemMesh(m.ctx, adapter, tier, core.MeshAddressDirectory(profilePath))
	if err != nil {
		m.mu.Lock()
		m.err = err
		m.mu.Unlock()
		return
	}
	m.mu.Lock()
	m.engine = engine
	engine.SetEasyTier(m.tier)
	engine.SetPaused(m.paused)
	m.mu.Unlock()
	defer func() {
		err := engine.Close()
		m.mu.Lock()
		m.err = err
		m.engine = nil
		m.mu.Unlock()
	}()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-engine.Done():
			return
		case grants := <-m.updates:
			m.reconcile(grants)
		}
	}
}

func (m *desktopMesh) reconcile(grants map[string]*v1.Grant) {
	m.mu.Lock()
	for source, prior := range m.mapped {
		if grants[source].GetGrantId() == prior.id && !grants[source].HardExp.AsTime().Equal(prior.hardExp) {
			delete(grants, source)
		}
		if grants[source].GetGrantId() != prior.id {
			m.engine.Unmap(source)
			delete(m.mapped, source)
		}
	}
	m.mu.Unlock()
	for source, g := range grants {
		if m.ctx.Err() != nil {
			return
		}
		if !g.HardExp.AsTime().After(time.Now()) {
			continue
		}
		if _, ok := m.engine.Lookup(source); ok {
			continue
		}
		// v0.6 labels are canonical. Bound the publication to the approved
		// subset here. Map verifies the signed permit and the local device.
		src := &v1.Source{SourceId: source, MeshLabel: "svc-" + source, ResourceRef: g.ResourceRef, Access: g.Access}
		mapping, err := m.engine.Map(m.ctx, src, g.GrantId)
		if err != nil {
			continue
		}
		if mapping.HardExp.After(g.HardExp.AsTime()) {
			m.engine.Unmap(source)
			continue
		}
		m.mu.Lock()
		m.mapped[source] = mappedGrant{g.GrantId, mapping.HardExp}
		m.mu.Unlock()
	}
}

func (m *desktopMesh) status() MeshStatus {
	status := MeshStatus{State: "off", Addresses: make(map[string]MeshAddress)}
	if m == nil {
		return status
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil || m.ctx.Err() != nil {
		status.State = "failed"
		status.Detail = "mesh_unavailable"
		switch {
		case errors.Is(m.err, core.ErrMeshCancelled):
			status.Detail = "mesh_cancelled"
		case errors.Is(m.err, core.ErrMeshDenied):
			status.Detail = "mesh_denied"
		case errors.Is(m.err, core.ErrMeshDevice):
			status.Detail = "mesh_device"
		case errors.Is(m.err, core.ErrMeshInstall):
			status.Detail = "mesh_install"
		case errors.Is(m.err, core.ErrMeshBusy):
			status.Detail = "mesh_busy"
		}
		return status
	}
	if m.engine == nil {
		status.State = "starting"
		return status
	}
	if m.paused {
		status.State = "paused"
		return status
	}
	status.State = "on"
	status.DNS = m.engine.DNSAvailable()
	for source, grant := range m.mapped {
		if mapping, ok := m.engine.Lookup(source); ok {
			address := MeshAddress{SourceID: source, IP: mapping.IP.String(), Access: mapping.Access, HardExp: mapping.HardExp.UTC().Format(time.RFC3339)}
			if status.DNS {
				address.Hostname = mapping.Hostname
			}
			status.Addresses[grant.id] = address
		}
	}
	return status
}

// SetSystemMeshPaused is native-only. A locked desktop cannot admit new flows.
func SetSystemMeshPaused(b *BootstrapBridge, paused bool) {
	b.mu.Lock()
	b.meshPaused = paused
	b.mu.Unlock()
	b.syncSystemMeshPaused()
}

func (b *BootstrapBridge) syncSystemMeshPaused() {
	if m := b.host.mesh.Load(); m != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		// Read both inputs under the mesh lock so concurrent events cannot
		// overwrite a newer pause decision with an older snapshot.
		b.mu.Lock()
		m.paused = b.meshPaused || b.host.locked.Load()
		b.mu.Unlock()
		if m.engine != nil {
			m.engine.SetPaused(m.paused)
		}
	}
}

func (b *BootstrapBridge) recordMeshResult(result *S2Result[MeshStatus]) {
	if !result.OK {
		b.events.Mesh(result.Reason)
		return
	}
	b.events.Mesh(cmp.Or(result.Value.Detail, result.Value.State))
}

func (b *BootstrapBridge) GetSystemMesh(raw json.RawMessage) (result S2Result[MeshStatus]) {
	defer b.recordMeshResult(&result)
	var input s3Scope
	if jsonv2.Unmarshal(raw, &input, jsonv2.RejectUnknownMembers(true)) != nil {
		return S2Result[MeshStatus]{Reason: "REASON_INVALID_REQUEST"}
	}
	return b.meshCall(input.Generation, nil, false)
}

func (b *BootstrapBridge) SetSystemMesh(raw json.RawMessage) (result S2Result[MeshStatus]) {
	defer b.recordMeshResult(&result)
	var input struct {
		Generation uint64 `json:"session_generation"`
		Enabled    *bool  `json:"enabled"`
	}
	if jsonv2.Unmarshal(raw, &input, jsonv2.RejectUnknownMembers(true)) != nil {
		return S2Result[MeshStatus]{Reason: "REASON_INVALID_REQUEST"}
	}
	return b.meshCall(input.Generation, input.Enabled, true)
}

func (b *BootstrapBridge) meshCall(generation uint64, enabled *bool, change bool) S2Result[MeshStatus] {
	stale := S2Result[MeshStatus]{Reason: "stale_session"}
	b.mu.Lock()
	if generation == 0 || b.activeS3Locked() != generation || b.fileDeviceLocked() == "" {
		b.mu.Unlock()
		return stale
	}
	s, owner := b.s2, b.s3
	b.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if b.host.draining.Load() || owner.ctx.Err() != nil {
		return stale
	}
	if change {
		if enabled == nil {
			return S2Result[MeshStatus]{Reason: "REASON_INVALID_REQUEST"}
		}
		if !*enabled {
			if err := s.stopMesh(); err != nil {
				return S2Result[MeshStatus]{Reason: "REASON_UNAVAILABLE"}
			}
		} else if s.mesh == nil || s.mesh.status().State == "failed" {
			if s.registration.State != "registered" {
				return S2Result[MeshStatus]{Reason: s.registrationFailure().String()}
			}
			b.mu.Lock()
			paused := b.meshPaused
			b.mu.Unlock()
			if paused || b.host.admissionPaused() || s.fileCacheDir == "" {
				return S2Result[MeshStatus]{Reason: "REASON_UNAVAILABLE"}
			}
			if err := s.stopMesh(); err != nil {
				reportMeshStop(err)
			}
			if s.meshAdapter == nil {
				adapter, err := core.NewPlatformMeshAdapter()
				if err != nil {
					return S2Result[MeshStatus]{Reason: "REASON_UNAVAILABLE"}
				}
				s.meshAdapter = adapter
			}
			if err := s.ensureRelay(); err != nil {
				return S2Result[MeshStatus]{Reason: s2Reason(err).String()}
			}
			if _, err := s.ensureRevocations(s.registration.DeviceRef); err != nil {
				return S2Result[MeshStatus]{Reason: s2Reason(err).String()}
			}
			ctx, cancel := context.WithCancel(owner.ctx)
			s.mesh = &desktopMesh{tier: s.tier, ctx: ctx, cancel: cancel, done: make(chan struct{}), updates: make(chan map[string]*v1.Grant, 1), mapped: make(map[string]mappedGrant)}
			mesh := s.mesh
			b.host.mesh.Store(mesh)
			b.syncSystemMeshPaused()
			context.AfterFunc(ctx, func() { b.host.mesh.CompareAndSwap(mesh, nil) })
			go s.mesh.run(s.client, s.meshAdapter, s.tier, filepath.Join(s.fileCacheDir, "mesh"))
		}
	}
	status := s.mesh.status()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.s2 != s || b.s3 != owner || b.activeS3Locked() != generation || owner.ctx.Err() != nil {
		return stale
	}
	return S2Result[MeshStatus]{OK: true, Value: &status}
}
