package core

import (
	"context"
	"errors"
	"maps"
	"os"
	"sort"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

type S4AttachmentCard struct {
	S4SourceRef
	EventID       string `json:"event_id"`
	Filename      string `json:"filename"`
	MIMEType      string `json:"mime_type"`
	PlaintextSize int64  `json:"plaintext_size"`
	Access        string `json:"access"`
	MediaKind     string `json:"media_kind"`
	Thumbnail     string `json:"thumbnail_base64,omitempty"`
	DurationMS    int64  `json:"duration_ms,omitempty"`
}

func (c *S4Chat) ListAttachmentCards(ctx context.Context, room string, q S3PageRequest) (S3Page[S4AttachmentCard], error) {
	result := S3Page[S4AttachmentCard]{Items: []S4AttachmentCard{}}
	params, err := q.params(room, 24)
	if err != nil || room == "" {
		return result, errInvalidS3Input
	}
	params["include_attachments"] = true
	var page S3Page[struct {
		Kind       string         `json:"kind"`
		Event      string         `json:"event_id"`
		Attachment chatAttachment `json:"attachment"`
		Revoked    bool           `json:"revoked"`
	}]
	ctx, done := c.request(ctx)
	defer done()
	if !acquireS3(ctx, c.session.serial) {
		return result, ctx.Err()
	}
	err = c.session.rpc(ctx, "room.timeline", params, &page)
	<-c.session.serial
	if err != nil {
		return result, err
	}
	if page.Items == nil || len(page.Items) > 24 || page.NextCursor != nil && *page.NextCursor == q.Cursor {
		return result, ErrHelperProtocol
	}
	result.NextCursor = page.NextCursor
	var history attachmentHistory
	for _, item := range page.Items {
		if item.Kind == "redacted" {
			if err := c.ApplyChatRedaction(ctx, room, item.Event); err != nil {
				return result, err
			}
			continue
		}
		a := item.Attachment
		if item.Kind != "attachment" || a.Source == "" {
			continue
		}
		ref := chatRef(a.Source)
		if !ref.isChat() || !validContentID(a.Content) || !validS3MatrixID(item.Event, '$') {
			return result, ErrHelperProtocol
		}
		access := "available"
		if item.Revoked || c.permanentlyRevoked(ref, a.Content) {
			if err := c.tombstone(ctx, ref, a.Content); err != nil {
				return result, err
			}
			access = "revoked"
			a.Thumbnail = ""
		} else if err := c.rememberOnPage(ctx, chatIndex{Attachment: a, Room: room, Event: item.Event}, &history); err != nil {
			if !IsS4PermitRevoked(err) {
				return result, err
			}
			access = "revoked"
			a.Thumbnail = ""
		}
		result.Items = append(result.Items, S4AttachmentCard{ref, item.Event, a.Filename, a.MIME, a.Size, access, a.Kind, a.Thumbnail, a.Duration})
	}
	return result, nil
}

func (c *S4Chat) ApplyChatRedaction(ctx context.Context, room, event string) error {
	if !validS3MatrixID(room, '!') || !validS3MatrixID(event, '$') {
		return errInvalidS3Input
	}
	target := chatEvent{room, event}
	if value, ok := c.session.attachmentEvents.Load(target); ok {
		return c.tombstone(ctx, value.(S4SourceRef), "")
	}

	// Enqueue normally returns before Matrix assigns an event ID. A redaction
	// can arrive after a restart, before any timeline page has supplied it.
	c.mu.Lock()
	awaiting := maps.Clone(c.awaiting)
	c.mu.Unlock()
	var failures error
	for ref, send := range awaiting {
		if send.room != room {
			continue
		}
		confirmed, err := c.confirmedEvent(ctx, ref, send)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		if confirmed == "" {
			continue
		}
		c.mu.Lock()
		c.session.attachmentEvents.Store(chatEvent{room, confirmed}, ref)
		delete(c.awaiting, ref)
		c.mu.Unlock()
		if confirmed == event {
			return c.tombstone(ctx, ref, "")
		}
	}
	if value, ok := c.session.attachmentEvents.Load(target); ok {
		return c.tombstone(ctx, value.(S4SourceRef), "")
	}
	return failures
}

func (c *S4Chat) confirmedEvent(ctx context.Context, ref S4SourceRef, send chatSend) (string, error) {
	if !acquireS3(ctx, c.session.serial) {
		return "", ctx.Err()
	}
	defer func() { <-c.session.serial }()
	var status struct {
		Operation string `json:"operation_id"`
		Room      string `json:"room_id"`
		Event     string `json:"event_id"`
		State     string `json:"state"`
		Redacted  bool   `json:"redacted"`
		Action    struct {
			Kind   string `json:"kind"`
			Source string `json:"source_id"`
		} `json:"action"`
	}
	params := map[string]any{"operation_id": send.operation, "include_attachments": true}
	if err := c.session.rpc(ctx, "message.status", params, &status); err != nil {
		var failure *HelperRPCError
		if errors.As(err, &failure) && failure.Code == -32019 {
			return "", nil
		}
		return "", err
	}
	if status.Operation != send.operation || status.Room != send.room {
		return "", ErrHelperProtocol
	}
	if status.State != "sent" {
		return "", nil
	}
	// Rust removes action when the operation is already redacted.
	if !validS3MatrixID(status.Event, '$') || !status.Redacted && (status.Action.Kind != "attachment" || status.Action.Source != ref.SourceID) {
		return "", ErrHelperProtocol
	}
	return status.Event, nil
}

// A room departure or a single permit loss must never become a source tombstone.
func (c *S4Chat) permanentlyRevoked(ref S4SourceRef, content string) bool {
	if ref.private() {
		return c.sourceRevoked(ref, content)
	}
	c.mu.Lock()
	revoked := c.revoked[ref]
	c.mu.Unlock()
	return revoked || c.fileAccessRevoked(ref, content, privateAccess{})
}

func (c *S4Chat) sourceRevoked(ref S4SourceRef, content string) bool {
	c.mu.Lock()
	revoked := c.revoked[ref]
	access := c.access[ref]
	c.mu.Unlock()
	return revoked || c.fileAccessRevoked(ref, content, access)
}

type transferStage string

const (
	stageAuthorization transferStage = "authorization"
	stageTransport     transferStage = "transport"
	stageVerification  transferStage = "verification"
	stageSave          transferStage = "save"
)

type S4TransferError struct {
	Stage  transferStage `json:"stage"`
	Reason string        `json:"reason"`
}

func (e *S4TransferError) Error() string { return string(e.Stage) + ": " + e.Reason }

type S4TransferTask struct {
	ID          string           `json:"task_id"`
	Source      S4SourceRef      `json:"source"`
	Filename    string           `json:"filename"`
	Direction   string           `json:"direction"`
	Status      string           `json:"status"`
	Completed   int64            `json:"bytes_transferred"`
	Total       int64            `json:"total_bytes"`
	PauseReason string           `json:"pause_reason,omitempty"`
	Error       *S4TransferError `json:"error,omitempty"`
}
type S4TransferSnapshot struct {
	Policy S4TransferPolicy `json:"policy"`
	S3Version
	Tasks   []S4TransferTask `json:"tasks"`
	Capsule struct {
		Active int `json:"active"`
		Paused int `json:"paused"`
		Failed int `json:"failed"`
	} `json:"capsule"`
}
type chatRow struct {
	S4SourceRef
	ID        string           `json:"transfer_id"`
	Content   string           `json:"content_id"`
	Completed int64            `json:"completed_bytes"`
	Total     int64            `json:"ciphertext_size"`
	Field     string           `json:"bitfield"`
	Status    string           `json:"status"`
	Failure   *S4TransferError `json:"error,omitempty"`
}
type chatTask struct {
	interrupt   context.CancelFunc
	interrupted bool
	missing     bool
	row         chatRow
	filename    string
	stop        context.CancelFunc
	done        chan struct{}
}

func (c *S4Chat) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
	c.revision = c.session.transferRevision.Add(1)
}

