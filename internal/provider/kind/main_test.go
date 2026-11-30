package kind

import (
	"testing"

	"github.com/guzalv/kind-ocp/internal/testscratch"
)

// TestMain keeps this suite hermetic against the ambient scratch
// environment. See internal/testscratch.
func TestMain(m *testing.M) {
	testscratch.Main(m)
}
