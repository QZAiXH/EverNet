package v1

import (
	"regexp"

	"github.com/QZAiXH/EverNet/protocol/internal/limits"
)

const DiagnosticUploadPath = "/v1/s5/diagnostics"
const DiagnosticMaxBytes = limits.DiagnosticMaxBytes

var reportID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// ValidateDiagnosticHeaders checks the declared size before streaming.
// The receiver must also bound the actual bytes and verify the signed ZIP.
func ValidateDiagnosticHeaders(media string, length int64) error {
	if length > DiagnosticMaxBytes {
		return ErrorReasonDiagnosticTooLarge("diagnostic exceeds 5 MiB")
	}
	if media != "application/zip" || length < 1 {
		return ErrorReasonInvalidRequest("expected ZIP with content length")
	}
	return nil
}

func (r *UploadDiagnosticBundleResponse) Validate() error {
	if !reportID.MatchString(r.GetReportId()) || r.GetRetentionDays() == 0 || r.GetExpiresAt().CheckValid() != nil {
		return ErrorReasonInvalidRequest("invalid diagnostic receipt")
	}
	return nil
}
