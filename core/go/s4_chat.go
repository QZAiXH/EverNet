package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"filippo.io/age"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type chatEvent struct{ room, event string }

type S4SourceRef struct {
	ResourceRef string `json:"resource_ref"`
	SourceID    string `json:"source_id"`
}

func chatRef(source string) S4SourceRef { return S4SourceRef{"chat:" + source, source} }

// Valid reports whether the reference identifies a chat attachment or private file source.
func (r S4SourceRef) Valid() bool {
	return r.isChat() || r.private()
}

func (r S4SourceRef) isChat() bool {
	return validS2Ref(r.SourceID) && len(r.SourceID) <= 128 && r == chatRef(r.SourceID)
}
func (r S4SourceRef) private() bool {
	return privateResource(r.ResourceRef) && validS2Ref(r.SourceID) && len(r.SourceID) <= 128
}
func (r S4SourceRef) metadataName() string {
	if r.private() {
		return "priv-" + r.ResourceRef[5:] + "." + r.SourceID + ".meta"
	}
	return "chat-" + r.SourceID + ".meta"
}

func (r S4SourceRef) id() string {
	if r.private() {
		return s2Digest([]byte(r.ResourceRef + "/" + r.SourceID))
	}
	return s2Digest([]byte(r.ResourceRef))
}

type S4ChatConfig struct {
	Seeds                  *S4SeedPool
	PauseInterrupted       bool
	PowerStateProvider     PowerStateProvider
	NetworkMeteredProvider NetworkMeteredProvider
	// CacheDir belongs to one local account and device.
	CacheDir  string
	PermitKey ed25519.PublicKey
	Tier      *EasyTier
	Sync      *S4RevocationSynchronizer
	// Publish registers locally sent seeds with the host's running file gate.
	Publish func(context.Context, *S4Blocks) error
}

type chatSend struct{ room, operation string }

type S4Chat struct {
	publishing           map[string]bool
	foreground           map[S4SourceRef]int
	upload, downloadRate transferRate
	leases               map[string]*seedLease
	pendingStops         map[string]string
	pauseReason          string
	cfg                  S4ChatConfig
	session              *s3Session
	ctx                  context.Context
	cancel               context.CancelFunc
	mu                   sync.Mutex
	recording            *audioRecording
	previews             map[*S4Preview]S4SourceRef
	revoked              map[S4SourceRef]bool
	contents             map[S4SourceRef]string
	pending              map[S4SourceRef]string
	awaiting             map[S4SourceRef]chatSend
	wake                 chan struct{}

	listings   map[S4SourceRef]*v1.S4FileListing
	grants     map[string]*v1.S4FileGrant
	access     map[S4SourceRef]privateAccess
	unresolved map[S4SourceRef]bool

	pool     transferCache
	policy   S4TransferPolicy
	tasks    map[string]*chatTask
	actions  sync.Mutex
	revision uint64
	changed  chan struct{}
}

