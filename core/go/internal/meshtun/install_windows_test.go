package meshtun

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestInstallationTrust(t *testing.T) {
	for _, tc := range []struct {
		sd string
		ok bool
	}{
		{"O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)(A;;FRFX;;;BU)", true},
		{"O:SYD:(A;;FW;;;BU)", false},
		{"O:BUD:(A;;FA;;;SY)", false},
		{"O:SYD:(A;;0x40;;;IU)", false},
		{"O:BAD:(A;;WD;;;AU)", false},
		{"O:SYD:(A;;GA;;;WD)", false},
		{"O:SY", false},
	} {
		sd, err := windows.SecurityDescriptorFromString(tc.sd)
		if err != nil {
			t.Fatal(err)
		}
		if protected(sd) != tc.ok {
			t.Fatal(tc.sd)
		}
	}
}
