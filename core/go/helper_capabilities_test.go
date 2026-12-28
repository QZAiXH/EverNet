package core

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestHelperCapabilitiesSecretStore(t *testing.T) {
	for store, want := range map[string]bool{
		"macos-keychain":       true,
		"windows-dpapi":        true,
		"linux-secret-service": true,
		"unsupported":          true,
		"linux-fixture-vault":  true,
		"unknown":              false,
		"":                     false,
	} {
		t.Run(store, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			h := &Helper{
				options: HelperOptions{RequestTimeout: 5 * time.Second},
				pending: make(map[uint64]chan helperReply),
				outbox:  make(chan helperRequest),
			}
			response, err := json.Marshal(HelperCapabilities{
				IPCProtocolVersion: ipcVersion,
				MatrixEngine:       "matrix-sdk-0.20.0",
				Methods:            helperMethods,
				SQLCipherVersion:   "4",
				SecretStore:        store,
			})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var got HelperCapabilities
			go func() {
				defer close(done)
				got, err = h.Capabilities(ctx)
			}()
			id := takeOutgoing(t, ctx, h, capabilityMethod)
			publishReply(t, h, id, string(response))
			<-done
			if want {
				if err != nil || got.SecretStore != store {
					t.Fatalf("Capabilities() = %q, %v", got.SecretStore, err)
				}
			} else if err != ErrHelperProtocol {
				t.Fatalf("Capabilities() error = %v, want ErrHelperProtocol", err)
			}
		})
	}
}
