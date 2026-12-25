package verifys2

import (
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	enabled   = flag.Bool("verify-s2", false, "run the real cross-repository S2 suite")
	serverDir = flag.String("verify-s2-server", "../../../EverNet-server", "EverNet-server checkout")
	image     = flag.String("verify-s2-image", "", "EverNet-server local image ID or repository digest (default: source build)")
	bundleDir = flag.String("verify-s2-easytier", "", "directory containing the patched EverNet EasyTier bundle")
)

const revocationBudget = 5 * time.Second

func TestS2TCP(t *testing.T) {
	if !*enabled {
		t.Skip("enable with -args -verify-s2 -verify-s2-easytier <bundle>")
	}
	if *bundleDir == "" {
		t.Fatal("-verify-s2-easytier is required for the relay scenario")
	}
	bundle, err := filepath.Abs(*bundleDir)
	require(t, "resolve EasyTier bundle", err)
	for _, name := range []string{"easytier-core", "easytier-cli", "evernet-easytier.json"} {
		_, err := os.Stat(filepath.Join(bundle, name))
		require(t, "find EverNet bundle "+name, err)
	}
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	t.Cleanup(stop)
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	listener := listenTCP(t)
	origin := "https://" + listener.Addr().String()
	stack, matrix := startStack(t, ctx, *serverDir, *image, origin)
	serveControlTLS(t, listener, stack.endpoint(t, ctx, "control-plane", "8080"))
	for _, mode := range []string{"direct", "easytier"} {
		t.Run(mode, func(t *testing.T) {
			runMode(t, ctx, stack, matrix, origin, mode, bundle)
		})
		if ctx.Err() != nil {
			t.Fatalf("verification interrupted: %v", ctx.Err())
		}
	}
	t.Run("sensitive_request_without_watchers", func(t *testing.T) {
		checkSensitiveRequest(t, ctx, stack, matrix, origin)
	})
}

type scenario struct {
	access           *v1.ServiceAccess
	t                *testing.T
	ctx              context.Context
	path             *dataPath
	provider, a, b   *core.S2Client
	aSigner, bSigner *deviceSigner
	aRef, bRef       string
	resource         string
}

func runMode(t *testing.T, parent context.Context, stack *stack, matrix *matrixServer, origin, mode, bundle string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()
	provider := matrix.register(t, ctx, "provider_"+mode, "PROVIDER")
	a := matrix.register(t, ctx, "visitor_"+mode, "A")
	b := matrix.login(t, ctx, a.MXID, "B")
	for _, identity := range []*device{provider, a, b} {
		matrix.uploadDevice(t, ctx, identity)
	}
	matrix.crossSign(t, ctx, provider)
	oldMaster := matrix.crossSign(t, ctx, a, b)
	s := &scenario{
		t: t, ctx: ctx, aSigner: &deviceSigner{device: *a}, bSigner: &deviceSigner{device: *b},
	}
	s.provider = newClient(t, origin, &deviceSigner{device: *provider})
	s.a, s.b = newClient(t, origin, s.aSigner), newClient(t, origin, s.bSigner)
	providerRef := register(t, ctx, s.provider).GetDevice().GetDeviceRef()
	regA, regB := register(t, ctx, s.a).GetDevice(), register(t, ctx, s.b).GetDevice()
	s.aRef, s.bRef = regA.GetDeviceRef(), regB.GetDeviceRef()
	if providerRef == "" || s.aRef == "" || s.bRef == "" || s.aRef == s.bRef ||
		regA.GetMxid() != regB.GetMxid() || regA.GetDeviceId() != "A" || regB.GetDeviceId() != "B" ||
		regA.GetDevicePub() == regB.GetDevicePub() {
		t.Fatal("expected distinct and independently verified devices A/B on one Matrix account")
	}
	s.path, s.resource = startDataPath(t, ctx, mode, bundle, s.provider, providerRef, func(endpoints *v1.ServiceEndpoints, port uint32) string {
		s.access = &v1.ServiceAccess{Protocol: "TCP", Ports: []uint32{port}}
		response, err := s.provider.PublishService(ctx, &v1.PublishServiceRequest{Access: s.access, Name: "S2 TCP echo " + mode, Endpoints: endpoints})
		require(t, "publish the S2 echo service", err)
		return response.GetService().GetResourceRef()
	})
	firstSource, firstGrant, secondGrant := s.checkInitialAccess(origin)
	s.checkSourceRevocation(firstSource, firstGrant, secondGrant)
	s.checkDeviceRevocation(secondGrant)
	s.checkAbsoluteExpiry()
	s.checkFreeze(stack, matrix, a, b, oldMaster, secondGrant)
}