func (c *S4Chat) WatchTransfers() (S4TransferSnapshot, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	snap := S4TransferSnapshot{Policy: c.policy.clone(), S3Version: S3Version{c.session.generation, c.revision}, Tasks: []S4TransferTask{}}
	for _, task := range c.tasks {
		if task.missing {
			continue
		}
		r := task.row
		view := S4TransferTask{ID: r.ID, Source: r.S4SourceRef, Filename: task.filename, Direction: "download", Status: r.Status, Completed: r.Completed, Total: r.Total}
		if r.Failure != nil {
			failure := *r.Failure
			view.Error = &failure
		}
		if c.blockedDownloadLocked(r) {
			view.Status = "paused"
			view.PauseReason = "metered_network"
		}
		switch view.Status {
		case "active", "queued":
			snap.Capsule.Active++
		case "paused":
			if view.PauseReason == "" {
				view.PauseReason = "user"
			}
			snap.Capsule.Paused++
		case "failed":
			snap.Capsule.Failed++
		}
		snap.Tasks = append(snap.Tasks, view)
	}
	sort.Slice(snap.Tasks, func(i, j int) bool { return snap.Tasks[i].ID < snap.Tasks[j].ID })
	return snap, c.changed
}
func (c *S4Chat) GetS4TransferSnapshot() S4TransferSnapshot {
	snap, _ := c.WatchTransfers()
	return snap
}