func (core *S3Core) OpenS4Chat(ctx context.Context, generation uint64, cfg S4ChatConfig) (*S4Chat, error) {
	core.mu.Lock()
	s := core.session
	core.mu.Unlock()
	if s == nil || s.generation != generation || s.ctx.Err() != nil {
		return nil, errS3StaleSession
	}
	if !filepath.IsAbs(cfg.CacheDir) {
		return nil, errInvalidS3Input
	}
	if err := os.MkdirAll(cfg.CacheDir, 0700); err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.WithValue(s.ctx, s3SessionKey{}, s))
	c := &S4Chat{cfg: cfg, session: s, ctx: lifetime, cancel: cancel, previews: make(map[*S4Preview]S4SourceRef), revoked: make(map[S4SourceRef]bool)}
	if cfg.Seeds != nil {
		if cfg.Sync == nil || cfg.Sync.store == nil || ValidateS4SeederEndpoints(cfg.Seeds.Endpoints) != nil {
			cancel()
			return nil, errInvalidS3Input
		}
		c.cfg.Publish = c.publishSeed
	}
	c.leases = make(map[string]*seedLease)
	c.pendingStops = make(map[string]string)
	c.foreground = make(map[S4SourceRef]int)
	c.publishing = make(map[string]bool)
	c.pool = newTransferCache()
	c.listings = make(map[S4SourceRef]*v1.S4FileListing)
	c.grants = make(map[string]*v1.S4FileGrant)
	c.access = make(map[S4SourceRef]privateAccess)
	c.unresolved = make(map[S4SourceRef]bool)
	c.awaiting = make(map[S4SourceRef]chatSend)
	c.contents = make(map[S4SourceRef]string)
	c.pending = make(map[S4SourceRef]string)
	c.wake = make(chan struct{}, 1)
	if err := c.restorePolicy(ctx); err != nil {
		cancel()
		return nil, err
	}
	if cfg.Sync != nil {
		cfg.Sync.reset.RLock()
		defer cfg.Sync.reset.RUnlock()
	}
	if err := c.restoreAttachments(ctx); err != nil {
		cancel()
		return nil, err
	}
	c.tasks = make(map[string]*chatTask)
	c.changed = make(chan struct{})
	if err := c.restore(ctx); err != nil {
		cancel()
		return nil, err
	}
	if cfg.Sync != nil {
		core.BindRevocations(generation, cfg.Sync)
		s.client.mu.Lock()
		ref := s.client.registration.GetDevice().GetDeviceRef()
		s.client.mu.Unlock()
		cfg.Sync.mu.Lock()
		if cfg.Sync.deviceRef == "" {
			cfg.Sync.deviceRef = ref
		}
		cfg.Sync.chats[c] = struct{}{}
		cfg.Sync.mu.Unlock()
	}
	context.AfterFunc(lifetime, c.Close)
	go c.watchRevocations()
	go c.watchPolicy()
	return c, nil
}

func (c *S4Chat) Close() {
	if syncer := c.cfg.Sync; syncer != nil {
		syncer.mu.Lock()
		delete(syncer.chats, c)
		syncer.mu.Unlock()
	}
	c.cancel()
	c.mu.Lock()
	c.clearRecordingLocked()
	for id := range c.leases {
		reportTransferError(c.stopSeedLocked(id))
	}
	for id := range c.pendingStops {
		reportTransferError(c.stopSeedLocked(id))
	}
	var waits []chan struct{}
	for _, task := range c.tasks {
		if task.done != nil {
			waits = append(waits, task.done)
		}
	}
	for p := range c.previews {
		p.closeLocked()
	}
	c.mu.Unlock()
	for _, done := range waits {
		<-done
	}
}

func (c *S4Chat) request(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.WithValue(ctx, s3SessionKey{}, c.session))
	stop := context.AfterFunc(c.ctx, cancel)
	if c.ctx.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

func (c *S4Chat) file(ctx context.Context, method string, input, output any) error {
	ctx, cancel := context.WithTimeout(ctx, s3RPCTimeout)
	defer cancel()
	if c.ctx.Err() != nil {
		return errS3StaleSession
	}
	if output == nil {
		output = &struct{}{}
	}
	if err := c.session.client.rpc.Call(ctx, "file."+method, input, output); err != nil {
		return err
	}
	if c.ctx.Err() != nil {
		return errS3StaleSession
	}
	return ctx.Err()
}

type chatAttachment struct {
	Kind       string `json:"media_kind"`
	Filename   string `json:"filename"`
	MIME       string `json:"mime_type"`
	Size       int64  `json:"plaintext_size"`
	Digest     string `json:"plaintext_sha256"`
	CipherSize int64  `json:"ciphertext_size"`
	Content    string `json:"content_id"`
	Source     string `json:"source_id"`
	Secret     string `json:"source_secret"`
	Key        string `json:"age_key,omitempty"`
	Thumbnail  string `json:"thumbnail,omitempty"`
	Duration   int64  `json:"duration_ms,omitempty"`
}

func (index chatIndex) ref() S4SourceRef {
	if index.Manifest != nil {
		return S4SourceRef{index.Manifest.ResourceRef, index.Attachment.Source}
	}
	return chatRef(index.Attachment.Source)
}

