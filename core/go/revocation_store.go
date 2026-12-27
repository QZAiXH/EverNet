package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const maxRevocationSnapshotBytes = 192 * 1024

var errInvalidRevocationState = errors.New("invalid revocation state")

// RevocationStateRPC is the narrow Helper boundary used by the SQLCipher
// adapter. Keeping the boundary small also permits strict Rust-parity fakes.
type RevocationStateRPC interface {
	PutRevocationState(context.Context, S4FileState) error
	GetRevocationState(context.Context, S4FileState) (S4FileState, error)
}

// HelperRevocationStore persists one global row and one row per content
// stream. The cache is only an admission aid. Helper remains the source of
// truth after a process restart.
type HelperRevocationStore struct {
	helper RevocationStateRPC
	prefix string

	mu    sync.Mutex
	putMu sync.Mutex
	cache map[string]S4FileState
}

func NewHelperRevocationStore(helper RevocationStateRPC) *HelperRevocationStore {
	return &HelperRevocationStore{helper: helper, cache: make(map[string]S4FileState)}
}

// Put writes a canonical Rust-compatible row. A row that moves any cursor
// backwards is ignored so a stale feed cannot roll back a newer local state.
func (s *HelperRevocationStore) Put(ctx context.Context, value S4FileState) error {
	s.putMu.Lock()
	defer s.putMu.Unlock()
	canonical, err := canonicalRevocationState(value)
	if err != nil {
		return err
	}
	reset := value["authoritative_reset"] == true
	if reset && (canonical["stream"] != "global" || canonical["cursor"] != canonical["snapshot_cursor"] || canonical["cursor"] != canonical["head_cursor"]) {
		return errInvalidRevocationState
	}
	stream := s.prefix + canonical["stream"].(string)
	canonical["stream"] = stream

	s.mu.Lock()
	previous := cloneRevocationState(s.cache[stream])
	if previous != nil && !reset {
		cmp, err := compareRevocationState(previous, canonical)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		if cmp > 0 {
			s.mu.Unlock()
			return nil
		}
		if cmp == 0 {
			s.mu.Unlock()
			return nil
		}
		if sameRevocationCursors(previous, canonical) && !sameRevocationSnapshot(previous, canonical) {
			s.mu.Unlock()
			return fmt.Errorf("%w: snapshot changed at an existing cursor", errInvalidRevocationState)
		}
	}
	s.mu.Unlock()

	if s.helper == nil {
		return ErrHelperProtocol
	}
	wire := canonical
	if reset {
		wire = maps.Clone(canonical)
		wire["authoritative_reset"] = true
	}
	if err := s.helper.PutRevocationState(ctx, wire); err != nil {
		return err
	}
	s.mu.Lock()
	if reset {
		head := stateCursor(canonical, "head_cursor")
		for name, state := range s.cache {
			if strings.HasPrefix(name, s.prefix+"content:") && stateCursor(state, "head_cursor") > head {
				delete(s.cache, name)
			}
		}
	}
	s.cache[stream] = cloneRevocationState(canonical)
	s.mu.Unlock()
	return nil
}

// Get returns nil, nil for the Rust Helper's JSON null cold-start response.
func (s *HelperRevocationStore) Get(ctx context.Context, query S4FileState) (S4FileState, error) {
	state, _, err := s.Load(ctx, query)
	return state, err
}

// Load exposes the cold-start distinction needed by callers restoring both
// stream layers.
func (s *HelperRevocationStore) Load(ctx context.Context, query S4FileState) (S4FileState, bool, error) {
	stream, ok := query["stream"].(string)
	if !ok || !validRevocationStream(stream) {
		return nil, false, errInvalidRevocationState
	}
	if s.helper == nil {
		return nil, false, ErrHelperProtocol
	}
	stream = s.prefix + stream
	state, err := s.helper.GetRevocationState(ctx, S4FileState{"stream": stream})
	if err != nil {
		return nil, false, err
	}
	if state == nil {
		return nil, false, nil
	}
	// Rust returns only the cursors and snapshot for the queried stream.
	if returned, present := state["stream"]; present && returned != stream {
		return nil, false, errInvalidRevocationState
	}
	state = maps.Clone(state)
	state["stream"] = stream
	canonical, err := canonicalRevocationState(state)
	if err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	s.cache[stream] = cloneRevocationState(canonical)
	s.mu.Unlock()
	return canonical, true, nil
}

type revocationSnapshotWire struct {
	Events                  []RevocationEvent `json:"events,omitempty"`
	ActiveRevokedPermitIDs  []string          `json:"active_revoked_permit_ids"`
	ActiveRevokedSourceIDs  []string          `json:"active_revoked_source_ids"`
	ActiveRevokedGrantIDs   []string          `json:"active_revoked_grant_ids"`
	ActiveRevokedDeviceRefs []string          `json:"active_revoked_device_refs"`
}

