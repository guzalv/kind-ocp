package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestKindLibraryVersion pins the go.mod read: both require forms,
// quoted paths and versions, trailing comments, and the refusal when
// the requirement is absent.
func TestKindLibraryVersion(t *testing.T) {
	cases := []struct {
		name  string
		gomod string
		want  string
	}{
		{
			name: "block entry",
			gomod: "module github.com/guzalv/kind-ocp\n\nrequire (\n" +
				"\tgithub.com/openshift/api v0.0.0-20260317165824-54a3998d81eb\n" +
				"\tsigs.k8s.io/kind v0.33.0\n)\n",
			want: "v0.33.0",
		},
		{
			name:  "single-line require",
			gomod: "module example\n\nrequire sigs.k8s.io/kind v0.34.0\n",
			want:  "v0.34.0",
		},
		{
			name: "trailing comment",
			gomod: "require (\n" +
				"\tsigs.k8s.io/kind v0.33.0 // tracked with the node image\n" +
				")\n",
			want: "v0.33.0",
		},
		{
			name:  "quoted path",
			gomod: "module example\n\nrequire \"sigs.k8s.io/kind\" v0.33.0\n",
			want:  "v0.33.0",
		},
		{
			name:  "quoted version",
			gomod: "module example\n\nrequire sigs.k8s.io/kind \"v0.33.0\"\n",
			want:  "v0.33.0",
		},
		{
			name:  "quoted path and version",
			gomod: "module example\n\nrequire \"sigs.k8s.io/kind\" \"v0.33.0\"\n",
			want:  "v0.33.0",
		},
		{
			name: "quoted block entry",
			gomod: "require (\n" +
				"\t\"sigs.k8s.io/kind\" \"v0.33.0\"\n" +
				")\n",
			want: "v0.33.0",
		},
		{
			name:  "requirement listed twice, same version",
			gomod: "module example\n\nrequire sigs.k8s.io/kind v0.33.0\n\nrequire sigs.k8s.io/kind v0.33.0\n",
			want:  "v0.33.0",
		},
		{
			name: "requirement listed twice around another module",
			gomod: "require (\n" +
				"\tsigs.k8s.io/kind v0.33.0\n" +
				"\tgithub.com/openshift/api v0.0.0-20260317165824-54a3998d81eb\n" +
				"\tsigs.k8s.io/kind v0.33.0\n" +
				")\n",
			want: "v0.33.0",
		},
		{
			name: "replace before the require block does not shadow it",
			gomod: "replace sigs.k8s.io/kind => sigs.k8s.io/kind v0.99.0\n\n" +
				"require (\n\tsigs.k8s.io/kind v0.33.0\n)\n",
			want: "v0.33.0",
		},
		{
			name: "exclude naming the module is not a requirement",
			gomod: "require (\n\tgithub.com/openshift/api v0.0.0-20260317165824-54a3998d81eb\n)\n" +
				"exclude sigs.k8s.io/kind v0.99.0\n" +
				"require (\n\tsigs.k8s.io/kind v0.33.0\n)\n",
			want: "v0.33.0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := kindLibraryVersion(tc.gomod)
			if err != nil {
				t.Fatalf("kindLibraryVersion: %v", err)
			}
			if got != tc.want {
				t.Errorf("kindLibraryVersion = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestKindLibraryVersionRefusesNonRequirements pins the refusal side:
// only a require directive is a requirement. exclude and replace
// lines naming the module must not fabricate a pin — an earlier
// version of the parser returned the excluded version as if required
// (the tester's increment-1 probe).
func TestKindLibraryVersionRefusesNonRequirements(t *testing.T) {
	cases := []struct {
		name  string
		gomod string
	}{
		{
			name:  "exclude only",
			gomod: "module example\n\nexclude sigs.k8s.io/kind v0.99.0\n",
		},
		{
			name:  "replace only",
			gomod: "module example\n\nreplace sigs.k8s.io/kind => sigs.k8s.io/kind v0.99.0\n",
		},
		{
			name:  "replace only, no version",
			gomod: "module example\n\nreplace sigs.k8s.io/kind => ../kind\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := kindLibraryVersion(tc.gomod); err == nil {
				t.Fatalf("kindLibraryVersion(%s) = %q, want the refusal: an exclude or replace line is not a requirement", tc.name, got)
			}
		})
	}
}

// TestKindLibraryVersionRefusesAMalformedRequirement pins the parser
// side of the structural failure: a requirement the go command would
// refuse is refused here too, rather than being read as a pin (the
// review round's probes — a token scanner accepted not-a-version and
// passed literal quotes through as the value).
func TestKindLibraryVersionRefusesAMalformedRequirement(t *testing.T) {
	cases := []struct {
		name  string
		gomod string
	}{
		{
			name:  "version is not a version",
			gomod: "module example\n\nrequire sigs.k8s.io/kind not-a-version\n",
		},
		{
			name:  "requirement without a version",
			gomod: "module example\n\nrequire sigs.k8s.io/kind\n",
		},
		{
			name:  "unterminated require block",
			gomod: "module example\n\nrequire (\n\tsigs.k8s.io/kind v0.33.0\n",
		},
		{
			name:  "extra token in the requirement",
			gomod: "module example\n\nrequire sigs.k8s.io/kind v0.33.0 extra\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := kindLibraryVersion(tc.gomod); err == nil {
				t.Fatalf("kindLibraryVersion(%s) = %q, want the refusal: the go command refuses this go.mod", tc.name, got)
			}
		})
	}
}

// TestKindLibraryVersionRefusesConflictingRequirements pins the
// ambiguity refusal: requirements naming different versions do not
// resolve to a pin by file order — the inventory is ambiguous and
// the run fails (the review round's probe: the first version in
// document order was silently reported as the pin, while the go
// command's readonly mode refuses the file outright). A version
// listed more than once is not ambiguous — see the same-version
// cases above.
func TestKindLibraryVersionRefusesConflictingRequirements(t *testing.T) {
	cases := []struct {
		name  string
		gomod string
	}{
		{
			name:  "single-line requires",
			gomod: "module example\n\nrequire sigs.k8s.io/kind v0.32.0\n\nrequire sigs.k8s.io/kind v0.33.0\n",
		},
		{
			name:  "one block, two entries",
			gomod: "require (\n\tsigs.k8s.io/kind v0.32.0\n\tsigs.k8s.io/kind v0.33.0\n)\n",
		},
		{
			name:  "block and single line",
			gomod: "require (\n\tsigs.k8s.io/kind v0.33.0\n)\n\nrequire sigs.k8s.io/kind v0.32.0\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := kindLibraryVersion(tc.gomod)
			if err == nil {
				t.Fatalf("kindLibraryVersion(%s) = %q, want the refusal: conflicting requirements do not resolve by file order", tc.name, got)
			}
			// The refusal names what conflicts, so the maintainer sees
			// the ambiguity and not just a failure.
			for _, want := range []string{"v0.32.0", "v0.33.0"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %s: %v", want, err)
				}
			}
		})
	}
}

func TestKindLibraryVersionRefusesAModuleWithoutKind(t *testing.T) {
	if _, err := kindLibraryVersion("module example\n\nrequire (\n\tgithub.com/spf13/cobra v1.10.2\n)\n"); err == nil {
		t.Fatal("a go.mod without the kind requirement is a structural failure")
	}
}

// TestKindLibraryVersionReadsTheModuleGoMod checks the parser against
// the repository's real go.mod: the requirement must be present and
// version-shaped (the value itself is go.mod's to hold, not a
// duplicate here).
func TestKindLibraryVersionReadsTheModuleGoMod(t *testing.T) {
	data, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatalf("reading go.mod: %v", err)
	}
	got, err := kindLibraryVersion(string(data))
	if err != nil {
		t.Fatalf("kindLibraryVersion: %v", err)
	}
	if !regexp.MustCompile(`^v\d+\.\d+\.\d+$`).MatchString(got) {
		t.Errorf("the kind requirement %q is not a plain version tag", got)
	}
	if strings.Contains(got, " ") {
		t.Errorf("the kind requirement %q carries whitespace", got)
	}
}
