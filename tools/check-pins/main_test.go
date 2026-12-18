package main

import (
	"context"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/internal/payload"
)

// realRepoFiles points run at the repository's real pin sources,
// resolved from the package directory: the staged create/delete
// replacements while they wait under tools/ci/action-staging for
// the authorized placement, the operative files after it (the
// placement flips these paths).
func realRepoFiles() repoFiles {
	return repoFiles{
		gomod:    "../../go.mod",
		create:   "../../tools/ci/action-staging/create/action.yml",
		delete:   "../../tools/ci/action-staging/delete/action.yml",
		selfTest: "../../.github/workflows/action-self-test.yaml",
		version:  "../../VERSION",
	}
}

// TestRunProducesACompleteReport is the run-level contract: the real
// inventory, rendered end to end against the real go.mod, the real
// consumer-action YAML, and canned upstream responses, produces the
// report header and exits nil — every canned classification is
// advisory (drift, unknown, exclusion), and every canned pinned
// digest resolves, so the existence gate's fail-loud pass does not
// fire (TestRunFailsWhenAPinnedDigestIsMissing pins the other side).
// The canned sources mix current and drifted entries (which pins the
// exit-0 contract: drifted entries still complete the report), and
// the exclusions carry their recorded reasons, so the summary
// carries no unknown.
func TestRunProducesACompleteReport(t *testing.T) {
	var b strings.Builder
	if err := run(context.Background(), &b, nil, realRepoFiles(), cannedSourcesTransport(t)); err != nil {
		t.Fatalf("run: %v", err)
	}
	got := b.String()
	if !strings.HasPrefix(got, "kind-ocp pins staleness report — ") {
		t.Errorf("the report does not start with its header, got %q", firstLine(got))
	}
	if !strings.Contains(got, "this tool edits nothing") {
		t.Error("the report is missing the standing advisory note")
	}
	// The consumer-action pins are read from the real files: their
	// lines carry values, not "see the enforcing location" (AC-1.2).
	for _, want := range []string{
		"VERSION v",
		"go_version default ",
		"actions/setup-go@",
		"actions/checkout@",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the report is missing the consumer-action pin line prefix %q", want)
		}
	}
	// Every entry appears, whatever its state; nothing is silently
	// absent (AC-1.1). One released-tag entry: the latest tag alone.
	for _, name := range []string{
		"openshift/api CRDs (33 consumed manifests)",
		"tracked release payload (the operator layers' provenance source)",
		"deployed operator images bound to the tracked payload",
		"kind node image and kind library",
		"OLM release and its configmap registry image",
		"platform-objects managed content",
		"service-ca operator (layer)",
		"machine-config operator (layer)",
		"pinned image digest existence (internal/)",
		"StackRox charts (example)",
		"StackRox master-build family (consumer proof)",
		"CO proof workload image pins (Quay :master feed)",
		"CO proof catalog server image",
		"CO proof crane (registry reader)",
		"CO proof bundle image (GHCR :latest feed)",
		"Strimzi operator release (example)",
		"Strimzi catalog server image (example)",
		"Strimzi crane (registry reader)",
		"Strimzi bundle and CSV image digests (example)",
		"monitoring crane (registry reader)",
		"monitoring catalog server image",
		"monitoring Prometheus operand image",
		"monitoring bundle and CSV image digests",
		"scc-admission builder image",
		"route-shim builder image",
		"monitoring builder image",
		"kind-ocp release (consumer actions)",
		"consumer-action toolchain pins (setup-go, checkout, go_version)",
		"pinned image digest existence (released tag v9.9.9)",
	} {
		if !strings.Contains(got, name+"\n  pinned:") {
			t.Errorf("the report is missing the entry %q", name)
		}
	}
	// The older discovered tag never became an entry.
	if strings.Contains(got, "released tag v9.8.7") {
		t.Error("the older tag v9.8.7 became a report entry, want the latest tag alone")
	}
	// The landed checks ran and classified against the canned
	// sources, the excluded entries carry their recorded exclusions,
	// and the summary counts match: 12 current, 7 drifted, 1 unknown,
	// 9 excluded — a complete report classifies everything, and every
	// pinned digest resolved, the checked-out tree's and the released
	// tag's alike, so the existence gate's fail-loud pass did not
	// fire. The deployed-image binding entry is the one unknown:
	// the canned graph's tracked node carries the fixture payload,
	// not the production recorded identity, and the cross-check
	// refuses to compare a deployed pin against an unverified
	// payload — the same synthetic-fixture limit that drifts OLM and
	// the Quay pins, expressed as the refusal it is.
	for _, want := range []string{
		"29 entries: 12 current, 7 drifted, 0 missing, 0 not-anonymously-pullable, 1 unknown, 9 excluded",
		"status:    current — the kind ",
		"status:    current — both pinned chart digests match",
		"status:    current — no go-containerregistry release newer than ",
		"status:    current — no Strimzi release newer than ",
		"status:    current — all 22 pinned image digests resolve",
		"status:    current — all 2 pinned image digests resolve at their registries (quay.io, ghcr.io, docker.io), each read anonymously by digest, deduplicated within the tag",
		"status:    excluded — no stable upstream tag exists",
		releaseTagFixtureRefA + " (internal/layers/machineconfig/pins.go)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the report is missing %q", want)
		}
	}
	// The listing's non-release names never became entries.
	if strings.Contains(got, "released tag v9.9.9-rc1") || strings.Contains(got, "released tag weekly-drift") {
		t.Error("a non-release tag name became a report entry")
	}
	if got := strings.Count(got, "status:    drifted\n"); got != 7 {
		t.Errorf("the report carries %d plain drifted statuses, want 7 (OLM, the Quay pins, the tracked payload, the stackrox master-build family, the Strimzi catalog server image, and the monitoring catalog server and Prometheus operand images)", got)
	}
	// The binding entry's unknown names the cross-check's refusal.
	for _, want := range []string{
		"status:    unknown — the stable-5.0 graph's node for " + payload.TrackedVersion + " carries payload ",
		"refusing to compare a deployed pin against an unverified payload",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the report is missing the binding unknown line %q", want)
		}
	}
}

