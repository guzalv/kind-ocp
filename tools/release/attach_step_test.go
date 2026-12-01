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

// The shas the stubs report: the event commit the harness pins as
// GITHUB_SHA (what the run built), the commit a moved tag is
// re-pointed to, and the tag object an annotated tag's ref names.
const (
	eventSHA  = "2468ace013579bdf2468ace013579bdf2468ace0"
	movedSHA  = "fedcba9876543210fedcba9876543210fedcba98"
	tagObjSHA = "0123456789abcdef0123456789abcdef01234567"
)

// TestReleaseAttachStep executes the release job's attach step — the
// step that authenticates gh with the ephemeral job token — against a
// stub gh and a stub git, proving the draft discipline as behavior,
// not text:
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
//   - before the create, the tag is resolved on the remote through
//     one git ls-remote for the tag's exact ref pair — the direct
//     ref and the peeled ref (^{}, the commit an annotated tag
//     marks; a lightweight tag has no peeled ref and its direct ref
//     names the commit) — and must still name the event commit the
//     run built: a moved tag (lightweight, or annotated through its
//     peel), a failed or missing lookup, and a lookup that matched
//     no exact ref are all refused with nothing created, while a
//     lightweight and an annotated tag naming the built commit both
//     proceed. The resolution must ask for the tag's own name: "#"
//     is legal in a tag name (check-ref-format allows it), and the
//     stub answers the #-tag's own patterns with another commit but
//     its prefix tag's patterns with the built one — a step that
//     stripped or re-interpreted the name (a REST path would read
//     the "#" as a URL fragment, resolving the prefix tag instead)
//     would accept the wrong sha and create;
//   - a missing release becomes exactly one gh release create call
//     carrying --draft, --verify-tag, the five release files, and
//     the built commit in its notes;
//   - a create failure fails the step with gh's own error passing
//     through.
//
// The stubs never touch the network; the step script is the real
// one parsed out of the real workflow file, and the tag matching
// the script performs is the script's own — the stubs only supply
// data: the listing shape gh api --paginate --jq '.[].tag_name'
// prints (one raw tag_name per line), and the "<sha>\t<ref>" lines
// git ls-remote prints (verified read-only: cli/cli's v2.60.0 is a
// lightweight tag whose single ref names its commit; git/git's
// v2.45.0 is annotated, its direct ref naming the tag object and
// its peeled ref the commit; a #-tag pattern matches nothing on
// cli/cli and ls-remote exits 2 — while the same name through gh
// api's REST path resolves the prefix tag's ref).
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
			calls:    1, // the listing only — no tag resolution, no create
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
			git:    "light",
			create: "ok",
			calls:  2, // the listing, the create
		},
		{
			name:   "an empty release list plus an annotated tag naming the built commit is one draft create",
			list:   "empty",
			git:    "annotated",
			create: "ok",
			calls:  2,
		},
		{
			name:     "a lightweight tag that names another commit is refused and nothing is created",
			list:     "absent",
			git:      "moved",
			wantFail: true,
			wantErr:  "does not name the commit this run built",
			calls:    1,
		},
		{
			name:     "an annotated tag whose peeled commit is not the built one is refused",
			list:     "absent",
			git:      "peeled-moved",
			wantFail: true,
			wantErr:  "does not name the commit this run built",
			calls:    1,
		},
		{
			name:     "a failed resolution is refused with its exit code shown",
			list:     "absent",
			git:      "fail",
			wantFail: true,
			wantErr:  "git ls-remote exit 128",
			calls:    1,
		},
		{
			name:     "a missing tag is refused by the resolution",
			list:     "absent",
			git:      "missing",
			wantFail: true,
			wantErr:  "resolving v9.9.9 on the remote failed",
			calls:    1,
		},
		{
			// "#" is legal in a tag name, and a REST path would read
			// it as a URL fragment, resolving the tag's PREFIX tag
			// instead. The stub answers the #-tag's own patterns
			// with another commit and the prefix tag's patterns with
			// the built one, and the listing holds a release for the
			// prefix tag only: the step must ask for the exact name,
			// refuse on the #-tag's own resolution, and never
			// create.
			name:     "a tag containing a hash is resolved by its own name, never its prefix tag's",
			refName:  "v9.9.9#x",
			list:     "prefix",
			git:      "hashfix",
			wantFail: true,
			wantErr:  "does not name the commit this run built",
			calls:    1,
		},
		{
			// A ref pattern tail-matches longer ref names too
			// (verified: the pattern refs/tags/v9.9.9 also matches a
			// ref named refs/tags/refs/tags/v9.9.9), so a resolution
			// that took the first line's sha would accept this
			// answer — the sha is the built commit, but no exact ref
			// carries it.
			name:     "a resolution that matched no exact ref is refused even when the sha is the built commit",
			list:     "absent",
			git:      "tail",
			wantFail: true,
			wantErr:  "no exact refs/tags/v9.9.9 came back",
			calls:    1,
		},
		{
			name:     "a failed create fails the step with gh's error visible",
			list:     "absent",
			git:      "light",
			create:   "fail",
			wantFail: true,
			wantErr:  "HTTP 500",
			calls:    2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stderr, ghLog, gitLog, runErr := runAttachStep(t, attach.Run, tc)

			lines := nonEmpty(strings.Split(strings.TrimSpace(ghLog), "\n"))
			if len(lines) != tc.calls {
				t.Fatalf("the step made %d gh calls, want exactly %d:\n%s", len(lines), tc.calls, ghLog)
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
			// Every case that passes the listing resolves the tag
			// exactly once, through git, asking for the tag's exact
			// ref pair by its full name — special characters
			// included. The env config that authenticates the real
			// request is invisible here on purpose: it must never
			// reach the arguments.
			gitLines := nonEmpty(strings.Split(strings.TrimSpace(gitLog), "\n"))
			if tc.git == "" {
				if len(gitLines) != 0 {
					t.Fatalf("a step refused at the listing must not resolve the tag, got git invocations:\n%s", gitLog)
				}
			} else {
				if len(gitLines) != 1 {
					t.Fatalf("the step must resolve the tag through exactly one git call, got:\n%s", gitLog)
				}
				if want := "ls-remote --exit-code origin refs/tags/" + tag + " refs/tags/" + tag + "^{}"; gitLines[0] != want {
					t.Fatalf("the resolution must ask for the tag's exact ref pair by its full name, got %q", gitLines[0])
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
					t.Fatalf("the step must fail, but it exited 0 (log:\n%s)", ghLog)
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
// stub gh's and stub git's behavior for each kind of call the step
// makes.
type attachCase struct {
	name     string // the scenario's name
	refName  string // the pushed tag; empty means v9.9.9
	list     string // the stub gh's release-listing behavior
	git      string // the stub git's tag-resolution behavior; empty means the step must not get that far
	create   string // the stub gh's gh release create behavior
	wantFail bool   // the step must exit non-zero
	wantErr  string // a substring of the step's stderr when it fails
	calls    int    // the exact number of gh invocations allowed
}

// runAttachStep runs the attach step's script under bash in a scratch
// directory that holds the five release files, with a stub gh and a
// stub git first on PATH. The stubs record every invocation (argv on
// one line) to the logs the test reads, and behave per the case's
// list/git/create modes. It returns the step's stderr, the gh
// invocation log, the git invocation log, and the step's error (nil
// on success).
func runAttachStep(t *testing.T, script string, tc attachCase) (string, string, string, error) {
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
	ghLogPath := filepath.Join(dir, "gh.log")
	gitLogPath := filepath.Join(dir, "git.log")
	// The git stub appends on first use; cases refused before the
	// resolution never invoke it, so the log starts empty here.
	if err := os.WriteFile(gitLogPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ghStub := `#!/bin/sh
printf '%s\n' "$*" >> "$GH_STUB_LOG"
case "$1 $2" in
  "api --paginate")
    case "$GH_STUB_LIST" in
      fail)   echo "gh: HTTP 500: server exploded" >&2; exit 1 ;;
      match)  printf '%s\n' v9.9.9 v9.9.9 v9.9.9-rc.1 v9.9.91 v0.1.0; exit 0 ;;
      quoted) printf '%s\n' v9.9.9-rc.1 'v9.9.9"x'; exit 0 ;;
      absent) printf '%s\n' v9.9.9-rc.1 v9.9.91 v0.1.0; exit 0 ;;
      prefix) printf '%s\n' v9.9.9 v0.1.0; exit 0 ;;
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
echo "gh stub: unhandled invocation: $*" >&2
exit 64
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(ghStub), 0o755); err != nil {
		t.Fatal(err)
	}
	// The git stub answers one ls-remote with the "<sha>\t<ref>"
	// lines a real remote would print for the exact patterns it
	// receives — the tag is derived from the pattern itself, so a
	// step that asked for a mangled name gets different data than
	// one that asked for the real one. The modes are the shapes
	// verified against real remotes: a lightweight tag prints one
	// line naming its commit; an annotated tag prints its tag
	// object plus the peeled commit; a pattern also tail-matches
	// longer ref names.
	gitStub := `#!/bin/sh
printf '%s\n' "$*" >> "$GIT_STUB_LOG"
case "$1 $2" in
  "ls-remote --exit-code") ;;
  *) echo "git stub: unhandled invocation: $*" >&2; exit 64 ;;
esac
tag="${4#refs/tags/}"
case "$GH_STUB_GIT" in
  light)        printf '%s\t%s\n' "$GITHUB_SHA" "refs/tags/$tag"; exit 0 ;;
  annotated)    printf '%s\t%s\n' "$GH_STUB_TAGOBJ" "refs/tags/$tag"
                printf '%s\t%s\n' "$GITHUB_SHA" "refs/tags/$tag^{}"; exit 0 ;;
  moved)        printf '%s\t%s\n' "$GH_STUB_OTHER" "refs/tags/$tag"; exit 0 ;;
  peeled-moved) printf '%s\t%s\n' "$GH_STUB_TAGOBJ" "refs/tags/$tag"
                printf '%s\t%s\n' "$GH_STUB_OTHER" "refs/tags/$tag^{}"; exit 0 ;;
  fail)         echo "git: fatal: unable to access 'origin': server exploded" >&2; exit 128 ;;
  missing)      exit 2 ;;
  tail)         printf '%s\t%s\n' "$GITHUB_SHA" "refs/tags/refs/tags/$tag"; exit 0 ;;
  hashfix)
                # The #-tag names another commit; its prefix tag — what a
                # URL-fragment lookup would resolve — names the built one.
                case "$tag" in
                  *#*) printf '%s\t%s\n' "$GH_STUB_OTHER" "refs/tags/$tag"; exit 0 ;;
                esac
                printf '%s\t%s\n' "$GITHUB_SHA" "refs/tags/$tag"; exit 0 ;;
esac
echo "git stub: unhandled mode $GH_STUB_GIT" >&2
exit 64
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(gitStub), 0o755); err != nil {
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
		"GH_TOKEN=stub-token",
		"GH_STUB_LOG="+ghLogPath,
		"GH_STUB_LIST="+tc.list,
		"GH_STUB_CREATE="+tc.create,
		"GH_STUB_GIT="+tc.git,
		"GH_STUB_OTHER="+movedSHA,
		"GH_STUB_TAGOBJ="+tagObjSHA,
		"GIT_STUB_LOG="+gitLogPath,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	ghLog, err := os.ReadFile(ghLogPath)
	if err != nil {
		t.Fatalf("reading the gh stub log: %v", err)
	}
	gitLog, err := os.ReadFile(gitLogPath)
	if err != nil {
		t.Fatalf("reading the git stub log: %v", err)
	}
	return stderr.String(), string(ghLog), string(gitLog), runErr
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
