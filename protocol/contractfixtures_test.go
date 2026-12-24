package protocol

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestS4SeederEndpointsV1(t *testing.T) {
	data, err := os.ReadFile("testdata/s4-seeder-endpoints-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, seederEndpointsV1) {
		t.Fatal("embedded S4 seeder endpoints differ from testdata")
	}
	cases, err := LoadS4SeederEndpointsV1()
	if err != nil {
		t.Fatal(err)
	}

	// A typed round trip catches missing fields (including false and null),
	// unknown keys and values silently converted to Go zero values.
	encoded, err := json.Marshal(seederEndpointFile{Version: 1, Cases: cases})
	if err != nil {
		t.Fatal(err)
	}
	var original, decoded any
	if err := json.Unmarshal(data, &original); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, decoded) {
		t.Fatal("fixture does not round-trip through the v1 schema")
	}

	seen := make(map[string]bool)
	categories := map[string]bool{
		"accepted": false, "missing_endpoint": false, "direct_address": false,
		"direct_spki": false, "overlay_address": false,
	}
	for i, c := range cases {
		if strings.TrimSpace(c.ID) == "" || seen[c.ID] || strings.TrimSpace(c.Description) == "" {
			t.Errorf("case %d needs a unique nonempty ID and description, got %q, %q", i, c.ID, c.Description)
		}
		seen[c.ID] = true
		if _, ok := categories[c.ReasonCategory]; !ok || c.Valid != (c.ReasonCategory == "accepted") {
			t.Errorf("%s: unexpected category %q for valid=%t", c.ID, c.ReasonCategory, c.Valid)
		}
		categories[c.ReasonCategory] = true
		empty := c.Input.GetDirectAddress() == "" && c.Input.GetOverlayAddress() == ""
		if empty != (c.ReasonCategory == "missing_endpoint") {
			t.Errorf("%s: route presence disagrees with category", c.ID)
		}
	}
	for category, covered := range categories {
		if !covered {
			t.Errorf("missing cases for %s", category)
		}
	}
}
