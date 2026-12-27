package core

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// strictRevocationRPC independently models the validation and UPSERT
// predicate in local/files.rs. It deliberately does not call the production
// canonicalizer so the adapter tests exercise the boundary contract.
type strictRevocationRPC struct {
	puts         []S4FileState
	putCalls     int
	stored       map[string]S4FileState
	rawSnapshots map[string][]byte
	getNull      bool
}

func (f *strictRevocationRPC) PutRevocationState(_ context.Context, value S4FileState) error {
	f.putCalls++
	reset := value["authoritative_reset"] == true
	if reset {
		value = cloneTestRevocationState(value)
		delete(value, "authoritative_reset")
	}
	stream, cursor, snapshotCursor, headCursor, snapshotJSON, err := validateStrictRustRevocationState(value)
	if err != nil {
		return err
	}
	if f.stored == nil {
		f.stored = make(map[string]S4FileState)
	}
	if f.rawSnapshots == nil {
		f.rawSnapshots = make(map[string][]byte)
	}
	if reset {
		for name, state := range f.stored {
			if strings.HasPrefix(name, strings.TrimSuffix(stream, "global")+"content:") && stateCursor(state, "head_cursor") > headCursor {
				delete(f.stored, name)
			}
		}
	}
	if previous := f.stored[stream]; previous != nil && !reset {
		oldCursor, _ := strconv.ParseUint(previous["cursor"].(string), 10, 64)
		oldSnapshotCursor, _ := strconv.ParseUint(previous["snapshot_cursor"].(string), 10, 64)
		oldHeadCursor, _ := strconv.ParseUint(previous["head_cursor"].(string), 10, 64)
		if cursor < oldCursor || snapshotCursor < oldSnapshotCursor || headCursor < oldHeadCursor {
			return nil
		}
		if cursor == oldCursor && !reflect.DeepEqual(f.rawSnapshots[stream], snapshotJSON) {
			return nil
		}
	}
	f.puts = append(f.puts, cloneTestRevocationState(value))
	f.stored[stream] = cloneTestRevocationState(value)
	f.rawSnapshots[stream] = append([]byte(nil), snapshotJSON...)
	return nil
}

func (f *strictRevocationRPC) GetRevocationState(_ context.Context, value S4FileState) (S4FileState, error) {
	stream, ok := value["stream"].(string)
	if len(value) != 1 || !ok || !strictRevocationToken(stream) {
		return nil, errors.New("rust stream query rejected")
	}
	if f.getNull {
		return nil, nil
	}
	if state := f.stored[stream]; state != nil {
		result := cloneTestRevocationState(state)
		delete(result, "stream")
		return result, nil
	}
	return nil, nil
}

func validateStrictRustRevocationState(value S4FileState) (string, uint64, uint64, uint64, []byte, error) {
	if len(value) != 5 {
		return "", 0, 0, 0, nil, errors.New("rust state has unknown fields")
	}
	stream, ok := value["stream"].(string)
	if !ok || !strictRevocationToken(stream) {
		return "", 0, 0, 0, nil, errors.New("rust stream rejected")
	}
	parse := func(key string) (uint64, error) {
		text, ok := value[key].(string)
		if !ok || text == "" || (text != "0" && strings.HasPrefix(text, "0")) {
			return 0, errors.New("rust cursor rejected")
		}
		parsed, err := strconv.ParseUint(text, 10, 64)
		if err != nil || strconv.FormatUint(parsed, 10) != text {
			return 0, errors.New("rust cursor rejected")
		}
		return parsed, nil
	}
	cursor, err := parse("cursor")
	if err != nil {
		return "", 0, 0, 0, nil, err
	}
	snapshotCursor, err := parse("snapshot_cursor")
	if err != nil {
		return "", 0, 0, 0, nil, err
	}
	headCursor, err := parse("head_cursor")
	if err != nil || snapshotCursor > cursor || cursor > headCursor {
		return "", 0, 0, 0, nil, errors.New("rust cursor ordering rejected")
	}
	snapshot := value["snapshot"]
	if snapshot == nil {
		return "", 0, 0, 0, nil, errors.New("rust snapshot must be an object")
	}
	snapshotJSON, err := json.Marshal(snapshot)
	if err != nil || len(snapshotJSON) > maxRevocationSnapshotBytes || len(snapshotJSON) == 0 || snapshotJSON[0] != '{' {
		return "", 0, 0, 0, nil, errors.New("rust snapshot rejected")
	}
	return stream, cursor, snapshotCursor, headCursor, snapshotJSON, nil
}

