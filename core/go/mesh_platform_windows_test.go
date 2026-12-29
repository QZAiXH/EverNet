package core

import (
	"fmt"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// Run the test executable as the installed EverNet.exe on a disposable
// Windows machine with the actual helper registered and started.
func TestWindowsSystemMeshLive(t *testing.T) {
	mode := os.Getenv("EVERNET_TEST_WINDOWS_MESH")
	if mode == "" {
		t.Skip("requires installed Windows fixture")
	}
	adapter, err := NewPlatformMeshAdapter()
	if err != nil {
		t.Fatal(err)
	}
	src := meshSource("TCP+UDP")
	port := meshEchoPort(t, 25565)
	src.Access.Ports = []uint32{port}
	_, client := directService(t, src.Access, time.Now().Unix()+120)
	mesh, err := client.OpenSystemMesh(t.Context(), adapter, nil, MeshAddressDirectory(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := mesh.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, _, err := adapter.Open(t.Context()); err != ErrMeshBusy {
		t.Fatal("second open", err)
	}
	mapping, err := mesh.Map(t.Context(), src, "grant")
	if err != nil {
		t.Fatal(err)
	}
	if mesh.DNSAvailable() != (mode != "ip") {
		t.Fatal("DNS", mesh.DNSAvailable())
	}
	if mesh.DNSAvailable() {
		ips, err := net.LookupHost(mapping.Hostname + ".")
		if err != nil || len(ips) != 1 || ips[0] != mapping.IP.String() {
			t.Fatal("split DNS", ips, err)
		}
	}
	for _, proto := range []string{"tcp4", "udp4"} {
		c, err := net.DialTimeout(proto, fmt.Sprintf("%s:%d", mapping.IP, port), 4*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(4 * time.Second))
		if _, err := c.Write([]byte("echo")); err != nil {
			t.Fatal(err)
		}
		var got [4]byte
		if _, err := io.ReadFull(c, got[:]); err != nil || string(got[:]) != "echo" {
			t.Fatal(proto, got, err)
		}
	}
	t.Log("active", mapping.IP, mapping.Hostname)
	if mode == "hold" {
		time.Sleep(time.Minute)
	}
}
