package version

import (
	"runtime/debug"
	"strings"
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

// TestVersionSelectsTheKindOcpModule pins the selection on
// synthesized build info, with distinct host and kind-ocp versions:
// the main module's entry only when the main module is kind-ocp,
// the kind-ocp dependency's otherwise, never the host's.
func TestVersionSelectsTheKindOcpModule(t *testing.T) {
	const host = "example.com/downstream"
	cases := []struct {
		name string
		bi   *debug.BuildInfo
		want string
	}{
		{
			name: "main module is kind-ocp at a recorded version",
			bi: &debug.BuildInfo{
				Main: debug.Module{Path: modulePath, Version: "v0.4.3"},
			},
			want: "v0.4.3",
		},
		{
			name: "main module is kind-ocp without a recorded version (go run without -buildvcs)",
			bi: &debug.BuildInfo{
				Main: debug.Module{Path: modulePath, Version: "(devel)"},
			},
			want: unknownVersion,
		},
		{
			name: "downstream main reports the kind-ocp dependency, never the host",
			bi: &debug.BuildInfo{
				Main: debug.Module{Path: host, Version: "v1.2.3-host"},
				Deps: []*debug.Module{
					{Path: "example.com/other", Version: "v2.0.0"},
					{Path: modulePath, Version: "v0.4.4"},
				},
			},
			want: "v0.4.4",
		},
		{
			name: "kind-ocp replaced by a local directory records no version",
			bi: &debug.BuildInfo{
				Main: debug.Module{Path: host, Version: "v1.2.3-host"},
				Deps: []*debug.Module{
					{
						Path:    modulePath,
						Version: "v0.0.0-nominal",
						Replace: &debug.Module{Path: "../../kind-ocp"},
					},
				},
			},
			want: unknownVersion,
		},
		{
			name: "a fork sharing upstream's tag reports path@version, never the bare tag",
			bi: &debug.BuildInfo{
				Main: debug.Module{Path: host, Version: "v1.2.3-host"},
				Deps: []*debug.Module{
					{
						Path:    modulePath,
						Version: "v0.0.0-nominal",
						Replace: &debug.Module{Path: "example.com/fork", Version: "v0.4.4"},
					},
				},
			},
			want: "example.com/fork@v0.4.4",
		},
		{
			name: "kind-ocp replaced by the canonical module keeps the bare version",
			bi: &debug.BuildInfo{
				Main: debug.Module{Path: host, Version: "v1.2.3-host"},
				Deps: []*debug.Module{
					{
						Path:    modulePath,
						Version: "v0.0.0-nominal",
						Replace: &debug.Module{Path: modulePath, Version: "v0.4.5"},
					},
				},
			},
			want: "v0.4.5",
		},
		{
			name: "no kind-ocp entry at all",
			bi: &debug.BuildInfo{
				Main: debug.Module{Path: host, Version: "v1.2.3-host"},
				Deps: []*debug.Module{{Path: "example.com/other", Version: "v2.0.0"}},
			},
			want: unknownVersion,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ofBuildInfo(tc.bi); got != tc.want {
				t.Errorf("Version() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKnownSkewDriftHint(t *testing.T) {
	if !Known("v0.4.3") || Known("") || Known(unknownVersion) {
		t.Errorf("Known(): recorded versions only, want Known(v0.4.3) and not Known(\"\")/Known(%q)", unknownVersion)
	}
	if !Skew("v1", "v2") {
		t.Error("Skew(v1, v2) = false, want true — two recorded versions that differ")
	}
	for _, c := range [][2]string{
		{"v1", "v1"},           // same version
		{"", "v2"},             // pre-field record
		{unknownVersion, "v2"}, // creator recorded nothing
		{"v1", ""},             // verifier recorded nothing
		{"v1", unknownVersion},
	} {
		if Skew(c[0], c[1]) {
			t.Errorf("Skew(%q, %q) = true, want false: a build that recorded no version keeps today's behavior", c[0], c[1])
		}
	}
	hint := DriftHint("v1", "v2")
	for _, want := range []string{"creator/verifier version skew is a possible cause", "kind-ocp v1", "kind-ocp v2"} {
		if !strings.Contains(hint, want) {
			t.Errorf("DriftHint(v1, v2) = %q, want it to contain %q", hint, want)
		}
	}
	if !strings.HasPrefix(hint, "; ") {
		t.Errorf("DriftHint must append to a sentence (lead with \"; \"): %q", hint)
	}
	const unknownWord = "a kind-ocp build that recorded no version"
	if h := DriftHint("", unknownVersion); strings.Count(h, unknownWord) != 2 || strings.Contains(h, "kind-ocp v") {
		t.Errorf("DriftHint(\"\", unknown) = %q, want both builds reported as unrecorded", h)
	}
	if h := DriftHint("v1", unknownVersion); !strings.Contains(h, "kind-ocp v1") || strings.Count(h, unknownWord) != 1 {
		t.Errorf("DriftHint(v1, unknown) = %q, want the creator named and the verifier unrecorded", h)
	}
}
