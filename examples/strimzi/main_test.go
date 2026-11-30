package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/testscratch"
)

// TestMain keeps this suite hermetic against the ambient scratch
// environment (umask 002, a policy-refused TMPDIR chain). See
// internal/testscratch.
func TestMain(m *testing.M) {
	testscratch.Main(m)
}

// TestParseFlagsCountPath pins the parse-to-validation path the ≥2
// rule lives on: an omitted count resolves to kind-ocp's default, and
// an explicit zero is a real zero the guard refuses — never the
// unset-default sentinel in disguise.
func TestParseFlagsCountPath(t *testing.T) {
	cfg, err := parseFlags(nil, io.Discard)
	if err != nil {
		t.Fatalf("parseFlags with no flags = %v", err)
	}
	if cfg.Count != config.DefaultCount {
		t.Errorf("omitted count = %d, want kind-ocp's default %d", cfg.Count, config.DefaultCount)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"--count", "0"}, want: "at least 2"},
		{args: []string{"--count", "1"}, want: "at least 2"},
		{args: []string{"--count", "2"}, want: ""},
		{args: []string{"--count=2"}, want: ""},
	} {
		cfg, err := parseFlags(tc.args, io.Discard)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("parseFlags %v: unexpected refusal: %v", tc.args, err)
		case tc.want == "" && cfg.Count != 2:
			t.Errorf("parseFlags %v: count = %d, want 2", tc.args, cfg.Count)
		case tc.want != "" && err == nil:
			t.Errorf("parseFlags %v: expected a refusal naming %q", tc.args, tc.want)
		case tc.want != "" && !strings.Contains(err.Error(), tc.want):
			t.Errorf("parseFlags %v: refusal %q does not name %q", tc.args, err, tc.want)
		}
	}
}

// TestParseFlagsRejectsUnknownFlags pins the flag-set's own refusal:
// an unknown flag is a parse error, not a silently ignored one.
func TestParseFlagsRejectsUnknownFlags(t *testing.T) {
	if _, err := parseFlags([]string{"--nope"}, io.Discard); err == nil {
		t.Error("parseFlags accepted an unknown flag")
	}
}

// TestParseFlagsHelpPrintsUsageAndReturnsHelp pins the restored help
// path: -h prints the usage to the writer the caller chooses and
// returns flag.ErrHelp — which main turns into a successful exit
// before anything deploys. The regression it pins: a discarded
// flag-set output turned the same request into "flag: help requested"
// and exit 1.
func TestParseFlagsHelpPrintsUsageAndReturnsHelp(t *testing.T) {
	var usage bytes.Buffer
	cfg, err := parseFlags([]string{"-h"}, &usage)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("parseFlags -h = %v, want flag.ErrHelp (the signal main exits 0 on)", err)
	}
	if cfg != nil {
		t.Error("parseFlags -h returned a config — a help request must not reach deployment")
	}
	if !strings.Contains(usage.String(), "-count") || !strings.Contains(usage.String(), "-state-root") {
		t.Errorf("parseFlags -h printed no usage (got %q)", usage.String())
	}
	if strings.Contains(usage.String(), "flag: help requested") {
		t.Errorf("the help path leaked the flag set's error text: %q", usage.String())
	}
}
