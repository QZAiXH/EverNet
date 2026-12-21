package core

import "testing"

func TestHelperCapabilitiesSecretStore(t *testing.T) {
	for store, want := range map[string]bool{"macos-keychain": true, "unsupported": true, "linux-fixture-vault": true, "unknown": false, "": false} {
		caps := HelperCapabilities{IPCProtocolVersion: ipcVersion, MatrixEngine: "matrix-sdk-0.20.0", Methods: helperMethods, SQLCipherVersion: "4", SecretStore: store}
		if got := caps.validate(); (want && got != nil) || (!want && got != ErrHelperProtocol) {
			t.Errorf("store %q: %v", store, got)
		}
	}
}
