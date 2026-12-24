package verifys4

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"sync"
	"testing"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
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
	for field, binding := range invalidBindings(response.Binding, visitor) {
		t.Logf("checking rejection of invalid %s", field)
		response.Binding = binding
		body, err := protojson.Marshal(response)
		require(t, "encode invalid binding", err)
		f.binding.checkDenial(t, ref, body, check)
	}
}

func invalidBindings(valid *v1.S4FileEncryptionKeyBinding, visitor bool) map[string]*v1.S4FileEncryptionKeyBinding {
	matrix, business := proto.CloneOf(valid), proto.CloneOf(valid)
	invalidSignature := encode(make([]byte, 64))
	matrix.MatrixSignature = invalidSignature
	business.BusinessSignature = invalidSignature
	cases := map[string]*v1.S4FileEncryptionKeyBinding{
		"matrix_signature":   matrix,
		"business_signature": business,
	}
	key := proto.CloneOf(valid)
	invalid := digest([]byte("invalid fixture public key"))
	if visitor {
		key.DeviceAgePub = invalid
		cases["device_age_pub"] = key
	} else {
		key.DevicePub = invalid
		cases["device_pub"] = key
	}
	return cases
}

func (b *bindingFixture) checkDenial(t *testing.T, ref string, body []byte, check func() error) {
	t.Helper()
	b.mu.Lock()
	b.path = "/v1/s4/deviceFileEncryptionKeys/" + ref
	b.response = body
	b.mu.Unlock()
	err := check()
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

func TestInvalidBindingFixtures(t *testing.T) {
	valid := &v1.S4FileEncryptionKeyBinding{
		DevicePub: digest([]byte("business")), DeviceAgePub: digest([]byte("age")),
		MatrixSignature:   encode(bytes.Repeat([]byte{1}, 64)),
		BusinessSignature: encode(bytes.Repeat([]byte{2}, 64)),
	}
	for _, path := range []struct {
		name    string
		visitor bool
		key     string
	}{
		{"listing", false, "device_pub"},
		{"approval", true, "device_age_pub"},
	} {
		t.Run(path.name, func(t *testing.T) {
			cases := invalidBindings(valid, path.visitor)
			for _, field := range []string{path.key, "matrix_signature", "business_signature"} {
				b := cases[field]
				if b == nil || proto.Equal(b, valid) {
					t.Fatalf("missing isolated change to %s", field)
				}
				switch field {
				case "device_pub":
					b.DevicePub = valid.DevicePub
				case "device_age_pub":
					b.DeviceAgePub = valid.DeviceAgePub
				case "matrix_signature":
					b.MatrixSignature = valid.MatrixSignature
				case "business_signature":
					b.BusinessSignature = valid.BusinessSignature
				}
				if !proto.Equal(b, valid) {
					t.Fatalf("%s fixture changed additional fields", field)
				}
			}
		})
	}
}