// Only the helper persists the key. The encrypted index lets a restarted
// transfer recover its Matrix metadata or signed manifest and grant deadline.
type chatIndex struct {
	// During a binding change SQLCipher selects the committed version.
	Previous                               *chatIndex `json:",omitempty"`
	Manifest                               *v1.S4PrivateFileManifest
	Access                                 privateAccess
	Target                                 S4PrivateFileTarget
	Attachment                             chatAttachment
	Room, Event, OperationID, CipherDigest string
	HardExp                                int64
}

func (c *S4Chat) path(name string) string { return filepath.Join(c.cfg.CacheDir, name) }
func (c *S4Chat) write(name string, data []byte) (err error) {
	f, err := os.CreateTemp(c.cfg.CacheDir, ".age-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if removeErr := os.Remove(f.Name()); removeErr != nil && !os.IsNotExist(removeErr) {
				err = errors.Join(err, removeErr)
			}
		}
	}()
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), c.path(name))
}

func (c *S4Chat) storeIndex(index chatIndex, key []byte) error {
	index.Attachment.Key = ""
	raw, err := json.Marshal(index)
	if err != nil {
		return err
	}
	id, err := s4Identity(key)
	if err != nil {
		return err
	}
	var data bytes.Buffer
	w, err := age.Encrypt(&data, id.Recipient())
	if err != nil {
		return err
	}
	if _, err = w.Write(raw); err != nil {
		return err
	}
	if err = w.Close(); err != nil {
		return err
	}
	return c.write(index.ref().metadataName(), data.Bytes())
}

type s4FileKeyRow struct {
	Access  map[string]string `json:"access"`
	Key     string            `json:"age_key"`
	Content string            `json:"content_id"`
	Revoked bool
}

func (c *S4Chat) load(ctx context.Context, ref S4SourceRef) (chatIndex, []byte, error) {
	var index chatIndex
	if !ref.Valid() {
		return index, nil, errInvalidS3Input
	}
	var row s4FileKeyRow
	if err := c.file(ctx, "get_key", ref, &row); err != nil {
		return index, nil, err
	}
	return readChatIndex(c.cfg.CacheDir, ref, row)
}

func readChatIndex(dir string, ref S4SourceRef, row s4FileKeyRow) (chatIndex, []byte, error) {
	var index chatIndex
	key, ok := decodeS2Bytes(row.Key, 32)
	if row.Revoked || !ok || !validContentID(row.Content) {
		return index, nil, errS4PermitRevoked
	}
	encrypted, err := os.ReadFile(filepath.Join(dir, ref.metadataName()))
	if err != nil {
		return index, nil, err
	}
	data, err := DecryptS4Content(encrypted, key)
	defer clear(data)
	if err != nil || json.Unmarshal(data, &index) != nil {
		clear(key)
		return chatIndex{}, nil, errS4Content
	}
	if ref.isChat() {
		// A global reset clamps SQL sequences without rewriting encrypted metadata.
		seq, ok := parseS2Cursor(row.Access["recorded_seq"])
		if !ok {
			clear(key)
			return chatIndex{}, nil, errS4Content
		}
		index.Access.RecordedSeq = seq
		if index.Previous != nil {
			index.Previous.Access.RecordedSeq = seq
		}
	}
	if index.Previous != nil && !maps.Equal(index.boundAccess(), row.Access) {
		index = *index.Previous
	}
	index.Previous = nil
	if !maps.Equal(index.boundAccess(), row.Access) || index.Attachment.Content != row.Content || index.ref() != ref {
		clear(key)
		return index, nil, errS4Content
	}
	if index.Manifest != nil {
		expected := privateIndex(index.Manifest, ref.SourceID)
		if expected.Attachment != index.Attachment || !validManifestSignature(index.Manifest) {
			clear(key)
			return chatIndex{}, nil, fileDenial(v1.Reason_REASON_FILE_MANIFEST_INVALID)
		}
	}
	if ref.isChat() {
		index.Access.RoomID = index.Room
	}
	return index, key, nil
}

func (c *S4Chat) rememberAttachment(ctx context.Context, index chatIndex) error {
	return c.rememberOnPage(ctx, index, &attachmentHistory{})
}

