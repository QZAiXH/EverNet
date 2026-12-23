package bootstrap

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

// One gate serves all complete seeds sent by this session.
type fileGate struct {
	ctx       context.Context
	stop      context.CancelFunc
	workers   sync.WaitGroup
	mu        sync.Mutex
	leases    map[string]bool
	client    *core.S2Client
	syncer    *core.S4RevocationSynchronizer
	endpoints v1.S4SeederEndpoints
	seeds     sync.Map
}

func (g *fileGate) seed(id string) *core.S4Blocks {
	value, _ := g.seeds.Load(id)
	seed, _ := value.(*core.S4Blocks)
	if seed == nil {
		return &core.S4Blocks{}
	}
	return seed
}
func (g *fileGate) Has(id string) bool        { return g.seed(id).Has(id) }
func (g *fileGate) Size(id string) uint64     { return g.seed(id).Size(id) }
func (g *fileGate) IsPartial(string) bool     { return false }
func (g *fileGate) Bitfield(id string) []byte { return g.seed(id).Bitfield(id) }
func (g *fileGate) ReadBlock(id string, i uint32) (core.S4MerkleProof, bool) {
	return g.seed(id).ReadBlock(id, i)
}
func (g *fileGate) SubscribeHave(string) (<-chan uint32, func()) { return nil, func() {} }

func reportFileWorkerError(ctx context.Context, operation string, err error) {
	if err == nil || ctx.Err() != nil && (errors.Is(err, ctx.Err()) || errors.Is(err, net.ErrClosed)) {
		return
	}
	// Raw errors may contain local paths, endpoints or request details.
	slog.Warn("文件服务异常", "operation", operation, "type", fmt.Sprintf("%T", err), "reason", s2Reason(err).String())
}

func (g *fileGate) start(session *s2Session, config S2Config, cfg *core.S4ChatConfig, issuer, device string) error {
	g.leases = make(map[string]bool)
	gate := core.NewS4FileGate(core.S4FileGateConfig{PermitPublicKey: cfg.PermitKey, PermitIssuer: issuer, SeederRef: device, Synchronizer: g.syncer, BlockStore: g})
	if config.DirectListenIP != "" {
		listener, cert, ep, err := listenDirectGate(g.ctx, config.DirectListenIP, netip.AddrPort{})
		if err != nil {
			return err
		}
		g.endpoints.DirectAddress = ep.GateAddress
		g.endpoints.DirectSpkiSha256 = ep.TlsSpkiSha256
		g.workers.Go(func() {
			defer g.stop()
			reportFileWorkerError(g.ctx, "serve_direct", gate.ServeDirect(g.ctx, listener, cert))
		})
	}
	if config.Relay != "" {
		listener, err := core.ListenOverlayGate()
		if err != nil {
			return err
		}
		ip := overlayIP()
		tier, err := session.startTier(g.ctx, config.Relay, ip, listener)
		if err != nil {
			return errors.Join(err, listener.Close())
		}
		cfg.Tier = tier
		g.endpoints.OverlayAddress = net.JoinHostPort(ip.String(), strconv.Itoa(int(listener.Port())))
		g.workers.Go(func() {
			reportFileWorkerError(g.ctx, "serve_overlay", gate.ServeOverlay(g.ctx, listener, tier))
			g.stop()
			reportFileWorkerError(g.ctx, "close_tier", tier.Close())
			reportFileWorkerError(g.ctx, "close_listener", listener.Close())
		})
	}
	if config.DirectListenIP != "" || config.Relay != "" {
		if err := core.ValidateS4SeederEndpoints(&g.endpoints); err != nil {
			return err
		}
		cfg.Publish = g.publish
	}
	return nil
}

