// Package protocol provides shared EverNet contract fixtures.
package protocol

import (
	_ "embed"
	"encoding/json"
	"fmt"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

//go:embed testdata/s4-seeder-endpoints-v1.json
var seederEndpointsV1 []byte

// S4SeederEndpointCase describes one validation decision. Input may be nil.
type S4SeederEndpointCase struct {
	ID             string                `json:"id"`
	Description    string                `json:"description"`
	Input          *v1.S4SeederEndpoints `json:"input"`
	Valid          bool                  `json:"valid"`
	ReasonCategory string                `json:"reason_category"`
}

type seederEndpointFile struct {
	Version int                    `json:"version"`
	Cases   []S4SeederEndpointCase `json:"cases"`
}

// LoadS4SeederEndpointsV1 returns a fresh copy of the v1 validation cases.
func LoadS4SeederEndpointsV1() ([]S4SeederEndpointCase, error) {
	var file seederEndpointFile
	if err := json.Unmarshal(seederEndpointsV1, &file); err != nil {
		return nil, err
	}
	if file.Version != 1 {
		return nil, fmt.Errorf("unexpected S4 seeder endpoint fixture version %d", file.Version)
	}
	return file.Cases, nil
}
