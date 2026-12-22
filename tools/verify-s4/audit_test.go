package verifys4

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

// Exercise a fresh transfer and a live SQLCipher profile even with -run .../zero_plaintext_disk_audit.
func (f *fixture) audit(t *testing.T) {
	x := f.file(t)
	e := x.listen(t, x.owner, x.seed, nil)
	visitor := x.permit(t, f.account(t, 1)[0])
	src := e.source(visitor, x.ContentID)
	connect(t, src).Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require(t, "populate ciphertext cache", x.download(ctx, x.cache(t), src, core.S4DownloadOptions{}))
	profile := "audit" + randomHex(5)
	h, _ := f.registerHelper(t, profile)
	snap, err := core.NewS4RevocationFeed(x.owner.S2Client, x.owner.ref).Snapshot(t.Context(), x.ContentID)
	require(t, "fetch audit snapshot", err)
	s := core.NewS4RevocationSynchronizer(core.S4RevocationConfig{Store: core.NewHelperS4RevocationStore(h)})
	defer s.Close()
	require(t, "persist audit snapshot", s.RegisterContentSnapshot(t.Context(), snap))
	required := map[string]bool{"database": false, "wal": false, "shm": false, "cache": false}
	if runtime.GOOS == "linux" {
		required["vault"] = false
	}
	err = filepath.WalkDir(f.root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(f.root, path)
		if err != nil {
			return err
		}
		switch {
		case rel == filepath.Join(".vault", profile+".vault"):
			required["vault"] = true
		case strings.HasPrefix(rel, "cache/") && filepath.Base(filepath.Dir(path)) == x.ContentID:
			required["cache"] = true
		case strings.HasPrefix(rel, profile+"/"):
			switch {
			case strings.HasSuffix(rel, ".sqlite3"), strings.HasSuffix(rel, ".db"):
				required["database"] = true
			case strings.HasSuffix(rel, "-wal"):
				required["wal"] = true
			case strings.HasSuffix(rel, "-shm"):
				required["shm"] = true
			}
		}
		return nil
	})
	require(t, "inventory audit files", err)
	for kind, found := range required {
		if !found {
			t.Fatalf("missing audit target: %s", kind)
		}
	}
	require(t, "scan live profiles and caches", scanPlaintext(f.root, f.samples))
	require(t, "close audit Helper", h.Close())
	require(t, "scan after checkpoint", scanPlaintext(f.root, f.samples))
}
