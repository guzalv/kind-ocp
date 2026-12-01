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
// the local gate runs (linux as a per-architecture matrix on native
// runners, darwin on macOS because cgo needs the macOS toolchain),
// and a release job that alone holds contents: write, is serialized
// per tag, and only ever assembles and creates one draft — and
// nothing in it may depend on where it lives, so the move stays a
// pure git mv.
//
// This file asserts structure only. The build and artifact behavior
// behind the make targets is proven by the local release gate, the
// attach step's script is executed as behavior by
// attach_step_test.go, and actionlint proves the syntax — so the
// checks here are parsed assertions on the workflow's shape, plus a
// few byte-level bans that fail closed: a stray match refuses the
// file, so a comment can only cause a spurious refusal, never a
// spurious pass. The inverse class — substring REQUIREMENTS on
// script text, which a comment could satisfy — is deliberately
// absent.
//
//   - TestReleaseWorkflowContract checks the real workflow, at
//     whichever path it occupies, against the repository's real
//     ci.yaml (reading .github is allowed; writing it is what these
//     sessions must not do).
//   - TestReleaseWorkflowContractMutations breaks the real file a
//     few focused ways and requires the check to refuse each break
//     naming the broken invariant, so no assertion is dead letter.

// workflowCandidates are the two paths the release workflow can
// occupy: staged in this directory before the authorized move, at its
// operative filename under .github/workflows after. Holding both
// keeps the contract check valid across the move with no test edit.
var workflowCandidates = []string{
	"workflow.yaml",
	"../../.github/workflows/release-binaries.yaml",
}

// stepShape is the subset of a workflow job step the contract
// asserts: the action reference (empty for run steps), the run
// script, the with mapping, and the env mapping.
type stepShape struct {
	Uses string         `yaml:"uses"`
	Run  string         `yaml:"run"`
	With map[string]any `yaml:"with"`
	Env  map[string]any `yaml:"env"`
}

