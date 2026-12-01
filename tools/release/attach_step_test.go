package release

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The shas the stub gh reports: the event commit the harness pins as
// GITHUB_SHA (what the run built), the commit a moved tag is
// re-pointed to, and the tag object an annotated tag's ref names.
const (
	eventSHA  = "2468ace013579bdf2468ace013579bdf2468ace0"
	movedSHA  = "fedcba9876543210fedcba9876543210fedcba98"
	tagObjSHA = "0123456789abcdef0123456789abcdef01234567"
)

// TestReleaseAttachStep executes the release job's attach step — the
// step that authenticates gh with the ephemeral job token — against a
// stub gh, proving the draft discipline as behavior, not text:
//
//   - a release that already exists for the tag, published or draft
//     (a tag can carry both), is refused, and no write command is
//     ever attempted against it — including when the listing is
//     larger than the pipe buffer and the tag appears first, the
//     shape under which a grep -q match SIGPIPEs its own printf
//     and pipefail reads the match as a miss (the guard's grep has
//     no -q, so it drains the pipe and its own exit status decides);
//   - a failed listing of the repository's releases is refused with
//     its error shown, not read as an empty list (which would paper
//     over auth or upstream trouble with a create);
//   - a listing that matches the tag exactly — including a tag
//     containing a double quote, matched literally — is refused,
//     while near-miss names and an empty list are a missing release;
//   - before the create, the tag is resolved on the remote and must
//     still name the event commit the run built: a moved tag, a
//     failed or missing lookup, a tag pointing at no commit, and an
//     annotated tag that marks no commit are all refused with
//     nothing created. A lightweight tag's ref names the commit
//     directly; an annotated tag's ref names the tag object, and the
//     commit it marks is one lookup further — both resolve to the
//     built commit and proceed;
//   - a missing release becomes exactly one gh release create call
//     carrying --draft, --verify-tag, the five release files, and
//     the built commit in its notes;
//   - a create failure fails the step with gh's own error passing
//     through.
//
// The stub never touches the network; the step script is the real
// one parsed out of the real workflow file, and the tag matching the
// script performs is the script's own — the stub only supplies data:
// the listing shape gh api --paginate --jq '.[].tag_name' prints
// (one raw tag_name per line), and the "type sha" lines the tag-ref
// and tag-object lookups resolve to (verified read-only against gh
// 2.102.1: cli/cli's v2.60.0 is a lightweight tag naming its commit;
// git/git's v2.45.0 is annotated, its ref naming the tag object and
// the tag-object lookup resolving the commit git ls-remote ^{}
// prints).
func TestReleaseAttachStep(t *testing.T) {
	_, body := resolveWorkflow(t)
	var wf workflowShape
	if err := yaml.Unmarshal(body, &wf); err != nil {
		t.Fatalf("parsing the workflow: %v", err)
	}
	job, ok := wf.Jobs["release"]
	if !ok {
		t.Fatal("the workflow carries no release job")
	}
	var attach *stepShape
	for i := range job.Steps {
		if _, ok := job.Steps[i].Env["GH_TOKEN"]; ok {
			attach = &job.Steps[i]
			break
		}
	}
	if attach == nil {
		t.Fatal("the release job carries no step setting GH_TOKEN — the attach step")
	}
	if attach.Uses != "" {
		t.Fatalf("the attach step must be a run step, not an action, got uses %q", attach.Uses)
	}
	if !reflect.DeepEqual(attach.Env, map[string]any{"GH_TOKEN": "${{ github.token }}"}) {
		t.Fatalf("the attach step must authenticate gh with exactly the ephemeral job token, got %v", attach.Env)
	}
	// The rc=$? discipline and the if-guards only hold their
	// failures back from set -e when the script opens with it; a
	// trailing command added later would otherwise mask a failed
	// create.
	if !strings.HasPrefix(attach.Run, "set -euo pipefail\n") {
		t.Fatalf("the attach step must open with set -euo pipefail, got:\n%s", attach.Run)
	}

	cases := []attachCase{
		{
			name:     "an exact-tag release — published, draft, or both — is refused and never written to",
			list:     "match",
			wantFail: true,
			wantErr:  "already exists",
			calls:    1, // the listing only — no tag lookup, no create
		},
		{
			// The regression shape: a listing larger than the pipe
			// buffer with the tag first. grep -q exits at that first
			// match, printf takes SIGPIPE, and pipefail reads the
			// match as a miss — the guard would sail past the
			// refusal and create a duplicate draft. The listing is
			// ~254KB (20,000 names), far past the 64KB pipe buffer
			// of the release job's Linux runner.
			name:     "an exact-tag release first in a listing larger than the pipe buffer is still refused",
			list:     "huge",
			wantFail: true,
			wantErr:  "already exists",
			calls:    1,
		},
		{
			name:     "a listing failure is refused with its error shown, not read as an empty list",
			list:     "fail",
			wantFail: true,
			wantErr:  "HTTP 500",
			calls:    1,
		},
		{
			name:     "a tag containing a double quote is matched literally",
			refName:  `v9.9.9"x`,
			list:     "quoted",
			wantFail: true,
			wantErr:  "already exists",
			calls:    1,
		},
		{
			name:   "a near-miss list plus a lightweight tag naming the built commit is one draft create",
			list:   "absent",
			ref:    "ok-light",
			create: "ok",
			calls:  3, // the listing, the tag lookup, the create
		},
		{
			name:   "an empty release list plus an annotated tag naming the built commit is one draft create",
			list:   "empty",
			ref:    "ok-annotated",
			peel:   "ok",
			create: "ok",
			calls:  4, // the listing, the tag lookup, the peel, the create
			peeled: true,
		},
		{
			name:     "a tag that moved — it names another commit now — is refused and nothing is created",
			list:     "absent",
			ref:      "moved",
			wantFail: true,
			wantErr:  "has moved",
			calls:    2,
		},
		{
			name:     "a failed tag lookup is refused with its error shown",
			list:     "absent",
			ref:      "fail",
			wantFail: true,
			wantErr:  "HTTP 500",
			calls:    2,
		},
		{
			name:     "a missing tag is refused by the lookup",
			list:     "absent",
			ref:      "missing",
			wantFail: true,
			wantErr:  "resolving v9.9.9 on the remote failed",
			calls:    2,
		},
		{
			name:     "a tag pointing at a tree is refused",
			list:     "absent",
			ref:      "tree",
			wantFail: true,
			wantErr:  "points at a tree",
			calls:    2,
		},
		{
			name:     "a failed peel is refused with its error shown",
			list:     "absent",
			ref:      "ok-annotated",
			peel:     "fail",
			wantFail: true,
			wantErr:  "peeling the tag object of v9.9.9 failed",
			calls:    3,
		},
		{
			name:     "an annotated tag that does not mark a commit is refused",
			list:     "absent",
			ref:      "ok-annotated",
			peel:     "nested",
			wantFail: true,
			wantErr:  "does not mark a commit",
			calls:    3,
		},
		{
			name:     "a failed create fails the step with gh's error visible",
			list:     "absent",
			ref:      "ok-light",
			create:   "fail",
			wantFail: true,
			wantErr:  "HTTP 500",
			calls:    3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stderr, log, runErr := runAttachStep(t, attach.Run, tc)

			lines := nonEmpty(strings.Split(strings.TrimSpace(log), "\n"))
			if len(lines) != tc.calls {
				t.Fatalf("the step made %d gh calls, want exactly %d:\n%s", len(lines), tc.calls, log)
			}
			if lines[0] != "api --paginate --jq .[].tag_name repos/example/kind-ocp/releases" {
				t.Fatalf("the first gh call must be the paginated release listing, got %q", lines[0])
			}
			for _, line := range lines {
				if strings.Contains(line, "upload") || strings.Contains(line, "publish") || strings.Contains(line, "delete") || strings.Contains(line, "edit") {
					t.Fatalf("the step must never mutate a release, got gh invocation %q", line)
				}
			}
			tag := tc.refName
			if tag == "" {
				tag = "v9.9.9"
			}
			if tc.calls >= 2 {
				if lines[1] != `api repos/example/kind-ocp/git/ref/tags/`+tag+` --jq .object.type + " " + .object.sha` {
					t.Fatalf("the second gh call must be the tag's ref lookup, got %q", lines[1])
				}
			}
			if tc.peeled {
				if lines[2] != `api repos/example/kind-ocp/git/tags/`+tagObjSHA+` --jq .object.type + " " + .object.sha` {
					t.Fatalf("an annotated tag must be peeled through its tag object, got %q", lines[2])
				}
			}
			if tc.create != "" {
				create := lines[len(lines)-1]
				if !strings.HasPrefix(create, "release create v9.9.9 --draft --verify-tag") {
					t.Fatalf("the create must be one draft call for the tag carrying --draft and --verify-tag, got %q", create)
				}
				for _, file := range []string{
					"dist/kind-ocp-linux-amd64", "dist/kind-ocp-linux-arm64",
					"dist/kind-ocp-darwin-amd64", "dist/kind-ocp-darwin-arm64",
					"dist/SHA256SUMS",
				} {
					if !strings.Contains(create, file) {
						t.Fatalf("the create must attach %s, got %q", file, create)
					}
				}
				if !strings.Contains(create, eventSHA) {
					t.Fatalf("the create's notes must record the built commit %s, got %q", eventSHA, create)
				}
			}

			if tc.wantFail {
				if runErr == nil {
					t.Fatalf("the step must fail, but it exited 0 (log:\n%s)", log)
				}
				if !strings.Contains(stderr, tc.wantErr) {
					t.Fatalf("the step's failure must surface %q, got stderr:\n%s", tc.wantErr, stderr)
				}
				return
			}
			if runErr != nil {
				t.Fatalf("the step must succeed, got error %v (stderr:\n%s)", runErr, stderr)
			}
		})
	}
}