func newClient(t *testing.T, origin string, signer *deviceSigner) *core.S2Client {
	t.Helper()
	client, err := core.NewS2Client(origin, signer, 10*time.Second)
	require(t, "create production S2 client", err)
	t.Cleanup(client.Close)
	return client
}

func register(t *testing.T, ctx context.Context, client *core.S2Client) *v1.RegisterDeviceResponse {
	t.Helper()
	result, err := client.RegisterDevice(ctx)
	require(t, "register S2 device with real Matrix and business signatures", err)
	return result
}

func (s *scenario) source(scope *v1.SourceScope) string {
	s.t.Helper()
	reply, err := s.provider.CreateSource(s.ctx, s.resource, scope)
	require(s.t, "create Source", err)
	if id := reply.GetSource().GetSourceId(); id != "" {
		return id
	}
	s.t.Fatal("missing Source ID")
	return ""
}

func deviceScope(ref string) *v1.SourceScope {
	return &v1.SourceScope{Scope: &v1.SourceScope_VisitorDeviceRef{VisitorDeviceRef: ref}}
}

func (s *scenario) request(visitor *core.S2Client, source string) string {
	s.t.Helper()
	reply, err := visitor.RequestGrant(s.ctx, &v1.RequestGrantRequest{Access: s.access, SourceId: source})
	require(s.t, "request Grant", err)
	if reply.GetGrant().GetGrantId() == "" || reply.GetGrant().GetState() != v1.GrantState_GRANT_STATE_PENDING {
		s.t.Fatal("new Grant is missing or did not start pending")
	}
	return reply.GetGrant().GetGrantId()
}

func (s *scenario) approve(grant string, deadline time.Time) {
	s.t.Helper()
	reply, err := s.provider.ApproveGrant(s.ctx, grant, &v1.GrantApproval{Access: s.access, HardExp: timestamppb.New(deadline)})
	require(s.t, "approve Grant", err)
	if reply.GetGrant().GetState() != v1.GrantState_GRANT_STATE_APPROVED ||
		!reply.GetGrant().GetHardExp().AsTime().Equal(deadline) {
		s.t.Fatal("approved Grant did not retain the requested fixed absolute deadline")
	}
}

func (s *scenario) proxy(visitor *core.S2Client, grant string, tier *core.EasyTier) *core.VisitorProxy {
	s.t.Helper()
	proxy, err := visitor.OpenVisitorProxy(s.ctx, s.resource, grant, tier)
	require(s.t, "open production VisitorProxy", err)
	s.t.Cleanup(func() { require(s.t, "close VisitorProxy", proxy.Close()) })
	if proxy.Path() != s.path.name {
		s.t.Fatalf("VisitorProxy selected %q, want %q", proxy.Path(), s.path.name)
	}
	return proxy
}

func deadlineAfter(duration time.Duration) time.Time {
	return time.Now().UTC().Truncate(time.Second).Add(duration)
}

func reason(t *testing.T, step string, err error, want v1.Reason) {
	t.Helper()
	failure, ok := errors.AsType[*core.HTTPError](err)
	if !ok || failure.Kind != core.HTTPStatus || failure.Reason != want.String() {
		got := ""
		if ok {
			got = failure.Reason
		}
		t.Fatalf("%s: got %v (%s), want %s", step, err, got, want)
	}
}

