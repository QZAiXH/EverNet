package core

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"time"
)

type S4CacheResult struct {
	Cleared int `json:"cleared"`
	Skipped int `json:"skipped"`
}

type cacheEntry struct {
	ID       string `json:"content_id"`
	Size     int64  `json:"ciphertext_size"`
	Accessed int64  `json:"accessed_at"`
}

type transferCache struct {
	entries   map[string]cacheEntry
	owners    map[S4SourceRef]string
	uncertain map[string]bool
	pins      map[string]int
	ready     bool
	removed   map[string]bool
}

func newTransferCache() transferCache {
	return transferCache{
		removed: make(map[string]bool), entries: make(map[string]cacheEntry),
		owners: make(map[S4SourceRef]string), uncertain: make(map[string]bool), pins: make(map[string]int),
	}
}

func (c *S4Chat) restoreCache(ctx context.Context) error {
	entries, err := os.ReadDir(c.cfg.CacheDir)
	if err != nil {
		return err
	}
	for _, file := range entries {
		id, ok := strings.CutSuffix(file.Name(), ".age")
		if ok && validContentID(id) {
			c.pool.entries[id] = cacheEntry{ID: id}
		}
	}
	params := S4FileState{}
	var last cacheEntry
	for {
		var page struct {
			Items []cacheEntry
			Next  *cacheEntry
		}
		if err := c.file(ctx, "list_cache", params, &page); err != nil {
			return err
		}
		for _, row := range page.Items {
			if !validContentID(row.ID) || row.Size <= 0 || row.Accessed < last.Accessed || row.Accessed == last.Accessed && row.ID <= last.ID {
				return ErrHelperProtocol
			}
			if c.pool.entries[row.ID].Size != 0 {
				return ErrHelperProtocol
			}
			c.pool.entries[row.ID] = row
			last = row
		}
		if page.Next == nil {
			break
		}
		if len(page.Items) == 0 || page.Next.ID != last.ID || page.Next.Accessed != last.Accessed {
			return ErrHelperProtocol
		}
		params["after"] = S4FileState{"content_id": last.ID, "accessed_at": last.Accessed}
	}
	for _, task := range c.tasks {
		r := task.row
		if !validContentID(r.Content) {
			return ErrHelperProtocol
		}
		if r.Status == "completed" && c.pool.entries[r.Content].Size == 0 {
			c.pool.entries[r.Content] = cacheEntry{ID: r.Content}
		}
	}
	for id, row := range c.pool.entries {
		info, err := os.Lstat(c.path(id + ".age"))
		if os.IsNotExist(err) {
			if err := c.forgetCacheLocked(ctx, id); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		// Charge actual bytes even when the index is absent or stale.
		// Only a verified rewrite may make this entry eligible again.
		if row.Size == 0 || !info.Mode().IsRegular() || info.Size() != row.Size {
			c.pool.uncertain[id] = true
			row.Size = 0
			if info.Mode().IsRegular() {
				row.Size = info.Size()
			}
			c.pool.entries[id] = row
		}
	}
	c.pool.ready = true
	return nil
}

func (c *S4Chat) cache(ctx context.Context, a chatAttachment, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil || ctx.Err() != nil {
		return context.Canceled
	}
	if err := c.write(a.Content+".age", data); err != nil {
		return err
	}
	row := cacheEntry{a.Content, int64(len(data)), time.Now().UnixNano()}
	c.pool.entries[row.ID] = row
	delete(c.pool.removed, row.ID)
	if err := c.file(ctx, "put_cache", row, nil); err != nil {
		c.pool.uncertain[row.ID] = true
		return err
	}
	delete(c.pool.uncertain, row.ID)
	return nil
}

// Caller holds c.mu. The file is already gone. Retain a retry marker until
// every completed source and the device's cache index agree with disk.
func (c *S4Chat) forgetCacheLocked(ctx context.Context, id string) error {
	c.pool.removed[id] = true
	var failure error
	for key, t := range c.tasks {
		if t.row.Content != id || t.row.Status != "completed" {
			continue
		}
		t.missing = true
		c.notifyLocked()
		if err := c.file(ctx, "delete_transfer", S4FileState{"transfer_id": key}, nil); err != nil {
			failure = errors.Join(failure, err)
			continue
		}
		delete(c.tasks, key)
	}
	if failure != nil {
		return failure
	}
	if err := c.file(ctx, "delete_cache", S4FileState{"content_id": id}, nil); err != nil {
		return err
	}
	delete(c.pool.entries, id)
	delete(c.pool.removed, id)
	return nil
}

func (c *S4Chat) ClearTransferCache(ctx context.Context) (S4CacheResult, error) {
	ctx, done := c.request(ctx)
	defer done()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.trimLocked(ctx, true)
}

// Merge by content before considering eviction. A completed download proves
// provenance for its own source only. Any local publisher or busy alias wins.
func (c *S4Chat) trimLocked(ctx context.Context, all bool) (S4CacheResult, error) {
	var result S4CacheResult
	if c.ctx.Err() != nil {
		return result, errS3StaleSession
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	var failure error
	for id := range c.pool.removed {
		failure = errors.Join(failure, c.forgetCacheLocked(ctx, id))
	}
	var total int64
	rows := make([]cacheEntry, 0, len(c.pool.entries))
	for _, row := range c.pool.entries {
		if c.pool.removed[row.ID] {
			continue
		}
		rows = append(rows, row)
		total += row.Size
	}
	if !all && total <= c.policy.CacheQuotaBytes {
		return result, failure
	}
	blocked := make(map[string]bool)
	known := make(map[string]bool)
	for _, id := range c.pool.owners {
		blocked[id] = true
	}
	for _, id := range c.pending {
		blocked[id] = true
	}
	for p := range c.previews {
		blocked[p.content] = true
	}
	for _, t := range c.tasks {
		r := t.row
		complete := r.Status == "revoked" || r.Status == "completed" && c.contents[r.S4SourceRef] == r.Content
		if complete && r.Completed == r.Total {
			known[r.Content] = true
		} else {
			blocked[r.Content] = true
		}
		if row, ok := c.pool.entries[r.Content]; ok && row.Size != r.Total {
			blocked[r.Content] = true
		}
		if _, err := os.Lstat(c.path(r.ID + ".partial")); !os.IsNotExist(err) {
			blocked[r.Content] = true
		}
	}
	for id := range blocked {
		if _, ok := c.pool.entries[id]; !ok {
			result.Skipped++
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Accessed == rows[j].Accessed {
			return rows[i].ID < rows[j].ID
		}
		return rows[i].Accessed < rows[j].Accessed
	})
	for _, row := range rows {
		if !all && total <= c.policy.CacheQuotaBytes {
			break
		}
		id := row.ID
		if !c.pool.ready || c.publishing[id] || blocked[id] || !known[id] || c.pool.uncertain[id] || c.pool.pins[id] > 0 {
			result.Skipped++
			continue
		}
		if err := ctx.Err(); err != nil {
			return result, errors.Join(failure, err)
		}
		path := c.path(id + ".age")
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			total -= row.Size
			failure = errors.Join(failure, c.forgetCacheLocked(ctx, id))
			continue
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() != row.Size {
			result.Skipped++
			failure = errors.Join(failure, err)
			continue
		}
		if err = c.stopSeedLocked(id); err != nil {
			result.Skipped++
			failure = errors.Join(failure, err)
			continue
		}
		if ctx.Err() != nil || c.ctx.Err() != nil {
			return result, errors.Join(failure, context.Canceled)
		}
		if err = os.Remove(path); err != nil {
			failure = errors.Join(failure, err)
			result.Skipped++
			continue
		}
		total -= row.Size
		result.Cleared++
		failure = errors.Join(failure, c.forgetCacheLocked(ctx, id))
	}
	return result, failure
}
