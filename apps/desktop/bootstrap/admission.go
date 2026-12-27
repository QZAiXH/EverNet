package bootstrap

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

type logoutState uint8

const (
	logoutIdle logoutState = iota
	logoutNeedsRestore
	logoutCleanupPending
)

// sessionAdmission belongs to one bridge. Locked methods require BootstrapBridge.mu
// unless specified otherwise. Acquire only in this order:
// operations (serializes helper transitions), s2Session.mu, BootstrapBridge.mu,
// desktopHost.mu. Release the bridge lock before entering a network session
// or waiting for RPCs. Mesh updates take desktopMesh.mu without bridge or
// host locks. Native events and proxy callbacks never wait for operations.
type sessionAdmission struct {
	operations sync.Mutex
	host       desktopHost

	// Native callbacks publish these independently of a blocked helper RPC.
	screenLocked  atomic.Bool
	keyringLocked atomic.Bool
	reconnecting  atomic.Bool

	// Guarded by BootstrapBridge.mu alongside the sessions they identify.
	account           *Account
	sessionGeneration uint64
	sessionRevision   uint64
	endedGeneration   uint64
	logout            logoutState
	restoring         bool
	s2LogoutUnknown   bool
}

// Screen locking only pauses system mesh. Network recovery closes new flows
// while retaining the current mesh and its grant deadlines.
func (a *sessionAdmission) meshPaused() bool {
	return a.screenLocked.Load() || a.keyringLocked.Load()
}

func (a *sessionAdmission) meshStartBlocked() bool {
	return a.meshPaused() || a.reconnecting.Load()
}

func (a *sessionAdmission) admissionPaused() bool {
	return a.keyringLocked.Load() || a.reconnecting.Load()
}

func (a *sessionAdmission) networkBlocked() bool {
	return a.admissionPaused() || a.host.draining.Load()
}

func (a *sessionAdmission) recoveryBlocked() bool {
	return a.keyringLocked.Load() || a.host.draining.Load()
}

// SetSystemMeshPaused is native-only. A locked desktop cannot admit new flows.
func SetSystemMeshPaused(b *BootstrapBridge, paused bool) {
	b.screenLocked.Store(paused)
	b.syncSystemMeshPaused()
}

func (b *BootstrapBridge) syncSystemMeshPaused() {
	if m := b.host.mesh.Load(); m != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		// Read both inputs under the mesh lock so concurrent events cannot
		// overwrite a newer pause decision with an older snapshot.
		m.paused = b.meshPaused()
		if m.engine != nil {
			m.engine.SetPaused(m.paused)
		}
	}
}

func (b *BootstrapBridge) setKeyring(state string) {
	h := &b.host
	h.mu.Lock()
	if h.state.Keyring == state {
		h.mu.Unlock()
		return
	}
	if state == "awaiting_unlock" {
		b.events.Helper("KEYRING_LOCKED")
	} else {
		b.events.Helper(state)
	}
	h.state.Keyring = state
	b.keyringLocked.Store(state != "ready")
	snapshot, platform := h.state, h.platform
	h.mu.Unlock()
	b.syncSystemMeshPaused()
	if platform != nil {
		platform.Notify(snapshot)
	}
}

func (b *BootstrapBridge) finishUnlock() {
	if !b.keyringLocked.Load() {
		return
	}
	b.setKeyring("ready")
	b.host.mu.Lock()
	b.scheduleRecoveryLocked()
	b.host.mu.Unlock()
}

func (b *BootstrapBridge) RetryUnlock() HostState {
	b.operations.Lock()
	defer b.operations.Unlock()
	if b.keyringLocked.Load() && !b.host.draining.Load() {
		b.setKeyring("probing_keyring")
		if b.ensureUnlockHelper != nil {
			b.ensureUnlockHelper()
		}
		if err := b.restoreSession(); err != nil {
			b.setKeyring("awaiting_unlock")
		} else {
			b.finishUnlock()
			b.mu.Lock()
			b.startS3Locked()
			b.mu.Unlock()
		}
	}
	return b.GetHostState()
}