func (s *scenario) checkInitialAccess(origin string) (string, string, string) {
	s.t.Helper()
	space, err := s.provider.CreateSpace(s.ctx, &v1.CreateSpaceRequest{Name: "S2 verification"})
	require(s.t, "create Space for the first Source", err)
	spaceID := space.GetSpace().GetSpaceId()
	invite, err := s.provider.CreateSpaceInvite(s.ctx, spaceID, &v1.SpaceInviteOptions{})
	require(s.t, "create Space invitation", err)
	_, err = s.a.JoinSpace(s.ctx, &v1.JoinSpaceRequest{Code: invite.GetCode()})
	require(s.t, "join Space with the visitor account", err)
	firstSource := s.source(&v1.SourceScope{Scope: &v1.SourceScope_SpaceId{SpaceId: spaceID}})
	firstGrant := s.request(s.a, firstSource)
	secondGrant := s.request(s.a, s.source(deviceScope(s.aRef)))
	pendingB := s.request(s.b, firstSource)
	deadline := deadlineAfter(5 * time.Minute)
	s.approve(firstGrant, deadline)
	s.approve(secondGrant, deadline)

	for _, grant := range []string{firstGrant, secondGrant} {
		_, err = s.b.IssuePermit(s.ctx, grant)
		reason(s.t, "B cannot issue a Permit with A's Grant", err, v1.Reason_REASON_FORBIDDEN)
	}
	_, err = s.b.IssuePermit(s.ctx, pendingB)
	reason(s.t, "B's own Grant is still pending", err, v1.Reason_REASON_GRANT_PENDING)
	_, err = s.b.OpenVisitorProxy(s.ctx, s.resource, firstGrant, s.path.b)
	reason(s.t, "B cannot discover the Gate using A's Grant", err, v1.Reason_REASON_FORBIDDEN)
	discovery, err := s.a.DiscoverService(s.ctx, s.resource, firstGrant)
	require(s.t, "discover the single published path", err)
	if !proto.Equal(discovery.GetEndpoints(), s.path.endpoints) {
		s.t.Fatal("discovery did not return the exact endpoint for this mode")
	}
	proxy := s.proxy(s.a, firstGrant, s.path.a)
	conn := waitForEcho(s.t, s.ctx, proxy)
	_ = conn.Close()
	if s.path.relay != nil {
		s.path.verifyRelay(s.t, s.ctx, proxy)
	} else {
		stage(s.t, "real TCP through the local TLS-pinned direct Gate")
	}
	require(s.t, "close path verification proxy", proxy.Close())

	probe := &deviceSigner{device: s.aSigner.device}
	probeProxy := s.proxy(newClient(s.t, origin, probe), firstGrant, s.path.b)
	conn = requireEcho(s.t, s.ctx, probeProxy)
	_ = conn.Close()
	original := probe.proof.Load()
	probe.tcpDevice.Store(&s.bSigner.device)
	s.deniedWithSamePermit(probeProxy, probe, original)
	require(s.t, "close device binding verification proxy", probeProxy.Close())
	stage(s.t, "A echoed; cross-signed B was denied by the control plane and the TCP Gate")
	return firstSource, firstGrant, secondGrant
}

func (s *scenario) deniedWithSamePermit(proxy *core.VisitorProxy, signer *deviceSigner, original *tcpProof) {
	s.t.Helper()
	accepted := s.path.target.accepted.Load()
	expectProxyDenial(s.t, proxy, revocationBudget-time.Second)
	replay := signer.proof.Load()
	if original == nil || replay == nil || original.PermitHash == "" || replay.PermitHash != original.PermitHash ||
		replay.Nonce == "" || replay.Nonce == original.Nonce {
		s.t.Fatal("denied flow did not sign the same Permit on a fresh Gate challenge")
	}
	if s.path.target.accepted.Load() != accepted {
		s.t.Fatal("denied flow reached the protected TCP target")
	}
}

func (s *scenario) checkSourceRevocation(source, firstGrant, secondGrant string) {
	s.t.Helper()
	first := s.proxy(s.a, firstGrant, s.path.a)
	second := s.proxy(s.a, secondGrant, s.path.a)
	firstConn := requireEcho(s.t, s.ctx, first)
	defer firstConn.Close()
	secondConn := requireEcho(s.t, s.ctx, second)
	defer secondConn.Close()
	start := time.Now()
	require(s.t, "revoke only the first Source", s.provider.RevokeSource(s.ctx, source))
	expectClose(s.t, firstConn, start.Add(revocationBudget))
	require(s.t, "existing flow for the other Source still echoes", echo(secondConn))
	conn := requireEcho(s.t, s.ctx, second)
	_ = conn.Close()
	_, err := s.a.IssuePermit(s.ctx, firstGrant)
	reason(s.t, "the revoked Source cannot issue another Permit", err, v1.Reason_REASON_GRANT_REVOKED)
	_, err = s.a.IssuePermit(s.ctx, secondGrant)
	require(s.t, "the other Source still issues Permits", err)
	require(s.t, "close first Source proxy", first.Close())
	require(s.t, "close second Source proxy", second.Close())
	stage(s.t, "revoking one Source interrupted its stream and preserved the other Source")
}

