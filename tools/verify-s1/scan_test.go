package main

import "testing"

func TestShortRegistrationTokenUsesContextInDiagnosticScan(t *testing.T) {
	var suite suite
	suite.rememberRegistrationToken("A")
	var result diskScan
	suite.scanDiagnosticBytes(&result, []byte(`{"deviceId":"A","token":"AB"}`), needles(suite.samples))
	if result.PlaintextHits != 0 {
		t.Fatal("an unrelated short value was reported as a registration token")
	}
	for _, sample := range []string{
		`{"registrationToken": "A"}`,
		`{"registration_token":"A"}`,
		`{"auth":{"token": "A"}}`,
	} {
		suite.scanDiagnosticBytes(&result, []byte(sample), needles(suite.samples))
	}
	if result.PlaintextHits != 3 {
		t.Fatalf("found %d correlated leaks, want 3", result.PlaintextHits)
	}
}
