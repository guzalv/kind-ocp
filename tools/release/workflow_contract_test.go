package release

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The release workflow's structural contract (PLAN.md §7, increment
// 2): the workflow staged in this directory must be exactly the job
// graph the authorized session will move into .github/workflows/ — a
// v*-tag push trigger, two build jobs running the same make targets
// the local gate runs (linux as a per-architecture matrix, darwin on
// macOS because cgo needs the macOS toolchain), and a release job
// that alone holds contents: write and only ever assembles and
// drafts — and nothing in it may depend on where it lives, so the
// move stays a pure git mv.
//
// TestReleaseWorkflowContract checks the real workflow, at whichever
// path it occupies, against the repository's real ci.yaml (reading
// .github is allowed; writing it is what these sessions must not
// do). TestReleaseWorkflowContractMutations proves every invariant
// the check asserts actually bites, by breaking a fixed valid fixture
// of the workflow and requiring the check to refuse each break
// naming the broken invariant.

// workflowCandidates are the two paths the release workflow can
// occupy: staged in this directory before the authorized move, at its
// operative filename under .github/workflows after. Holding both
// keeps the contract check valid across the move with no test edit.
var workflowCandidates = []string{
	"workflow.yaml",
	"../../.github/workflows/release-binaries.yaml",
}

// workflowStepShape is the subset of a workflow job step the contract
// asserts: the action reference (empty for run steps), the run
// script, the with mapping, and the env mapping.
type workflowStepShape struct {
	Uses string         `yaml:"uses"`
	Run  string         `yaml:"run"`
	With map[string]any `yaml:"with"`
	Env  map[string]any `yaml:"env"`
}

// workflowJobShape is the subset of a workflow job the contract
// asserts. TimeoutMinutes stays a raw any on purpose: decoding into
// an int silently coerces `20.5` and `2e1` to 20 with no error, so
// the integer-ness is asserted on the decoded scalar — a missing one
// decodes as nil and a quoted one as a string, both below the floor.
type workflowJobShape struct {
	RunsOn         string              `yaml:"runs-on"`
	TimeoutMinutes any                 `yaml:"timeout-minutes"`
	Permissions    map[string]string   `yaml:"permissions"`
	Needs          []string            `yaml:"needs"`
	Strategy       workflowStrategy    `yaml:"strategy"`
	Steps          []workflowStepShape `yaml:"steps"`
}

// workflowStrategy carries the build matrix the linux job selects its
// runner from.
type workflowStrategy struct {
	Matrix struct {
		Include []map[string]string `yaml:"include"`
	} `yaml:"matrix"`
}

// workflowShape is the subset of a workflow document the contract
// asserts. On maps trigger names to their raw decoded values.
type workflowShape struct {
	Name        string                      `yaml:"name"`
	On          map[string]any              `yaml:"on"`
	Permissions map[string]string           `yaml:"permissions"`
	Jobs        map[string]workflowJobShape `yaml:"jobs"`
}

// ciFacts is the contract's ci.yaml side: the action pins the release
// workflow must reuse byte-for-byte (trimmed uses: lines, version
// comment included).
type ciFacts struct {
	checkoutPin string
	setupGoPin  string
}

// readCIFacts extracts ci.yaml's action pins at test time. A ci.yaml
// whose jobs carry different pins for the same action is itself a
// failure: the contract would be comparing against an ambiguous
// reference.
func readCIFacts(t *testing.T) ciFacts {
	t.Helper()
	body, err := os.ReadFile("../../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatalf("reading ci.yaml: %v", err)
	}
	var ci workflowShape
	if err := yaml.Unmarshal(body, &ci); err != nil {
		t.Fatalf("parsing ci.yaml: %v", err)
	}
	var facts ciFacts
	for _, line := range usesLines(string(body)) {
		var slot *string
		switch {
		case strings.HasPrefix(line, "uses: actions/checkout@"):
			slot = &facts.checkoutPin
		case strings.HasPrefix(line, "uses: actions/setup-go@"):
			slot = &facts.setupGoPin
		}
		if slot == nil {
			continue
		}
		if *slot != "" && *slot != line {
			t.Fatalf("ci.yaml carries two different pins for the same action:\n  %s\n  %s", *slot, line)
		}
		*slot = line
	}
	if facts.checkoutPin == "" || facts.setupGoPin == "" {
		t.Fatal("ci.yaml carries no actions/checkout or actions/setup-go pin to mirror")
	}
	return facts
}

