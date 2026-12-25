//go:build linux || darwin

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