// TestRunFailsOnAnUnreadableInventory pins the structural-failure
// side of the exit semantics: an unreadable, unparseable, or
// ambiguous go.mod, or an unreadable consumer-action file, fails the
// run (AC-5.3's non-zero side).
func TestRunFailsOnAnUnreadableInventory(t *testing.T) {
	cases := []struct {
		name  string
		files repoFiles
	}{
		{
			name:  "missing go.mod",
			files: repoFiles{gomod: "testdata/no-such-go.mod"},
		},
		{
			name: "go.mod with a malformed requirement",
			files: repoFiles{
				gomod:    "testdata/malformed-go.mod",
				create:   "../../.github/actions/create/action.yml",
				delete:   "../../.github/actions/delete/action.yml",
				selfTest: "../../.github/workflows/action-self-test.yaml",
			},
		},
		{
			name: "go.mod with conflicting kind requirements",
			files: repoFiles{
				gomod:    "testdata/conflicting-go.mod",
				create:   "../../.github/actions/create/action.yml",
				delete:   "../../.github/actions/delete/action.yml",
				selfTest: "../../.github/workflows/action-self-test.yaml",
			},
		},
		{
			name: "missing consumer action file",
			files: repoFiles{
				gomod:    "../../go.mod",
				create:   "testdata/no-such.action.yml",
				delete:   "../../tools/ci/action-staging/delete/action.yml",
				selfTest: "../../.github/workflows/action-self-test.yaml",
				version:  "../../VERSION",
			},
		},
		{
			name: "missing VERSION file",
			files: repoFiles{
				gomod:    "../../go.mod",
				create:   "../../tools/ci/action-staging/create/action.yml",
				delete:   "../../tools/ci/action-staging/delete/action.yml",
				selfTest: "../../.github/workflows/action-self-test.yaml",
				version:  "testdata/no-such-VERSION",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			if err := run(context.Background(), &b, nil, tc.files, nil); err == nil {
				t.Fatalf("run succeeded against %s, want a structural failure", tc.name)
			}
			if b.Len() != 0 {
				t.Errorf("run wrote a report despite the structural failure: %q", firstLine(b.String()))
			}
		})
	}
}

// TestRunReadsTheFixtureFiles pins that run's report carries the
// fixture files' pin values — different from the checked-in ones —
// proving the values cross from file to report (AC-1.2).
func TestRunReadsTheFixtureFiles(t *testing.T) {
	var b strings.Builder
	files := repoFiles{
		gomod:    "../../go.mod",
		create:   "testdata/create.action.yml",
		delete:   "testdata/delete.action.yml",
		selfTest: "testdata/self-test.yaml",
		version:  "testdata/VERSION",
	}
	if err := run(context.Background(), &b, nil, files, cannedSourcesTransport(t)); err != nil {
		t.Fatalf("run: %v", err)
	}
	got := b.String()
	for _, want := range []string{
		"VERSION v9.9.9-fixture",
		"go_version default 1.99.0 (testdata/delete.action.yml)",
		"actions/setup-go@ffffffffffffffffffffffffffffffffffffffff",
		"actions/checkout@eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee (testdata/self-test.yaml)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the report is missing the fixture pin line %q", want)
		}
	}
}

// TestRunRefusesArguments pins the no-arguments contract (AC-5.3):
// the tool defines no arguments and no flags, so any argument is a
// structural failure — refused before anything is read or rendered,
// with no report on stdout (an earlier version printed a full report
// and exited 0 for --bad-flag).
func TestRunRefusesArguments(t *testing.T) {
	var b strings.Builder
	err := run(context.Background(), &b, []string{"--bad-flag"}, realRepoFiles(), nil)
	if err == nil {
		t.Fatal("run accepted --bad-flag, want the refusal")
	}
	for _, want := range []string{"--bad-flag", "no arguments"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
	if b.Len() != 0 {
		t.Errorf("run wrote a report despite refusing the argument: %q", firstLine(b.String()))
	}

	// The refusal fires before the inventory read: a missing go.mod
	// must not shadow it (the run-from-subdir remedy stays reachable
	// for the no-argument case).
	var b2 strings.Builder
	err = run(context.Background(), &b2, []string{"--bad-flag"}, repoFiles{gomod: "testdata/no-such-go.mod"}, nil)
	if err == nil || !strings.Contains(err.Error(), "--bad-flag") {
		t.Errorf("the argument refusal must fire before the inventory read, got %v", err)
	}
	if b2.Len() != 0 {
		t.Errorf("run wrote output despite refusing the argument: %q", firstLine(b2.String()))
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