// attachCase is one attach-step scenario: the pushed tag, and the
// stub gh's behavior for each kind of call the step makes.
type attachCase struct {
	name     string
	refName  string // the pushed tag; empty means v9.9.9
	list     string // the stub's release-listing behavior
	ref      string // the stub's tag-ref lookup behavior
	peel     string // the stub's tag-object lookup behavior
	create   string // the stub's gh release create behavior
	wantFail bool   // the step must exit non-zero
	wantErr  string // a substring of the step's stderr when it fails
	calls    int    // the exact number of gh invocations allowed
	peeled   bool   // the tag resolves through a tag object (annotated)
}

// runAttachStep runs the attach step's script under bash in a scratch
// directory that holds the five release files, with a stub gh first
// on PATH. The stub records every invocation (argv on one line) to
// the log the test reads, and behaves per the case's list/ref/peel/
// create modes. It returns the step's stderr, the gh invocation log,
// and the step's error (nil on success).
func runAttachStep(t *testing.T, script string, tc attachCase) (string, string, error) {
	t.Helper()
	refName := tc.refName
	if refName == "" {
		refName = "v9.9.9"
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"kind-ocp-linux-amd64", "kind-ocp-linux-arm64",
		"kind-ocp-darwin-amd64", "kind-ocp-darwin-arm64", "SHA256SUMS",
	} {
		if err := os.WriteFile(filepath.Join(dir, "dist", name), []byte("scratch"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "gh.log")
	stub := `#!/bin/sh
printf '%s\n' "$*" >> "$GH_STUB_LOG"
case "$1 $2" in
  "api --paginate")
    case "$GH_STUB_LIST" in
      fail)   echo "gh: HTTP 500: server exploded" >&2; exit 1 ;;
      match)  printf '%s\n' v9.9.9 v9.9.9 v9.9.9-rc.1 v9.9.91 v0.1.0; exit 0 ;;
      quoted) printf '%s\n' v9.9.9-rc.1 'v9.9.9"x'; exit 0 ;;
      absent) printf '%s\n' v9.9.9-rc.1 v9.9.91 v0.1.0; exit 0 ;;
      empty)  exit 0 ;;
      huge)   awk 'BEGIN{printf "v9.9.9\n"; for(i=0;i<20000;i++) printf "tag%07d-x\n", i}'; exit 0 ;;
    esac
    ;;
  "release create")
    case "$GH_STUB_CREATE" in
      ok)   exit 0 ;;
      fail) echo "gh: HTTP 500: release create exploded" >&2; exit 1 ;;
    esac
    ;;
esac
case "$*" in
  *"git/ref/tags/"*)
    case "$GH_STUB_REF" in
      ok-light)     printf 'commit %s\n' "$GITHUB_SHA"; exit 0 ;;
      ok-annotated) printf 'tag %s\n' "$GH_STUB_TAGOBJ"; exit 0 ;;
      moved)        printf 'commit %s\n' "$GH_STUB_OTHER"; exit 0 ;;
      tree)         printf 'tree %s\n' "$GH_STUB_OTHER"; exit 0 ;;
      fail)         echo "gh: HTTP 500: server exploded" >&2; exit 1 ;;
      missing)      echo "gh: Not Found (HTTP 404)" >&2; exit 1 ;;
    esac
    ;;
  *"git/tags/"*)
    case "$GH_STUB_PEEL" in
      ok)     printf 'commit %s\n' "$GITHUB_SHA"; exit 0 ;;
      nested) printf 'tag %s\n' "$GH_STUB_OTHER"; exit 0 ;;
      fail)   echo "gh: HTTP 500: server exploded" >&2; exit 1 ;;
    esac
    ;;
esac
echo "gh stub: unhandled invocation: $*" >&2
exit 64
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}

	scriptPath := filepath.Join(dir, "attach.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", scriptPath)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"GITHUB_REF_NAME="+refName,
		"GITHUB_REPOSITORY=example/kind-ocp",
		"GITHUB_SHA="+eventSHA,
		"GH_STUB_LOG="+logPath,
		"GH_STUB_LIST="+tc.list,
		"GH_STUB_REF="+tc.ref,
		"GH_STUB_PEEL="+tc.peel,
		"GH_STUB_CREATE="+tc.create,
		"GH_STUB_OTHER="+movedSHA,
		"GH_STUB_TAGOBJ="+tagObjSHA,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading the gh stub log: %v", err)
	}
	return stderr.String(), string(log), runErr
}

func nonEmpty(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}
