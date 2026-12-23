package verifys4

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

func (f *fixture) chatRoom(t *testing.T, kind string, owner *chatDevice, guests ...*chatDevice) (string, string) {
	ctx := t.Context()
	for _, guest := range guests {
		owner.verify(t, guest)
		guest.verify(t, owner)
	}
	var room, space string
	switch kind {
	case "direct":
		invite := chatValue(t, "start direct", owner.chat.StartDirectChat(ctx, owner.session, guests[0].MXID))
		room = invite.RoomID
		guests[0].accept(t, room, invite.InviteEventID)
	case "temporary":
		room = chatValue(t, "create temporary", owner.chat.CreateTemporaryRoom(ctx, owner.session, "S4 temporary")).RoomID
	case "space":
		created, err := owner.client.CreateSpace(ctx, &v1.CreateSpaceRequest{Name: "S4 associated"})
		require(t, "create space", err)
		space = created.GetSpace().GetSpaceId()
		for _, guest := range guests {
			invite := chatValue(t, "create invite", owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, nil))
			joined, err := guest.client.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: invite.Code})
			require(t, "join space", err)
			if joined.GetSpace().GetSpaceId() != space {
				t.Fatal("wrong space")
			}
		}
		bound := chatValue(t, "bind room", owner.chat.CreateSpaceRoom(ctx, owner.session, space, "S4 associated"))
		if bound.BindingID == "" || bound.SpaceID != space {
			t.Fatal("missing binding")
		}
		room = bound.RoomID
	default:
		t.Fatal("unknown chat kind")
	}
	if kind != "direct" {
		for _, guest := range guests {
			invite := chatValue(t, "invite member", owner.chat.InviteToRoom(ctx, owner.session, room, guest.MXID))
			guest.join = guest.accept(t, room, invite.InviteEventID)
		}
	}
	awaitChat(t, "reciprocal admission", func() bool {
		ready := true
		for _, d := range append([]*chatDevice{owner}, guests...) {
			result := d.chat.ConfirmRoomMembers(ctx, d.session, room)
			if !result.OK || result.Value == nil || len(*result.Value) != 0 {
				ready = false
			}
		}
		return ready
	})
	return room, space
}

func (f *fixture) chatMedia(t *testing.T, kind string) {
	owner, guest := f.chatDevice(t), f.chatDevice(t)
	room, _ := f.chatRoom(t, kind, owner, guest)
	for _, size := range []int{30 << 20, 30<<20 + 2} {
		data := chatWave(size)
		event := owner.send(t, room, "file", ".wav", data)
		card := guest.card(t, room, event)
		a := guest.attachment(t, room, event)
		if card.MediaKind != "file" || card.MIMEType != "audio/wave" || card.PlaintextSize != int64(size) {
			t.Fatal("local audio must remain a file")
		}
		guest.download(t, card.S4SourceRef, data)
		f.checkCache(t, a.Content, 0, 404)
		if owner.served.Load() == 0 {
			t.Fatal("no direct blocks served")
		}
		owner.served.Store(0)
		guest.preview(t, card, data)
		t.Logf("direct file bytes=%d", size)
	}
	pixels := image.NewRGBA(image.Rect(0, 0, 64, 64))
	rand.Read(pixels.Pix)
	var picture bytes.Buffer
	require(t, "encode PNG", png.Encode(&picture, pixels))
	imageEvent := owner.send(t, room, "image", ".png", picture.Bytes())
	data := []byte(randomHex(20000))
	fileEvent := owner.send(t, room, "file", ".bin", data)
	voice := chatWave(44 + 60*32000)
	voiceEvent := owner.voice(t, room, voice)
	owner.stop()
	require(t, "scan after normal sender exit", scanPlaintext(f.root, f.samples))
	for _, item := range []struct {
		event, kind string
		data        []byte
	}{
		{imageEvent, "image", picture.Bytes()}, {fileEvent, "file", data}, {voiceEvent, "audio", voice},
	} {
		card := guest.card(t, room, item.event)
		if card.MediaKind != item.kind || card.PlaintextSize != int64(len(item.data)) ||
			item.kind == "image" && card.Thumbnail == "" || item.kind == "audio" && card.DurationMS != 60000 {
			t.Fatal("incorrect media card")
		}
		a := guest.attachment(t, room, item.event)
		guest.download(t, card.S4SourceRef, item.data)
		f.checkCache(t, a.Content, 204, 206)
		guest.rebuild(t, a)
		if item.kind != "file" {
			guest.preview(t, card, item.data)
		}
	}
	f.scanLiveHelper(t, guest.helper, "after offline downloads")
	proc, err := os.FindProcess(guest.helper.PID())
	require(t, "find recipient", err)
	require(t, "crash recipient", proc.Kill())
	guest.crashed = true
	guest.stop()
	require(t, "scan after recipient crash", scanPlaintext(f.root, f.samples))
}

