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
// and a release job that alone holds contents: write and only ever
// assembles and creates one draft — and nothing in it may depend on
// where it lives, so the move stays a pure git mv.
//
// The build and artifact behavior behind those targets is proven by
// the local release gate, not here. What these tests hold:
//
//   - TestReleaseWorkflowContract checks the real workflow, at
//     whichever path it occupies, against the repository's real
//     ci.yaml (reading .github is allowed; writing it is what these
//     sessions must not do).
//   - TestReleaseWorkflowContractMutations breaks the real file a
//     few focused ways and requires the check to refuse each break
//     naming the broken invariant, so no assertion is dead letter.
//   - attach_step_test.go executes the attach step's actual script
//     against a stub gh — the draft discipline is behavior, not
//     text, and is tested as behavior.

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
	Strategy       struct {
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

// runText returns a job's run scripts concatenated, for substring
// contracts on what the job executes.
func runText(job jobShape) string {
	var b strings.Builder
	for _, s := range job.Steps {
		b.WriteString(s.Run)
		b.WriteString("\n")
	}
	return b.String()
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

// findStep returns the job's first step whose uses: line starts with
// prefix, or nil.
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

	// Byte-level invariants, whatever the parse does.
	if strings.Contains(s, "secrets.") {
		return fmt.Errorf("the workflow must not reference secrets — the jobs need no credential beyond the ephemeral job token")
	}
	if strings.Contains(s, "tools/release") {
		return fmt.Errorf("the workflow must not contain the string \"tools/release\" — nothing in it may depend on where it lives, and the authorized move must stay a pure git mv")
	}
	if strings.Contains(s, "gh release publish") || strings.Contains(s, "gh release upload") || strings.Contains(s, "--draft=false") {
		return fmt.Errorf("the workflow must never publish or mutate a release — the release job creates one draft in a single gh release create, and publishing is the human step after validation")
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

	// Permission scope: workflow-wide read; only the release job
	// writes, and only to create the draft.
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
	// emulation), building and smoking through the local gate's own
	// contracts.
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
	for _, sub := range []string{"want=0", "alpine:3.20", "kind-ocp requires Docker"} {
		if !strings.Contains(runText(linux), sub) {
			return fmt.Errorf("build-linux job: the job's scripts must carry the local gate's build-settings and smoke contracts (CGO_ENABLED want=0, the alpine:3.20 container probe, the Docker refusal); %q is absent", sub)
		}
	}

	// build-darwin: one macOS runner — cgo needs the macOS toolchain,
	// and the universal SDK builds both darwin arches on one host —
	// with the amd64 smoke under Rosetta.
	if darwin.RunsOn != "macos-latest" {
		return fmt.Errorf("build-darwin job: must run on macos-latest (cgo needs the macOS toolchain), got %q", darwin.RunsOn)
	}
	if !hasRun(darwin, "make release-darwin") {
		return fmt.Errorf("build-darwin job: some step must run exactly make release-darwin (the same target the local gate runs)")
	}
	if findStep(darwin, "actions/upload-artifact@") == nil {
		return fmt.Errorf("build-darwin job: must upload its artifacts through actions/upload-artifact")
	}
	for _, sub := range []string{"want=1", "arch -x86_64 dist/kind-ocp-darwin-amd64"} {
		if !strings.Contains(runText(darwin), sub) {
			return fmt.Errorf("build-darwin job: the job's scripts must carry the local gate's build-settings and smoke contracts (CGO_ENABLED want=1, the amd64 smoke under Rosetta); %q is absent", sub)
		}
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
	for _, sub := range []string{"sha256sum -c SHA256SUMS", `gh release create "$tag" --draft --verify-tag`} {
		if !strings.Contains(runText(release), sub) {
			return fmt.Errorf("release job: the job's scripts must verify the manifest with the consumer command and create the draft in one call (gh release create \"$tag\" --draft --verify-tag); %q is absent", sub)
		}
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

// flipSHA changes the first hex digit of the commit SHA in a trimmed
// uses: pin line, so a mutated pin differs from ci.yaml's in the SHA
// itself, not just the version comment.
func flipSHA(t *testing.T, pin string) string {
	t.Helper()
	i := strings.Index(pin, "@")
	if i < 0 || len(pin) < i+41 {
		t.Fatalf("pin %q carries no 40-hex SHA to flip", pin)
	}
	d := pin[i+1]
	if d == '0' {
		d = '1'
	} else {
		d = '0'
	}
	return pin[:i+1] + string(d) + pin[i+2:]
}

// TestReleaseWorkflowContractMutations proves the contract's checks
// bite. Each case breaks the real workflow file — no separate fixture
// to drift from what ships — and the check must refuse the break
// naming the broken invariant. A case whose anchor text is absent
// from the real file fails the test, so the table cannot rot
// silently.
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
		{name: "draft flag dropped", old: `gh release create "$tag" --draft --verify-tag`, new: `gh release create "$tag" --verify-tag`, count: 1, want: "must carry --draft"},
		{name: "asset upload reintroduced", old: `gh release create "$tag" --draft --verify-tag`, new: `gh release upload "$tag" --clobber dist/* && gh release create "$tag" --draft --verify-tag`, count: 1, want: "never publish or mutate"},
		{name: "secret referenced", old: "${{ github.token }}", new: "${{ secrets.GITHUB_TOKEN }}", count: 1, want: "must not reference secrets"},
		{name: "checkout pin drifted from ci.yaml", old: ci.checkoutPin, new: flipSHA(t, ci.checkoutPin), count: -1, want: "byte-equal ci.yaml's"},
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
