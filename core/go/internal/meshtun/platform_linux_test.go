package meshtun

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/QZAiXH/EverNet/core/go/internal/diaglog"
)

func TestLinuxSplitDNS(t *testing.T) {
	for _, offline := range []bool{false, true} {
		var calls []string
		run := func(path string, args ...string) error {
			calls = append(calls, path+" "+strings.Join(args, " "))
			if offline && strings.HasSuffix(path, "resolvectl") {
				return errors.New("resolved unavailable")
			}
			return nil
		}
		dns, err := configureLinux(run, "evernet0", nil)
		if err != nil || dns == offline {
			t.Fatal(dns, err)
		}
		got := strings.Join(calls, "\n")
		for _, want := range []string{"100.118.0.1/32", "mtu 65535", "100.118.0.0/16"} {
			if !strings.Contains(got, want) {
				t.Fatal(got)
			}
		}
		if offline {
			if strings.Contains(got, "default-route") || strings.Contains(got, "resolv.conf") || strings.Contains(got, " dns ") {
				t.Fatal(got)
			}
		} else if !strings.Contains(got, "default-route evernet0 no") || !strings.Contains(got, "domain evernet0 ~evernet.internal") || !strings.Contains(got, "dns evernet0 100.118.0.2") {
			t.Fatal(got)
		}
	}
}

func TestRelayDropsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires isolated root child")
	}
	if os.Getenv("MESH_DROP_CHILD") == "1" {
		if err := dropPrivileges(65534); err != nil {
			t.Fatal(err)
		}
		groups, err := os.Getgroups()
		if err != nil || len(groups) != 0 || os.Geteuid() != 65534 || os.Getegid() != 65534 || syscall.Setuid(0) == nil {
			t.Fatal(groups, err)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRelayDropsRoot$")
	cmd.Env = append(os.Environ(), "MESH_DROP_CHILD=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(string(output), err)
	}
}

func TestDNSRollbackFailureAbortsSetup(t *testing.T) {
	setup, rollback := errors.New("dns failed"), errors.New("revert failed")
	var events []diaglog.Event
	dns, err := configureLinux(func(_ string, args ...string) error {
		switch args[0] {
		case "dns":
			return setup
		case "revert":
			return rollback
		}
		return nil
	}, "evernet0", func(event diaglog.Event) { events = append(events, event) })
	if len(events) != 3 || events[0].Stage != "route" || events[0].Outcome != "ok" || events[1].Stage != "dns" || events[1].Outcome != "error" || events[2].Stage != "dns_rollback" || events[2].Outcome != "error" {
		t.Fatal(events)
	}
	if dns || !errors.Is(err, setup) || !errors.Is(err, rollback) {
		t.Fatal(dns, err)
	}
}