func (d *chatDevice) voice(t *testing.T, room string, wave []byte) string {
	ctx := t.Context()
	d.fixture.samples = append(d.fixture.samples, bytes.Clone(wave[44:92]))
	recordMinute := func() string {
		id, err := d.files.BeginAudioRecording(ctx, room, "audio/wav")
		require(t, "begin recording", err)
		for i := range 60 {
			offset := 44 + i*32000
			chunk := base64.StdEncoding.EncodeToString(wave[offset : offset+32000])
			require(t, "append voice", d.files.AppendAudioRecordingChunk(ctx, id, i, chunk))
		}
		return id
	}
	if _, err := d.files.FinishAudioRecordingAndSend(ctx, recordMinute(), randomHex(16), 60001); err == nil {
		t.Fatal("accepted reported voice duration over 60s")
	}
	id := recordMinute()
	if d.files.AppendAudioRecordingChunk(ctx, id, 60, "AAA=") == nil {
		t.Fatal("accepted extra PCM frame after 60s")
	}
	if _, err := d.files.FinishAudioRecordingAndSend(ctx, id, randomHex(16), 60000); err == nil {
		t.Fatal("sent oversized recording")
	}
	op, err := d.files.FinishAudioRecordingAndSend(ctx, recordMinute(), randomHex(16), 60000)
	require(t, "send voice", err)
	return d.confirm(t, op)
}

func chatWave(size int) []byte {
	data := make([]byte, size)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(size-8))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 16000)
	binary.LittleEndian.PutUint32(data[28:], 32000)
	binary.LittleEndian.PutUint16(data[32:], 2)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], uint32(size-44))
	copy(data[44:], randomHex(32))
	return data
}

func (d *chatDevice) preview(t *testing.T, card core.S4AttachmentCard, data []byte) {
	p, err := d.files.OpenPreview(t.Context(), card.S4SourceRef)
	if len(data) > 30<<20 {
		if err == nil || p != nil {
			t.Fatal("oversized preview allowed")
		}
		return
	}
	require(t, "open preview", err)
	got, err := io.ReadAll(io.NewSectionReader(p, 0, p.PlaintextSize))
	require(t, "close preview", p.Close())
	require(t, "read preview", err)
	if !bytes.Equal(got, data) {
		t.Fatal("preview bytes differ")
	}
}

func (owner *chatDevice) send(t *testing.T, room, kind, ext string, data []byte) string {
	ctx := t.Context()
	name := randomHex(16) + ext
	if len(data) < 92 {
		t.Fatal("missing payload scan marker")
	}
	owner.fixture.samples = append(owner.fixture.samples, bytes.Clone(data[44:92]), []byte(name))
	path := filepath.Join(t.TempDir(), name)
	require(t, "write fixture", os.WriteFile(path, data, 0600))
	op, err := owner.files.SendChatAttachmentFromPath(ctx, room, randomHex(16), kind, path)
	require(t, "send "+kind, err)
	return owner.confirm(t, op)
}

func (owner *chatDevice) confirm(t *testing.T, op core.S3Operation) string {
	ctx := t.Context()
	awaitChat(t, "confirmed send", func() bool {
		status := chatValue(t, "attachment status", owner.chat.ChatOperationStatus(ctx, owner.session, op.OperationID))

		op = status
		if op.State == "failed" {
			t.Fatalf("send failed: %s", op.Reason)
		}
		return op.State == "sent" && op.EventID != ""
	})
	return op.EventID
}

type countedSeed struct {
	*core.S4Blocks
	served *atomic.Int64
	delay  time.Duration
}

func (s countedSeed) ReadBlock(id string, index uint32) (core.S4MerkleProof, bool) {
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	proof, ok := s.S4Blocks.ReadBlock(id, index)
	if ok {
		s.served.Add(1)
	}
	return proof, ok
}

type chatDevice struct {
	identity
	password  string
	join      string
	crashed   bool
	fixture   *fixture
	stopGates []func()
	seeds     sync.Map // content ID to publisher blocks for live gate checks
	seedDelay time.Duration
	probes    *poolProbes
	overlay   *chatNetwork
	served    atomic.Int64
	session   uint64
	chat      core.S3Core
	client    *core.S2Client
	files     *core.S4Chat
	helper    *core.Helper
	cache     string
	stop      func()
}

func (f *fixture) chatDevice(t *testing.T) *chatDevice {
	return f.deviceOnTier(t, nil, *verifyS4Helper)
}
func (f *fixture) deviceOnTier(t *testing.T, tier *core.EasyTier, binary string) *chatDevice {
	return f.newDevice(t, tier, binary, nil)
}

func (f *fixture) newDevice(t *testing.T, tier *core.EasyTier, binary string, probes *poolProbes) *chatDevice {
	profile := "chat" + randomHex(6)
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s4."+profile)
	h := helperAt(t, profile, binary)
	password := randomHex(24)
	f.samples = append(f.samples, []byte(password))
	d := &chatDevice{password: password, fixture: f, probes: probes,
		identity: registerSession(t, h, f.matrix.base, password), helper: h, cache: filepath.Join(f.root, profile, "files")}
	return f.openDevice(t, d, tier)
}

