package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

var errS4VoiceTooLong = errors.New("S4 voice message exceeds 60 seconds")

func describeAttachment(kind, name string, data []byte) (chatAttachment, error) {
	a := chatAttachment{Kind: kind, Filename: name, Size: int64(len(data)), Digest: s2Digest(data), MIME: chatMIME(data)}
	if len(name) > 255 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return a, errInvalidS3Input
	}
	switch kind {
	case "audio":
		var duration time.Duration
		switch a.MIME {
		case "audio/wave":
			duration = waveDuration(data)
		case "audio/mpeg":
			duration = mp3Duration(data)
		}
		if duration > time.Minute {
			return a, errS4VoiceTooLong
		}
		a.Duration = duration.Milliseconds()
		if a.Duration <= 0 {
			return a, errS4Content
		}
		return a, nil
	case "file":
		return a, nil
	case "image":
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 64000000/cfg.Height {
			return a, errS4Content
		}
		src, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return a, errS4Content
		}
		scale := max(1, (max(cfg.Width, cfg.Height)+127)/128)
		thumb := image.NewRGBA(image.Rect(0, 0, max(1, cfg.Width/scale), max(1, cfg.Height/scale)))
		for y := range thumb.Bounds().Dy() {
			for x := range thumb.Bounds().Dx() {
				thumb.Set(x, y, src.At(x*scale, y*scale))
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, thumb, &jpeg.Options{Quality: 65}); err != nil || buf.Len() > 24<<10 {
			return a, errS4Content
		}
		a.Thumbnail = s2Base64(buf.Bytes())
		return a, nil
	default:
		return a, errInvalidS3Input
	}
}

type S4Preview struct {
	access        privateAccess
	PlaintextSize int64
	MIMEType      string
	chat          *S4Chat
	reader        io.ReaderAt
	ref           S4SourceRef
	content       string
	revoked       chan struct{}
	mu            sync.Mutex
}

func (p *S4Preview) Revoked() <-chan struct{} { return p.revoked }
func (p *S4Preview) ReadAt(dst []byte, offset int64) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ready, _ := p.chat.cfg.Sync.readerReady(); !ready {
		return 0, errFileRevocationsUnavailable
	}
	if p.reader == nil || p.chat.ctx.Err() != nil || p.chat.cfg.Sync.fileAccessRevoked(p.ref, p.content, p.access) {
		return 0, errS4PermitRevoked
	}
	return p.reader.ReadAt(dst, offset)
}
func (p *S4Preview) closeLocked() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reader != nil {
		p.reader = nil
		delete(p.chat.previews, p)
		close(p.revoked)
	}
}
func (p *S4Preview) Close() error {
	p.chat.mu.Lock()
	defer p.chat.mu.Unlock()
	p.closeLocked()
	return nil
}