func (c *S4Chat) restore(ctx context.Context) error {
	params := S4FileState{}
	for {
		var page struct {
			Items []chatRow
			Next  string
		}
		if err := c.file(ctx, "list_transfers", params, &page); err != nil {
			return err
		}
		for _, r := range page.Items {
			if !r.S4SourceRef.Valid() || r.ID != r.S4SourceRef.id() {
				c.pool.uncertain[r.Content] = true
				continue
			}
			t := &chatTask{row: r}
			c.tasks[r.ID] = t
			if r.Status == "revoked" {
				c.revoked[r.S4SourceRef] = true
				continue
			}
			index, _, err := c.load(ctx, r.S4SourceRef)
			if errors.Is(err, errS4PermitRevoked) {
				t.row.Status = "revoked"
				t.row.Failure = nil
				continue
			}
			if err != nil {
				return err
			}
			if r.Content != index.Attachment.Content || r.Total != index.Attachment.CipherSize {
				c.pool.uncertain[r.Content] = true
				c.pool.uncertain[index.Attachment.Content] = true
			}
			t.filename = index.Attachment.Filename
			// Commit crash recovery before starting seed or download workers.
			if c.cfg.PauseInterrupted && (r.Status == "active" || r.Status == "queued") {
				t.row.Status = "paused"
				if err := c.file(ctx, "put_transfer", t.row, nil); err != nil {
					return err
				}
			}

		}
		if page.Next == "" {
			break
		}
		if after, _ := params["after"].(string); page.Next <= after {
			return ErrHelperProtocol
		}
		params["after"] = page.Next
	}
	if err := c.restoreCache(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.notifyLocked()
	reportTransferError(c.refreshPolicyLocked(ctx))
	for _, t := range c.tasks {
		if t.row.Status == "active" || t.row.Status == "queued" {
			if c.revoked[t.row.S4SourceRef] {
				t.row.Status = "revoked"
				continue
			}
			t.row.Status = "active"
			c.launchLocked(t)
		}
	}
	return nil
}

func (index chatIndex) expired() bool {
	return index.HardExp != 0 && time.Now().Unix() >= index.HardExp
}

// Only an explicit new transfer may discard a previous deadline. The worker
// must obtain and verify a fresh permit before reading any bytes.
func (c *S4Chat) resetDeadline(index chatIndex, key []byte) error {
	if index.Manifest != nil {
		if index.expired() {
			return errS4PermitRevoked
		}
		return nil
	}
	if index.HardExp == 0 {
		return nil
	}
	index.HardExp = 0
	return c.storeIndex(index, key)
}

func (c *S4Chat) StartFileDownload(ctx context.Context, ref S4SourceRef) (string, error) {
	c.actions.Lock()
	defer c.actions.Unlock()
	if ready, _ := c.readerReady(); !ready {
		return "", ErrRevocationSyncUnavailable
	}
	index, key, err := c.load(ctx, ref)
	if err != nil {
		return "", err
	}
	defer clear(key)
	if ref.private() && (index.expired() || c.sourceRevoked(ref, index.Attachment.Content)) {
		return "", errS4PermitRevoked
	}
	a := index.Attachment
	id := ref.id()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revoked[ref] {
		return "", errS4PermitRevoked
	}
	if old := c.tasks[id]; old != nil {
		switch old.row.Status {
		case "completed":
			if info, err := os.Stat(c.path(a.Content + ".age")); err == nil && info.Mode().IsRegular() && info.Size() == a.CipherSize && !old.missing && !c.pool.uncertain[a.Content] && old.row.Content == a.Content {
				return id, nil
			} else if err != nil && !os.IsNotExist(err) {
				return "", err
			}
		case "failed":
			if !index.expired() {
				return id, nil
			}
		default:
			return id, nil
		}
	}
	if err := c.resetDeadline(index, key); err != nil {
		return "", err
	}
	t := &chatTask{filename: a.Filename, row: chatRow{S4SourceRef: ref, ID: id, Content: a.Content, Total: a.CipherSize, Status: "active"}}
	if err := c.file(ctx, "put_transfer", t.row, nil); err != nil {
		return "", err
	}
	c.tasks[id] = t
	c.launchLocked(t)
	return id, nil
}

// DownloadForRead joins the transfer until the source is ready or requires user action.
func (c *S4Chat) DownloadForRead(ctx context.Context, ref S4SourceRef) error {
	return c.WithDownloadedFile(ctx, ref, func() error { return nil })
}

func releasePinLocked[K comparable](pins map[K]int, key K) {
	if pins[key] <= 1 {
		delete(pins, key)
	} else {
		pins[key]--
	}
}

// WithDownloadedFile keeps the ciphertext pinned until read returns.
// The callback can open a preview or save the file without holding c.mu.
func (c *S4Chat) WithDownloadedFile(ctx context.Context, ref S4SourceRef, read func() error) error {
	c.mu.Lock()
	c.foreground[ref]++
	idContent := c.contents[ref]
	c.pool.pins[idContent]++
	c.notifyLocked()
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		releasePinLocked(c.foreground, ref)
		releasePinLocked(c.pool.pins, idContent)
		c.interruptDownloadsLocked(false)
		c.mu.Unlock()
	}()
	id, err := c.StartFileDownload(ctx, ref)
	if err != nil {
		return err
	}
	for {
		c.mu.Lock()
		task, changed := c.tasks[id], c.changed
		if task == nil {
			c.mu.Unlock()
			return errS3NotFound
		}
		row := task.row
		c.mu.Unlock()
		if ready, _ := c.readerReady(); !ready {
			return ErrRevocationSyncUnavailable
		}
		switch row.Status {
		case "completed":
			return read()
		case "revoked":
			return errS4PermitRevoked
		case "active", "queued":
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-c.ctx.Done():
				return c.ctx.Err()
			case <-changed:
			}
		case "failed":
			if row.Failure != nil {
				failure := *row.Failure
				return &failure
			}
			return errS4Content
		default:
			return errS4Content
		}
	}
}

