package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/QZAiXH/EverNet/core/go"
)

func TestS4NativeSelection(t *testing.T) {
	b := s3TestBridge(t, func(context.Context, string, json.RawMessage, any) error { return core.ErrHelperProtocol })
	setS3TestAccount(b, b.homeserver.DefaultURL)
	generation := awaitS3TestGeneration(t, b)
	path := filepath.Join(t.TempDir(), "photo.png")
	if err := os.WriteFile(path, []byte("example"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	b.s4Open = func() (string, error) { calls++; return path, nil }
	input := fmt.Appendf(nil, `{"session_generation":%d,"media_kind":"image"}`, generation)
	if b.ChooseS4File([]byte(`{"session_generation":42,"media_kind":"file"}`)).Reason != "stale_session" || calls != 0 {
		t.Fatal("stale dialog")
	}
	audio := fmt.Appendf(nil, `{"session_generation":%d,"media_kind":"audio"}`, generation)
	if b.ChooseS4File(audio).OK || calls != 0 {
		t.Fatal("voice selection opened local dialog")
	}
	selected := b.ChooseS4File(input)
	wire, err := json.Marshal(selected)
	if err != nil || !selected.OK || calls != 1 || strings.Contains(string(wire), filepath.Dir(path)) || !strings.Contains(string(wire), `"size":7`) || !strings.Contains(string(wire), `"selection_token":"`) {
		t.Fatal("invalid selection", selected.Reason)
	}
	b.s4Open = func() (string, error) { return "", nil }
	wire, err = json.Marshal(b.ChooseS4File(input))
	if err != nil {
		t.Fatal(err)
	}
	if string(wire) != `{"ok":true,"value":null}` {
		t.Fatal("cancel", string(wire))
	}
	b.s4Open = func() (string, error) { b.mu.Lock(); b.endS3Locked(); b.mu.Unlock(); return path, nil }
	if b.ChooseS4File(input).Reason != "stale_session" {
		t.Fatal("selection survived session end")
	}
}

func TestPrivateFileSessionScope(t *testing.T) {
	b := s3TestBridge(t, func(context.Context, string, json.RawMessage, any) error { return core.ErrHelperProtocol })
	setS3TestAccount(b, b.homeserver.DefaultURL)
	generation := awaitS3TestGeneration(t, b)
	for name, call := range map[string]func(json.RawMessage) S2Result[any]{
		"publish": b.PublishPrivateFile, "close": b.ClosePrivateFile,
		"space": b.ListSpaceFiles, "direct": b.ListDirectFiles,
		"create": b.CreateFileSource, "withdraw": b.RevokeFileSource,
		"request": b.RequestFileGrant, "grants": b.ListFileGrants,
		"approve": b.ApproveFileGrant, "revoke": b.RevokeFileGrant,
	} {
		stale := fmt.Appendf(nil, `{"session_generation":%d}`, generation+1)
		if reply := call(stale); reply.OK || reply.Value != nil || reply.Reason != "stale_session" {
			t.Errorf("%s stale session: %+v", name, reply)
		}
		if reply := call([]byte("{}")); reply.OK || reply.Reason != "REASON_INVALID_REQUEST" {
			t.Errorf("%s missing session: %+v", name, reply)
		}
	}
}
