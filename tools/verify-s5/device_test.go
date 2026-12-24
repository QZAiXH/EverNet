package verifys5

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type chatDevice struct {
	identity
	password string
	ref      string
	syncer   *core.RevocationSync
	crashed  bool
	fixture  *fixture
	session  uint64
	chat     core.S3Core
	client   *core.S2Client
	files    *core.S4Chat
	helper   *core.Helper
	cache    string
	stop     func()
}

func (f *fixture) device(t *testing.T) *chatDevice {
	profile := "chat" + randomHex(6)
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s5."+profile)
	h := startHelper(t, profile)
	password := randomHex(24)
	f.samples = append(f.samples, []byte(password))
	d := &chatDevice{password: password, fixture: f,
		identity: registerSession(t, h, f.matrix, password), helper: h, cache: filepath.Join(f.root, profile, "files")}
	return f.openDevice(t, d)
}

func (f *fixture) openDevice(t *testing.T, d *chatDevice) *chatDevice {
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	h := d.helper
	var err error
	d.client, err = core.NewS2Client(f.origin, h, 22*time.Second)
	require(t, "start control client", err)
	var stopGate func()
	d.stop = sync.OnceFunc(func() {
		if stopGate != nil {
			stopGate()
		}
		if d.files != nil {
			d.files.Close()
		}
		d.chat.EndSession(d.session)
		d.client.Close()
		stop()
		if err := h.Close(); err != nil && !(d.crashed && errors.Is(err, core.ErrHelperExited)) {
			t.Error(err)
		}
	})
	t.Cleanup(d.stop)
	d.session, err = d.chat.StartSession(ctx, d.client, core.S3SessionIdentity{HelperGeneration: d.Generation, MXID: d.MXID, DeviceID: d.Device,
		HomeserverURL: f.matrix, ManagedHomeserverURL: f.matrix})
	require(t, "start chat", err)
	h.OnNotification(func(note core.HelperNotification) { d.chat.ObserveHelperNotification(d.session, note) })
	reg, err := d.client.EnsureRegistered(ctx)
	require(t, "register device", err)
	require(t, "bind device", d.client.EnsureFileEncryptionKeyBound(ctx))

	d.ref = reg.GetDevice().DeviceRef
	d.syncer, err = d.client.StartRevocationSync(ctx, d.ref)
	require(t, "start unified stream", err)

	pool := &core.S4SeedPool{Endpoints: &v1.S4SeederEndpoints{}}
	key := f.key.Public().(ed25519.PublicKey)
	gate := core.NewS4FileGate(core.S4FileGateConfig{PermitPublicKey: key, PermitIssuer: f.origin, SeederRef: d.ref, Synchronizer: d.syncer, BlockStore: pool})
	pool.Endpoints.DirectAddress, pool.Endpoints.DirectSpkiSha256, stopGate = startDirect(t, gate)
	cfg := core.S4ChatConfig{CacheDir: d.cache, PermitKey: key, Sync: d.syncer, Seeds: pool}
	d.files, err = d.chat.OpenS4Chat(ctx, d.session, cfg)
	require(t, "open files", err)
	return d
}

func chatValue[V any](t *testing.T, step string, r core.S3Result[V]) V {
	t.Helper()
	if !r.OK || r.Value == nil {
		t.Fatalf("%s: %s", step, r.Reason)
	}
	return *r.Value
}

func (d *chatDevice) verify(t *testing.T, peer *chatDevice) {
	ctx := t.Context()
	card := chatValue(t, "get contact", peer.chat.GetContactCard(ctx, peer.session))
	contact := chatValue(t, "inspect contact", d.chat.InspectContactCard(ctx, d.session, card))
	chatValue(t, "verify contact", d.chat.VerifyContact(ctx, d.session, contact))
}

func awaitChat(t *testing.T, step string, ready func() bool) {
	t.Helper()
	eventually(t, t.Context(), 45*time.Second, step, func() error {
		if ready() {
			return nil
		}
		return errors.New("still pending")
	})
}

func (d *chatDevice) accept(t *testing.T, room, anchor string) string {
	ctx := t.Context()
	awaitChat(t, "invite", func() bool {
		page := d.chat.ListRoomInvites(ctx, d.session, core.S3PageRequest{})
		if page.OK && page.Value != nil {
			for _, item := range page.Value.Items {
				if item.RoomID == room && item.InviteEventID == anchor {
					return true
				}
			}
		}
		return false
	})
	return chatValue(t, "accept", d.chat.AcceptRoomInvite(ctx, d.session, room, anchor)).JoinEventID
}

// Card and metadata reads each revalidate room admission. An earlier
// successful read does not guarantee that the next lookup is ready.
func timelineReady(t *testing.T, err error) bool {
	t.Helper()
	var admission *core.HelperRPCError
	if errors.As(err, &admission) && admission.Code == -32016 {
		return false
	}
	require(t, "read attachment timeline", err)
	return true
}

func (d *chatDevice) card(t *testing.T, room, event string) core.S4AttachmentCard {
	var found core.S4AttachmentCard
	awaitChat(t, "recipient attachment", func() bool {
		page, err := d.files.ListAttachmentCards(t.Context(), room, core.S3PageRequest{})
		if !timelineReady(t, err) {
			return false
		}
		for _, card := range page.Items {
			if card.EventID == event && card.Access == "available" {
				found = card
				return true
			}
		}
		return false
	})
	return found
}

func (d *chatDevice) download(t *testing.T, ref core.S4SourceRef, want []byte) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	id, err := d.files.StartFileDownload(ctx, ref)
	require(t, "start download", err)
	for {
		snap, changed := d.files.WatchTransfers()
		for _, task := range snap.Tasks {
			if task.ID != id {
				continue
			}
			switch task.Status {
			case "completed":
				path := filepath.Join(t.TempDir(), "saved")
				require(t, "save", d.files.SaveFileToPath(ctx, ref, path))
				got, err := os.ReadFile(path)
				require(t, "read saved file", err)
				if !bytes.Equal(got, want) {
					t.Fatal("downloaded bytes differ")
				}
				return
			case "failed", "paused":
				t.Fatalf("download %s: %+v", task.Status, task.Error)
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func startDirect(t *testing.T, g *core.S4FileGate) (addr, pin string, stop func()) {
	l := mustListen(t)
	cert, err := core.NewGateCertificate()
	require(t, "certificate", err)
	pin, err = core.GateTLSFingerprint(cert)
	require(t, "pin", err)
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	go func() { done <- g.ServeDirect(ctx, l, cert) }()
	stop = func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("stop file gate: %v", err)
		}
	}
	return l.Addr().String(), pin, stop
}
