package verifys4

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOverlaySnapshotOwnership(t *testing.T) {
	const foreign = "0: 0100007F:1234 0100007F:5678 01 0:0 00:0 0 1000 0 42"
	snapshot := socketSnapshot{
		descriptors: map[string]bool{"socket:[41]": true},
		tables:      []socketTable{{"tcp", foreign}},
	}
	if _, err := snapshot.check(); err == nil || !strings.Contains(err.Error(), "no live") {
		t.Fatalf("another PID's connection must not prove activity: %v", err)
	}
}

func TestOverlayMissingNetworkTable(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "123", "fd"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := collectSockets(root, 123); err == nil || !strings.Contains(err.Error(), "tcp") {
		t.Fatalf("missing network table must identify protocol: %v", err)
	}
}

func TestOverlaySnapshotActivity(t *testing.T) {
	const (
		live4    = "0: 0100007F:1234 0100007F:5678 01 0:0 00:0 0 1000 0 41\n"
		live6    = "1: 00000000000000000000000001000000:1234 00000000000000000000000001000000:5678 01 0:0 00:0 0 1000 0 43\n"
		listener = "2: 0100007F:1234 00000000:0000 0A 0:0 00:0 0 1000 0 44\n"
		wildcard = "3: 00000000:1234 00000000:0000 07 0:0 00:0 0 1000 0 45\n"
		external = "4: 0100007F:1234 0101A8C0:5678 01 0:0 00:0 0 1000 0 46\n"
	)
	for _, tc := range []struct {
		name    string
		tables  []socketTable
		want    int
		problem string
	}{
		{"empty", nil, 0, "no live"},
		{"listener only", []socketTable{{"tcp", listener}, {"udp6", ""}}, 0, "no live EasyTier sockets (inspected: [tcp udp6])"},
		{"both families", []socketTable{{"tcp", listener + live4}, {"udp6", live6}}, 2, ""},
		{"wildcard despite activity", []socketTable{{"tcp", live4}, {"udp", wildcard}}, 0, "udp: non-loopback local"},
		{"external peer despite activity", []socketTable{{"tcp", live4 + external}}, 0, "tcp: invalid or non-loopback peer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := socketSnapshot{
				descriptors: map[string]bool{"socket:[41]": true, "socket:[43]": true, "socket:[44]": true, "socket:[45]": true, "socket:[46]": true},
				tables:      tc.tables,
			}
			got, err := snapshot.check()
			if tc.problem != "" {
				if err == nil || !strings.Contains(err.Error(), tc.problem) {
					t.Fatalf("want %q, got %v", tc.problem, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("want %d active sockets, got %d (%v)", tc.want, got, err)
			}
		})
	}
}