// usesLines returns every line of body that declares an action
// reference (`uses:` at any indentation), trimmed and in file order.
// The trimmed line carries the repo@SHA and the version comment, so
// comparing lines compares the whole pin.
func usesLines(body string) []string {
	var lines []string
	for _, line := range strings.Split(body, "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "uses:") {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

// resolveWorkflow returns the path and bytes of the one existing
// release workflow. Both candidates existing means the authorized
// move left a copy behind — dead text that would drift from the live
// file, and the move was to be a pure git mv. Neither existing means
// the workflow is gone and the contract is vacuous.
func resolveWorkflow(t *testing.T) (string, []byte) {
	t.Helper()
	var found []string
	for _, path := range workflowCandidates {
		if _, err := os.Stat(path); err == nil {
			found = append(found, path)
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stat %s: %v", path, err)
		}
	}
	switch len(found) {
	case 1:
	case 0:
		t.Fatalf("the release workflow exists at none of %v", workflowCandidates)
	default:
		t.Fatalf("the release workflow exists at every one of %v — the authorized move must be a pure git mv, not a copy", found)
	}
	body, err := os.ReadFile(found[0])
	if err != nil {
		t.Fatalf("reading %s: %v", found[0], err)
	}
	return found[0], body
}

// shaPinnedLine matches one trimmed uses: line pinned to a full
// commit SHA with a version comment naming what the SHA is.
var shaPinnedLine = regexp.MustCompile(`^uses: [^/\s]+/[^@\s]+@[0-9a-f]{40} # v\S+$`)

// checkActionPins asserts the byte-level pin discipline: every uses:
// line belongs to one of the four actions the workflow is allowed to
// run, is pinned to a full SHA with a version comment, appears with
// one pin per action (no two spellings of the same action), and — for
// the two actions ci.yaml also uses — byte-equals ci.yaml's pin.
func checkActionPins(body string, ci ciFacts) error {
	allowed := map[string]string{
		"uses: actions/checkout@":          "",
		"uses: actions/setup-go@":          "",
		"uses: actions/upload-artifact@":   "",
		"uses: actions/download-artifact@": "",
	}
	lines := usesLines(body)
	if len(lines) == 0 {
		return fmt.Errorf("action pins: the workflow declares no action references at all")
	}
	for _, line := range lines {
		if !shaPinnedLine.MatchString(line) {
			return fmt.Errorf("action pins: every uses: line must be SHA-pinned with a version comment (repo@<40 hex> # v<version>), got %q", line)
		}
		var prefix string
		for p := range allowed {
			if strings.HasPrefix(line, p) {
				prefix = p
				break
			}
		}
		if prefix == "" {
			return fmt.Errorf("action pins: no other action may run (only actions/checkout, actions/setup-go, actions/upload-artifact, and actions/download-artifact), got %q", line)
		}
		if allowed[prefix] == "" {
			allowed[prefix] = line
		} else if allowed[prefix] != line {
			return fmt.Errorf("action pins: every %s* line must be identical — one pin per action — got:\n  %s\n  %s", strings.TrimPrefix(prefix, "uses: "), allowed[prefix], line)
		}
	}
	if pin := allowed["uses: actions/checkout@"]; pin != ci.checkoutPin {
		return fmt.Errorf("action pins: every actions/checkout line must byte-equal ci.yaml's (repo, SHA, version comment), got:\n  %s\nwant:\n  %s", pin, ci.checkoutPin)
	}
	if pin := allowed["uses: actions/setup-go@"]; pin != ci.setupGoPin {
		return fmt.Errorf("action pins: every actions/setup-go line must byte-equal ci.yaml's (repo, SHA, version comment), got:\n  %s\nwant:\n  %s", pin, ci.setupGoPin)
	}
	return nil
}

// checkTimeout asserts the job carries an explicit integer timeout of
// at least 15 minutes.
func checkTimeout(job string, v any) error {
	if t, ok := v.(int); !ok || t < 15 {
		return fmt.Errorf("%s job: must set an explicit integer timeout of at least 15, got %T %#v", job, v, v)
	}
	return nil
}

// checkCheckoutStep asserts the canonical checkout step: the
// SHA-pinned actions/checkout with exactly persist-credentials:
// false and no run script.
func checkCheckoutStep(job string, index int, s workflowStepShape) error {
	if !strings.HasPrefix(s.Uses, "actions/checkout@") {
		return fmt.Errorf("%s job, step %d: must be the actions/checkout step, got uses %q", job, index, s.Uses)
	}
	if !reflect.DeepEqual(s.With, map[string]any{"persist-credentials": false}) {
		return fmt.Errorf("%s job, step %d: the checkout must run with exactly persist-credentials: false, got %v", job, index, s.With)
	}
	if s.Run != "" {
		return fmt.Errorf("%s job, step %d: the checkout step must carry no run script, got %q", job, index, s.Run)
	}
	return nil
}

// checkSetupGoStep asserts the canonical setup-go step: the
// SHA-pinned actions/setup-go with exactly go-version-file: go.mod.
func checkSetupGoStep(job string, index int, s workflowStepShape) error {
	if !strings.HasPrefix(s.Uses, "actions/setup-go@") {
		return fmt.Errorf("%s job, step %d: must be the actions/setup-go step, got uses %q", job, index, s.Uses)
	}
	if !reflect.DeepEqual(s.With, map[string]any{"go-version-file": "go.mod"}) {
		return fmt.Errorf("%s job, step %d: setup-go must run with exactly go-version-file: go.mod, got %v", job, index, s.With)
	}
	if s.Run != "" {
		return fmt.Errorf("%s job, step %d: the setup-go step must carry no run script, got %q", job, index, s.Run)
	}
	return nil
}

// checkRunSubstrings asserts a run step's script contains every
// wanted substring, so the mutation table can break the contract by
// removing any one of them.
func checkRunSubstrings(job string, index int, what, run string, want ...string) error {
	for _, sub := range want {
		if !strings.Contains(run, sub) {
			return fmt.Errorf("%s job, step %d: %s must contain %q, got:\n%s", job, index, what, sub, run)
		}
	}
	return nil
}

// checkBuildLinux asserts the linux build job: a two-leg matrix, one
// per architecture on its own architecture's runner, and six steps in
// a fixed order — checkout, setup-go, the make build, the CGO
// assertion, the per-leg smoke, the upload.
func checkBuildLinux(job workflowJobShape) error {
	if job.RunsOn != "${{ matrix.runner }}" {
		return fmt.Errorf("build-linux job: the legs must select runs-on from the matrix (${{ matrix.runner }}), got %q", job.RunsOn)
	}
	wantMatrix := []map[string]string{
		{"arch": "amd64", "runner": "ubuntu-24.04"},
		{"arch": "arm64", "runner": "ubuntu-24.04-arm"},
	}
	if !reflect.DeepEqual(job.Strategy.Matrix.Include, wantMatrix) {
		return fmt.Errorf("build-linux job: the matrix must carry exactly one leg per linux architecture, each on its own architecture's runner (amd64 on ubuntu-24.04, arm64 on ubuntu-24.04-arm), got %v", job.Strategy.Matrix.Include)
	}
	if err := checkTimeout("build-linux", job.TimeoutMinutes); err != nil {
		return err
	}
	if len(job.Permissions) > 0 {
		return fmt.Errorf("build-linux job: only the release job may grant permissions, got %v", job.Permissions)
	}
	if len(job.Steps) != 6 {
		return fmt.Errorf("build-linux job: must carry exactly six steps (checkout, setup-go, build, assert, smoke, upload), got %d", len(job.Steps))
	}
	if err := checkCheckoutStep("build-linux", 1, job.Steps[0]); err != nil {
		return err
	}
	if err := checkSetupGoStep("build-linux", 2, job.Steps[1]); err != nil {
		return err
	}
	s := job.Steps[2]
	if s.Uses != "" || s.Run != "make release-linux" {
		return fmt.Errorf("build-linux job, step 3: the run must be exactly make release-linux (the same target the local gate runs), got uses %q run %q", s.Uses, s.Run)
	}
	s = job.Steps[3]
	if s.Uses != "" {
		return fmt.Errorf("build-linux job, step 4: must be a run step, not an action, got %q", s.Uses)
	}
	if err := checkRunSubstrings("build-linux", 4, "the build-settings assertion", s.Run,
		"go version -m", "CGO_ENABLED", "want=0"); err != nil {
		return err
	}
	s = job.Steps[4]
	if s.Uses != "" {
		return fmt.Errorf("build-linux job, step 5: must be a run step, not an action, got %q", s.Uses)
	}
	if err := checkRunSubstrings("build-linux", 5, "the smoke", s.Run,
		"Usage:", "alpine:3.20", "kind-ocp requires Docker"); err != nil {
		return err
	}
	s = job.Steps[5]
	if !strings.HasPrefix(s.Uses, "actions/upload-artifact@") {
		return fmt.Errorf("build-linux job, step 6: must be the actions/upload-artifact step, got uses %q", s.Uses)
	}
	wantWith := map[string]any{
		"name":              "kind-ocp-linux-${{ matrix.arch }}",
		"path":              "dist/kind-ocp-linux-${{ matrix.arch }}",
		"if-no-files-found": "error",
	}
	if !reflect.DeepEqual(s.With, wantWith) {
		return fmt.Errorf("build-linux job, step 6: the upload must carry exactly the leg's artifact as name and path with if-no-files-found: error, got %v", s.With)
	}
	return nil
}

// checkBuildDarwin asserts the darwin build job: a macOS runner (cgo
// needs the macOS toolchain; the universal SDK builds both darwin
// arches on one host) and the same six-step shape as the linux job,
// with the darwin smoke running both artifacts' --help, the amd64 one
// under Rosetta.
func checkBuildDarwin(job workflowJobShape) error {
	if job.RunsOn != "macos-latest" {
		return fmt.Errorf("build-darwin job: must run on macos-latest (cgo needs the macOS toolchain), got %q", job.RunsOn)
	}
	if err := checkTimeout("build-darwin", job.TimeoutMinutes); err != nil {
		return err
	}
	if len(job.Permissions) > 0 {
		return fmt.Errorf("build-darwin job: only the release job may grant permissions, got %v", job.Permissions)
	}
	if len(job.Steps) != 6 {
		return fmt.Errorf("build-darwin job: must carry exactly six steps (checkout, setup-go, build, assert, smoke, upload), got %d", len(job.Steps))
	}
	if err := checkCheckoutStep("build-darwin", 1, job.Steps[0]); err != nil {
		return err
	}
	if err := checkSetupGoStep("build-darwin", 2, job.Steps[1]); err != nil {
		return err
	}
	s := job.Steps[2]
	if s.Uses != "" || s.Run != "make release-darwin" {
		return fmt.Errorf("build-darwin job, step 3: the run must be exactly make release-darwin (the same target the local gate runs), got uses %q run %q", s.Uses, s.Run)
	}
	s = job.Steps[3]
	if s.Uses != "" {
		return fmt.Errorf("build-darwin job, step 4: must be a run step, not an action, got %q", s.Uses)
	}
	if err := checkRunSubstrings("build-darwin", 4, "the build-settings assertion", s.Run,
		"go version -m", "CGO_ENABLED", "want=1"); err != nil {
		return err
	}
	s = job.Steps[4]
	if s.Uses != "" {
		return fmt.Errorf("build-darwin job, step 5: must be a run step, not an action, got %q", s.Uses)
	}
	if err := checkRunSubstrings("build-darwin", 5, "the smoke", s.Run,
		"Usage:", "kind-ocp-darwin-arm64", "arch -x86_64 /usr/bin/true", "arch -x86_64 dist/kind-ocp-darwin-amd64"); err != nil {
		return err
	}
	s = job.Steps[5]
	if !strings.HasPrefix(s.Uses, "actions/upload-artifact@") {
		return fmt.Errorf("build-darwin job, step 6: must be the actions/upload-artifact step, got uses %q", s.Uses)
	}
	wantWith := map[string]any{
		"name":              "kind-ocp-darwin",
		"path":              "dist/kind-ocp-darwin-amd64\ndist/kind-ocp-darwin-arm64\n",
		"if-no-files-found": "error",
	}
	if !reflect.DeepEqual(s.With, wantWith) {
		return fmt.Errorf("build-darwin job, step 6: the upload must carry exactly name kind-ocp-darwin, both artifact paths, and if-no-files-found: error, got %v", s.With)
	}
	return nil
}

// checkReleaseJob asserts the assembly job: it waits for both build
// jobs, is the only job granted contents: write, downloads the four
// artifacts flat into dist/, assembles through make release-checksums
// (never building), verifies the manifest, and attaches the five
// files to a draft release through gh.
func checkReleaseJob(job workflowJobShape) error {
	if !slices.Equal(job.Needs, []string{"build-linux", "build-darwin"}) {
		return fmt.Errorf("release job: must wait for both build jobs (needs: [build-linux, build-darwin]), got %v", job.Needs)
	}
	if job.RunsOn != "ubuntu-24.04" {
		return fmt.Errorf("release job: must run on ubuntu-24.04, got %q", job.RunsOn)
	}
	if err := checkTimeout("release", job.TimeoutMinutes); err != nil {
		return err
	}
	if len(job.Permissions) != 1 || job.Permissions["contents"] != "write" {
		return fmt.Errorf("release job: must grant exactly contents: write — it is the only job that writes, and only to create the draft and attach its files — got %v", job.Permissions)
	}
	if len(job.Steps) != 5 {
		return fmt.Errorf("release job: must carry exactly five steps (checkout, download, assemble, verify, attach), got %d", len(job.Steps))
	}
	if err := checkCheckoutStep("release", 1, job.Steps[0]); err != nil {
		return err
	}
	s := job.Steps[1]
	if !strings.HasPrefix(s.Uses, "actions/download-artifact@") {
		return fmt.Errorf("release job, step 2: must be the actions/download-artifact step, got uses %q", s.Uses)
	}
	wantWith := map[string]any{
		"pattern":        "kind-ocp-*",
		"path":           "dist",
		"merge-multiple": true,
	}
	if !reflect.DeepEqual(s.With, wantWith) {
		return fmt.Errorf("release job, step 2: the download must carry exactly pattern kind-ocp-*, path dist, and merge-multiple: true, got %v", s.With)
	}
	s = job.Steps[2]
	if s.Uses != "" || s.Run != "make release-checksums" {
		return fmt.Errorf("release job, step 3: the run must be exactly make release-checksums — the job assembles and never builds — got uses %q run %q", s.Uses, s.Run)
	}
	s = job.Steps[3]
	if s.Uses != "" {
		return fmt.Errorf("release job, step 4: must be a run step, not an action, got %q", s.Uses)
	}
	if err := checkRunSubstrings("release", 4, "the manifest verification", s.Run,
		"sha256sum -c SHA256SUMS"); err != nil {
		return err
	}
	s = job.Steps[4]
	if s.Uses != "" {
		return fmt.Errorf("release job, step 5: must be a run step, not an action, got %q", s.Uses)
	}
	if !reflect.DeepEqual(s.Env, map[string]any{"GH_TOKEN": "${{ github.token }}"}) {
		return fmt.Errorf("release job, step 5: the attach step must authenticate gh with exactly GH_TOKEN: the ephemeral job token, got %v", s.Env)
	}
	return checkRunSubstrings("release", 5, "the attach step", s.Run,
		"GITHUB_REF_NAME", "gh release create", "gh release upload", "--clobber",
		"dist/kind-ocp-linux-amd64", "dist/kind-ocp-linux-arm64",
		"dist/kind-ocp-darwin-amd64", "dist/kind-ocp-darwin-arm64", "dist/SHA256SUMS")
}

// checkReleaseWorkflowContract asserts the release workflow's
// structural contract, returning the first violation it finds (nil
// when the contract holds). It takes the workflow's bytes so the
// mutation test can feed deliberate breaks of each invariant: a
// mutation that produces no violation means the invariant is asserted
// in name only.
func checkReleaseWorkflowContract(body []byte, ci ciFacts) error {
	s := string(body)

	// Byte-level invariants, whatever the parse does.
	if strings.Contains(s, "secrets.") {
		return fmt.Errorf("the workflow must not reference secrets — the jobs need no credential beyond the ephemeral job token")
	}
	if strings.Contains(s, "tools/release") {
		return fmt.Errorf("the workflow must not contain the string \"tools/release\" — nothing in it may depend on where it lives, and the authorized move must stay a pure git mv")
	}
	if strings.Contains(s, "gh release publish") || strings.Contains(s, "--draft=false") {
		return fmt.Errorf("the workflow must never publish — the release job creates or updates a draft, and publishing is the human step after validation")
	}
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, "gh release create") && !strings.Contains(line, "--draft") {
			return fmt.Errorf("every gh release create must carry --draft — an undrafted create publishes the release immediately")
		}
	}
	if err := checkActionPins(s, ci); err != nil {
		return err
	}

	var wf workflowShape
	if err := yaml.Unmarshal(body, &wf); err != nil {
		return fmt.Errorf("the workflow must parse as YAML: %v", err)
	}

	if wf.Name != "release-binaries" {
		return fmt.Errorf("name: the workflow name must be release-binaries (the target filename), got %q", wf.Name)
	}

	// Triggers: push of v* tags, nothing else — no branches, no
	// pull_request, no schedule.
	if len(wf.On) != 1 {
		return fmt.Errorf("triggers: the workflow must run on push of v* tags only, got %d triggers (%v)", len(wf.On), wf.On)
	}
	push, ok := wf.On["push"].(map[string]any)
	if !ok || len(push) != 1 {
		return fmt.Errorf("triggers: the workflow must run on push of v* tags only, got push: %v", wf.On["push"])
	}
	tags, ok := push["tags"].([]any)
	if !ok || len(tags) != 1 || tags[0] != "v*" {
		return fmt.Errorf("triggers: the push trigger must carry exactly the v* tag pattern, got %v", push["tags"])
	}

	if len(wf.Permissions) != 1 || wf.Permissions["contents"] != "read" {
		return fmt.Errorf("permissions: the workflow-level grant must be exactly contents: read, got %v", wf.Permissions)
	}

	if len(wf.Jobs) != 3 {
		return fmt.Errorf("jobs: the workflow must carry exactly the three jobs build-linux, build-darwin, and release, got %d", len(wf.Jobs))
	}
	linux, hasLinux := wf.Jobs["build-linux"]
	darwin, hasDarwin := wf.Jobs["build-darwin"]
	release, hasRelease := wf.Jobs["release"]
	if !hasLinux || !hasDarwin || !hasRelease {
		return fmt.Errorf("jobs: the workflow must carry exactly the three jobs build-linux, build-darwin, and release (build-linux: %v, build-darwin: %v, release: %v)", hasLinux, hasDarwin, hasRelease)
	}
	if err := checkBuildLinux(linux); err != nil {
		return err
	}
	if err := checkBuildDarwin(darwin); err != nil {
		return err
	}
	return checkReleaseJob(release)
}

