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

const maxS4RevocationSnapshotBytes = 192 * 1024

var errInvalidS4RevocationState = errors.New("invalid S4 revocation state")

// S4RevocationStateRPC is the narrow Helper boundary used by the SQLCipher
// adapter. Keeping the boundary small also permits strict Rust-parity fakes.
type S4RevocationStateRPC interface {
	PutS4RevocationState(context.Context, S4FileState) error
	GetS4RevocationState(context.Context, S4FileState) (S4FileState, error)
}

// HelperS4RevocationStore persists one global row and one row per content
// stream. The cache is only an admission aid. Helper remains the source of
// truth after a process restart.
type HelperS4RevocationStore struct {
	helper S4RevocationStateRPC
	prefix string

	mu    sync.Mutex
	putMu sync.Mutex
	cache map[string]S4FileState
}

func NewHelperS4RevocationStore(helper S4RevocationStateRPC) *HelperS4RevocationStore {
	return &HelperS4RevocationStore{helper: helper, cache: make(map[string]S4FileState)}
}

// Put writes a canonical Rust-compatible row. A row that moves any cursor
// backwards is ignored so a stale feed cannot roll back a newer local state.
func (s *HelperS4RevocationStore) Put(ctx context.Context, value S4FileState) error {
	s.putMu.Lock()
	defer s.putMu.Unlock()
	canonical, err := canonicalS4RevocationState(value)
	if err != nil {
		return err
	}
	reset := value["authoritative_reset"] == true
	if reset && (canonical["stream"] != "global" || canonical["cursor"] != canonical["snapshot_cursor"] || canonical["cursor"] != canonical["head_cursor"]) {
		return errInvalidS4RevocationState
	}
	stream := s.prefix + canonical["stream"].(string)
	canonical["stream"] = stream

	s.mu.Lock()
	previous := cloneS4State(s.cache[stream])
	if previous != nil && !reset {
		cmp, err := compareS4RevocationState(previous, canonical)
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
		if sameS4Cursors(previous, canonical) && !sameS4Snapshot(previous, canonical) {
			s.mu.Unlock()
			return fmt.Errorf("%w: snapshot changed at an existing cursor", errInvalidS4RevocationState)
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
	if err := s.helper.PutS4RevocationState(ctx, wire); err != nil {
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
	s.cache[stream] = cloneS4State(canonical)
	s.mu.Unlock()
	return nil
}

// Get returns nil, nil for the Rust Helper's JSON null cold-start response.
func (s *HelperS4RevocationStore) Get(ctx context.Context, query S4FileState) (S4FileState, error) {
	state, _, err := s.Load(ctx, query)
	return state, err
}

// Load exposes the cold-start distinction needed by callers restoring both
// stream layers.
func (s *HelperS4RevocationStore) Load(ctx context.Context, query S4FileState) (S4FileState, bool, error) {
	stream, ok := query["stream"].(string)
	if !ok || !validS4Stream(stream) {
		return nil, false, errInvalidS4RevocationState
	}
	if s.helper == nil {
		return nil, false, ErrHelperProtocol
	}
	stream = s.prefix + stream
	state, err := s.helper.GetS4RevocationState(ctx, S4FileState{"stream": stream})
	if err != nil {
		return nil, false, err
	}
	if state == nil {
		return nil, false, nil
	}
	// Rust returns only the cursors and snapshot for the queried stream.
	if returned, present := state["stream"]; present && returned != stream {
		return nil, false, errInvalidS4RevocationState
	}
	state = maps.Clone(state)
	state["stream"] = stream
	canonical, err := canonicalS4RevocationState(state)
	if err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	s.cache[stream] = cloneS4State(canonical)
	s.mu.Unlock()
	return canonical, true, nil
}

type s4RevocationSnapshotWire struct {
	Events                  []S4RevocationEvent `json:"events,omitempty"`
	ActiveRevokedPermitIDs  []string            `json:"active_revoked_permit_ids"`
	ActiveRevokedSourceIDs  []string            `json:"active_revoked_source_ids"`
	ActiveRevokedGrantIDs   []string            `json:"active_revoked_grant_ids"`
	ActiveRevokedDeviceRefs []string            `json:"active_revoked_device_refs"`
}

func canonicalS4RevocationState(value S4FileState) (S4FileState, error) {
	stream, ok := value["stream"].(string)
	if !ok || !validS4Stream(stream) {
		return nil, errInvalidS4RevocationState
	}
	cursor, err := canonicalS4Cursor(value, "cursor")
	if err != nil {
		return nil, err
	}
	snapshotCursor, err := canonicalS4Cursor(value, "snapshot_cursor")
	if err != nil {
		return nil, err
	}
	headCursor, err := canonicalS4Cursor(value, "head_cursor")
	if err != nil {
		return nil, err
	}
	cursorValue, _ := strconv.ParseUint(cursor, 10, 64)
	snapshotCursorValue, _ := strconv.ParseUint(snapshotCursor, 10, 64)
	headCursorValue, _ := strconv.ParseUint(headCursor, 10, 64)
	if snapshotCursorValue > cursorValue || cursorValue > headCursorValue {
		return nil, errInvalidS4RevocationState
	}
	snapshot, err := canonicalS4Snapshot(value["snapshot"])
	if err != nil {
		return nil, err
	}
	if len(snapshot.Events) > 0 && (S4RevocationBatch{Events: snapshot.Events, ScannedThrough: cursorValue, Head: headCursorValue}).validate(0, false) != nil {
		return nil, errInvalidS4RevocationState
	}
	encoded, err := marshalS4Snapshot(snapshot)
	if err != nil || len(encoded) > maxUnifiedSnapshotBytes {
		return nil, errInvalidS4RevocationState
	}
	return S4FileState{
		"stream": stream, "cursor": cursor, "snapshot_cursor": snapshotCursor,
		"head_cursor": headCursor, "snapshot": snapshot,
	}, nil
}

func canonicalS4Snapshot(value any) (s4RevocationSnapshotWire, error) {
	if snapshot, ok := value.(s4RevocationSnapshotWire); ok {
		return snapshot, nil
	}
	var input map[string]any
	switch snapshot := value.(type) {
	case S4FileState:
		input = map[string]any(snapshot)
	case map[string]any:
		input = snapshot
	default:
		return s4RevocationSnapshotWire{}, errInvalidS4RevocationState
	}
	var events []S4RevocationEvent
	if raw, ok := input["events"]; ok {
		data, err := json.Marshal(raw)
		if err != nil || json.Unmarshal(data, &events) != nil {
			return s4RevocationSnapshotWire{}, errInvalidS4RevocationState
		}
	}
	permitIDs, err := canonicalS4StringSlice(input["active_revoked_permit_ids"])
	if err != nil {
		return s4RevocationSnapshotWire{}, err
	}
	sourceIDs, err := canonicalS4StringSlice(input["active_revoked_source_ids"])
	if err != nil {
		return s4RevocationSnapshotWire{}, err
	}
	grantIDs, err := canonicalS4StringSlice(input["active_revoked_grant_ids"])
	if err != nil {
		return s4RevocationSnapshotWire{}, err
	}
	deviceRefs, err := canonicalS4StringSlice(input["active_revoked_device_refs"])
	if err != nil {
		return s4RevocationSnapshotWire{}, err
	}
	return s4RevocationSnapshotWire{
		Events: events, ActiveRevokedPermitIDs: permitIDs, ActiveRevokedSourceIDs: sourceIDs,
		ActiveRevokedGrantIDs: grantIDs, ActiveRevokedDeviceRefs: deviceRefs,
	}, nil
}

func marshalS4Snapshot(value any) ([]byte, error) {
	snapshot, err := canonicalS4Snapshot(value)
	if err != nil {
		return nil, err
	}
	return json.Marshal(snapshot)
}

func canonicalS4StringSlice(value any) ([]string, error) {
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
				return nil, errInvalidS4RevocationState
			}
			values = append(values, text)
		}
	default:
		return nil, errInvalidS4RevocationState
	}
	values = uniqueS4Strings(values)
	sort.Strings(values)
	return values, nil
}

