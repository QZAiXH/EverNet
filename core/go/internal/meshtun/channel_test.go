package meshtun

import (
	"bytes"
	"net"
	"testing"
)

func TestPacketBoundaries(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go func() {
		for _, n := range []int{65535, 28} {
			if _, err := (packets{a}).Write(bytes.Repeat([]byte{7}, n)); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 65536)
	for _, size := range []int{65535, 28} {
		n, err := (packets{b}).Read(buf)
		if err != nil || n != size || !bytes.Equal(buf[:n], bytes.Repeat([]byte{7}, size)) {
			t.Fatal(n, err)
		}
	}
}

func TestMeshPacketPolicy(t *testing.T) {
	for _, reply := range []bool{false, true} {
		packet := []byte{0x45, 0, 0, 28, 0, 0, 0, 0, 64, 17, 0, 0, 100, 118, 0, 1, 100, 118, 0, 2, 1, 2, 0, 53, 0, 8, 0, 0}
		remote := 16
		if reply {
			packet[15], packet[19] = 2, 1
			remote = 12
		}
		if !localPacket(packet, reply) || localPacket(packet, !reply) {
			t.Fatal("DNS direction", reply)
		}
		for _, addr := range [][4]byte{{100, 118, 0, 0}, {100, 118, 255, 255}, {224, 0, 0, 1}, {100, 118, 0, 1}, {8, 8, 8, 8}} {
			b := bytes.Clone(packet)
			copy(b[remote:], addr[:])
			if localPacket(b, reply) {
				t.Fatal("accepted", addr)
			}
		}
		for i, v := range map[int]byte{0: 0x46, 3: 22, 6: 32, 7: 1, 9: 1, 25: 7} {
			b := bytes.Clone(packet)
			b[i] = v
			if localPacket(b, reply) {
				t.Errorf("invalid field %d accepted", i)
			}
		}
		tcp := append(packet, make([]byte, 12)...)
		tcp[3], tcp[9], tcp[32] = 40, 6, 0x50
		if !localPacket(tcp, reply) {
			t.Fatal("TCP dropped")
		}
		tcp[32] = 0x60
		if localPacket(tcp, reply) {
			t.Error("truncated TCP accepted")
		}
	}
}