func strictRevocationToken(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || strings.ContainsRune("-_:.~", char)) {
			return false
		}
	}
	return true
}

func cloneTestRevocationState(value S4FileState) S4FileState {
	data, _ := json.Marshal(value)
	var out S4FileState
	_ = json.Unmarshal(data, &out)
	return out
}

func TestStrictRevocationRPCMatchesRustValidation(t *testing.T) {
	base := func() S4FileState {
		return S4FileState{
			"stream": "content:abc", "cursor": "5", "snapshot_cursor": "5", "head_cursor": "7",
			"snapshot": S4FileState{"active_revoked_source_ids": []string{"source-1"}},
		}
	}
	for _, test := range []struct {
		name string
		edit func(S4FileState)
	}{
		{name: "unknown field", edit: func(value S4FileState) { value["extra"] = true }},
		{name: "invalid token", edit: func(value S4FileState) { value["stream"] = "content/abc" }},
		{name: "leading zero cursor", edit: func(value S4FileState) { value["cursor"] = "05" }},
		{name: "snapshot after cursor", edit: func(value S4FileState) { value["snapshot_cursor"] = "6" }},
		{name: "cursor after head", edit: func(value S4FileState) { value["head_cursor"] = "4" }},
		{name: "snapshot is not object", edit: func(value S4FileState) { value["snapshot"] = []string{"bad"} }},
		{name: "snapshot too large", edit: func(value S4FileState) {
			value["snapshot"] = S4FileState{"large": strings.Repeat("x", maxRevocationSnapshotBytes)}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := base()
			test.edit(value)
			if err := (&strictRevocationRPC{}).PutRevocationState(t.Context(), value); err == nil {
				t.Fatal("strict Rust fake accepted invalid state")
			}
		})
	}
}