func (a *sessionAdmission) sessionStateLocked() string {
	if a.restoring {
		return "restoring"
	}
	if a.logout != logoutIdle {
		return "unavailable"
	}
	return "ready"
}

func (a *sessionAdmission) verifiedLocked() bool {
	return a.logout == logoutIdle && a.account != nil && a.account.VerificationState == "verified"
}

func (a *sessionAdmission) currentRevisionLocked(revision uint64) bool {
	return a.sessionRevision == revision && a.logout == logoutIdle
}

func (a *sessionAdmission) networkIdentityLocked() bool {
	return a.verifiedLocked() && !a.s2LogoutUnknown
}

func (a *sessionAdmission) canCallMatrix(method string) bool {
	// A locked cold start must still let the helper persist logout intent.
	return !a.keyringLocked.Load() || method == "auth.restore_session" || method == "auth.logout"
}

func (a *sessionAdmission) requireRestoreLocked() {
	if a.logout == logoutIdle {
		a.logout = logoutNeedsRestore
	}
}

func (b *BootstrapBridge) invalidateSessionLocked() {
	b.logout = logoutNeedsRestore
	b.setAccountLocked(nil)
}

func (b *BootstrapBridge) endGenerationLocked(state logoutState) {
	b.logout = state
	b.endedGeneration = max(b.endedGeneration, b.sessionGeneration)
	b.setAccountLocked(nil)
}

func (a *sessionAdmission) shouldRestoreLocked() bool {
	return a.logout != logoutIdle && !a.keyringLocked.Load()
}

func (a *sessionAdmission) restoreBeforeLogoutLocked() bool {
	return a.logout == logoutNeedsRestore && !a.keyringLocked.Load()
}

func (b *BootstrapBridge) beginHelperLocked() {
	b.restoring = true
	b.invalidateSessionLocked()
	b.endedGeneration = 0
}

func (b *BootstrapBridge) finishProbeLocked(reconnected bool) {
	b.restoring = false
	b.startS3Locked()
	if generation := b.activeS3Locked(); reconnected && generation != 0 {
		b.s3Core.Refresh(generation)
	}
}

