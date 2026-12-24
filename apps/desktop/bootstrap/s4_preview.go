package bootstrap

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	"github.com/egoist/mygo"
)

const DesktopCSP = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' blob:; media-src 'self' blob:; base-uri 'none'; form-action 'none'"

const previewPath = "/__evernet_preview/"

type previewRevocation struct {
	Generation uint64 `json:"session_generation"`
	Token      string `json:"token"`
	SourceID   string `json:"source_id"`
}

var previewRevoked = mygo.NewEvent[previewRevocation]("s4:preview-revoked")

type filePreview struct {
	revoked previewRevocation
	*core.S4Preview
	expires time.Time
	mime    string
}

func (b *BootstrapBridge) OpenFilePreview(raw json.RawMessage) S2Result[any] {
	return chatCall(b, raw, func(ctx context.Context, f *desktopFiles, chat *core.S4Chat, in fileInput) (any, error) {
		stream, err := readAttachment(ctx, chat, in.S4SourceRef, func() (*core.S4Preview, error) {
			return chat.OpenPreview(ctx, in.S4SourceRef)
		})
		if err != nil {
			return nil, err
		}
		if stream.PlaintextSize <= 0 || stream.PlaintextSize > 30<<20 {
			_ = stream.Close()
			return nil, invalidFileInput
		}
		switch stream.MIMEType {
		case "image/png", "image/jpeg", "image/gif", "audio/wav", "audio/wave", "audio/mpeg":
		default:
			_ = stream.Close()
			return nil, invalidFileInput
		}
		token := rand.Text()
		mime := stream.MIMEType
		// Go sniffs WAV as audio/wave. WebKitGTK accepts audio/wav.
		if mime == "audio/wave" {
			mime = "audio/wav"
		}
		p := filePreview{
			S4Preview: stream, expires: time.Now().Add(5 * time.Minute), mime: mime,
			revoked: previewRevocation{Generation: in.Generation, Token: token, SourceID: in.SourceID},
		}
		f.mu.Lock()
		if f.previews == nil {
			f.previews = make(map[string]filePreview)
		}
		f.previews[token] = p
		f.mu.Unlock()
		go func() {
			select {
			case <-p.Revoked():
			case <-ctx.Done():
			case <-time.After(time.Until(p.expires)):
			}
			f.closePreview(token)
		}()
		return map[string]any{"session_generation": in.Generation, "token": token, "url": "mygo://localhost" + previewPath + token, "mime_type": p.mime, "expires_at": p.expires.Unix()}, nil
	})
}

func (f *desktopFiles) closePreview(token string) {
	f.mu.Lock()
	p, ok := f.previews[token]
	delete(f.previews, token)
	f.mu.Unlock()
	if ok {
		_ = p.Close()
		if err := previewRevoked.Broadcast(p.revoked); err != nil {
			slog.Warn("附件预览吊销通知发送失败")
		}
	}
}

type closePreviewInput struct {
	s3Scope
	Token string `json:"token"`
}

func (b *BootstrapBridge) CloseFilePreview(raw json.RawMessage) S2Result[any] {
	return fileCall(b, raw, func(ctx context.Context, f *desktopFiles, in closePreviewInput) (any, error) {
		f.closePreview(in.Token)
		return nil, nil
	})
}

// Keep the protocol handler outside BootstrapBridge's reflected IPC surface.
// Each core preview owns exactly one source. Each request gets its own offset.
func WithFilePreviews(b *BootstrapBridge, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, preview := strings.CutPrefix(r.URL.Path, previewPath)
		if !preview {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if (r.Method != "GET" && r.Method != "HEAD") || r.URL.Scheme != "mygo" || r.URL.Host != "localhost" || r.URL.User != nil || r.URL.RawPath != "" || r.URL.RawQuery != "" || strings.Contains(r.Header.Get("Range"), ",") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		b.mu.Lock()
		generation := b.activeS3Locked()
		session := b.s3
		b.mu.Unlock()
		if generation == 0 || session.ctx.Err() != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f := &session.files
		f.mu.Lock()
		p, ok := f.previews[token]
		f.mu.Unlock()
		if !ok || !time.Now().Before(p.expires) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		select {
		case <-p.Revoked():
			w.WriteHeader(http.StatusNotFound)
			return
		default:
		}
		w.Header().Set("Content-Type", p.mime)
		http.ServeContent(previewResponse{w}, r, "", time.Time{}, io.NewSectionReader(p, 0, p.PlaintextSize))
	})
}

// ServeContent removes Cache-Control for range errors.
type previewResponse struct{ http.ResponseWriter }

func (w previewResponse) WriteHeader(code int) {
	w.Header().Set("Cache-Control", "no-store")
	w.ResponseWriter.WriteHeader(code)
}