func (c *S4Chat) launchLocked(t *chatTask) {
	ctx, stop := context.WithCancel(c.ctx)
	t.stop = stop
	t.done = make(chan struct{})
	c.notifyLocked()
	go func(row chatRow, done chan struct{}) {
		defer close(done)
		defer stop()
		var stage transferStage
		var err error
		c.mu.Lock()
		for ctx.Err() == nil && t.row.Status == "active" {
			if ready, proof := c.readerReady(); !ready {
				c.mu.Unlock()
				select {
				case <-ctx.Done():
				case <-proof:
				}
				c.mu.Lock()
				continue
			}
			if c.blockedDownloadLocked(row) {
				changed := c.changed
				c.mu.Unlock()
				select {
				case <-ctx.Done():
				case <-changed:
				}
				c.mu.Lock()
				continue
			}
			attempt, cancel := context.WithCancel(ctx)
			t.interrupt = cancel
			t.interrupted = false
			c.mu.Unlock()
			stage, err = c.download(attempt, row)
			cancel()
			c.mu.Lock()
			t.interrupt = nil
			if !t.interrupted || err == nil {
				break
			}
			row = t.row
		}
		defer c.mu.Unlock()
		if t.row.Status != "active" || ctx.Err() != nil {
			return
		}
		next := t.row
		if err != nil {
			next.Status = "failed"
			next.Failure = &S4TransferError{stage, s3Reason(err)}
			if stage == stageVerification {
				next.Failure.Reason = v1.Reason_REASON_FILE_CONTENT_INVALID.String()
			}
		} else {
			next.Status = "completed"
			next.recordPieces(nil)
		}
		if err := c.file(ctx, "put_transfer", next, nil); err != nil {
			next.Status = "failed"
			next.Failure = &S4TransferError{stageSave, s3Reason(err)}
		}
		t.row = next
		c.notifyLocked()
		reportTransferError(c.refreshPolicyLocked(ctx))
	}(t.row, t.done)
}

