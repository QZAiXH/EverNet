//go:build linux || darwin

package meshtun

import (
	"encoding/binary"
	"io"
	"slices"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
)

// Request 1 retains the original single status byte. Request 2 allows
// bounded, fixed-size events before that byte. No event can enter the
// subsequent packet stream or carry strings supplied by either peer.
const (
	requestEvents byte = 2
	eventFrame    byte = 0x80
)

var setupStages = []string{"auth", "device", "route", "dns", "dns_rollback", "drop_privileges", "configure", "cleanup"}
var setupKinds = []string{"", "denied", "device", "busy", "timeout", "ipc", "setup", "cancelled", "install"}

func forwardEvents(w io.Writer, failure *error) reporter {
	return func(event diaglog.Event) {
		if *failure != nil {
			return
		}
		stage, kind := slices.Index(setupStages, event.Stage), slices.Index(setupKinds, event.ErrKind)
		if stage < 0 || kind < 0 {
			return
		}
		frame := [11]byte{eventFrame, byte(stage), byte(kind)}
		binary.BigEndian.PutUint32(frame[3:], event.OSErrno)
		binary.BigEndian.PutUint32(frame[7:], uint32(event.DurMS))
		_, *failure = w.Write(frame[:])
	}
}

func readSetup(r io.Reader, emit reporter) (byte, error) {
	for count := 0; ; count++ {
		var code [1]byte
		if _, err := io.ReadFull(r, code[:]); err != nil {
			return 0, err
		}
		if code[0] != eventFrame {
			return code[0], nil
		}
		if count >= 16 {
			return 0, ErrSetup
		}
		var fields [10]byte
		if _, err := io.ReadFull(r, fields[:]); err != nil {
			return 0, err
		}
		if int(fields[0]) >= len(setupStages) || int(fields[1]) >= len(setupKinds) {
			return 0, ErrSetup
		}
		if emit != nil {
			event := diaglog.Event{
				Op: "mesh", Stage: setupStages[fields[0]], Outcome: "ok",
				ErrKind: setupKinds[fields[1]], OSErrno: binary.BigEndian.Uint32(fields[2:]),
				DurMS: int64(binary.BigEndian.Uint32(fields[6:])),
			}
			if event.ErrKind != "" {
				event.Outcome = "error"
			}
			emit(event)
		}
	}
}