func (b *BootstrapBridge) restoreSession() error {
	b.mu.Lock()
	b.restoring = true
	b.mu.Unlock()
	var account *matrixAccount
	err := b.callMatrix("auth.restore_session", nil, &account)
	if err == nil && account != nil && (account.MXID == "" || account.DeviceID == "") {
		err = core.ErrHelperProtocol
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.restoring = false
	rpc, _ := errors.AsType[*core.HelperRPCError](err)
	switch {
	case err == nil:
		if b.confirmAccountLocked(account) {
			b.startS3Locked()
		}
	case errors.Is(err, errKeyringLocked):
		// The helper still owns the profile, pending login and any live session.
	case rpc != nil && rpc.Code == matrixLogoutCleanupPending:
		b.endGenerationLocked(logoutCleanupPending)
	case b.admissionPaused() && b.verifiedLocked() &&
		(rpc == nil || (rpc.Code != matrixNoSession && rpc.Code != matrixAuthenticationFailed)):
		// An inconclusive unlock or reconnect probe leaves admission paused. Keep the
		// session that owns the mesh until the helper confirms its state.
	default:
		b.logout = logoutNeedsRestore
		b.endS3Locked()
	}
	return err
}

func (b *BootstrapBridge) confirmAccountLocked(account *matrixAccount) bool {
	if !b.setAccountLocked(account) {
		return false
	}
	b.logout = logoutIdle
	return true
}

func (b *BootstrapBridge) setAccountLocked(account *matrixAccount) bool {
	if account != nil && b.endedGeneration != 0 && account.Generation <= b.endedGeneration {
		return false
	}
	previousURL := b.effectiveHomeserverLocked()
	newSession := account != nil && (b.account == nil || b.sessionGeneration != account.Generation ||
		b.account.DeviceID != account.DeviceID || b.account.MXID != account.MXID ||
		b.account.HomeserverURL != account.HomeserverURL)
	trustChanged := account != nil && !newSession && b.account.VerificationState != account.VerificationState
	if newSession || trustChanged || (account == nil && b.account != nil) {
		b.cancelS2Locked()
		b.s2Withdrawal = nil
		b.pendingMatrixSignOuts = nil
		b.pendingIdentityResetReason = ""
		b.sessionRevision++
	}
	if account == nil || newSession {
		b.promptDismissed = false
		b.verification = nil
		b.s2LogoutUnknown = false
	}
	if trustChanged && account.VerificationState != "verified" && b.verification != nil && b.verification.Stage == "done" {
		b.verification = nil
	}
	if account == nil {
		b.account = nil
		b.sessionGeneration = 0
	} else {
		b.account = &account.Account
		b.sessionGeneration = account.Generation
		if newSession {
			b.logout = logoutIdle
		}
	}
	if previousURL != b.effectiveHomeserverLocked() {
		b.clearHomeserverProbeLocked()
	}
	b.startS3Locked()
	return true
}

func (b *BootstrapBridge) observeSessionLocked(state *matrixAccount, loggedOut bool) {
	affectsS3 := b.s3 != nil && b.sessionGeneration != 0 && state.Generation >= b.sessionGeneration
	if loggedOut {
		if state.Generation > b.endedGeneration {
			b.endedGeneration = state.Generation
			if b.sessionGeneration <= state.Generation {
				b.requireRestoreLocked()
				if b.sessionGeneration == state.Generation || affectsS3 {
					b.setAccountLocked(nil)
				}
				if affectsS3 {
					b.requestProbeLocked()
				}
			}
		}
	} else if b.s3 != nil && state.Generation > b.sessionGeneration {
		b.invalidateSessionLocked()
		b.requestProbeLocked()
	} else if b.account != nil && state.Generation == b.sessionGeneration &&
		state.DeviceID == b.account.DeviceID && state.MXID == b.account.MXID {
		b.setAccountLocked(state)
	}
}

func (a *sessionAdmission) logoutRequiredLocked(restoreErr error) (bool, error) {
	if restoreErr != nil && a.logout != logoutCleanupPending {
		return false, restoreErr
	}
	return a.account != nil || a.logout != logoutIdle, nil
}

func (b *BootstrapBridge) finishLogoutLocked(err error, generation uint64, withdrawal *s2ServiceWithdrawal) bool {
	rpc, _ := errors.AsType[*core.HelperRPCError](err)
	cleanupPending := rpc != nil && rpc.Code == matrixLogoutCleanupPending
	ended := err == nil || cleanupPending
	b.s2LogoutUnknown = !ended
	b.s3Suspended = false
	switch {
	case err == nil:
		b.endGenerationLocked(logoutIdle)
	case cleanupPending:
		b.endGenerationLocked(logoutCleanupPending)
	default:
		if rpc == nil || (rpc.Code != matrixRequestFailed && rpc.Code != matrixAuthenticationFailed) {
			b.logout = logoutNeedsRestore
		}
		if b.account != nil && b.sessionGeneration == generation {
			b.s2Withdrawal = withdrawal
		}
	}
	b.cancelS2Locked()
	return ended
}

func (b *BootstrapBridge) resolveIdentityReset(err error) {
	rpc, _ := errors.AsType[*core.HelperRPCError](err)
	if rpc != nil && rpc.Code == matrixAuthenticationFailed {
		return
	}
	b.mu.Lock()
	b.cancelS2Locked()
	b.mu.Unlock()
	b.s2Sessions.Wait()
	if err != nil {
		b.mu.Lock()
		b.logout = logoutNeedsRestore
		b.requestProbeLocked()
		b.mu.Unlock()
	}
}

type connectivityEvent uint8

const (
	systemSuspended connectivityEvent = iota
	systemResumed
	networkOffline
	networkOnline
)

// Native callbacks close admission immediately. Only the newest online
// transition may reopen it, even if an earlier RPC is still completing.
func (b *BootstrapBridge) changeConnectivity(event connectivityEvent) {
	h := &b.host
	h.mu.Lock()
	if h.cancelRecovery != nil {
		h.cancelRecovery()
	}
	switch event {
	case systemSuspended, systemResumed:
		h.suspended = event == systemSuspended
	case networkOffline, networkOnline:
		h.offline = event == networkOffline
	}
	b.reconnecting.Store(true)
	h.state.Reconnecting = true
	state := h.state
	b.scheduleRecoveryLocked()
	h.mu.Unlock()
	h.platform.Notify(state)
}

// Caller holds desktopHost.mu.
func (b *BootstrapBridge) scheduleRecoveryLocked() {
	h := &b.host
	if !b.reconnecting.Load() || h.suspended || h.offline || b.recoveryBlocked() {
		return
	}
	ctx, cancel := context.WithCancel(b.ctx)
	h.cancelRecovery = cancel
	go func() {
		defer cancel()
		for ctx.Err() == nil && !b.recoveryBlocked() {
			b.operations.Lock()
			err := b.reconnect(ctx)
			b.operations.Unlock()
			if err == nil || ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(s3ProbeInterval):
			}
		}
	}()
}

