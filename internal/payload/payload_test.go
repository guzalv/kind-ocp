package payload

import "testing"

// The coupled re-pin's central invariant, pinned at unit level: the
// emulated release Version and the tracked payload's TrackedVersion
// are one identity (docs/PLAN.md §17). The deployed SCOS operators
// carry the tracked payload's own version string, and their
// version-matched surfaces compare by string equality — a bump that
// moves one constant without the other leaves the layers deploying
// operators whose version-keyed reads (the MCO's images.json, the
// service-ca FeatureGate entry) mismatch their own release. The
// live binding entry catches this too, but only on a check-pins run.
func TestVersionEqualsTrackedVersion(t *testing.T) {
	if Version != TrackedVersion {
		t.Fatalf("Version %q != TrackedVersion %q — the emulated release and the tracked payload moved apart; move both together in the coupled re-pin", Version, TrackedVersion)
	}
}