func (s *scenario) checkDeviceRevocation(survivingGrant string) {
	s.t.Helper()
	grant := s.request(s.b, s.source(deviceScope(s.bRef)))
	s.approve(grant, deadlineAfter(5*time.Minute))
	a := s.proxy(s.a, survivingGrant, s.path.a)
	b := s.proxy(s.b, grant, s.path.b)
	aConn := requireEcho(s.t, s.ctx, a)
	defer aConn.Close()
	bConn := requireEcho(s.t, s.ctx, b)
	defer bConn.Close()
	permit, err := s.b.IssuePermit(s.ctx, grant)
	require(s.t, "issue device B Gate probe Permit", err)
	dial, release := s.path.gateDialer(s.t, s.ctx)
	defer release()
	start := time.Now()
	require(s.t, "revoke device B from the same account's device A", s.a.RevokeDevice(s.ctx, s.bSigner.ID))
	at := expectClose(s.t, bConn, start.Add(revocationBudget))
	eventually(s.t, s.ctx, revocationBudget, "revoked device listener closed", func() error {
		if !b.Closed() {
			return errors.New("still listening")
		}
		return nil
	})
	probe, err := dial(s.ctx)
	require(s.t, "connect directly to Gate after device revocation", err)
	defer probe.Close()
	deadline := time.Now().Add(revocationBudget)
	require(s.t, "bound revoked device proof", probe.SetDeadline(deadline))
	s.path.sendGateProof(s.t, probe, s.bSigner, permit, s.resource)
	expectClose(s.t, probe, deadline)
	_, err = s.b.IssuePermit(s.ctx, grant)
	reason(s.t, "revoked B cannot obtain a fresh Permit", err, v1.Reason_REASON_DEVICE_REVOKED)
	require(s.t, "device A's existing TCP stream survives device B revocation", echo(aConn))
	require(s.t, "close A's device revocation proxy", a.Close())
	require(s.t, "close B's device revocation proxy", b.Close())
	s.t.Logf("PASS device B disconnected after %s; pre-revocation Permit denied on a fresh challenge; device A still echoed", at.Sub(start).Round(time.Millisecond))
}

func (s *scenario) checkAbsoluteExpiry() {
	s.t.Helper()
	grant := s.request(s.a, s.source(deviceScope(s.aRef)))
	deadline := deadlineAfter(16 * time.Second)
	s.approve(grant, deadline)
	initial := s.proxy(s.a, grant, s.path.a)
	conn := requireEcho(s.t, s.ctx, initial)
	_ = conn.Close()
	proof := s.aSigner.proof.Load()
	waitUntil(s.t, s.ctx, time.Now().Add(2*time.Second))
	conn = requireEcho(s.t, s.ctx, initial)
	_ = conn.Close()
	if next := s.aSigner.proof.Load(); proof == nil || next == nil || proof.PermitHash != next.PermitHash ||
		proof.Nonce == next.Nonce {
		s.t.Fatal("TCP reconnect did not reuse the original Permit on a fresh challenge")
	}
	_, err := s.provider.ApproveGrant(s.ctx, grant, &v1.GrantApproval{Access: s.access, HardExp: timestamppb.New(deadline.Add(time.Minute))})
	reason(s.t, "approval cannot extend the deadline after the first connection", err, v1.Reason_REASON_INVALID_REQUEST)
	fresh := s.proxy(s.a, grant, s.path.a)
	if !initial.HardExp().Equal(deadline) || !fresh.HardExp().Equal(deadline) {
		s.t.Fatal("the original and re-opened proxy must use the exact same absolute deadline")
	}
	conn = requireEcho(s.t, s.ctx, fresh)
	defer conn.Close()
	if next := s.aSigner.proof.Load(); proof == nil || next == nil || proof.PermitHash == next.PermitHash {
		s.t.Fatal("the re-opened proxy did not use a freshly issued Permit")
	}
	gatePermit, err := s.a.IssuePermit(s.ctx, grant)
	require(s.t, "issue Permit for the independent Gate connection", err)
	dialGate, releaseGate := s.path.gateDialer(s.t, s.ctx)
	defer releaseGate()
	gateConn, err := dialGate(s.ctx)
	require(s.t, "dial the Gate without a VisitorProxy", err)
	defer gateConn.Close()
	require(s.t, "bound Gate proof", gateConn.SetDeadline(deadline.Add(-3*time.Second)))
	s.path.sendGateProof(s.t, gateConn, s.aSigner, gatePermit, s.resource)
	var status [1]byte
	_, err = io.ReadFull(gateConn, status[:])
	require(s.t, "observe Gate admission before the deadline", err)
	if status[0] != 1 {
		s.t.Fatal("Gate-only connection did not receive the admission receipt")
	}
	waitUntil(s.t, s.ctx, deadline.Add(-3*time.Second))
	require(s.t, "reconnected stream remains usable shortly before hard expiry", echo(conn))
	require(s.t, "Gate-only stream remains usable shortly before hard expiry", echo(gateConn))
	gateClosed := expectClose(s.t, gateConn, deadline.Add(2*time.Second))
	if gateClosed.Before(deadline) {
		s.t.Fatal("Gate closed a valid stream before the fixed deadline")
	}
	closed := expectClose(s.t, conn, deadline.Add(2*time.Second))
	if closed.Before(deadline) {
		s.t.Fatalf("reconnected flow disconnected before its deadline: %s < %s", closed, deadline)
	}
	eventually(s.t, s.ctx, time.Second, "expired VisitorProxy listener closed", func() error {
		conn, err := net.DialTimeout("tcp", fresh.Address(), time.Second)
		if errors.Is(err, syscall.ECONNREFUSED) {
			return nil
		}
		if err != nil {
			return err
		}
		_ = conn.Close()
		return errors.New("expired VisitorProxy still accepts TCP connections")
	})
	_, err = s.a.IssuePermit(s.ctx, grant)
	reason(s.t, "expired Grant cannot mint a new Permit", err, v1.Reason_REASON_GRANT_EXPIRED)
	before := s.path.target.accepted.Load()
	deniedConn, err := dialGate(s.ctx)
	require(s.t, "dial the Gate with an expired Permit", err)
	defer deniedConn.Close()
	rejectBy := time.Now().Add(3 * time.Second)
	require(s.t, "bound expired Gate proof", deniedConn.SetDeadline(rejectBy))
	s.path.sendGateProof(s.t, deniedConn, s.aSigner, gatePermit, s.resource)
	expectClose(s.t, deniedConn, rejectBy)
	if s.path.target.accepted.Load() != before {
		s.t.Fatal("expired Permit reached the protected target")
	}
	require(s.t, "reap original expiry proxy", initial.Close())
	require(s.t, "reap re-opened expiry proxy", fresh.Close())
	s.t.Logf("PASS reconnect preserved hard_exp=%s; Gate-only stream stopped after %s and expired Permit was denied",
		deadline.Format(time.RFC3339), gateClosed.Sub(deadline).Round(time.Millisecond))
}