func (b *BootstrapBridge) canRegisterForRecoveryLocked() bool {
	_, supported := b.matrix.(core.RevocationStateRPC)
	return supported && !b.s3Blocked && b.s3Capable && b.networkIdentityLocked() &&
		managedS3Homeserver(b.account.HomeserverURL, b.homeserver.DefaultURL)
}

// Catch-up precedes restore. Only the session that survived restore may
// reuse the stream, and chat must refresh before visitors can reconnect.
func (b *BootstrapBridge) restoreForReconnect(ctx context.Context, session *s2Session, chat core.ChatRevocations) (*s2Session, error) {
	if err := b.restoreSession(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if b.s2 != session {
		session = nil
		chat = nil
	}
	if session != nil && b.networkIdentityLocked() {
		b.startS3WithSessionLocked(session)
	}
	messaging := b.s3
	b.mu.Unlock()
	if messaging == nil {
		return session, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-messaging.ctx.Done():
		return nil, messaging.ctx.Err()
	case <-messaging.ready:
	}
	if chat != nil {
		b.s3Core.BindRevocations(messaging.generation, chat)
	}
	return session, b.s3Core.RefreshAndWait(ctx, messaging.generation)
}

// Serialize reopening with native events. A newer event cancels ctx under
// this same lock. Keep Reconnecting visible until services have resumed.
func (a *sessionAdmission) reopenAdmission(ctx context.Context) bool {
	a.host.mu.Lock()
	defer a.host.mu.Unlock()
	if ctx.Err() != nil || a.recoveryBlocked() {
		return false
	}
	a.reconnecting.Store(false)
	return true
}

func (b *BootstrapBridge) finishReconnect(ctx context.Context) error {
	h := &b.host
	b.mu.Lock()
	b.startS3Locked()
	b.requestProbeLocked()
	b.mu.Unlock()
	h.mu.Lock()
	if ctx.Err() != nil {
		h.mu.Unlock()
		return ctx.Err()
	}
	h.state.Reconnecting = false
	state := h.state
	h.mu.Unlock()
	h.platform.Notify(state)
	return nil
}

func (a *sessionAdmission) currentGenerationLocked(generation uint64) bool {
	return a.account != nil && a.sessionGeneration == generation && a.logout == logoutIdle
}