// TestReleaseWorkflowContract holds the staged (or, after the
// authorized move, operative) release workflow to its structural
// contract against the repository's real ci.yaml.
func TestReleaseWorkflowContract(t *testing.T) {
	path, body := resolveWorkflow(t)
	if err := checkReleaseWorkflowContract(body, readCIFacts(t)); err != nil {
		t.Fatalf("%s violates the release workflow contract:\n%s", path, err)
	}
}

// mutationWorkflow is the mutation table's subject: a small, fixed,
// valid release workflow in the real document's shape — the same
// names, steps, and fields the contract asserts — with placeholder
// SHA pins nothing outside this file references.
const mutationWorkflow = `name: release-binaries

on:
  push:
    tags:
      - "v*"

permissions:
  contents: read

jobs:
  build-linux:
    name: build and smoke linux (${{ matrix.arch }})
    strategy:
      fail-fast: false
      matrix:
        include:
          - arch: amd64
            runner: ubuntu-24.04
          - arch: arm64
            runner: ubuntu-24.04-arm
    runs-on: ${{ matrix.runner }}
    timeout-minutes: 20
    steps:
      - name: Check out the repository
        uses: actions/checkout@1111111111111111111111111111111111111111 # v7.0.1
        with:
          persist-credentials: false
      - name: Set up Go
        uses: actions/setup-go@2222222222222222222222222222222222222222 # v7.1.0
        with:
          go-version-file: go.mod
      - name: Build the linux artifact pair
        run: make release-linux
      - name: Assert the linux artifacts' build settings
        run: |
          set -euo pipefail
          want=0
          for arch in amd64 arm64; do
            go version -m "dist/kind-ocp-linux-$arch" | grep CGO_ENABLED
          done
      - name: Smoke the linux/${{ matrix.arch }} artifact
        run: |
          set -euo pipefail
          artifact="kind-ocp-linux-${{ matrix.arch }}"
          dist/"$artifact" --help | grep -q "Usage:"
          rc=0
          out="$(docker run --rm -v "$PWD/dist":/dist:ro alpine:3.20 "/dist/$artifact" kubeconfig release-smoke-1 --config '' --prefix release-smoke --state-root /tmp/kind-ocp-release-smoke 2>&1)" || rc=$?
          case "$out" in
            *"kind-ocp requires Docker"*) ;;
            *) exit 1 ;;
          esac
      - name: Upload the linux/${{ matrix.arch }} artifact
        uses: actions/upload-artifact@3333333333333333333333333333333333333333 # v7.0.2
        with:
          name: kind-ocp-linux-${{ matrix.arch }}
          path: dist/kind-ocp-linux-${{ matrix.arch }}
          if-no-files-found: error

  build-darwin:
    name: build and smoke darwin
    runs-on: macos-latest
    timeout-minutes: 30
    steps:
      - name: Check out the repository
        uses: actions/checkout@1111111111111111111111111111111111111111 # v7.0.1
        with:
          persist-credentials: false
      - name: Set up Go
        uses: actions/setup-go@2222222222222222222222222222222222222222 # v7.1.0
        with:
          go-version-file: go.mod
      - name: Build the darwin artifact pair
        run: make release-darwin
      - name: Assert the darwin artifacts' build settings
        run: |
          set -euo pipefail
          want=1
          for arch in amd64 arm64; do
            go version -m "dist/kind-ocp-darwin-$arch" | grep CGO_ENABLED
          done
      - name: Smoke the darwin artifacts
        run: |
          set -euo pipefail
          arch -x86_64 /usr/bin/true
          dist/kind-ocp-darwin-arm64 --help | grep -q "Usage:"
          arch -x86_64 dist/kind-ocp-darwin-amd64 --help | grep -q "Usage:"
      - name: Upload the darwin artifacts
        uses: actions/upload-artifact@3333333333333333333333333333333333333333 # v7.0.2
        with:
          name: kind-ocp-darwin
          path: |
            dist/kind-ocp-darwin-amd64
            dist/kind-ocp-darwin-arm64
          if-no-files-found: error

  release:
    name: assemble and draft the release
    needs: [build-linux, build-darwin]
    runs-on: ubuntu-24.04
    timeout-minutes: 15
    permissions:
      contents: write
    steps:
      - name: Check out the repository
        uses: actions/checkout@1111111111111111111111111111111111111111 # v7.0.1
        with:
          persist-credentials: false
      - name: Download the built artifacts
        uses: actions/download-artifact@4444444444444444444444444444444444444444 # v8.0.2
        with:
          pattern: kind-ocp-*
          path: dist
          merge-multiple: true
      - name: Assemble the checksum manifest
        run: make release-checksums
      - name: Verify the manifest
        run: |
          set -euo pipefail
          cd dist && sha256sum -c SHA256SUMS
      - name: Attach the five files to the tag's draft release
        env:
          GH_TOKEN: ${{ github.token }}
        run: |
          set -euo pipefail
          tag="${GITHUB_REF_NAME}"
          if ! gh release view "$tag" >/dev/null 2>&1; then
            gh release create "$tag" --draft --title "$tag" --notes "notes"
          fi
          gh release upload "$tag" --clobber dist/kind-ocp-linux-amd64 dist/kind-ocp-linux-arm64 dist/kind-ocp-darwin-amd64 dist/kind-ocp-darwin-arm64 dist/SHA256SUMS
`

