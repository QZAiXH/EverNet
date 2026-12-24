package core

import (
	"testing"

	"github.com/QZAiXH/EverNet/protocol"
)

func TestS4SeederEndpointContractFixtures(t *testing.T) {
	cases, err := protocol.LoadS4SeederEndpointsV1()
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("empty S4 seeder endpoint fixture")
	}
	for _, tc := range cases {
		t.Run(tc.ID, func(t *testing.T) {
			err := ValidateS4SeederEndpoints(tc.Input)
			if (err == nil) != tc.Valid {
				t.Errorf("%s: want valid=%t (%s), got error %v", tc.Description, tc.Valid, tc.ReasonCategory, err)
			}
		})
	}
}