func (f *fixture) openDevice(t *testing.T, d *chatDevice, tier *core.EasyTier) *chatDevice {
	ctx, h := t.Context(), d.helper
	var err error
	var rpc core.BusinessRPC = h
	if d.probes != nil && d.probes.recovery != nil {
		rpc = &recoveryRPC{Helper: h, check: d.probes.recovery}
	}
	d.client, err = core.NewS2Client(f.origin, rpc, 22*time.Second)
	require(t, "start control client", err)
	var stopFeed func()
	d.stop = sync.OnceFunc(func() {
		for _, stop := range d.stopGates {
			stop()
		}
		if d.files != nil {
			d.files.Close()
		}
		if stopFeed != nil {
			stopFeed()
		}
		d.chat.EndSession(d.session)
		d.client.Close()
		if err := h.Close(); err != nil && !(d.crashed && errors.Is(err, core.ErrHelperExited)) {
			t.Error(err)
		}
	})
	t.Cleanup(d.stop)
	d.session, err = d.chat.StartSession(ctx, d.client, core.S3SessionIdentity{HelperGeneration: d.Generation, MXID: d.MXID, DeviceID: d.Device,
		HomeserverURL: f.matrix.base, ManagedHomeserverURL: f.matrix.base})
	require(t, "start chat", err)
	h.OnNotification(func(note core.HelperNotification) { d.chat.ObserveHelperNotification(d.session, note) })
	reg, err := d.client.EnsureRegistered(ctx)
	require(t, "register device", err)
	require(t, "bind device", d.client.EnsureFileEncryptionKeyBound(ctx))
	var feed core.S4RevocationFeed = core.NewS4RevocationFeed(d.client, reg.GetDevice().DeviceRef)
	if d.probes != nil {
		d.probes.S4RevocationFeed = feed
		feed = d.probes
	}
	s := core.NewS4RevocationSynchronizer(core.S4RevocationConfig{Feed: feed, Store: core.NewHelperS4RevocationStore(h)})
	require(t, "restore chat feed", s.Restore(ctx, nil))
	publish := func(ctx context.Context, seed *core.S4Blocks) error {
		id := seed.ContentID()
		d.seeds.Store(id, seed)
		gate := core.NewS4FileGate(core.S4FileGateConfig{PermitPublicKey: f.key.Public().(ed25519.PublicKey), PermitIssuer: f.origin,
			SeederRef: reg.GetDevice().DeviceRef, Synchronizer: s, BlockStore: countedSeed{seed, &d.served, d.seedDelay}})
		ep := &v1.S4SeederEndpoints{}
		if n := d.overlay; n != nil {
			// Advertise a closed direct listener to force production overlay fallback.
			unused := mustListen(t)
			ep.DirectAddress = unused.Addr().String()
			require(t, "disable direct", unused.Close())
			ep.DirectSpkiSha256 = digest([]byte("unused direct pin"))
			ep.OverlayAddress = n.address
			done := make(chan error, 1)
			go func() { done <- gate.ServeOverlay(t.Context(), n.listener, n.node) }()
			t.Cleanup(func() { require(t, "stop chat overlay", <-done) })
		} else {
			var stop func()
			ep.DirectAddress, ep.DirectSpkiSha256, stop = startDirect(t, gate)
			d.stopGates = append(d.stopGates, stop)
		}
		proof := seedProof(t, ctx, d.client, seed, nil)
		_, err := d.client.RegisterSeeder(ctx, &v1.RegisterSeederRequest{ContentId: id, Proof: proof, Endpoints: ep})
		require(t, "register chat seeder", err)
		snapshot, err := feed.Snapshot(ctx, id)
		require(t, "get chat snapshot", err)
		require(t, "install chat snapshot", s.RegisterContentSnapshot(ctx, snapshot))
		return nil
	}
	cfg := core.S4ChatConfig{CacheDir: d.cache, PermitKey: f.key.Public().(ed25519.PublicKey), Sync: s, Tier: tier, Publish: publish}
	if p := d.probes; p != nil {
		p.pool = &core.S4SeedPool{Endpoints: &v1.S4SeederEndpoints{}}
		gate := core.NewS4FileGate(core.S4FileGateConfig{PermitPublicKey: cfg.PermitKey, PermitIssuer: f.origin, SeederRef: reg.GetDevice().DeviceRef, Synchronizer: s, BlockStore: p.pool})
		addr, pin, stop := startDirect(t, gate)
		d.stopGates = append(d.stopGates, stop)
		p.pool.Endpoints.DirectAddress = addr
		p.pool.Endpoints.DirectSpkiSha256 = pin
		cfg.Seeds = p.pool
		cfg.PowerStateProvider = func() (bool, error) { return p.battery.Load(), nil }
		cfg.NetworkMeteredProvider = p.network
	}
	d.files, err = d.chat.OpenS4Chat(ctx, d.session, cfg)
	require(t, "open files", err)
	stopFeed = runFeed(t, s)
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