func (g *fileGate) proof(ctx context.Context, seed *core.S4Blocks) (*v1.S4SeederProof, error) {
	challenge, err := g.client.CreateSeederChallenge(ctx, seed.ContentID(), nil)
	if err != nil {
		return nil, err
	}
	block, ok := seed.ReadBlock(seed.ContentID(), uint32(challenge.BlockIndex))
	if !ok || challenge.BlockIndex > math.MaxUint32 {
		return nil, core.ErrHelperProtocol
	}
	encode := base64.RawURLEncoding.EncodeToString
	proof := &v1.S4SeederProof{ChallengeId: challenge.ChallengeId, Nonce: challenge.Nonce, Block: encode(block.Leaf)}
	for _, hash := range block.Siblings {
		proof.SiblingHashes = append(proof.SiblingHashes, encode(hash[:]))
	}
	return proof, nil
}

func (g *fileGate) publish(ctx context.Context, seed *core.S4Blocks) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	detach := context.AfterFunc(g.ctx, cancel)
	defer detach()
	if err := g.client.EnsureFileEncryptionKeyBound(ctx); err != nil {
		return err
	}
	proof, err := g.proof(ctx, seed)
	if err != nil {
		return err
	}
	id := seed.ContentID()
	reply, err := g.client.RegisterSeeder(ctx, &v1.RegisterSeederRequest{ContentId: id, Proof: proof, Endpoints: &g.endpoints})
	if err != nil {
		return err
	}
	leaseID := reply.GetSeeder().GetSeederId()
	installed := false
	defer func() {
		if !installed && leaseID != "" {
			g.unregister(ctx, leaseID)
		}
	}()
	snap := reply.GetSnapshot()
	lease := reply.GetSeeder()
	cursor, err := strconv.ParseUint(snap.GetSnapshotCursor(), 10, 64)
	head, headErr := strconv.ParseUint(snap.GetHeadCursor(), 10, 64)
	if err != nil || headErr != nil || snap.GetContentId() != id || lease.GetSeederId() == "" || lease.GetLeaseExp() <= time.Now().Unix() {
		return core.ErrHelperProtocol
	}
	err = g.syncer.RegisterContentSnapshot(ctx, core.S4RevocationSnapshot{
		ContentID: id, SnapshotCursor: cursor, HeadCursor: head,
		ActiveRevokedPermitIDs: snap.ActiveRevokedPermitIds, ActiveRevokedSourceIDs: snap.ActiveRevokedSourceIds,
		ActiveRevokedGrantIDs: snap.ActiveRevokedGrantIds, ActiveRevokedDeviceRefs: snap.ActiveRevokedDeviceRefs,
	})
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ctx.Err() != nil {
		return g.ctx.Err()
	}
	g.seeds.Store(id, seed)
	g.leases[leaseID] = true
	installed = true
	g.workers.Go(func() { g.renew(seed, leaseID, lease.LeaseExp) })
	return nil
}

func (g *fileGate) renew(seed *core.S4Blocks, id string, expiry int64) {
	for time.Now().Unix() < expiry {
		select {
		case <-g.ctx.Done():
			return
		case <-time.After(max(time.Second, time.Until(time.Unix(expiry, 0))/2)):
		}
		proof, err := g.proof(g.ctx, seed)
		if err != nil {
			continue
		}
		if reply, err := g.client.RenewSeeder(g.ctx, id, proof); err == nil {
			expiry = reply.LeaseExp
		}
	}
}

// Any listener exit invalidates the advertised endpoint set. Stop serving
// and renewing before withdrawing leases while the device is still signed in.
func (g *fileGate) shutdown(session context.Context) {
	g.stop()
	g.mu.Lock()
	leases := g.leases
	g.mu.Unlock()
	g.workers.Wait()
	ctx, cancel := context.WithTimeout(session, probeTimeout)
	defer cancel()
	for id := range leases {
		if ctx.Err() != nil {
			return
		}
		g.unregister(ctx, id)
	}
}

func (g *fileGate) unregister(ctx context.Context, id string) {
	if err := g.client.UnregisterSeeder(ctx, id); err != nil && ctx.Err() == nil {
		slog.Warn("文件做种租约未确认注销")
	}
}
