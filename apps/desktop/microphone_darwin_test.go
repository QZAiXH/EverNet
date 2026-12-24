//go:build darwin && cgo

package main

import (
	"bytes"
	"debug/macho"
	"os"
	"testing"
)

func TestMicrophoneUsageDescription(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := macho.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer binary.Close()
	section := binary.Section("__info_plist")
	if section == nil {
		t.Fatal("missing embedded Info.plist")
	}
	data, err := section.Data()
	if err != nil || !bytes.Contains(data, []byte("<key>NSMicrophoneUsageDescription</key>")) {
		t.Fatal("missing microphone usage description", err)
	}
}
