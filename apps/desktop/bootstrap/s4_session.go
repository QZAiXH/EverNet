package bootstrap

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

// S4Chat needs the raw verifier. S2's PermitKeys only exposes S2 verification.
func filePermitKey(ctx context.Context, origin string) (string, ed25519.PublicKey, error) {
	client := newMatrixHealthClient()
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(origin, "/")+"/v1/s2/permitSigningKeys", nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Accept", "application/protojson")
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	var keys v1.GetPermitSigningKeysResponse
	if err != nil || resp.StatusCode != 200 || len(raw) > 65536 || protojson.Unmarshal(raw, &keys) != nil || keys.Issuer == "" || len(keys.Keys) == 0 {
		return "", nil, core.ErrHelperProtocol
	}
	key := keys.Keys[0]
	pub, err := base64.RawURLEncoding.Strict().DecodeString(key.GetPublicKey())
	if err != nil || len(pub) != ed25519.PublicKeySize || key.GetAlg() != "Ed25519" || key.GetKid() == "" {
		return "", nil, core.ErrHelperProtocol
	}
	return keys.Issuer, pub, nil
}

type fileService struct {
	snapshotMu  sync.Mutex
	starting    atomic.Int32
	downloading atomic.Bool
	ctx         context.Context
	tier        *core.EasyTier
	chat        *core.S4Chat
	done        chan struct{}
}

// Serialize sampling and publication so a delayed watcher cannot overwrite
// the snapshot taken at the end of a start or resume.
func (s *fileService) observeDownloads() <-chan struct{} {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
	snapshot, changed := s.chat.WatchTransfers()
	s.downloading.Store(snapshot.Capsule.Active > 0)
	return changed
}

// S4 persists the active row under its snapshot lock before notifying watchers.
// Keep the start visible to Quit until a fresh snapshot takes over.
func (s *fileService) trackDownload() func() {
	s.starting.Add(1)
	return func() {
		s.observeDownloads()
		s.starting.Add(-1)
	}
}

func fileCacheDir(origin, mxid, device string) string {
	profile := customHomeserverPath()
	if !filepath.IsAbs(profile) {
		return ""
	}
	id := sha256.Sum256([]byte(filepath.Base(profile) + "\x00" + origin + "\x00" + mxid + "\x00" + device))
	return filepath.Join(filepath.Dir(profile), "files", fmt.Sprintf("%x", id))
}

func (b *BootstrapBridge) openFiles(ctx context.Context, session *s2Session, caller matrixCaller, identity core.S3SessionIdentity, generation uint64) (*fileService, error) {
	if session.fileCacheDir == "" {
		return nil, core.ErrHelperProtocol
	}
	registration, err := session.client.EnsureRegistered(ctx)
	if err != nil {
		return nil, err
	}
	device := registration.GetDevice()
	if device.GetDeviceRef() == "" || device.GetMxid() != identity.MXID || device.GetDeviceId() != identity.DeviceID {
		return nil, s2Failure(v1.Reason_REASON_DEVICE_AUTH_INVALID)
	}
	if err := session.client.EnsureFileEncryptionKeyBound(ctx); err != nil {
		return nil, err
	}
	session.mu.Lock()
	config := session.config
	session.mu.Unlock()
	issuer, key, err := filePermitKey(ctx, config.origin)
	if err != nil {
		return nil, err
	}
	if _, ok := caller.(core.RevocationStateRPC); !ok {
		return nil, core.ErrHelperProtocol
	}
	session.mu.Lock()
	syncer, err := session.ensureRevocations(device.DeviceRef)
	session.mu.Unlock()
	if err != nil {
		return nil, err
	}
	cfg := core.S4ChatConfig{PauseInterrupted: true, CacheDir: session.fileCacheDir, PermitKey: key, Sync: syncer}
	cfg.PowerStateProvider = b.host.onBattery
	cfg.NetworkMeteredProvider = b.host.metered
	lifetime, stop := context.WithCancel(ctx)
	gate := fileGate{stop: stop, ctx: lifetime}
	if err := gate.start(session, config, &cfg, syncer, issuer, device.DeviceRef); err != nil {
		gate.shutdown()
		return nil, err
	}
	chat, err := b.s3Core.OpenS4Chat(lifetime, generation, cfg)
	if err != nil {
		gate.shutdown()
		return nil, err
	}
	service := &fileService{ctx: lifetime, tier: cfg.Tier, chat: chat, done: make(chan struct{})}
	// Include restored tasks before publishing this session to the host.
	changed := service.observeDownloads()
	b.mu.Lock()
	defer b.mu.Unlock()
	if ctx.Err() != nil || b.activeS3Locked() != generation {
		chat.Close()
		gate.shutdown()
		return nil, context.Canceled
	}
	b.host.files.Store(service)
	b.s2Sessions.Go(func() {
		defer b.host.files.CompareAndSwap(service, nil)
		for lifetime.Err() == nil {
			select {
			case <-lifetime.Done():
				return
			case <-changed:
				changed = service.observeDownloads()
			}
		}
	})
	b.s2Sessions.Go(func() {
		defer close(service.done)
		// A terminal sync error must close every reader and force a fresh restore.
		select {
		case <-lifetime.Done():
		case <-syncer.Done():
			reportFileWorkerError(lifetime, "sync_revocations", syncer.Err())
		}
		stop()
		chat.Close()
		gate.shutdown()
	})
	return service, nil
}

