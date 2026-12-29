package verifys4

import (
	"testing"

	"github.com/QZAiXH/EverNet/tools/internal/audittest"
)

func TestScanPlaintextLockedProfile(t *testing.T) {
	audittest.CheckLockedProfile(t, scanPlaintext)
}
