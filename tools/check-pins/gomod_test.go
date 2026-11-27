package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestKindLibraryVersion pins the go.mod read: both require forms,
// trailing comments, and the refusal when the requirement is absent.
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