func chatCall[I s3Scoped](b *BootstrapBridge, raw json.RawMessage, call func(context.Context, *desktopFiles, *core.S4Chat, I) (any, error)) S2Result[any] {
	return serviceCall(b, raw, func(s *fileService, f *desktopFiles, in I) (any, error) {
		return call(s.ctx, f, s.chat, in)
	})
}

func (f *desktopFiles) ensureService(ctx context.Context) (*fileService, error) {
	f.init.Lock()
	defer f.init.Unlock()
	if f.service != nil && f.service.ctx.Err() != nil {
		<-f.service.done
		f.service = nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if f.service == nil {
		service, err := f.open(ctx)
		if err != nil {
			return nil, err
		}
		f.service = service
	}
	return f.service, nil
}

func serviceCall[I s3Scoped](b *BootstrapBridge, raw json.RawMessage, call func(*fileService, *desktopFiles, I) (any, error)) S2Result[any] {
	return fileCall(b, raw, func(ctx context.Context, f *desktopFiles, in I) (any, error) {
		service, err := f.ensureService(ctx)
		if err != nil {
			return nil, err
		}
		return call(service, f, in)
	})
}

func (b *BootstrapBridge) GetS4TransferSnapshot(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(_ context.Context, _ *desktopFiles, chat *core.S4Chat, _ s3Scope) (any, error) {
		return chat.GetS4TransferSnapshot(), nil
	})
}

type transferPolicyInput struct {
	s3Scope
	Policy struct {
		Contribute *bool           `json:"contribute"`
		Rate       json.RawMessage `json:"rate_limit_bytes_per_second"`
		Quota      *int64          `json:"cache_quota_bytes"`
		Battery    *bool           `json:"allow_on_battery"`
		Metered    *bool           `json:"allow_metered_network"`
		Manual     bool            `json:"manual_metered_network"`
	} `json:"policy"`
}

func (b *BootstrapBridge) SetS4TransferPolicy(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, in transferPolicyInput) (any, error) {
		p := in.Policy
		// Missing quota must never become a request to evict the entire cache.
		var rate *int64
		if p.Contribute == nil || p.Quota == nil || *p.Quota < 0 || p.Battery == nil || p.Metered == nil ||
			json.Unmarshal(p.Rate, &rate) != nil || rate != nil && *rate <= 0 {
			return nil, invalidFileInput
		}
		return nil, chat.SetS4TransferPolicy(ctx, core.S4TransferPolicy{
			Contribute: *p.Contribute, RateLimitBytesPerSecond: rate, CacheQuotaBytes: *p.Quota,
			AllowOnBattery: *p.Battery, AllowMeteredNetwork: *p.Metered, ManualMeteredNetwork: p.Manual,
		})
	})
}

// A destructive request must name exactly one generation. The default
// struct decoder folds case and lets a duplicate field override a stale one.
type clearCacheInput struct{ s3Scope }

func (in *clearCacheInput) UnmarshalJSON(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return invalidFileInput
	}
	if key, err := decoder.Token(); err != nil || key != "session_generation" {
		return invalidFileInput
	}
	if err := decoder.Decode(&in.Generation); err != nil || decoder.More() {
		return invalidFileInput
	}
	return nil
}

func (b *BootstrapBridge) ClearS4TransferCache(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, _ *desktopFiles, chat *core.S4Chat, _ clearCacheInput) (any, error) {
		return chat.ClearTransferCache(ctx)
	})
}