// Reuse one signed cut across a page, only within the same join interval.
// A device may have advanced past invisible withdrawals while it was away.
type attachmentHistory struct {
	departure uint64
	withdrawn map[string]bool
}

func (h *attachmentHistory) reconcile(ctx context.Context, s *RevocationSync, room string, departure, cursor uint64) error {
	if h.departure == departure {
		return nil
	}
	if s.feed == nil {
		return errS4RevocationsUnavailable
	}
	cut, err := s.feed.Snapshot(ctx, "")
	if err != nil {
		return err
	}
	if cut.SnapshotCursor != cut.HeadCursor || cut.SnapshotCursor < cursor {
		return errS4RevocationsUnavailable
	}
	withdrawn := make(map[string]bool)
	for _, e := range cut.Events {
		if e.SourceKind == "room" && e.ResourceRef == room && e.appliesToReader(s.deviceRef) && e.Cursor > cursor {
			return errS4PermitRevoked
		}
		if e.SourceKind == "attachment" && e.PermitID == "" && e.VisitorDeviceRef == "" && e.Reason == v1.Reason_REASON_SOURCE_REVOKED {
			withdrawn[e.SourceID] = true
		}
	}
	h.departure, h.withdrawn = departure, withdrawn
	return nil
}

func (c *S4Chat) rememberOnPage(ctx context.Context, index chatIndex, history *attachmentHistory) error {
	a := index.Attachment
	ref := chatRef(a.Source)
	key, ok := decodeS2Bytes(a.Key, 32)
	if !ok || !ref.isChat() || !validContentID(a.Content) {
		return errS4Content
	}
	defer clear(key)
	index.Access.RoomID = index.Room
	if !acquireS3(ctx, c.session.serial) {
		return ctx.Err()
	}
	defer func() { <-c.session.serial }()
	// A joined reply may already be stale when it arrives. Bind it to the
	// pre-query cursor so the checks under c.mu fence a concurrent departure.
	if c.cfg.Sync != nil {
		c.cfg.Sync.reset.RLock()
		defer c.cfg.Sync.reset.RUnlock()
	}
	cursor, departure := c.cfg.Sync.attachmentObservation(index.Room)
	index.Access.RecordedSeq = cursor
	room, err := c.session.findRoom(ctx, index.Room)
	if errors.Is(err, errS3NotFound) || err == nil && room.Membership != "joined" {
		return errS4PermitRevoked
	}
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.access[ref].RecordedSeq < departure && index.Event != "" && index.OperationID == "" {
		c.mu.Unlock()
		if err := history.reconcile(ctx, c.cfg.Sync, index.Room, departure, cursor); err != nil {
			return err
		}
		if history.withdrawn[a.Source] {
			if err := c.tombstone(ctx, ref, a.Content); err != nil {
				return err
			}
			return errS4PermitRevoked
		}
		c.mu.Lock()
	}
	defer c.mu.Unlock()
	if c.revoked[ref] || c.cfg.Sync.fileAccessRevoked(ref, a.Content, index.Access) {
		return errS4PermitRevoked
	}
	var row s4FileKeyRow
	if err := c.file(ctx, "get_key", ref, &row); err != nil {
		return err
	}
	if row.Revoked {
		return errS4PermitRevoked
	}
	if row.Key != "" {
		if row.Key != a.Key || row.Content != a.Content {
			return errS4Content
		}
		// A crash can leave only the committed key. Timeline replay must
		// retain the original sequence even after the feed has advanced.
		seq, ok := parseS2Cursor(row.Access["recorded_seq"])
		if !ok || row.Access["room_id"] != index.Room {
			return errS4Content
		}
		index.Access.RecordedSeq = seq
		index.Access.PermitID = row.Access["permit_id"]
		old, oldKey, err := readChatIndex(c.cfg.CacheDir, ref, row)
		clear(oldKey)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil {
			if old.Room != index.Room || old.Event != "" && old.Event != index.Event {
				return errS4Content
			}
			index.OperationID = old.OperationID
			index.HardExp = old.HardExp
			index.CipherDigest = old.CipherDigest
		}
	}
	if c.cfg.Sync.fileAccessRevoked(ref, a.Content, index.Access) {
		return errS4PermitRevoked
	}
	if err := c.putBoundKey(ctx, index, key); err != nil {
		return err
	}
	if err := c.storeIndex(index, key); err != nil {
		return err
	}
	c.track(index)
	return nil
}

