package bootstrap

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type S2Config struct {
	meshAdapter    core.MeshSystemAdapter
	CorePath       string
	NetworkName    string
	NetworkSecret  string
	Relay          string
	DirectListenIP string
	origin         string
}

type S2Result[Value any] struct {
	OK     bool   `json:"ok"`
	Value  *Value `json:"value,omitzero"`
	Reason string `json:"reason,omitempty"`
}

type S2Registration struct {
	State               string `json:"state"`
	DeviceRef           string `json:"deviceRef,omitempty"`
	Reason              string `json:"reason,omitempty"`
	PreviousFingerprint string `json:"previousFingerprint,omitempty"`
	CurrentFingerprint  string `json:"currentFingerprint,omitempty"`
}

type s2Session struct {
	events       *core.DiagnosticEvents
	meshAdapter  core.MeshSystemAdapter
	mesh         *desktopMesh
	mu           sync.Mutex
	ctx          context.Context
	cancel       context.CancelFunc
	config       S2Config
	matrixID     string
	fileCacheDir string
	replayed     string
	client       *core.S2Client
	registration S2Registration
	blocked      v1.Reason
	published    atomic.Bool
	gates        map[string]*publishedGate
	closing      map[string]struct{}
	visitors     map[string]*core.VisitorProxy
	revocations  *core.RevocationSync
	tier         *core.EasyTier
	relay        string
}

func (b *BootstrapBridge) cancelS2Locked() {
	b.endS3Locked()
	b.s3Blocked = false
	if b.s2 != nil {
		b.s2.cancel()
		b.host.network.Store(nil)
		b.s2 = nil
	}
}

func (b *BootstrapBridge) stopS2() {
	b.mu.Lock()
	session := b.s2
	b.mu.Unlock()
	if session != nil {
		session.mu.Lock()
		session.withdrawServices()
		session.mu.Unlock()
	}
	b.mu.Lock()
	b.cancelS2Locked()
	b.mu.Unlock()
	b.s2Sessions.Wait()
}

func (b *BootstrapBridge) s2SessionLocked() (*s2Session, error) {
	if b.host.admissionPaused() || b.host.draining.Load() || b.matrix == nil || b.account == nil || b.account.VerificationState != "verified" ||
		b.logout != logoutIdle || b.s2LogoutUnknown {
		return nil, s2Failure(v1.Reason_REASON_DEVICE_AUTH_REQUIRED)
	}
	if b.ctx.Err() != nil {
		return nil, b.ctx.Err()
	}
	if b.s2 != nil {
		return b.s2, nil
	}
	client, err := core.NewS2Client(b.s2Config.origin, b.matrix, 5*time.Second)
	if err != nil {
		return nil, err
	}
	client.AdmissionPaused = b.host.admissionPaused
	ctx, cancel := context.WithCancel(b.ctx)
	session := &s2Session{
		events: &b.events, meshAdapter: b.s2Config.meshAdapter, ctx: ctx, cancel: cancel, config: b.s2Config, matrixID: b.account.DeviceID, client: client,
		fileCacheDir: fileCacheDir(b.s2Config.origin, b.account.MXID, b.account.DeviceID),
		registration: S2Registration{State: "unregistered"},
		gates:        make(map[string]*publishedGate), closing: make(map[string]struct{}), visitors: make(map[string]*core.VisitorProxy),
	}
	b.s2 = session
	b.host.network.Store(session)
	b.s2Sessions.Go(func() {
		<-ctx.Done()
		session.mu.Lock()
		defer session.mu.Unlock()
		session.stopNetworking()
		client.Close()
	})
	return session, nil
}

type s2Failure v1.Reason

func (reason s2Failure) Error() string { return v1.Reason(reason).String() }

func s2Reason(err error) v1.Reason {
	var failure s2Failure
	if errors.As(err, &failure) {
		return v1.Reason(failure)
	}
	var httpErr *core.HTTPError
	if errors.As(err, &httpErr) {
		if reason := v1.Reason(v1.Reason_value[httpErr.Reason]); reason != v1.Reason_REASON_UNSPECIFIED {
			return reason
		}
	}
	return v1.Reason_REASON_UNAVAILABLE
}