func canonicalRevocationState(value S4FileState) (S4FileState, error) {
	stream, ok := value["stream"].(string)
	if !ok || !validRevocationStream(stream) {
		return nil, errInvalidRevocationState
	}
	cursor, err := canonicalRevocationCursor(value, "cursor")
	if err != nil {
		return nil, err
	}
	snapshotCursor, err := canonicalRevocationCursor(value, "snapshot_cursor")
	if err != nil {
		return nil, err
	}
	headCursor, err := canonicalRevocationCursor(value, "head_cursor")
	if err != nil {
		return nil, err
	}
	cursorValue, _ := strconv.ParseUint(cursor, 10, 64)
	snapshotCursorValue, _ := strconv.ParseUint(snapshotCursor, 10, 64)
	headCursorValue, _ := strconv.ParseUint(headCursor, 10, 64)
	if snapshotCursorValue > cursorValue || cursorValue > headCursorValue {
		return nil, errInvalidRevocationState
	}
	snapshot, err := canonicalRevocationSnapshot(value["snapshot"])
	if err != nil {
		return nil, err
	}
	if len(snapshot.Events) > 0 && (RevocationBatch{Events: snapshot.Events, ScannedThrough: cursorValue, Head: headCursorValue}).validate(0, false) != nil {
		return nil, errInvalidRevocationState
	}
	encoded, err := marshalRevocationSnapshot(snapshot)
	if err != nil || len(encoded) > maxUnifiedSnapshotBytes {
		return nil, errInvalidRevocationState
	}
	return S4FileState{
		"stream": stream, "cursor": cursor, "snapshot_cursor": snapshotCursor,
		"head_cursor": headCursor, "snapshot": snapshot,
	}, nil
}

func canonicalRevocationSnapshot(value any) (revocationSnapshotWire, error) {
	if snapshot, ok := value.(revocationSnapshotWire); ok {
		return snapshot, nil
	}
	var input map[string]any
	switch snapshot := value.(type) {
	case S4FileState:
		input = map[string]any(snapshot)
	case map[string]any:
		input = snapshot
	default:
		return revocationSnapshotWire{}, errInvalidRevocationState
	}
	var events []RevocationEvent
	if raw, ok := input["events"]; ok {
		data, err := json.Marshal(raw)
		if err != nil || json.Unmarshal(data, &events) != nil {
			return revocationSnapshotWire{}, errInvalidRevocationState
		}
	}
	permitIDs, err := canonicalRevocationStringSlice(input["active_revoked_permit_ids"])
	if err != nil {
		return revocationSnapshotWire{}, err
	}
	sourceIDs, err := canonicalRevocationStringSlice(input["active_revoked_source_ids"])
	if err != nil {
		return revocationSnapshotWire{}, err
	}
	grantIDs, err := canonicalRevocationStringSlice(input["active_revoked_grant_ids"])
	if err != nil {
		return revocationSnapshotWire{}, err
	}
	deviceRefs, err := canonicalRevocationStringSlice(input["active_revoked_device_refs"])
	if err != nil {
		return revocationSnapshotWire{}, err
	}
	return revocationSnapshotWire{
		Events: events, ActiveRevokedPermitIDs: permitIDs, ActiveRevokedSourceIDs: sourceIDs,
		ActiveRevokedGrantIDs: grantIDs, ActiveRevokedDeviceRefs: deviceRefs,
	}, nil
}

func marshalRevocationSnapshot(value any) ([]byte, error) {
	snapshot, err := canonicalRevocationSnapshot(value)
	if err != nil {
		return nil, err
	}
	return json.Marshal(snapshot)
}

func canonicalRevocationStringSlice(value any) ([]string, error) {
	var values []string
	switch input := value.(type) {
	case nil:
		return []string{}, nil
	case []string:
		values = append(values, input...)
	case []any:
		for _, item := range input {
			text, ok := item.(string)
			if !ok {
				return nil, errInvalidRevocationState
			}
			values = append(values, text)
		}
	default:
		return nil, errInvalidRevocationState
	}
	values = uniqueRevocationStrings(values)
	sort.Strings(values)
	return values, nil
}

func uniqueRevocationStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func canonicalRevocationCursor(value S4FileState, key string) (string, error) {
	text, ok := value[key].(string)
	if !ok || text == "" {
		return "", errInvalidRevocationState
	}
	parsed, valid := parseS2Cursor(text)
	if !valid {
		return "", errInvalidRevocationState
	}
	return strconv.FormatUint(parsed, 10), nil
}

func validRevocationStream(stream string) bool {
	if len(stream) < 1 || len(stream) > 128 {
		return false
	}
	for _, char := range stream {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || strings.ContainsRune("-_:.~", char)) {
			return false
		}
	}
	return true
}

func cloneRevocationState(value S4FileState) S4FileState {
	if value == nil {
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var out S4FileState
	if json.Unmarshal(data, &out) != nil {
		return nil
	}
	return out
}

func sameRevocationCursors(left, right S4FileState) bool {
	return left["cursor"] == right["cursor"] && left["snapshot_cursor"] == right["snapshot_cursor"] && left["head_cursor"] == right["head_cursor"]
}

func sameRevocationSnapshot(left, right S4FileState) bool {
	l, _ := marshalRevocationSnapshot(left["snapshot"])
	r, _ := marshalRevocationSnapshot(right["snapshot"])
	return string(l) == string(r)
}

func compareRevocationState(left, right S4FileState) (int, error) {
	rolledBack := false
	advanced := false
	for _, key := range []string{"cursor", "snapshot_cursor", "head_cursor"} {
		l, err := canonicalRevocationCursor(left, key)
		if err != nil {
			return 0, err
		}
		r, err := canonicalRevocationCursor(right, key)
		if err != nil {
			return 0, err
		}
		lu, _ := strconv.ParseUint(l, 10, 64)
		ru, _ := strconv.ParseUint(r, 10, 64)
		if lu > ru {
			rolledBack = true
		} else if lu < ru {
			advanced = true
		}
	}
	if rolledBack {
		return 1, nil
	}
	if advanced {
		return -1, nil
	}
	if sameRevocationSnapshot(left, right) {
		return 0, nil
	}
	return -1, nil
}