func (c *S4Chat) open(ctx context.Context, ref S4SourceRef, preview bool) (*S4Preview, error) {
	c.mu.Lock()
	content := c.contents[ref]
	c.pool.pins[content]++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		releasePinLocked(c.pool.pins, content)
		c.mu.Unlock()
	}()
	if c.sourceRevoked(ref, content) {
		return nil, errS4PermitRevoked
	}
	if ready, _ := c.cfg.Sync.readerReady(); !ready {
		return nil, errFileRevocationsUnavailable
	}
	index, key, err := c.load(ctx, ref)
	if err != nil {
		return nil, err
	}
	a := index.Attachment
	if preview && a.Size > 30<<20 {
		return nil, errS4Content
	}
	// Shared ciphertext alone does not establish this source's verified digest.
	if index.CipherDigest == "" {
		return nil, os.ErrNotExist
	}
	c.mu.Lock()
	task := c.tasks[ref.id()]
	tracked := c.contents[ref] != ""
	owned := c.pool.owners[ref] == a.Content
	verified := task != nil && task.row.Status == "completed" && !task.missing && task.row.Content == a.Content
	c.mu.Unlock()
	if tracked && !owned && !verified {
		return nil, os.ErrNotExist
	}
	data, err := os.ReadFile(c.path(a.Content + ".age"))
	if err != nil {
		return nil, err
	}
	reader, err := verifyChatData(a, data, key, index.CipherDigest)
	if err != nil {
		return nil, err
	}
	if preview {
		var head [512]byte
		n, err := reader.ReadAt(head[:], 0)
		if err != nil && err != io.EOF {
			return nil, err
		}
		if a.MIME == "audio/wav" {
			a.MIME = "audio/wave"
		}
		if !safeChatMIME(a.Kind, a.MIME) || chatMIME(head[:n]) != a.MIME {
			return nil, errS4Content
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revoked[ref] || c.cfg.Sync.fileAccessRevoked(ref, a.Content, index.Access) || ctx.Err() != nil || c.ctx.Err() != nil {
		return nil, errS4PermitRevoked
	}
	if ready, _ := c.cfg.Sync.readerReady(); !ready {
		return nil, errFileRevocationsUnavailable
	}
	p := &S4Preview{access: index.Access, ref: ref, content: a.Content, PlaintextSize: a.Size, MIMEType: a.MIME, chat: c, reader: reader, revoked: make(chan struct{})}
	if row, ok := c.pool.entries[a.Content]; ok && !c.pool.uncertain[a.Content] {
		row.Accessed = time.Now().UnixNano()
		if err := c.file(ctx, "put_cache", row, nil); err != nil {
			return nil, err
		}
		c.pool.entries[a.Content] = row
	}
	c.previews[p] = ref
	return p, nil
}

func safeChatMIME(kind, mime string) bool {
	switch mime {
	case "image/png", "image/jpeg", "image/gif":
		return kind == "image"
	case "audio/wave", "audio/mpeg":
		return kind == "audio" || kind == "file"
	}
	return false
}

func (c *S4Chat) OpenPreview(ctx context.Context, ref S4SourceRef) (*S4Preview, error) {
	return c.open(ctx, ref, true)
}

func (c *S4Chat) SaveFileToPath(ctx context.Context, ref S4SourceRef, path string) error {
	if !filepath.IsAbs(path) {
		return errInvalidS3Input
	}
	p, err := c.open(ctx, ref, false)
	if err != nil {
		return err
	}
	defer p.Close()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.NewSectionReader(p, 0, p.PlaintextSize))
	err = errors.Join(err, f.Close(), ctx.Err())
	if err != nil || n != p.PlaintextSize {
		return errors.Join(err, io.ErrShortWrite, os.Remove(path))
	}
	return nil
}

func (c *S4Chat) RevokeChatAttachment(ctx context.Context, ref S4SourceRef, room, event string) error {
	ctx, done := c.request(ctx)
	defer done()
	if !ref.isChat() || !validS3MatrixID(room, '!') || !validS3MatrixID(event, '$') {
		return errInvalidS3Input
	}
	if err := c.session.client.RevokeChatAttachmentSource(ctx, ref.SourceID); err != nil {
		return err
	}
	local := c.tombstone(ctx, ref, "")
	_, err := c.enqueue(ctx, room, "redact-"+ref.id(), S3ChatAction{Kind: "redact", TargetEventID: event})
	return errors.Join(local, err)
}

func (c *S4Chat) tombstone(ctx context.Context, ref S4SourceRef, content string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tombstoneLocked(ctx, ref, content)
}

func (c *S4Chat) stopReadersLocked(ref S4SourceRef) {
	for p, r := range c.previews {
		if r == ref {
			p.closeLocked()
		}
	}
	if task := c.tasks[ref.id()]; task != nil && task.stop != nil {
		task.stop()
	}
}

