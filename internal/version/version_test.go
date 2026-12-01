package version

import (
	"runtime/debug"
	"testing"
)

// savePin restores the package's injection points after a test that
// pins them.
func savePin(t *testing.T) {
	t.Helper()
	origVersion, origRead := Version, readBuildInfo
	t.Cleanup(func() { Version, readBuildInfo = origVersion, origRead })
}

func TestCurrentPrefersTheStamp(t *testing.T) {
	savePin(t)
	Version = "v9.9.9-test"
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		t.Fatal("a stamped build must not consult the build info")
		return nil, false
	}
	if got := Current(); got != "v9.9.9-test" {
		t.Errorf("Current() = %q, want the stamp %q", got, "v9.9.9-test")
	}
}

func TestCurrentFallsBackToTheBuildInfo(t *testing.T) {
	savePin(t)
	Version = ""

	cases := []struct {
		name string
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		// The consumer-actions install path: go install at a tag.
		{name: "go install at a tag", info: &debug.BuildInfo{Main: debug.Module{Version: "v0.1.1"}}, ok: true, want: "v0.1.1"},
		// A plain go build from a checkout.
		{name: "checkout build", info: &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, ok: true, want: "(devel)"},
		{name: "no build info", info: nil, ok: false, want: Devel},
		{name: "empty module version", info: &debug.BuildInfo{}, ok: true, want: Devel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			readBuildInfo = func() (*debug.BuildInfo, bool) { return tc.info, tc.ok }
			if got := Current(); got != tc.want {
				t.Errorf("Current() = %q, want %q", got, tc.want)
			}
		})
	}
}
