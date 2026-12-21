package core

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

type strictS4RevocationRPC struct {
	puts    []S4FileState
	stored  map[string]S4FileState
	getNull bool
}

func (f *strictS4RevocationRPC) PutS4RevocationState(_ context.Context, value S4FileState) error {
	f.puts = append(f.puts, cloneTestS4State(value))
	if f.stored == nil {
		f.stored = make(map[string]S4FileState)
	}
	f.stored[value["stream"].(string)] = cloneTestS4State(value)
	return nil
}

func (f *strictS4RevocationRPC) GetS4RevocationState(_ context.Context, value S4FileState) (S4FileState, error) {
	if f.getNull {
		return nil, nil
	}
	if state := f.stored[value["stream"].(string)]; state != nil {
		return cloneTestS4State(state), nil
	}
	return nil, nil
}

func cloneTestS4State(value S4FileState) S4FileState {
	data, _ := json.Marshal(value)
	var out S4FileState
	_ = json.Unmarshal(data, &out)
	return out
}

func TestHelperS4RevocationStoreNormalizesAndSkipsIdenticalWrites(t *testing.T) {
	rpc := new(strictS4RevocationRPC)
	store := NewHelperS4RevocationStore(rpc)
	state := S4FileState{
		"stream": "content:abc",
		"cursor": "5", "snapshot_cursor": "5", "head_cursor": "7",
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
	want := []string{"a", "z"}
	got := rpc.puts[0]["snapshot"].(map[string]any)["active_revoked_permit_ids"]
	if !reflect.DeepEqual(got, []any{"a", "z"}) {
		t.Fatalf("normalized permits = %#v, want %#v", got, want)
	}
}

func TestHelperS4RevocationStoreProtectsRollbackAndDistinguishesColdStart(t *testing.T) {
	rpc := new(strictS4RevocationRPC)
	store := NewHelperS4RevocationStore(rpc)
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
	cold := NewHelperS4RevocationStore(&strictS4RevocationRPC{getNull: true})
	loaded, found, err = cold.Load(t.Context(), S4FileState{"stream": "global"})
	if err != nil || found || loaded != nil {
		t.Fatalf("cold load = %#v, found=%v, err=%v", loaded, found, err)
	}
}