func uniqueS4Strings(values []string) []string {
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

func canonicalS4Cursor(value S4FileState, key string) (string, error) {
	text, ok := value[key].(string)
	if !ok || text == "" {
		return "", errInvalidS4RevocationState
	}
	parsed, valid := parseS2Cursor(text)
	if !valid {
		return "", errInvalidS4RevocationState
	}
	return strconv.FormatUint(parsed, 10), nil
}

func validS4Stream(stream string) bool {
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

func cloneS4State(value S4FileState) S4FileState {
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

func sameS4Cursors(left, right S4FileState) bool {
	return left["cursor"] == right["cursor"] && left["snapshot_cursor"] == right["snapshot_cursor"] && left["head_cursor"] == right["head_cursor"]
}

func sameS4Snapshot(left, right S4FileState) bool {
	l, _ := marshalS4Snapshot(left["snapshot"])
	r, _ := marshalS4Snapshot(right["snapshot"])
	return string(l) == string(r)
}

func compareS4RevocationState(left, right S4FileState) (int, error) {
	rolledBack := false
	advanced := false
	for _, key := range []string{"cursor", "snapshot_cursor", "head_cursor"} {
		l, err := canonicalS4Cursor(left, key)
		if err != nil {
			return 0, err
		}
		r, err := canonicalS4Cursor(right, key)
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
	if sameS4Snapshot(left, right) {
		return 0, nil
	}
	return -1, nil
}