func s2Call[Value any](b *BootstrapBridge, registered bool, action func(*s2Session) (Value, error)) S2Result[Value] {
	b.operations.Lock()
	defer b.operations.Unlock()
	return s2CallLocked(b, registered, nil, action)
}

// Caller holds operations across the full desktop action.
func s2CallLocked[Value any](b *BootstrapBridge, registered bool, revision *uint64, action func(*s2Session) (Value, error)) S2Result[Value] {
	b.mu.Lock()
	if revision != nil && b.sessionRevision != *revision {
		b.mu.Unlock()
		return S2Result[Value]{Reason: v1.Reason_REASON_DEVICE_AUTH_REQUIRED.String()}
	}
	session, err := b.s2SessionLocked()
	b.mu.Unlock()
	if err != nil {
		return S2Result[Value]{Reason: s2Reason(err).String()}
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.ctx.Err() != nil {
		return S2Result[Value]{Reason: v1.Reason_REASON_DEVICE_AUTH_REQUIRED.String()}
	}
	if registered && session.registration.State != "registered" {
		return S2Result[Value]{Reason: session.registrationFailure().String()}
	}
	value, err := action(session)
	session.published.Store(len(session.gates) > 0)
	if session.ctx.Err() != nil {
		return S2Result[Value]{Reason: v1.Reason_REASON_DEVICE_AUTH_REQUIRED.String()}
	}
	if err != nil {
		var rpc *core.HelperRPCError
		if errors.As(err, &rpc) && rpc.Code == matrixNoSession {
			b.mu.Lock()
			if b.s2 == session {
				b.endedGeneration = max(b.endedGeneration, b.generation)
				b.logout = logoutNeedsRestore
				b.setAccountLocked(nil)
				b.requestProbeLocked()
			}
			b.mu.Unlock()
			return S2Result[Value]{Reason: v1.Reason_REASON_DEVICE_AUTH_REQUIRED.String()}
		}
		reason := s2Reason(err)
		b.blockChatOnIdentityFailure(session, reason)
		session.recordFailure(reason)
		return S2Result[Value]{Reason: reason.String()}
	}
	return S2Result[Value]{OK: true, Value: &value}
}

// Caller holds session.mu. Only terminal identity failures also end chat.
func (b *BootstrapBridge) blockChatOnIdentityFailure(session *s2Session, reason v1.Reason) bool {
	switch reason {
	case v1.Reason_REASON_ACCOUNT_KEY_FROZEN, v1.Reason_REASON_DEVICE_AUTH_INVALID, v1.Reason_REASON_DEVICE_REVOKED:
		b.mu.Lock()
		if b.s2 == session {
			b.blockS3Locked()
		}
		b.mu.Unlock()
		return true
	}
	return false
}

func (session *s2Session) registrationFailure() v1.Reason {
	if session.blocked != v1.Reason_REASON_UNSPECIFIED {
		return session.blocked
	}
	return v1.Reason_REASON_DEVICE_AUTH_REQUIRED
}

func (session *s2Session) recordFailure(reason v1.Reason) {
	switch reason {
	case v1.Reason_REASON_ACCOUNT_KEY_FROZEN:
		session.stopNetworking()
		session.blocked = reason
		if session.registration.State == "frozen" {
			return
		}
		session.registration = S2Registration{State: "unregistered"}
	case v1.Reason_REASON_DEVICE_AUTH_INVALID, v1.Reason_REASON_DEVICE_REVOKED, v1.Reason_REASON_DEVICE_AUTH_REQUIRED:
		session.stopNetworking()
		session.registration = S2Registration{State: "unregistered"}
		session.blocked = reason
	}
}

func registrationView(reply *v1.RegisterDeviceResponse) S2Registration {
	if frozen := reply.GetFrozen(); frozen != nil {
		return S2Registration{
			State: "frozen", Reason: frozen.GetReason().String(),
			PreviousFingerprint: frozen.GetPreviousFingerprint(), CurrentFingerprint: frozen.GetCurrentFingerprint(),
		}
	}
	return S2Registration{State: "registered", DeviceRef: reply.GetDevice().GetDeviceRef()}
}

func (b *BootstrapBridge) GetS2Registration() S2Result[S2Registration] {
	return s2Call(b, false, func(session *s2Session) (S2Registration, error) {
		b.mu.Lock()
		retryReset := b.s2 == session && b.pendingIdentityResetReason != ""
		b.mu.Unlock()
		if retryReset {
			return b.registerS2Device(session)
		}
		if session.registration.State == "registered" {
			if _, err := session.client.ListSpaces(session.ctx); err != nil {
				return S2Registration{}, err
			}
		} else if session.registration.State == "unregistered" &&
			(session.blocked == v1.Reason_REASON_UNSPECIFIED || session.blocked == v1.Reason_REASON_ACCOUNT_KEY_FROZEN) {
			b.mu.Lock()
			managedChat := b.s2 == session && (b.activeS3Locked() != 0 ||
				(b.s3Blocked && session.blocked == v1.Reason_REASON_ACCOUNT_KEY_FROZEN)) && b.s3Capable &&
				b.account != nil && managedS3Homeserver(b.account.HomeserverURL, b.homeserver.DefaultURL)
			b.mu.Unlock()
			if managedChat {
				reply, err := session.client.EnsureRegistered(session.ctx)
				if err != nil {
					return S2Registration{}, err
				}
				registration := registrationView(reply)
				if registration.State == "frozen" || session.blocked == v1.Reason_REASON_UNSPECIFIED {
					b.applyS2Registration(session, registration, false)
				}
			}
		}
		if session.blocked == v1.Reason_REASON_ACCOUNT_KEY_FROZEN && session.registration.State != "frozen" {
			return S2Registration{}, s2Failure(v1.Reason_REASON_ACCOUNT_KEY_FROZEN)
		}
		return session.registration, nil
	})
}

func (b *BootstrapBridge) applyS2Registration(session *s2Session, registration S2Registration, explicit bool) {
	if session.registration != registration && (session.revocations == nil || session.revocations.DeviceRef() != registration.DeviceRef || registration.State != "registered") {
		session.stopNetworking()
	}
	session.blocked = v1.Reason_REASON_UNSPECIFIED
	if registration.State == "frozen" {
		session.blocked = v1.Reason_REASON_ACCOUNT_KEY_FROZEN
	}
	session.registration = registration
	if registration.State == "registered" {
		session.replayWithdrawals(registration.DeviceRef)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.s2 != session {
		return
	}
	b.pendingIdentityResetReason = ""
	b.activeS3Locked()
	if registration.State == "frozen" {
		b.blockS3Locked()
	} else if explicit && b.s3Blocked {
		b.s3Blocked = false
		b.startS3Locked()
	}
}

func (b *BootstrapBridge) RegisterS2Device() S2Result[S2Registration] {
	return s2Call(b, false, b.registerS2Device)
}

func (b *BootstrapBridge) registerS2Device(session *s2Session) (S2Registration, error) {
	reply, err := session.client.RegisterDevice(session.ctx)
	if err != nil {
		return S2Registration{}, err
	}
	registration := registrationView(reply)
	b.applyS2Registration(session, registration, true)
	return registration, nil
}

func (b *BootstrapBridge) RevokeS2Device(deviceID string) S2Result[any] {
	return s2Call(b, true, func(session *s2Session) (any, error) {
		if deviceID == "" {
			return nil, s2Failure(v1.Reason_REASON_INVALID_REQUEST)
		}
		if err := session.client.RevokeDevice(session.ctx, deviceID); err != nil {
			return nil, err
		}
		if deviceID == session.matrixID {
			b.mu.Lock()
			if b.s2 == session {
				b.blockS3Locked()
			}
			b.mu.Unlock()
			session.recordFailure(v1.Reason_REASON_DEVICE_REVOKED)
		}
		return nil, nil
	})
}
