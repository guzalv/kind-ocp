package cli

import (
	"testing"

	"github.com/stackrox/kind-ocp/internal/testscratch"
)

// TestMain keeps this suite hermetic against the ambient scratch
// environment; see internal/testscratch.
func TestMain(m *testing.M) {
	testscratch.Main(m)
}