func (c *S4Chat) tombstoneLocked(ctx context.Context, ref S4SourceRef, content string) error {
	if c.revoked[ref] {
		if _, pending := c.pending[ref]; !pending {
			return nil
		}
	} else {
		c.revoked[ref] = true
		c.signalWatcher()
	}
	if content == "" {
		content = c.contents[ref]
	}
	c.pending[ref] = content
	c.stopReadersLocked(ref)
	if content == "" {
		var row struct {
			Content string `json:"content_id"`
		}
		if err := c.file(ctx, "get_key", ref, &row); err != nil {
			return err
		}
		content = row.Content
	}
	if !validContentID(content) {
		return errS4Content
	}
	if err := c.file(ctx, "revoke_key", S4FileState{"resource_ref": ref.ResourceRef, "source_id": ref.SourceID, "content_id": content}, nil); err != nil {
		return err
	}
	if t := c.tasks[ref.id()]; t != nil {
		t.row.Status = "revoked"
		t.row.Failure = nil
		c.notifyLocked()
		if err := c.file(ctx, "put_transfer", t.row, nil); err != nil {
			return err
		}
	}
	return c.removeIndexLocked(ref)
}

func (c *S4Chat) removeIndexLocked(ref S4SourceRef) error {
	if err := os.Remove(c.path(ref.metadataName())); err != nil && !os.IsNotExist(err) {
		return err
	}
	delete(c.unresolved, ref)
	delete(c.access, ref)
	delete(c.awaiting, ref)
	delete(c.pending, ref)
	delete(c.pool.owners, ref)
	delete(c.contents, ref)
	return nil
}

func waveDuration(data []byte) time.Duration {
	var rate int64
	for data = data[12:]; len(data) >= 8; {
		size := int(binary.LittleEndian.Uint32(data[4:]))
		if size < 0 || size > len(data)-8 {
			return 0
		}
		switch string(data[:4]) {
		case "fmt ":
			if size < 16 {
				return 0
			}
			rate = int64(binary.LittleEndian.Uint32(data[16:]))
			if binary.LittleEndian.Uint16(data[8:]) == 1 { // PCM
				channels := int64(binary.LittleEndian.Uint16(data[10:]))
				sampleRate := int64(binary.LittleEndian.Uint32(data[12:]))
				frameSize := int64(binary.LittleEndian.Uint16(data[20:]))
				bits := int64(binary.LittleEndian.Uint16(data[22:]))
				if frameSize != channels*((bits+7)/8) || rate != sampleRate*frameSize {
					return 0
				}
			}
		case "data":
			if rate > 0 {
				return time.Duration(size) * time.Second / time.Duration(rate)
			}
		}
		if size+8 >= len(data) {
			break
		}
		data = data[8+size+size%2:]
	}
	return 0
}

// Layer III may change bitrate at each frame.
func mp3Duration(data []byte) time.Duration {
	if len(data) >= 10 && string(data[:3]) == "ID3" {
		size := 0
		for _, b := range data[6:10] {
			if b >= 128 {
				return 0
			}
			size = size*128 + int(b)
		}
		if size+10 > len(data) {
			return 0
		}
		data = data[size+10:]
	}
	var seconds float64
	for len(data) >= 4 {
		if len(data) == 128 && string(data[:3]) == "TAG" {
			break
		}
		version, frequency := data[1]>>3&3, data[2]>>2&3
		if data[0] != 255 || data[1]&230 != 226 || version == 1 || frequency == 3 {
			return 0
		}
		hz := []int{44100, 48000, 32000}[frequency]
		rates := []int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
		samples := 1152
		if version != 3 {
			rates = []int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
			samples = 576
			hz /= 2
			if version == 0 {
				hz /= 2
			}
		}
		length := samples/8*rates[data[2]>>4]*1000/hz + int(data[2]>>1&1)
		if length < 4 || length > len(data) {
			return 0
		}
		seconds += float64(samples) / float64(hz)
		data = data[length:]
	}
	return time.Duration(math.Round(seconds * float64(time.Second)))
}

func chatMIME(data []byte) string {
	if len(data) >= 4 && data[0] == 0xff && data[1]&0xe6 == 0xe2 && data[1]>>3&3 != 1 && data[2]>>2&3 != 3 && data[2]>>4 > 0 && data[2]>>4 < 15 {
		return "audio/mpeg"
	}
	return http.DetectContentType(data)
}