func (c *S4Chat) enqueue(ctx context.Context, room, op string, action any) (S3Operation, error) {
	if !acquireS3(ctx, c.session.serial) {
		return S3Operation{}, ctx.Err()
	}
	defer func() { <-c.session.serial }()
	var reply s3OperationWire
	if err := c.session.rpc(ctx, "message.enqueue", map[string]any{"room_id": room, "operation_id": op, "action": action}, &reply); err != nil {
		return S3Operation{}, err
	}
	if reply.Action != nil && reply.Action.Kind == "attachment" {
		text := "[附件]"
		reply.Action = &S3ChatAction{Kind: "text", Text: &text}
	}
	result, err := reply.project()
	if err != nil || result == nil || result.RoomID != room || result.OperationID != op {
		return S3Operation{}, ErrHelperProtocol
	}
	c.session.requestRefresh()
	return *result, nil
}

func (c *S4Chat) SendChatAttachmentFromPath(ctx context.Context, room, op, kind, path string) (S3Operation, error) {
	var empty S3Operation
	if !validS3MatrixID(room, '!') || !validS3Segment(op) || !filepath.IsAbs(path) {
		return empty, errInvalidS3Input
	}
	ctx, done := c.request(ctx)
	defer done()
	plain, err := os.ReadFile(path)
	if err != nil {
		return empty, err
	}
	return c.sendAttachment(ctx, room, op, kind, filepath.Base(path), plain)
}

// sendAttachment takes ownership of plain and wipes it before any network I/O.
func (c *S4Chat) sendAttachment(ctx context.Context, room, op, kind, name string, plain []byte) (S3Operation, error) {
	var empty S3Operation
	a, err := describeAttachment(kind, name, plain)
	if err != nil {
		clear(plain)
		return empty, err
	}
	data, key, err := EncryptS4Content(plain)
	clear(plain)
	if err != nil {
		return empty, err
	}
	defer clear(key)
	content, err := c.registerCiphertext(ctx, data)
	if err != nil {
		return empty, err
	}
	defer c.beginPublication(content.ContentId)()
	size := content.CiphertextSize
	client := c.session.client
	source, err := client.CreateChatAttachmentSource(ctx, room, content.ContentId, true)
	if err != nil {
		return empty, err
	}
	a.Content, a.CipherSize, a.Source, a.Secret, a.Key = content.ContentId, int64(size), source.SourceId, source.SourceSecret, s2Base64(key)
	if _, ok := decodeS2Bytes(a.Secret, 32); !ok || !chatRef(a.Source).isChat() {
		return empty, ErrHelperProtocol
	}
	// Establish a delivery route before tracking a pending Matrix operation.
	if err := c.publishAttachment(ctx, a.Content, source.UploadTicket, data); err != nil {
		return empty, err
	}
	index := chatIndex{Attachment: a, Room: room, OperationID: op, CipherDigest: content.CiphertextSha256}
	if err = c.rememberAttachment(ctx, index); err != nil {
		return empty, err
	}
	if err = c.cache(ctx, a, data); err != nil {
		return empty, err
	}
	action := struct {
		Kind string `json:"kind"`
		chatAttachment
	}{"attachment", a}
	result, err := c.enqueue(ctx, room, op, action)
	if err == nil && result.EventID != "" {
		index.Event = result.EventID
		err = c.rememberAttachment(ctx, index)
	}
	return result, err
}