// SQLCipher accepts up to 4096 bytes per transfer. Verified proof files
// remain authoritative for resuming blocks outside that window.
const maxChatBitmapBytes = 4096

func (r *chatRow) recordPieces(blocks []byte) {
	piece := int64(v1.S4PieceLength(uint64(r.Total)))
	count := (r.Total-1)/piece + 1
	field := make([]byte, min(maxChatBitmapBytes, (count+7)/8))
	r.Completed = 0
pieces:
	for i := int64(0); i < count; i++ {
		end := min(r.Total, (i+1)*piece)
		if blocks != nil {
			for offset := i * piece; offset < end; offset += s4MerkleBlockSize {
				j := offset / s4MerkleBlockSize
				if blocks[j/8]&(128>>(j%8)) == 0 {
					continue pieces
				}
			}
		}
		r.Completed += end - i*piece
		if i/8 < int64(len(field)) {
			field[i/8] |= 128 >> (i % 8)
		}
	}
	r.Field = s2Base64(field)
}

func (c *S4Chat) SetFileTaskAction(ctx context.Context, id, action string) error {
	c.actions.Lock()
	defer c.actions.Unlock()
	c.mu.Lock()
	t := c.tasks[id]
	if t == nil {
		c.mu.Unlock()
		return errS3NotFound
	}
	r := t.row
	if ready, _ := c.readerReady(); !ready && (action == "retry" || action == "resume") {
		c.mu.Unlock()
		return ErrRevocationSyncUnavailable
	}
	if action == "verify" && r.Status == "completed" && !t.missing {
		c.mu.Unlock()
		reader, err := c.open(ctx, r.S4SourceRef, false)
		if err != nil {
			return err
		}
		return reader.Close()
	}
	if c.revoked[r.S4SourceRef] || c.fileAccessRevoked(r.S4SourceRef, r.Content, c.access[r.S4SourceRef]) {
		c.mu.Unlock()
		return errS4PermitRevoked
	}
	switch {
	case action == "pause" && r.Status == "active":
		r.Status = "paused"
	case action == "cancel" && r.Status != "completed" && r.Status != "revoked":
		r.Status = "paused"
	case action == "resume" && r.Status == "paused" && !r.S4SourceRef.private():
		r.Status = "active"
	case action == "retry" && r.Status == "failed", action == "resume" && r.Status == "paused":
		index, key, err := c.load(ctx, r.S4SourceRef)
		defer clear(key)
		if err == nil && index.expired() {
			err = c.resetDeadline(index, key)
		}
		if err != nil {
			c.mu.Unlock()
			return err
		}
		r.Status = "active"
	default:
		c.mu.Unlock()
		return errInvalidS3Input
	}
	r.Failure = nil
	if err := c.file(ctx, "put_transfer", r, nil); err != nil {
		c.mu.Unlock()
		return err
	}
	t.row = r
	if r.Status == "active" {
		c.launchLocked(t)
		c.mu.Unlock()
		return nil
	}
	if t.stop != nil {
		t.stop()
	}
	done := t.done
	c.notifyLocked()
	c.mu.Unlock()
	if done != nil {
		<-done
	}
	if action == "cancel" {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.revoked[r.S4SourceRef] {
			return errS4PermitRevoked
		}
		if err := os.RemoveAll(c.path(id + ".partial")); err != nil {
			return err
		}
		if err := c.file(ctx, "delete_transfer", S4FileState{"transfer_id": id}, nil); err != nil {
			return err
		}
		delete(c.tasks, id)
		c.notifyLocked()
	}
	return nil
}