// jobShape is the subset of a workflow job the contract asserts.
// TimeoutMinutes stays a raw any on purpose: decoding into an int
// silently coerces `20.5` and `2e1` to 20 with no error, so the
// integer-ness is asserted on the decoded scalar — a missing one
// decodes as nil and a quoted one as a string, both below the floor.
type jobShape struct {
	RunsOn         string            `yaml:"runs-on"`
	Needs          []string          `yaml:"needs"`
	Permissions    map[string]string `yaml:"permissions"`
	TimeoutMinutes any               `yaml:"timeout-minutes"`
	Concurrency    struct {
		Group            string `yaml:"group"`
		CancelInProgress bool   `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Strategy struct {
		Matrix struct {
			Include []map[string]string `yaml:"include"`
		} `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []stepShape `yaml:"steps"`
}

// workflowShape is the subset of a workflow document the contract
// asserts.
type workflowShape struct {
	Name        string              `yaml:"name"`
	On          map[string]any      `yaml:"on"`
	Permissions map[string]string   `yaml:"permissions"`
	Jobs        map[string]jobShape `yaml:"jobs"`
}

// ciFacts is the contract's ci.yaml side: the actions/checkout and
// actions/setup-go pins the release workflow must reuse, taken from
// the parsed uses: references (repo and commit SHA).
type ciFacts struct {
	checkoutPin string
	setupGoPin  string
}

// actionPin matches one parsed uses: reference the workflow is
// allowed to run: one of the four actions, pinned to a full commit
// SHA.
var actionPin = regexp.MustCompile(`^(actions/(checkout|setup-go|upload-artifact|download-artifact))@([0-9a-f]{40})$`)

// readCIFacts extracts ci.yaml's checkout and setup-go pins at test
// time, from the parsed references. A ci.yaml whose jobs carry
// different pins for the same action is itself a failure: the
// contract would be comparing against an ambiguous reference.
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
	pins := map[string]string{}
	for _, job := range ci.Jobs {
		for _, step := range job.Steps {
			m := actionPin.FindStringSubmatch(step.Uses)
			if m == nil || (m[1] != "actions/checkout" && m[1] != "actions/setup-go") {
				continue
			}
			if prev, ok := pins[m[1]]; ok && prev != m[3] {
				t.Fatalf("ci.yaml carries two different pins for %s: %s and %s", m[1], prev, m[3])
			}
			pins[m[1]] = m[3]
		}
	}
	if pins["actions/checkout"] == "" || pins["actions/setup-go"] == "" {
		t.Fatal("ci.yaml carries no actions/checkout or actions/setup-go pin to mirror")
	}
	return ciFacts{checkoutPin: pins["actions/checkout"], setupGoPin: pins["actions/setup-go"]}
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

// checkActionPins asserts the pin discipline over the parsed uses:
// references: every action is one of the four the workflow is allowed
// to run, referenced by full commit SHA, with one pin per action (no
// two spellings of the same action), and the checkout and setup-go
// pins identical to ci.yaml's.
func checkActionPins(wf workflowShape, ci ciFacts) error {
	pins := map[string]string{}
	for job, j := range wf.Jobs {
		for i, step := range j.Steps {
			if step.Uses == "" {
				continue
			}
			m := actionPin.FindStringSubmatch(step.Uses)
			if m == nil {
				return fmt.Errorf("%s job, step %d: every action reference must be one of actions/checkout, actions/setup-go, actions/upload-artifact, actions/download-artifact, pinned to a full commit SHA, got %q", job, i+1, step.Uses)
			}
			if prev, ok := pins[m[1]]; ok && prev != m[3] {
				return fmt.Errorf("%s job, step %d: %s is referenced with two pins (%s and %s) — one pin per action", job, i+1, m[1], prev, m[3])
			}
			pins[m[1]] = m[3]
		}
	}
	if len(pins) == 0 {
		return fmt.Errorf("action pins: the workflow declares no action references at all")
	}
	if pin := pins["actions/checkout"]; pin != ci.checkoutPin {
		return fmt.Errorf("action pins: the actions/checkout pin must be identical to ci.yaml's, got %s want %s", pin, ci.checkoutPin)
	}
	if pin := pins["actions/setup-go"]; pin != ci.setupGoPin {
		return fmt.Errorf("action pins: the actions/setup-go pin must be identical to ci.yaml's, got %s want %s", pin, ci.setupGoPin)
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

// hasRun reports whether some step of the job is a run step whose
// script is exactly want. The make targets are matched exactly on
// purpose: `make release` builds, and only the exact target names
// keep the release job assembly-only.
func hasRun(job jobShape, want string) bool {
	for _, s := range job.Steps {
		if s.Uses == "" && s.Run == want {
			return true
		}
	}
	return false
}

// findStep returns the job's first step whose uses: reference starts
// with prefix, or nil.
func findStep(job jobShape, prefix string) *stepShape {
	for i := range job.Steps {
		if strings.HasPrefix(job.Steps[i].Uses, prefix) {
			return &job.Steps[i]
		}
	}
	return nil
}

// checkReleaseWorkflowContract asserts the release workflow's
// structural contract, returning the first violation it finds (nil
// when the contract holds). It takes the workflow's bytes so the
// mutation test can feed deliberate breaks of each invariant: a
// mutation that produces no violation means the invariant is asserted
// in name only.
func checkReleaseWorkflowContract(body []byte, ci ciFacts) error {
	s := string(body)

	// Byte-level bans. Each fails closed: a stray match refuses the
	// file, so comments can only cause a spurious refusal, never a
	// spurious pass. The attach test executes the attach step's
	// script; these bans are what keep the rest of the file — any
	// other step, any other job — from publishing or mutating a
	// release or reaching for a secret.
	if strings.Contains(s, "secrets.") {
		return fmt.Errorf("the workflow must not reference secrets — the jobs need no credential beyond the ephemeral job token")
	}
	if strings.Contains(s, "tools/release") {
		return fmt.Errorf("the workflow must not contain the string \"tools/release\" — nothing in it may depend on where it lives, and the authorized move must stay a pure git mv")
	}
	for _, banned := range []string{"gh release publish", "gh release upload", "gh release edit", "gh release delete", "--draft=false"} {
		if strings.Contains(s, banned) {
			return fmt.Errorf("the workflow must never publish or mutate a release — the release job creates one draft in a single gh release create, and publishing is the human step after validation — but %q appears in the file", banned)
		}
	}

	var wf workflowShape
	if err := yaml.Unmarshal(body, &wf); err != nil {
		return fmt.Errorf("the workflow must parse as YAML: %v", err)
	}
	if err := checkActionPins(wf, ci); err != nil {
		return err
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

	// Permission scope: workflow-wide read; only the release job
	// writes, and only to create the draft.
	if len(wf.Permissions) != 1 || wf.Permissions["contents"] != "read" {
		return fmt.Errorf("permissions: the workflow-level grant must be exactly contents: read, got %v", wf.Permissions)
	}
	if len(wf.Jobs) != 3 {
		return fmt.Errorf("jobs: the workflow must carry exactly the three jobs build-linux, build-darwin, and release, got %d (%v)", len(wf.Jobs), wf.Jobs)
	}
	linux, hasLinux := wf.Jobs["build-linux"]
	darwin, hasDarwin := wf.Jobs["build-darwin"]
	release, hasRelease := wf.Jobs["release"]
	if !hasLinux || !hasDarwin || !hasRelease {
		return fmt.Errorf("jobs: the workflow must carry exactly the three jobs build-linux, build-darwin, and release (build-linux: %v, build-darwin: %v, release: %v)", hasLinux, hasDarwin, hasRelease)
	}
	for name, job := range wf.Jobs {
		if err := checkTimeout(name, job.TimeoutMinutes); err != nil {
			return err
		}
		if name == "release" {
			continue
		}
		if len(job.Permissions) > 0 {
			return fmt.Errorf("%s job: only the release job may grant permissions, got %v", name, job.Permissions)
		}
	}
	if len(release.Permissions) != 1 || release.Permissions["contents"] != "write" {
		return fmt.Errorf("release job: must grant exactly contents: write — it is the only job that writes, and only to create the draft and attach its files — got %v", release.Permissions)
	}
	if !slices.Equal(release.Needs, []string{"build-linux", "build-darwin"}) {
		return fmt.Errorf("release job: must wait for both build jobs (needs: [build-linux, build-darwin]), got %v", release.Needs)
	}
	if release.Concurrency.Group != "release-${{ github.ref_name }}" || release.Concurrency.CancelInProgress {
		return fmt.Errorf("release job: must serialize per tag — concurrency group release-${{ github.ref_name }} with cancel-in-progress: false, so a queued run waits instead of canceling a running upload (GitHub allows two drafts for one tag, so a re-run must not race its listing past the first run's create) — got group %q cancel-in-progress %v", release.Concurrency.Group, release.Concurrency.CancelInProgress)
	}

	// Step-level invariants, order-free: every checkout leaves no
	// token behind, setup-go follows the module's go directive, and
	// no upload forgives a missing file.
	for name, job := range wf.Jobs {
		for i, step := range job.Steps {
			switch {
			case strings.HasPrefix(step.Uses, "actions/checkout@"):
				if !reflect.DeepEqual(step.With, map[string]any{"persist-credentials": false}) {
					return fmt.Errorf("%s job, step %d: the checkout must run with exactly persist-credentials: false, got %v", name, i+1, step.With)
				}
			case strings.HasPrefix(step.Uses, "actions/setup-go@"):
				if !reflect.DeepEqual(step.With, map[string]any{"go-version-file": "go.mod"}) {
					return fmt.Errorf("%s job, step %d: setup-go must run with exactly go-version-file: go.mod, got %v", name, i+1, step.With)
				}
			case strings.HasPrefix(step.Uses, "actions/upload-artifact@"):
				if step.With["if-no-files-found"] != "error" {
					return fmt.Errorf("%s job, step %d: the upload must refuse a missing file (if-no-files-found: error), got %v", name, i+1, step.With)
				}
			}
		}
	}

	// build-linux: one leg per linux architecture, each on its own
	// architecture's runner (native arm64 hardware, not QEMU
	// emulation), building through the local gate's own target.
	if linux.RunsOn != "${{ matrix.runner }}" {
		return fmt.Errorf("build-linux job: the legs must select runs-on from the matrix (${{ matrix.runner }}), got %q", linux.RunsOn)
	}
	wantMatrix := []map[string]string{
		{"arch": "amd64", "runner": "ubuntu-24.04"},
		{"arch": "arm64", "runner": "ubuntu-24.04-arm"},
	}
	if !reflect.DeepEqual(linux.Strategy.Matrix.Include, wantMatrix) {
		return fmt.Errorf("build-linux job: the matrix must carry exactly one leg per linux architecture, each on its own architecture's runner (amd64 on ubuntu-24.04, arm64 on ubuntu-24.04-arm), got %v", linux.Strategy.Matrix.Include)
	}
	if !hasRun(linux, "make release-linux") {
		return fmt.Errorf("build-linux job: some step must run exactly make release-linux (the same target the local gate runs)")
	}
	if findStep(linux, "actions/upload-artifact@") == nil {
		return fmt.Errorf("build-linux job: must upload its artifact through actions/upload-artifact")
	}

	// build-darwin: one macOS runner — cgo needs the macOS toolchain,
	// and the universal SDK builds both darwin arches on one host.
	if darwin.RunsOn != "macos-latest" {
		return fmt.Errorf("build-darwin job: must run on macos-latest (cgo needs the macOS toolchain), got %q", darwin.RunsOn)
	}
	if !hasRun(darwin, "make release-darwin") {
		return fmt.Errorf("build-darwin job: some step must run exactly make release-darwin (the same target the local gate runs)")
	}
	if findStep(darwin, "actions/upload-artifact@") == nil {
		return fmt.Errorf("build-darwin job: must upload its artifacts through actions/upload-artifact")
	}

	// release: assembly-only, then one draft create. The attach
	// step's script is executed as behavior by attach_step_test.go.
	if release.RunsOn != "ubuntu-24.04" {
		return fmt.Errorf("release job: must run on ubuntu-24.04, got %q", release.RunsOn)
	}
	dl := findStep(release, "actions/download-artifact@")
	if dl == nil {
		return fmt.Errorf("release job: must download the built artifacts through actions/download-artifact")
	}
	wantWith := map[string]any{
		"pattern":        "kind-ocp-*",
		"path":           "dist",
		"merge-multiple": true,
	}
	if !reflect.DeepEqual(dl.With, wantWith) {
		return fmt.Errorf("release job: the download must carry exactly pattern kind-ocp-*, path dist, and merge-multiple: true (the four artifacts land flat in dist/), got %v", dl.With)
	}
	if !hasRun(release, "make release-checksums") {
		return fmt.Errorf("release job: some step must run exactly make release-checksums — the job assembles and never builds (make release would build)")
	}
	var attach *stepShape
	for i := range release.Steps {
		if _, ok := release.Steps[i].Env["GH_TOKEN"]; ok {
			attach = &release.Steps[i]
			break
		}
	}
	if attach == nil {
		return fmt.Errorf("release job: the attach step must authenticate gh with GH_TOKEN (the ephemeral job token)")
	}
	if !reflect.DeepEqual(attach.Env, map[string]any{"GH_TOKEN": "${{ github.token }}"}) {
		return fmt.Errorf("release job: the attach step must authenticate gh with exactly GH_TOKEN: the ephemeral job token, got %v", attach.Env)
	}
	return nil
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

// flipSHA changes the first hex digit of a 40-hex commit SHA, so a
// mutated pin differs from ci.yaml's in the SHA itself.
func flipSHA(t *testing.T, sha string) string {
	t.Helper()
	if len(sha) != 40 {
		t.Fatalf("pin %q carries no 40-hex SHA to flip", sha)
	}
	d := sha[0]
	if d == '0' {
		d = '1'
	} else {
		d = '0'
	}
	return string(d) + sha[1:]
}

// TestReleaseWorkflowContractMutations proves the contract's checks
// bite. Each case breaks the real workflow file — no separate fixture
// to drift from what ships — and the check must refuse the break
// naming the broken invariant. A case whose anchor text is absent
// from the real file fails the test, so the table cannot rot
// silently. The invariants the attach-step test and the local gate
// already prove as behavior are deliberately not re-proven here.
func TestReleaseWorkflowContractMutations(t *testing.T) {
	_, body := resolveWorkflow(t)
	ci := readCIFacts(t)
	if err := checkReleaseWorkflowContract(body, ci); err != nil {
		t.Fatalf("the workflow must itself satisfy the contract before it is broken:\n%s", err)
	}

	cases := []struct {
		name  string
		old   string
		new   string
		count int // occurrences to replace; -1 for all
		want  string
	}{
		{name: "tag pattern widened", old: `- "v*"`, new: `- "*"`, count: 1, want: "exactly the v* tag pattern"},
		{name: "pull_request trigger added", old: "on:\n  push:", new: "on:\n  pull_request:\n  push:", count: 1, want: "push of v* tags only"},
		{name: "workflow-level permissions escalated", old: "permissions:\n  contents: read", new: "permissions:\n  contents: write", count: 1, want: "exactly contents: read"},
		{name: "release job permissions dropped", old: "    permissions:\n      contents: write\n", new: "", count: 1, want: "exactly contents: write"},
		{name: "build job granted write", old: "    runs-on: macos-latest\n", new: "    runs-on: macos-latest\n    permissions:\n      contents: write\n", count: 1, want: "only the release job may grant permissions"},
		{name: "arm64 leg on the wrong runner", old: "runner: ubuntu-24.04-arm", new: "runner: ubuntu-24.04", count: 1, want: "own architecture's runner"},
		{name: "darwin job moved to linux", old: "runs-on: macos-latest", new: "runs-on: ubuntu-24.04", count: 1, want: "must run on macos-latest"},
		{name: "linux build target replaced", old: "run: make release-linux", new: "run: go build ./...", count: 1, want: "make release-linux"},
		{name: "assembly replaced by a build", old: "run: make release-checksums", new: "run: make release", count: 1, want: "make release-checksums"},
		{name: "needs dropped", old: "    needs: [build-linux, build-darwin]\n", new: "", count: 1, want: "wait for both build jobs"},
		{name: "per-tag serialization dropped", old: "    concurrency:\n      group: release-${{ github.ref_name }}\n      cancel-in-progress: false\n", new: "", count: 1, want: "serialize per tag"},
		{name: "queued run would cancel the running upload", old: "cancel-in-progress: false", new: "cancel-in-progress: true", count: 1, want: "serialize per tag"},
		{name: "asset upload reintroduced", old: `gh release create "$tag" --draft --verify-tag`, new: `gh release upload "$tag" --clobber dist/* && gh release create "$tag" --draft --verify-tag`, count: 1, want: "never publish or mutate"},
		{name: "secret referenced", old: "${{ github.token }}", new: "${{ secrets.GITHUB_TOKEN }}", count: 1, want: "must not reference secrets"},
		{name: "checkout pin drifted from ci.yaml", old: "actions/checkout@" + ci.checkoutPin, new: "actions/checkout@" + flipSHA(t, ci.checkoutPin), count: -1, want: "identical to ci.yaml's"},
		{name: "action unpinned", old: "actions/checkout@" + ci.checkoutPin, new: "actions/checkout@v7", count: 1, want: "pinned to a full commit SHA"},
		{name: "staged path named in the file", old: "name: release-binaries\n", new: "name: release-binaries # staged under tools/release\n", count: 1, want: `must not contain the string "tools/release"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := strings.Replace(string(body), tc.old, tc.new, tc.count)
			if mutated == string(body) {
				t.Fatalf("the mutation anchor %q is absent from the workflow — update the mutation with the contract", tc.old)
			}
			err := checkReleaseWorkflowContract([]byte(mutated), ci)
			if err == nil {
				t.Fatal("the contract check accepted a deliberately broken workflow — the invariant is not asserted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("the check refused the break for the wrong reason:\nwant a violation containing %q\ngot:\n%s", tc.want, err)
			}
		})
	}
}
