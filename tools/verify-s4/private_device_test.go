package verifys4

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
)

func (f *fixture) sibling(t *testing.T, a *chatDevice) *chatDevice {
	profile := "chat" + randomHex(6)
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s4."+profile)
	b := &chatDevice{fixture: f, helper: startHelper(t, profile), cache: filepath.Join(f.root, profile, "files")}
	user, _, _ := strings.Cut(strings.TrimPrefix(a.MXID, "@"), ":")
	require(t, "login sibling", b.helper.Call(t.Context(), "auth.login", map[string]string{"homeserverUrl": f.matrix.base, "username": user, "password": a.password}, &b.identity))
	if a.MXID != b.MXID || a.Device == b.Device {
		t.Fatal("expected distinct devices of one account")
	}
	verifySibling(t, a, b)
	return f.openDevice(t, b, nil)
}

// Follow the same on-device SAS exchange as verify-s3.
type verification struct {
	Flow     string           `json:"flowId"`
	Stage    string           `json:"stage"`
	Emojis   []map[string]any `json:"emojis"`
	Decimals []int            `json:"decimals"`
}

func verifySibling(t *testing.T, first, second *chatDevice) {
	t.Helper()
	ctx := t.Context()
	decodeErrors := make(chan error, 1)
	defer func() {
		select {
		case err := <-decodeErrors:
			t.Errorf("decode verification event: %v", err)
		default:
		}
	}()
	watch := func(dev *chatDevice) <-chan verification {
		events := make(chan verification, 64)
		generation := dev.session
		dev.helper.OnNotification(func(note core.HelperNotification) {
			if generation != 0 {
				dev.chat.ObserveHelperNotification(generation, note)
			}
			if note.Method != "event.verification_updated" {
				return
			}
			var event verification
			if err := json.Unmarshal(note.Params, &event); err != nil {
				select {
				case decodeErrors <- err:
				default:
				}
				return
			}
			select {
			case events <- event:
			default:
			}
		})
		return events
	}
	left, right := watch(first), watch(second)
	defer first.helper.OnNotification(func(note core.HelperNotification) {
		first.chat.ObserveHelperNotification(first.session, note)
	})
	call := func(dev *chatDevice, method string, input any) verification {
		var result verification
		require(t, method, dev.helper.Call(ctx, method, input, &result))
		return result
	}
	request := call(second, "verification.request_self", nil)
	if request.Flow == "" {
		t.Fatal("missing SAS flow")
	}
	wait := func(stream <-chan verification, stage string) verification {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		for {
			select {
			case err := <-decodeErrors:
				t.Fatalf("decode verification event awaiting %s: %v", stage, err)
			case event := <-stream:
				if event.Flow != request.Flow {
					continue
				}
				if event.Stage == "error" || event.Stage == "cancelled" {
					t.Fatal("SAS flow terminated before verification")
				}
				if event.Stage == stage {
					return event
				}
			case <-ctx.Done():
				t.Fatal("SAS context ended")
			case <-timer.C:
				t.Fatal("SAS did not reach " + stage)
			}
		}
	}
	input := map[string]any{"flowId": request.Flow}
	wait(left, "requested")
	call(first, "verification.accept", input)
	wait(right, "ready")
	call(second, "verification.start_sas", input)
	a, b := wait(left, "keys_exchanged"), wait(right, "keys_exchanged")
	if !(len(a.Emojis) == 7 && len(a.Decimals) == 3 &&
		reflect.DeepEqual(a.Emojis, b.Emojis) && slices.Equal(a.Decimals, b.Decimals)) {
		t.Fatal("SAS codes differed")
	}
	call(first, "verification.confirm_sas", input)
	call(second, "verification.confirm_sas", input)
	wait(left, "done")
	wait(right, "done")
	for _, dev := range []*chatDevice{first, second} {
		awaitChat(t, "Matrix device verification", func() bool {
			var state map[string]any
			err := dev.helper.Call(ctx, "session.status", nil, &state)
			return err == nil && state["verificationState"] == "verified" && state["crossSigningReady"] == true
		})
	}
}

func (d *chatDevice) restartPrivate(t *testing.T) *chatDevice {
	return d.restartWithProbes(t, nil)
}

func (d *chatDevice) restartWithProbes(t *testing.T, probes *poolProbes) *chatDevice {
	d.stop()
	profile := filepath.Base(filepath.Dir(d.cache))
	t.Setenv("EVERNET_KEYCHAIN_SERVICE", "com.evernet.verify.s4."+profile)
	next := &chatDevice{fixture: d.fixture, probes: probes, helper: startHelper(t, profile), cache: d.cache}
	require(t, "restore private session", next.helper.Call(t.Context(), "auth.restore_session", nil, &next.identity))
	if next.MXID != d.MXID || next.Device != d.Device {
		t.Fatal("restored a different device")
	}
	return d.fixture.openDevice(t, next, nil)
}
