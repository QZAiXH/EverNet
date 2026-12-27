package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

// The session owns the listeners. S4Chat manages all leases in the shared pool.
type fileGate struct {
	ctx     context.Context
	stop    context.CancelFunc
	workers sync.WaitGroup
}

func reportFileWorkerError(ctx context.Context, operation string, err error) {
	if err == nil || ctx.Err() != nil && (errors.Is(err, ctx.Err()) || errors.Is(err, net.ErrClosed)) {
		return
	}
	// Raw errors may contain local paths, endpoints or request details.
	slog.Warn("文件服务异常", "operation", operation, "type", fmt.Sprintf("%T", err), "reason", s2Reason(err).String())
}

func (g *fileGate) start(session *s2Session, config S2Config, cfg *core.S4ChatConfig, revocations core.FileGateRevocations, issuer, device string) error {
	endpoints := &v1.S4SeederEndpoints{}
	pool := &core.S4SeedPool{Endpoints: endpoints}
	gate := core.NewS4FileGate(core.S4FileGateConfig{PermitPublicKey: cfg.PermitKey, PermitIssuer: issuer, SeederRef: device, Revocations: revocations, BlockStore: pool})
	if config.DirectListenIP != "" {
		listener, cert, ep, err := listenDirectGate(g.ctx, config.DirectListenIP, netip.AddrPort{})
		if err != nil {
			return err
		}
		endpoints.DirectAddress = ep.GateAddress
		endpoints.DirectSpkiSha256 = ep.TlsSpkiSha256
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
		endpoints.OverlayAddress = net.JoinHostPort(ip.String(), strconv.Itoa(int(listener.Port())))
		g.workers.Go(func() {
			reportFileWorkerError(g.ctx, "serve_overlay", gate.ServeOverlay(g.ctx, listener, tier))
			g.stop()
			reportFileWorkerError(g.ctx, "close_tier", tier.Close())
			reportFileWorkerError(g.ctx, "close_listener", listener.Close())
		})
	}
	if config.DirectListenIP != "" || config.Relay != "" {
		if err := core.ValidateS4SeederEndpoints(endpoints); err != nil {
			return err
		}
		cfg.Seeds = pool
	}
	return nil
}

func (g *fileGate) shutdown() {
	g.stop()
	g.workers.Wait()
}
