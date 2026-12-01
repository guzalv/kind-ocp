package release

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestReleaseAttachStep executes the release job's attach step — the
// step that authenticates gh with the ephemeral job token — against a
// stub gh, proving the draft discipline as behavior, not text:
//
//   - a release that already exists for the tag, published or draft,
//     is refused, and no write command is ever attempted against it;
//   - a lookup failure is refused with its error shown, not mistaken
//     for a missing release (which would paper over auth or upstream
//     trouble with a create);
//   - a missing release becomes exactly one gh release create call
//     carrying --draft, --verify-tag, and the five release files;
//   - a missing tag is refused by the create (--verify-tag), with
//     gh's own error passing through.
//
// The stub never touches the network; the step script is the real
// one parsed out of the real workflow file.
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

	cases := []struct {
		name     string
		view     string // the stub's gh release view behavior
		create   string // the stub's gh release create behavior
		wantFail bool   // the step must exit non-zero
		wantErr  string // a substring of the step's stderr when it fails
		calls    int    // the exact number of gh invocations allowed
	}{
		{
			name:     "an existing release, published or draft, is refused and never written to",
			view:     "ok",
			wantFail: true,
			wantErr:  "already exists",
			calls:    1, // the lookup only — no create, no upload
		},
		{
			name:     "a lookup failure is refused with its error shown, not read as a missing release",
			view:     "fail",
			wantFail: true,
			wantErr:  "HTTP 500",
			calls:    1,
		},
		{
			name:     "a missing release becomes one draft create with the five files",
			view:     "missing",
			create:   "ok",
			wantFail: false,
			calls:    2, // the lookup, then exactly one create
		},
		{
			name:     "a missing tag is refused by the create",
			view:     "missing",
			create:   "tag-missing",
			wantFail: true,
			wantErr:  "tag not found on the remote",
			calls:    2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stderr, log, runErr := runAttachStep(t, attach.Run, tc.view, tc.create)

			lines := nonEmpty(strings.Split(strings.TrimSpace(log), "\n"))
			if len(lines) != tc.calls {
				t.Fatalf("the step made %d gh calls, want exactly %d:\n%s", len(lines), tc.calls, log)
			}
			if lines[0] != "release view v9.9.9" {
				t.Fatalf("the first gh call must be the release lookup, got %q", lines[0])
			}
			for _, line := range lines {
				if strings.Contains(line, "upload") || strings.Contains(line, "publish") || strings.Contains(line, "delete") || strings.Contains(line, "edit") {
					t.Fatalf("the step must never mutate a release, got gh invocation %q", line)
				}
			}
			if tc.calls == 2 {
				create := lines[1]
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

// runAttachStep runs the attach step's script under bash in a scratch
// directory that holds the five release files, with a stub gh first
// on PATH. The stub records every invocation (argv on one line) to
// the log the test reads, and behaves per the view/create modes. It
// returns the step's stderr, the gh invocation log, and the step's
// error (nil on success).
func runAttachStep(t *testing.T, script, view, create string) (string, string, error) {
	t.Helper()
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
	stub := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> "$GH_STUB_LOG"
case "$1 $2" in
  "release view")
    case "$GH_STUB_VIEW" in
      ok)      exit 0 ;;
      missing) echo "release not found" >&2; exit 1 ;;
      fail)    echo "gh: HTTP 500: server exploded" >&2; exit 1 ;;
    esac
    ;;
  "release create")
    case "$GH_STUB_CREATE" in
      ok)          exit 0 ;;
      tag-missing) echo "gh: tag not found on the remote" >&2; exit 1 ;;
    esac
    ;;
esac
echo "gh stub: unhandled invocation: $*" >&2
exit 64
`)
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
		"GITHUB_REF_NAME=v9.9.9",
		"GH_STUB_LOG="+logPath,
		"GH_STUB_VIEW="+view,
		"GH_STUB_CREATE="+create,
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
