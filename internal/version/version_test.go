package version

import (
	"runtime/debug"
	"testing"
)

// TestVersion pins the contract on whatever build runs it: never
// blank, and exactly the recorded module version when the build
// carries one. A test binary records none — Main.Version is
// "(devel)" with no VCS settings — so the test exercises the
// unknownVersion fallback and self-adapts if that ever changes.
func TestVersion(t *testing.T) {
	v := Version()
	if v == "" {
		t.Fatal("Version() is blank; it must never be")
	}
	bi, _ := debug.ReadBuildInfo()
	if mv := bi.Main.Version; mv != "" && mv != "(devel)" {
		if v != mv {
			t.Errorf("Version() = %q, want the build's recorded module version %q", v, mv)
		}
		return
	}
	if v != unknownVersion {
		t.Errorf("Version() = %q, want %q for a build that recorded no version", v, unknownVersion)
	}
}
