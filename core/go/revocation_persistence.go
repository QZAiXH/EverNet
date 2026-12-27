package core

import (
	"context"
	"sort"
	"strconv"
	"time"
)

func (s *RevocationSync) Restore(ctx context.Context, contentIDs []string) error {
	if s.store == nil {
		return nil
	}
	s.mu.Lock()
	s.contents = make(map[string]*contentRevocationState)
	for _, id := range contentIDs {
		s.ensureContentLocked(id)
	}
	s.mu.Unlock()
	global, found, err := s.store.Load(ctx, S4FileState{"stream": "global"})
	if err != nil {
		return err
	}
	s.mu.Lock()
	if found {
		s.cursor = stateCursor(global, "cursor")
		s.head = stateCursor(global, "head_cursor")
		loadKeysInto(s.revoked, global["snapshot"])
	}
	s.proofUntil = time.Time{}
	s.mu.Unlock()
	for _, id := range sortedStrings(contentIDs) {
		state, found, err := s.store.Load(ctx, S4FileState{"stream": "content:" + id})
		if err != nil {
			return err
		}
		s.mu.Lock()
		c := s.ensureContentLocked(id)
		c.open = false
		c.suspended = !found
		if found {
			c.snapshotCursor = stateCursor(state, "snapshot_cursor")
			persistedHead := stateCursor(state, "head_cursor")
			c.targetCursor = max(c.snapshotCursor, persistedHead, s.head)
			loadKeysInto(c.revoked, state["snapshot"])
		}
		s.mu.Unlock()
	}
	return nil
}

func snapshotKeys(snapshot RevocationSnapshot) map[revocationKey]struct{} {
	keys := make(map[revocationKey]struct{})
	for _, e := range snapshot.Events {
		keys[eventKey(e)] = struct{}{}
	}
	add := func(values []string, makeKey func(string) revocationKey) {
		for _, value := range values {
			if value != "" {
				keys[makeKey(value)] = struct{}{}
			}
		}
	}
	add(snapshot.ActiveRevokedPermitIDs, func(v string) revocationKey { return revocationKey{permit: v} })
	add(snapshot.ActiveRevokedSourceIDs, func(v string) revocationKey { return revocationKey{source: v} })
	add(snapshot.ActiveRevokedGrantIDs, func(v string) revocationKey { return revocationKey{grant: v} })
	add(snapshot.ActiveRevokedDeviceRefs, func(v string) revocationKey { return revocationKey{device: v} })
	return keys
}

func (s *RevocationSync) contentStateLocked(id string, c *contentRevocationState) S4FileState {
	return makeRevocationState("content:"+id, max(s.cursor, c.snapshotCursor), c.snapshotCursor, max(s.head, c.targetCursor), c.revoked)
}

func makeRevocationState(stream string, cursor, snapshotCursor, head uint64, revoked map[revocationKey]struct{}) S4FileState {
	return S4FileState{"stream": stream, "cursor": formatRevocationCursor(cursor), "snapshot_cursor": formatRevocationCursor(snapshotCursor), "head_cursor": formatRevocationCursor(head), "snapshot": snapshotMap(revoked)}
}

func snapshotMap(revoked map[revocationKey]struct{}) S4FileState {
	permits, sources, grants, devices := []string{}, []string{}, []string{}, []string{}
	var events []RevocationEvent
	for key := range revoked {
		if key.event.Cursor != 0 {
			events = append(events, key.event)
			continue
		}
		if key.permit != "" {
			permits = append(permits, key.permit)
		}
		if key.source != "" {
			sources = append(sources, key.source)
		}
		if key.grant != "" {
			grants = append(grants, key.grant)
		}
		if key.device != "" {
			devices = append(devices, key.device)
		}
	}
	sort.Strings(permits)
	sort.Strings(sources)
	sort.Strings(grants)
	sort.Strings(devices)
	sort.Slice(events, func(i, j int) bool { return events[i].Cursor < events[j].Cursor })
	return S4FileState{"events": events, "active_revoked_permit_ids": permits, "active_revoked_source_ids": sources, "active_revoked_grant_ids": grants, "active_revoked_device_refs": devices}
}