// mutationCI is the ci.yaml side the fixture is valid against: pins
// byte-equal to the fixture's uses: lines.
var mutationCI = ciFacts{
	checkoutPin: "uses: actions/checkout@1111111111111111111111111111111111111111 # v7.0.1",
	setupGoPin:  "uses: actions/setup-go@2222222222222222222222222222222222222222 # v7.1.0",
}

// TestReleaseWorkflowContractMutations proves every invariant the
// contract check asserts actually bites. Each case is a deliberate
// break of the fixture; the check must refuse it, naming the broken
// invariant. A case whose mutation leaves the fixture unchanged is
// caught too, so the table's anchors cannot rot silently.
func TestReleaseWorkflowContractMutations(t *testing.T) {
	if err := checkReleaseWorkflowContract([]byte(mutationWorkflow), mutationCI); err != nil {
		t.Fatalf("the mutation fixture must itself satisfy the contract:\n%s", err)
	}

	cases := []struct {
		name   string
		mutate func() string
		want   string // a substring of the violation the break must produce
	}{
		{name: "workflow renamed", mutate: func() string {
			return strings.Replace(mutationWorkflow, "name: release-binaries", "name: release", 1)
		}, want: "the workflow name must be release-binaries"},
		{name: "tag pattern widened", mutate: func() string {
			return strings.Replace(mutationWorkflow, `- "v*"`, `- "*"`, 1)
		}, want: "exactly the v* tag pattern"},
		{name: "tags filter dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "on:\n  push:\n    tags:\n      - \"v*\"\n", "on:\n  push:\n", 1)
		}, want: "push of v* tags only"},
		{name: "pull_request trigger added", mutate: func() string {
			return strings.Replace(mutationWorkflow, "on:\n", "on:\n  pull_request:\n", 1)
		}, want: "push of v* tags only"},
		{name: "workflow-level permissions escalated", mutate: func() string {
			return strings.Replace(mutationWorkflow, "permissions:\n  contents: read", "permissions:\n  contents: write", 1)
		}, want: "exactly contents: read"},
		{name: "release job permissions dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "    permissions:\n      contents: write\n", "", 1)
		}, want: "exactly contents: write"},
		{name: "build job granted write", mutate: func() string {
			return strings.Replace(mutationWorkflow, "    runs-on: macos-latest\n", "    runs-on: macos-latest\n    permissions:\n      contents: write\n", 1)
		}, want: "only the release job may grant permissions"},
		{name: "arm64 matrix leg dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "          - arch: arm64\n            runner: ubuntu-24.04-arm\n", "", 1)
		}, want: "one leg per linux architecture"},
		{name: "arm64 leg on the wrong runner", mutate: func() string {
			return strings.Replace(mutationWorkflow, "runner: ubuntu-24.04-arm", "runner: ubuntu-24.04", 1)
		}, want: "each on its own architecture's runner"},
		{name: "linux build target replaced", mutate: func() string {
			return strings.Replace(mutationWorkflow, "run: make release-linux", "run: go build ./...", 1)
		}, want: "exactly make release-linux"},
		{name: "darwin build target replaced", mutate: func() string {
			return strings.Replace(mutationWorkflow, "run: make release-darwin", "run: go build ./...", 1)
		}, want: "exactly make release-darwin"},
		{name: "linux CGO assertion flipped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "want=0", "want=1", 1)
		}, want: `must contain "want=0"`},
		{name: "darwin CGO assertion flipped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "want=1", "want=0", 1)
		}, want: `must contain "want=1"`},
		{name: "docker refusal dropped from the smoke", mutate: func() string {
			return strings.Replace(mutationWorkflow, `*"kind-ocp requires Docker"*`, `*never*`, 1)
		}, want: `must contain "kind-ocp requires Docker"`},
		{name: "alpine container dropped from the smoke", mutate: func() string {
			return strings.Replace(mutationWorkflow, "alpine:3.20", "ubuntu:24.04", 1)
		}, want: `must contain "alpine:3.20"`},
		{name: "usage banner dropped from the smoke", mutate: func() string {
			return strings.Replace(mutationWorkflow, `grep -q "Usage:"`, `grep -q "usage:"`, 1)
		}, want: `must contain "Usage:"`},
		{name: "rosetta smoke dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "arch -x86_64 dist/kind-ocp-darwin-amd64", "dist/kind-ocp-darwin-amd64", 1)
		}, want: `must contain "arch -x86_64 dist/kind-ocp-darwin-amd64"`},
		{name: "rosetta preflight dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "arch -x86_64 /usr/bin/true\n", "", 1)
		}, want: `must contain "arch -x86_64 /usr/bin/true"`},
		{name: "draft flag dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, `gh release create "$tag" --draft --title`, `gh release create "$tag" --title`, 1)
		}, want: "must carry --draft"},
		{name: "publish command added", mutate: func() string {
			return mutationWorkflow + "          gh release publish \"$tag\"\n"
		}, want: "must never publish"},
		{name: "draft flag inverted", mutate: func() string {
			return strings.Replace(mutationWorkflow, "--draft --title", "--draft=false --title", 1)
		}, want: "must never publish"},
		{name: "secret referenced", mutate: func() string {
			return strings.Replace(mutationWorkflow, "${{ github.token }}", "${{ secrets.GITHUB_TOKEN }}", 1)
		}, want: "must not reference secrets"},
		{name: "staged path named in the file", mutate: func() string {
			return mutationWorkflow + "# staged at tools/release/workflow.yaml\n"
		}, want: `must not contain the string "tools/release"`},
		{name: "checkout pin SHA changed", mutate: func() string {
			return strings.ReplaceAll(mutationWorkflow, "1111111111111111111111111111111111111111", "1111111111111111111111111111111111111112")
		}, want: "byte-equal ci.yaml's"},
		{name: "setup-go version comment changed", mutate: func() string {
			return strings.ReplaceAll(mutationWorkflow, "# v7.1.0", "# v7.1.1")
		}, want: "byte-equal ci.yaml's"},
		{name: "upload-artifact pin floated to a tag", mutate: func() string {
			return strings.ReplaceAll(mutationWorkflow, "actions/upload-artifact@3333333333333333333333333333333333333333 # v7.0.2", "actions/upload-artifact@v7")
		}, want: "SHA-pinned with a version comment"},
		{name: "download-artifact pin floated to a tag", mutate: func() string {
			return strings.Replace(mutationWorkflow, "actions/download-artifact@4444444444444444444444444444444444444444 # v8.0.2", "actions/download-artifact@v8", 1)
		}, want: "SHA-pinned with a version comment"},
		{name: "checkout credentials persisted", mutate: func() string {
			return strings.Replace(mutationWorkflow, "persist-credentials: false", "persist-credentials: true", 1)
		}, want: "exactly persist-credentials: false"},
		{name: "build job timeout dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "    timeout-minutes: 20\n", "", 1)
		}, want: "timeout of at least 15"},
		{name: "release job timeout below the floor", mutate: func() string {
			return strings.Replace(mutationWorkflow, "timeout-minutes: 15", "timeout-minutes: 14", 1)
		}, want: "timeout of at least 15"},
		{name: "assembly replaced by a build", mutate: func() string {
			return strings.Replace(mutationWorkflow, "run: make release-checksums", "run: make release", 1)
		}, want: "exactly make release-checksums"},
		{name: "needs dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "    needs: [build-linux, build-darwin]\n", "", 1)
		}, want: "wait for both build jobs"},
		{name: "download no longer merges", mutate: func() string {
			return strings.Replace(mutationWorkflow, "merge-multiple: true", "merge-multiple: false", 1)
		}, want: "merge-multiple: true"},
		{name: "a release file dropped from the upload", mutate: func() string {
			return strings.Replace(mutationWorkflow, "dist/kind-ocp-darwin-arm64 dist/SHA256SUMS", "dist/SHA256SUMS", 1)
		}, want: `must contain "dist/kind-ocp-darwin-arm64"`},
		{name: "clobber dropped from the upload", mutate: func() string {
			return strings.Replace(mutationWorkflow, `gh release upload "$tag" --clobber`, `gh release upload "$tag"`, 1)
		}, want: `must contain "--clobber"`},
		{name: "manifest verification dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "cd dist && sha256sum -c SHA256SUMS", "cd dist && cat SHA256SUMS", 1)
		}, want: `must contain "sha256sum -c SHA256SUMS"`},
		{name: "darwin job moved to linux", mutate: func() string {
			return strings.Replace(mutationWorkflow, "runs-on: macos-latest", "runs-on: ubuntu-24.04", 1)
		}, want: "must run on macos-latest"},
		{name: "release job runner changed", mutate: func() string {
			return strings.Replace(mutationWorkflow, "runs-on: ubuntu-24.04\n    timeout-minutes: 15", "runs-on: ubuntu-latest\n    timeout-minutes: 15", 1)
		}, want: "must run on ubuntu-24.04"},
		{name: "upload forgives a missing file", mutate: func() string {
			return strings.Replace(mutationWorkflow, "if-no-files-found: error", "if-no-files-found: warn", 1)
		}, want: "if-no-files-found: error"},
		{name: "job token dropped", mutate: func() string {
			return strings.Replace(mutationWorkflow, "        env:\n          GH_TOKEN: ${{ github.token }}\n", "", 1)
		}, want: "GH_TOKEN"},
		{name: "extra step appended", mutate: func() string {
			return mutationWorkflow + "      - name: Extra\n        run: echo hi\n"
		}, want: "exactly five steps"},
		{name: "release job renamed", mutate: func() string {
			return strings.Replace(mutationWorkflow, "  release:\n", "  publish:\n", 1)
		}, want: "exactly the three jobs"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutate()
			if mutated == mutationWorkflow {
				t.Fatal("the mutation did not change the fixture — the table's target text drifted; update the mutation with the contract")
			}
			err := checkReleaseWorkflowContract([]byte(mutated), mutationCI)
			if err == nil {
				t.Fatal("the contract check accepted a deliberately broken workflow — the invariant is not asserted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the check refused the break for the wrong reason:\nwant a violation containing %q\ngot:\n%s", tc.want, err)
			}
		})
	}
}