func (c *S4Chat) watchRevocations() {
	for {
		var changed <-chan struct{}
		if c.cfg.Sync != nil {
			changed = c.cfg.Sync.chatChanges()
		}
		c.mu.Lock()
		refs := maps.Clone(c.contents)
		maps.Copy(refs, c.pending)
		c.mu.Unlock()
		var retry <-chan time.Time
		for ref, content := range refs {
			if c.ctx.Err() != nil {
				return
			}
			// Match and erase under the same lock as grant replacement.
			c.mu.Lock()
			access := c.access[ref]
			if ref.isChat() {
				access = privateAccess{}
			}
			if c.revoked[ref] || c.fileAccessRevoked(ref, content, access) {
				if err := c.tombstoneLocked(c.ctx, ref, content); err != nil && retry == nil {
					retry = time.After(250 * time.Millisecond)
				}
			}
			c.mu.Unlock()
		}
		select {
		case <-c.ctx.Done():
			return
		case <-changed:
		case <-retry:
		case <-c.wake:
		}
	}
}

// The offline-cache threshold separates small attachments from bulk pulls.
// An explicit preview/save joins the task in the foreground.
func (c *S4Chat) blockedDownloadLocked(row chatRow) bool {
	return row.Status == "active" && row.Total > 10<<20 && c.pauseReason == "metered_network" && c.foreground[row.S4SourceRef] == 0
}

// Sharing is negotiated at dial time. Reconnect all peers on policy
// changes, or only interrupt blocked background pulls after a read.
func (c *S4Chat) interruptDownloadsLocked(reconnect bool) {
	for _, t := range c.tasks {
		if t.interrupt != nil && !t.interrupted && (reconnect || c.blockedDownloadLocked(t.row)) {
			t.interrupted = true
			t.interrupt()
		}
	}
	c.notifyLocked()
}

func (c *S4Chat) applyRevocations(update AttachmentUpdate) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for ref := range c.unresolved {
		if err := c.reconcileBindingLocked(c.ctx, ref); err != nil && c.ctx.Err() == nil {
			return err
		}
	}
	if update.Snapshot {
		for ref, access := range c.access {
			if ref.isChat() && access.RecordedSeq > update.Head {
				access.RecordedSeq = update.Head
				c.access[ref] = access
			}
		}
	}
	for _, e := range update.Events {
		if !e.appliesToReader(update.DeviceRef) {
			continue
		}
		clearOnly := e.SourceKind == "room" || e.SourceKind == "attachment" && e.PermitID != ""
		for ref, content := range c.contents {
			if !eventKey(e).matches(attachmentReader(update.DeviceRef, ref, content, c.access[ref])) {
				continue
			}
			if clearOnly {
				c.stopReadersLocked(ref)
				if !update.CoordinatorClearsKeys {
					if err := c.file(c.ctx, "revoke_key", e.keyEvent(), nil); err != nil && c.ctx.Err() == nil {
						return err
					}
				}
				delete(c.tasks, ref.id())
				c.notifyLocked()
				if err := c.removeIndexLocked(ref); err != nil {
					return err
				}
			} else if err := c.tombstoneLocked(c.ctx, ref, content); err != nil && c.ctx.Err() == nil {
				return err
			}
		}
	}
	return nil
}

func (c *S4Chat) pauseReaders() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for p := range c.previews {
		p.closeLocked()
	}
	c.interruptDownloadsLocked(true)
}