func formatRevocationCursor(value uint64) string { return strconv.FormatUint(value, 10) }

func stateCursor(state S4FileState, key string) uint64 {
	value, ok := state[key].(string)
	if !ok {
		return 0
	}
	parsed, ok := parseS2Cursor(value)
	if !ok {
		return 0
	}
	return parsed
}

func loadKeysInto(dst map[revocationKey]struct{}, value any) {
	if dst == nil {
		return
	}
	// HelperRevocationStore returns the canonical wire struct even when
	// the underlying RPC decoded a JSON object.
	if wire, ok := value.(revocationSnapshotWire); ok {
		for key := range snapshotKeys(RevocationSnapshot{
			Events: wire.Events, ActiveRevokedPermitIDs: wire.ActiveRevokedPermitIDs,
			ActiveRevokedSourceIDs:  wire.ActiveRevokedSourceIDs,
			ActiveRevokedGrantIDs:   wire.ActiveRevokedGrantIDs,
			ActiveRevokedDeviceRefs: wire.ActiveRevokedDeviceRefs,
		}) {
			dst[key] = struct{}{}
		}
		return
	}
	snapshot, ok := value.(map[string]any)
	if !ok {
		if typed, ok := value.(S4FileState); ok {
			snapshot = map[string]any(typed)
		} else {
			return
		}
	}
	if events, ok := snapshot["events"].([]RevocationEvent); ok {
		for _, e := range events {
			dst[eventKey(e)] = struct{}{}
		}
	}
	load := func(name string, makeKey func(string) revocationKey) {
		if values, ok := snapshot[name].([]any); ok {
			for _, value := range values {
				if text, ok := value.(string); ok && text != "" {
					dst[makeKey(text)] = struct{}{}
				}
			}
		}
		if values, ok := snapshot[name].([]string); ok {
			for _, text := range values {
				if text != "" {
					dst[makeKey(text)] = struct{}{}
				}
			}
		}
	}
	load("active_revoked_permit_ids", func(v string) revocationKey { return revocationKey{permit: v} })
	load("active_revoked_source_ids", func(v string) revocationKey { return revocationKey{source: v} })
	load("active_revoked_grant_ids", func(v string) revocationKey { return revocationKey{grant: v} })
	load("active_revoked_device_refs", func(v string) revocationKey { return revocationKey{device: v} })
}

func sortedStrings(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}
func (e RevocationEvent) appliesToReader(device string) bool {
	if e.SourceKind == "room" {
		return device != "" && e.VisitorDeviceRef == device && e.ResourceRef != ""
	}
	return e.Domain != "network" && (e.VisitorDeviceRef == "" || e.VisitorDeviceRef == device)
}

func (e RevocationEvent) keyEvent() S4FileState {
	return S4FileState{
		"source_kind": e.SourceKind, "source_id": e.SourceID, "resource_ref": e.ResourceRef,
		"content_id": e.ContentID, "grant_id": e.GrantID, "permit_id": e.PermitID,
		"space_id": e.SpaceID, "seq": formatRevocationCursor(e.Cursor),
	}
}

// Apply even when the chat is closed. SQLCipher owns the durable binding.
func (s *RevocationSync) revokeStoredKeys(ctx context.Context, device string, events []RevocationEvent) error {
	for _, e := range events {
		if !e.appliesToReader(device) {
			continue
		}
		call, cancel := context.WithTimeout(ctx, s3RPCTimeout)
		err := s.keyRPC.Call(call, "file.revoke_key", e.keyEvent(), &struct{}{})
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *RevocationSync) persistBatch(ctx context.Context, b RevocationBatch, snapshot bool, next map[revocationKey]struct{}, device string) error {
	if s.keyRPC != nil {
		if err := s.revokeStoredKeys(ctx, device, b.Events); err != nil {
			return err
		}
	}
	if s.store == nil {
		return nil
	}
	state := makeRevocationState("global", b.ScannedThrough, b.ScannedThrough, b.Head, next)
	if snapshot {
		state["authoritative_reset"] = true
	}
	return s.store.Put(ctx, state)
}