func waitUntil(t *testing.T, ctx context.Context, when time.Time) {
	t.Helper()
	timer := time.NewTimer(time.Until(when))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		t.Fatalf("wait for scheduled TCP observation: %v", ctx.Err())
	case <-timer.C:
	}
}

func checkSensitiveRequest(t *testing.T, ctx context.Context, stack *stack, matrix *matrixServer, origin string) {
	provider := matrix.register(t, ctx, "provider_sensitive", "PROVIDER")
	visitor := matrix.register(t, ctx, "visitor_sensitive", "VISITOR")
	for _, device := range []*device{provider, visitor} {
		matrix.uploadDevice(t, ctx, device)
	}
	matrix.crossSign(t, ctx, provider)
	previous := matrix.crossSign(t, ctx, visitor)
	s := &scenario{
		t: t, ctx: ctx,
		provider: newClient(t, origin, &deviceSigner{device: *provider}),
		a:        newClient(t, origin, &deviceSigner{device: *visitor}),
	}
	register(t, ctx, s.provider)
	s.aRef = register(t, ctx, s.a).GetDevice().GetDeviceRef()
	endpoint := listenTCP(t)
	cert, err := core.NewGateCertificate()
	require(t, "create fixture endpoint certificate", err)
	pin, err := core.GateTLSFingerprint(cert)
	require(t, "get fixture endpoint fingerprint", err)
	s.access = &v1.ServiceAccess{Protocol: "TCP", Ports: []uint32{443}}
	service, err := s.provider.PublishService(ctx, &v1.PublishServiceRequest{Access: s.access,
		Name: "S2 sensitive request isolation",
		Endpoints: &v1.ServiceEndpoints{Direct: &v1.DirectServiceEndpoint{
			GateAddress: endpoint.Addr().String(), TlsSpkiSha256: pin,
		}},
	})
	require(t, "publish an endpoint without starting a Gate or watcher", err)
	s.resource = service.GetService().GetResourceRef()
	grant := s.request(s.a, s.source(deviceScope(s.aRef)))
	s.approve(grant, deadlineAfter(5*time.Minute))
	_, err = s.a.IssuePermit(ctx, grant)
	require(t, "issue a Permit before rotation without watchers", err)
	current := matrix.crossSign(t, ctx, visitor)
	if current == previous {
		t.Fatal("Synapse master key did not change")
	}
	_, err = s.a.IssuePermit(ctx, grant)
	reason(t, "Permit request detects rotation with no revocation watcher", err, v1.Reason_REASON_ACCOUNT_KEY_FROZEN)
	assertConfirmationRejected(t, ctx, stack, provider.MXID, previous, current)
	frozen := register(t, ctx, s.a).GetFrozen()
	if frozen.GetPreviousFingerprint() != previous || frozen.GetCurrentFingerprint() != current {
		t.Fatal("confirmation with the wrong account changed the frozen registration")
	}
	if register(t, ctx, s.provider).GetDevice() == nil {
		t.Fatal("confirmation with the wrong account affected its registration")
	}
	stage(t, "sensitive Permit request independently detected master-key rotation; correct fingerprints for the wrong account were rejected")
}

