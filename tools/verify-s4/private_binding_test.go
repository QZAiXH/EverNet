package verifys4

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
)

// Only the next successful lookup of this fixture device gets the invalid response.
type bindingFixture struct {
	mu       sync.Mutex
	path     string
	response []byte
}

func (b *bindingFixture) respond(r *http.Response) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.Request.URL.Path != b.path {
		return nil
	}
	if err := r.Body.Close(); err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(b.response))
	r.ContentLength = int64(len(b.response))
	r.Header.Set("Content-Length", strconv.Itoa(len(b.response)))
	r.Header.Del("Content-Encoding")
	b.path = ""
	return nil
}

func (d *chatDevice) deviceRef(t *testing.T) string {
	t.Helper()
	reg, err := d.client.EnsureRegistered(t.Context())
	require(t, "registered device", err)
	return reg.GetDevice().DeviceRef
}

func (f *fixture) invalidBinding(t *testing.T, peer *chatDevice, visitor bool, check func() error) {
	t.Helper()
	ref := peer.deviceRef(t)
	response, err := peer.client.GetDeviceFileEncryptionKey(t.Context(), ref)
	require(t, "fixture binding", err)
	invalid := digest([]byte("invalid fixture public key"))
	if visitor {
		response.Binding.DeviceAgePub = invalid
	} else {
		response.Binding.DevicePub = invalid
	}
	body, err := protojson.Marshal(response)
	require(t, "encode invalid binding", err)
	b := f.binding
	b.mu.Lock()
	b.path = "/v1/s4/deviceFileEncryptionKeys/" + ref
	b.response = body
	b.mu.Unlock()
	err = check()
	b.mu.Lock()
	consumed := b.path == ""
	b.path = ""
	b.response = nil
	b.mu.Unlock()
	if !consumed {
		t.Fatal("expected peer binding lookup")
	}
	deniedChat(t, err, 403, "REASON_FILE_BINDING_PROOF_INVALID")
}