func (c *S4Chat) publishAttachment(ctx context.Context, id, ticket string, data []byte) error {
	seedErr := errors.New("S4 attachment seeder unavailable")
	if c.cfg.Publish != nil {
		var seed *S4Blocks
		seed, seedErr = NewS4Seed(data)
		if seedErr == nil {
			seedErr = c.cfg.Publish(ctx, seed)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ticket == "" {
		return seedErr
	}
	uploadErr := c.session.client.putOfflineCache(ctx, id, ticket, data, &c.upload)
	if err := ctx.Err(); err != nil {
		return err
	}
	if seedErr != nil && uploadErr != nil {
		return errors.Join(seedErr, uploadErr)
	}
	return nil
}

func verifyChatData(a chatAttachment, data, key []byte, digest string) (io.ReaderAt, error) {
	if int64(len(data)) != a.CipherSize || s2Digest(data) != digest {
		return nil, errS4Content
	}
	object, err := BuildS4CanonicalObject(data)
	if err != nil || object.ContentID != a.Content {
		return nil, errS4Content
	}
	id, err := s4Identity(key)
	if err != nil {
		return nil, err
	}
	reader, size, err := age.DecryptReaderAt(bytes.NewReader(data), int64(len(data)), id)
	if err != nil || size != a.Size {
		return nil, errS4Content
	}
	hash := sha256.New()
	if n, err := io.Copy(hash, io.NewSectionReader(reader, 0, size)); err != nil || n != size {
		return nil, errS4Content
	}
	sum := hash.Sum(nil)
	if a.Digest != s2Base64(sum) && a.Digest != hex.EncodeToString(sum) {
		return nil, errS4Content
	}
	return reader, nil
}

// The opaque source ID locates the SQLCipher key. Room, event and attachment
// metadata stay encrypted even for messages with no download task.
func (c *S4Chat) restoreAttachments(ctx context.Context) error {
	entries, err := os.ReadDir(c.cfg.CacheDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".meta") {
			continue
		}
		base := strings.TrimSuffix(name, ".meta")
		var ref S4SourceRef
		if source, ok := strings.CutPrefix(base, "chat-"); ok {
			ref = chatRef(source)
		} else if raw, ok := strings.CutPrefix(base, "priv-"); ok {
			id, source, _ := strings.Cut(raw, ".")
			ref = S4SourceRef{"priv:" + id, source}
		}
		if !ref.Valid() || ref.metadataName() != name {
			continue
		}
		index, _, err := c.load(ctx, ref)
		if errors.Is(err, errS4PermitRevoked) {
			if err := os.Remove(c.path(name)); err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		c.track(index)
	}
	return nil
}

func (c *S4Chat) track(index chatIndex) {
	ref := index.ref()
	delete(c.unresolved, ref)
	c.access[ref] = index.Access
	id := index.Attachment.Content
	if old := c.contents[ref]; old != "" && old != id {
		c.pool.uncertain[old] = true
		c.pool.uncertain[id] = true
	}
	if index.OperationID != "" || index.Manifest != nil && index.Access.GrantID == "" {
		c.pool.owners[ref] = id
	}
	c.contents[ref] = id
	if index.Event != "" {
		c.session.attachmentEvents.Store(chatEvent{index.Room, index.Event}, ref)
		delete(c.awaiting, ref)
	} else if index.OperationID != "" {
		c.awaiting[ref] = chatSend{index.Room, index.OperationID}
	}
	c.signalWatcher()
}

func (c *S4Chat) signalWatcher() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *S4Chat) registerCiphertext(ctx context.Context, data []byte) (*v1.S4FileContent, error) {
	object, err := BuildS4CanonicalObject(data)
	if err != nil {
		return nil, err
	}
	size := uint64(len(data))
	content := &v1.S4FileContent{ContentId: object.ContentID, CiphertextSize: size, PieceLength: v1.S4PieceLength(size), PiecesRoot: s2Base64(object.PiecesRoot[:]), CiphertextSha256: s2Digest(data)}
	client := c.session.client
	reg, err := client.RegisterFileContent(ctx, content)
	if err != nil {
		return nil, err
	}
	if reg.GetContent().ValidateCanonicalInfo() != nil || reg.GetContent().GetContentId() != content.ContentId || reg.Content.CiphertextSha256 != content.CiphertextSha256 {
		return nil, errS4Content
	}
	return content, nil
}