func confirmAccountCommand(mxid, previous, current string) []string {
	return []string{"exec", "-T", "control-plane", "/app/server", "s2-confirm-account-key",
		"-conf", "/app/config.yaml", "-mxid", mxid, "-previous", previous, "-current", current}
}

func assertConfirmationRejected(t *testing.T, ctx context.Context, stack *stack, mxid, previous, current string) {
	t.Helper()
	_, err := stack.compose(ctx, confirmAccountCommand(mxid, previous, current)...)
	failure, rejected := errors.AsType[*exec.ExitError](err)
	if !rejected || !strings.Contains(string(failure.Stderr), "account and frozen key fingerprints did not match") {
		t.Fatalf("local confirmation did not reject mismatched account or fingerprints: %v", err)
	}
}

func (s *scenario) checkFreeze(stack *stack, matrix *matrixServer, a, b *device, previous, grant string) {
	s.t.Helper()
	proxy := s.proxy(s.a, grant, s.path.a)
	active := requireEcho(s.t, s.ctx, proxy)
	defer active.Close()
	current := matrix.crossSign(s.t, s.ctx, a, b)
	if previous == current {
		s.t.Fatal("Synapse master key did not change")
	}
	start := time.Now()
	freezeCtx, cancel := context.WithDeadline(s.ctx, start.Add(revocationBudget))
	defer cancel()
	eventually(s.t, freezeCtx, revocationBudget, "changed Matrix master key freezes new Permit requests", func() error {
		_, err := s.a.IssuePermit(freezeCtx, grant)
		if failure, ok := errors.AsType[*core.HTTPError](err); ok && failure.Reason == v1.Reason_REASON_UNAVAILABLE.String() {
			return err
		}
		reason(s.t, "changed Matrix master key freezes new Permit requests", err, v1.Reason_REASON_ACCOUNT_KEY_FROZEN)
		return nil
	})
	expectClose(s.t, active, start.Add(revocationBudget))
	frozen := register(s.t, s.ctx, s.a)
	if frozen.GetDevice() != nil || frozen.GetFrozen().GetReason() != v1.Reason_REASON_ACCOUNT_KEY_FROZEN ||
		frozen.GetFrozen().GetPreviousFingerprint() != previous || frozen.GetFrozen().GetCurrentFingerprint() != current {
		s.t.Fatal("registration did not report the expected frozen account and exact fingerprints")
	}
	assertConfirmationRejected(s.t, s.ctx, stack, a.MXID, current, previous)
	if registered := register(s.t, s.ctx, s.a); registered.GetDevice() != nil || registered.GetFrozen().GetCurrentFingerprint() != current {
		s.t.Fatal("failed local confirmation changed the frozen account")
	}
	stack.run(s.t, s.ctx, confirmAccountCommand(a.MXID, previous, current)...)
	newRef := register(s.t, s.ctx, s.a).GetDevice().GetDeviceRef()
	if newRef == "" || newRef == s.aRef {
		s.t.Fatal("local confirmation did not require a fresh device registration")
	}
	_, err := s.a.IssuePermit(s.ctx, grant)
	reason(s.t, "local confirmation cannot restore the old Grant", err, v1.Reason_REASON_FORBIDDEN)
	newGrant := s.request(s.a, s.source(deviceScope(newRef)))
	s.approve(newGrant, deadlineAfter(5*time.Minute))
	restored := s.proxy(s.a, newGrant, s.path.a)
	conn := requireEcho(s.t, s.ctx, restored)
	_ = conn.Close()
	stage(s.t, "master-key rotation froze TCP and issuance; local confirmation restored TCP with a new Grant")
}
