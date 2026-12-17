// Package testscratch keeps kind-ocp's unit tests hermetic against the
// ambient temporary-directory environment.
//
// The boundary policy is right to refuse a scratch chain another local
// user can substitute entries in, and the suites build state trees
// under t.TempDir() to exercise it. That depends on two ambient facts a
// fresh machine can break (both observed on a clean Ubuntu install
// with umask 002, the Debian usergroups default): a permissive process
// umask (t.TempDir's 0777 subdirectories come out 0775 — user-owned,
// group-writable, non-sticky) and a TMPDIR chain that fails the
// ancestor policy outright. The helper neutralizes both, and only
// both: it never weakens a deliberately unsafe construction, because
// chmod applies exactly the requested mode regardless of the umask.
// The packages whose suites scratch under t.TempDir() (internal/cli,
// internal/state, internal/fscheck, internal/provider/kind,
// internal/verify/stackrox, kindocp, test/publicapi,
// examples/stackrox, examples/strimzi, examples/strimzi/proof) call
// it from their TestMain.
package testscratch

import (
	"os"
	"testing"

	"github.com/stackrox/kind-ocp/internal/fscheck"
)

// Main is the TestMain for a package whose tests must be hermetic
// against the ambient scratch environment: it neutralizes the two
// ambient facts, runs the tests, removes the replacement scratch
// directory when it created one, and exits with the suite's status. On
// a healthy ambient chain with a normal umask nothing changes.
func Main(m *testing.M) {
	scratch := hermetic()
	code := m.Run()
	if scratch != "" {
		_ = os.RemoveAll(scratch)
	}
	os.Exit(code)
}

// hermetic is the body of Main, split out so the package's own tests
// can exercise it. It returns the replacement scratch directory — a
// 0700 directory directly under the system /tmp, whose sticky bit the
// ancestor policy tolerates — or "" when the ambient environment is
// already fine or cannot be improved on.
func hermetic() string {
	maskAmbientWriteBits()
	if ambientScratchAccepted() {
		return ""
	}
	scratch, err := os.MkdirTemp("/tmp", "kind-ocp-test-")
	if err != nil {
		// No replacement available; the tests run against the ambient
		// chain and report its refusals themselves.
		return ""
	}
	// t.TempDir builds on GOTMPDIR; os.MkdirTemp("") and
	// os.CreateTemp("") build on TMPDIR. Point both at the fresh
	// scratch so every scratch path a test can create lands on the
	// policy-accepted chain.
	_ = os.Setenv("GOTMPDIR", scratch)
	_ = os.Setenv("TMPDIR", scratch)
	return scratch
}

// ambientScratchAccepted reports whether every ambient scratch base
// passes the boundary policy's ancestor checks, resolved through
// symlinks exactly the way the state walk resolves them. GOTMPDIR (the
// base t.TempDir uses when set) and os.TempDir() (TMPDIR, or /tmp when
// unset) can differ, so both are checked: a suite stays hermetic only
// when every base it can scratch on is accepted.
func ambientScratchAccepted() bool {
	bases := []string{os.Getenv("GOTMPDIR"), os.TempDir()}
	seen := make(map[string]bool, len(bases))
	for _, base := range bases {
		if base == "" || seen[base] {
			continue
		}
		seen[base] = true
		if _, err := fscheck.ResolveDir(base); err != nil {
			return false
		}
	}
	return true
}