func TestStrictRevocationRPCMatchesRustConflictAndColdStart(t *testing.T) {
	rpc := new(strictRevocationRPC)
	state := S4FileState{
		"stream": "global", "cursor": "9", "snapshot_cursor": "9", "head_cursor": "10",
		"snapshot": S4FileState{"active_revoked_device_refs": []string{"device"}},
	}
	if err := rpc.PutRevocationState(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	conflict := cloneTestRevocationState(state)
	conflict["snapshot"] = S4FileState{"active_revoked_device_refs": []string{"other"}}
	if err := rpc.PutRevocationState(t.Context(), conflict); err != nil {
		t.Fatal(err)
	}
	if len(rpc.puts) != 1 || rpc.stored["global"]["snapshot"].(map[string]any)["active_revoked_device_refs"].([]any)[0] != "device" {
		t.Fatalf("same-cursor conflict changed stored row: %#v", rpc.stored["global"])
	}
	rollback := cloneTestRevocationState(state)
	rollback["cursor"], rollback["snapshot_cursor"], rollback["head_cursor"] = "8", "8", "9"
	if err := rpc.PutRevocationState(t.Context(), rollback); err != nil {
		t.Fatal(err)
	}
	if len(rpc.puts) != 1 {
		t.Fatalf("rollback was persisted: %d writes", len(rpc.puts))
	}
	loaded, err := rpc.GetRevocationState(t.Context(), S4FileState{"stream": "global"})
	if err != nil || loaded == nil || loaded["head_cursor"] != "10" {
		t.Fatalf("loaded = %#v, err=%v", loaded, err)
	}
	cold := &strictRevocationRPC{getNull: true}
	loaded, err = cold.GetRevocationState(t.Context(), S4FileState{"stream": "global"})
	if err != nil || loaded != nil {
		t.Fatalf("cold load = %#v, err=%v", loaded, err)
	}
	if _, err := cold.GetRevocationState(t.Context(), S4FileState{"stream": "bad/value"}); err == nil {
		t.Fatal("invalid cold-start stream was accepted")
	}
}

func TestHelperRevocationStoreNormalizesAndUsesFixedSnapshotWire(t *testing.T) {
	rpc := new(strictRevocationRPC)
	store := NewHelperRevocationStore(rpc)
	state := S4FileState{
		"stream": "content:abc", "cursor": "5", "snapshot_cursor": "5", "head_cursor": "7",
		"snapshot": S4FileState{
			"active_revoked_permit_ids":  []string{"z", "a", "z"},
			"active_revoked_source_ids":  []string{"source-2", "source-1"},
			"active_revoked_grant_ids":   []string{"grant"},
			"active_revoked_device_refs": []string{},
		},
	}
	if err := store.Put(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	if len(rpc.puts) != 1 {
		t.Fatalf("puts = %d, want one idempotent write", len(rpc.puts))
	}
	got := rpc.rawSnapshots["content:abc"]
	want := `{"active_revoked_permit_ids":["a","z"],"active_revoked_source_ids":["source-1","source-2"],"active_revoked_grant_ids":["grant"],"active_revoked_device_refs":[]}`
	if string(got) != want {
		t.Fatalf("snapshot wire = %s, want fixed order %s", got, want)
	}
}

func TestHelperRevocationStoreProtectsRollbackAndDistinguishesColdStart(t *testing.T) {
	rpc := new(strictRevocationRPC)
	store := NewHelperRevocationStore(rpc)
	state := S4FileState{
		"stream": "global", "cursor": "9", "snapshot_cursor": "9", "head_cursor": "10",
		"snapshot": S4FileState{"active_revoked_device_refs": []string{"device"}},
	}
	if err := store.Put(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	rollback := S4FileState{
		"stream": "global", "cursor": "8", "snapshot_cursor": "8", "head_cursor": "9",
		"snapshot": S4FileState{"active_revoked_device_refs": []string{}},
	}
	if err := store.Put(t.Context(), rollback); err != nil {
		t.Fatal(err)
	}
	if len(rpc.puts) != 1 {
		t.Fatalf("rollback was persisted: %d writes", len(rpc.puts))
	}
	loaded, found, err := store.Load(t.Context(), S4FileState{"stream": "global"})
	if err != nil || !found || loaded["head_cursor"] != "10" {
		t.Fatalf("loaded = %#v, found=%v, err=%v", loaded, found, err)
	}
	cold := NewHelperRevocationStore(&strictRevocationRPC{getNull: true})
	loaded, found, err = cold.Load(t.Context(), S4FileState{"stream": "global"})
	if err != nil || found || loaded != nil {
		t.Fatalf("cold load = %#v, found=%v, err=%v", loaded, found, err)
	}
}

func TestHelperRevocationStoreSkipsPartialCursorRollback(t *testing.T) {
	rpc := new(strictRevocationRPC)
	store := NewHelperRevocationStore(rpc)
	initial := S4FileState{
		"stream": "global", "cursor": "5", "snapshot_cursor": "5", "head_cursor": "10",
		"snapshot": S4FileState{"active_revoked_device_refs": []string{"device"}},
	}
	if err := store.Put(t.Context(), initial); err != nil {
		t.Fatal(err)
	}
	partialRollback := S4FileState{
		"stream": "global", "cursor": "6", "snapshot_cursor": "4", "head_cursor": "10",
		"snapshot": S4FileState{"active_revoked_device_refs": []string{"device", "other"}},
	}
	if err := store.Put(t.Context(), partialRollback); err != nil {
		t.Fatal(err)
	}
	if rpc.putCalls != 1 {
		t.Fatalf("partial cursor rollback called Helper Put %d times", rpc.putCalls)
	}
}

type mismatchedStreamRPC struct{ strictRevocationRPC }

func (*mismatchedStreamRPC) GetRevocationState(context.Context, S4FileState) (S4FileState, error) {
	return S4FileState{"stream": "content:other", "cursor": "0", "snapshot_cursor": "0", "head_cursor": "0", "snapshot": map[string]any{}}, nil
}

func TestHelperRevocationStoreRejectsDifferentResponseStream(t *testing.T) {
	store := NewHelperRevocationStore(new(mismatchedStreamRPC))
	if _, found, err := store.Load(t.Context(), S4FileState{"stream": "global"}); found || !errors.Is(err, errInvalidRevocationState) {
		t.Fatalf("mismatched stream: found=%t err=%v", found, err)
	}
}
