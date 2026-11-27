package platformobjects

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// upstreamFixture reads one recorded upstream fixture — the pinned
// commits' real bytes, the same files tools/regenerate fetches and
// tools/check-pins compares against.
func upstreamFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "tools", "regenerate", "testdata", name))
	if err != nil {
		t.Fatalf("reading the recorded upstream fixture %s: %v", name, err)
	}
	return b
}

// TestUpstreamArgumentsBounds pins the bounded read: every shape whose
// map decoding would not be bounded work is refused with the bound
// named, and the one tolerated oddity — a stream ending in a bare
// separator, an empty trailing document — still reads. A refusal is an
// error like any unreadable input: regenerate stops, and check-pins
// classifies unknown.
func TestUpstreamArgumentsBounds(t *testing.T) {
	depthBomb := strings.Repeat("{a: ", maxUpstreamYAMLDepth+1) + "1" + strings.Repeat("}", maxUpstreamYAMLDepth+1)
	breadthBomb := &bytes.Buffer{}
	for i := 0; i <= maxUpstreamYAMLKeys; i++ {
		breadthBomb.WriteString("k: 1\n")
	}
	nodeBomb := &bytes.Buffer{}
	for i := 0; i < maxUpstreamYAMLNodes+1; i++ {
		nodeBomb.WriteString("- 1\n")
	}
	cases := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{"document past the size cap", strings.Repeat("#", maxUpstreamYAMLBytes+1), "past the 262144-byte bound"},
		{"empty document", "", "the document is empty"},
		{"comment-only document", "# nothing here\n", "the document is empty"},
		{"two documents", "apiVersion: v1\n---\nkind: Other\n", "more than one YAML document"},
		{"nesting past the depth bound", depthBomb, "nests deeper than 64 levels"},
		{"mapping past the key bound", breadthBomb.String(), "more than 1024 keys"},
		{"tree past the node bound", nodeBomb.String(), "more than 8192 parsed nodes"},
		{"anchor alias", "apiServerArguments: &anchor\n  f:\n  - v\nother: *anchor\n", "anchor alias"},
		{"duplicate mapping keys", "apiServerArguments: {}\na: 1\na: 2\n", "line 3: mapping key a already defined at line 2"},
		{"non-scalar mapping key", "? [a, b]\n: 1\n", "non-scalar mapping key"},
		{"not a mapping", "- one\n- two\n", "cannot unmarshal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args, err := UpstreamArguments([]byte(tc.doc), "repo", "commit", "path", "apiServerArguments")
			if err == nil {
				t.Fatalf("UpstreamArguments succeeded (%v), want the refusal %q", args, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to name %q", err, tc.wantErr)
			}
		})
	}
	t.Run("a trailing bare separator is an empty document, tolerated", func(t *testing.T) {
		args, err := UpstreamArguments([]byte("apiServerArguments:\n  f:\n  - v\n---\n"), "repo", "commit", "path", "apiServerArguments")
		if err != nil {
			t.Fatalf("UpstreamArguments: %v", err)
		}
		if len(args["f"]) != 1 || args["f"][0] != "v" {
			t.Errorf("args = %v, want the field read whole", args)
		}
	})
}

// TestUpstreamArgumentsDuplicateKeyBombIsBounded pins the availability
// property the bounds exist for: a body of repeated keys at the size
// cap is refused at the breadth bound in linear time. Decoding the
// same body straight into a map (the shape before the bounds) runs
// gopkg.in/yaml.v3's pairwise duplicate check — one retained
// diagnostic per matching pair — which is quadratic in the mapping's
// breadth: 8,000 repeated keys already measured 3.6 s and ~32M
// retained diagnostics, and this document carries 52,428.
func TestUpstreamArgumentsDuplicateKeyBombIsBounded(t *testing.T) {
	doc := bytes.Repeat([]byte("a: 1\n"), maxUpstreamYAMLBytes/len("a: 1\n"))
	if len(doc) > maxUpstreamYAMLBytes {
		t.Fatalf("test built %d bytes, want at most the %d-byte cap", len(doc), maxUpstreamYAMLBytes)
	}
	start := time.Now()
	_, err := UpstreamArguments(doc, "repo", "commit", "path", "apiServerArguments")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "more than 1024 keys") {
		t.Fatalf("UpstreamArguments returned %v, want the breadth-bound refusal", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("refusing the bomb took %s, want the bounded linear-time path", elapsed)
	}
}

// TestUpstreamArgumentsDeepNestingIsBounded pins the other adversarial
// shape at the cap: maximal flow nesting (two bytes per level). The
// parse itself stays stack-safe — gopkg.in/yaml.v3 refuses nesting
// past 10,000 levels on its own — and the read refuses the document
// quickly instead of spinning on it.
func TestUpstreamArgumentsDeepNestingIsBounded(t *testing.T) {
	n := maxUpstreamYAMLBytes / 2
	doc := strings.Repeat("[", n) + strings.Repeat("]", n)
	start := time.Now()
	_, err := UpstreamArguments([]byte(doc), "repo", "commit", "path", "apiServerArguments")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("maximally nested input was accepted, want a refusal")
	}
	if elapsed > 5*time.Second {
		t.Errorf("refusing the nesting bomb took %s, want the bounded path", elapsed)
	}
}

// TestUpstreamArgumentsRecordedFixturesPass pins the other direction:
// the pinned commits' real bytes — the largest managed files there are
// — read whole under the bounds, so regeneration output is preserved
// and the weekly check's current/drifted classifications for real
// upstream content are unchanged. A fixture that ever trips a bound
// fails here naming it, at development time rather than in the weekly
// report.
func TestUpstreamArgumentsRecordedFixturesPass(t *testing.T) {
	for name, field := range map[string]string{
		"kas-defaultconfig.yaml": "apiServerArguments",
		"kcm-defaultconfig.yaml": "extendedArguments",
	} {
		args, err := UpstreamArguments(upstreamFixture(t, name), "repo", "commit", "path", field)
		if err != nil {
			t.Errorf("UpstreamArguments(%s): %v", name, err)
			continue
		}
		if len(args) == 0 {
			t.Errorf("UpstreamArguments(%s) read no arguments; the real file carries them", name)
		}
	}
}

// TestValidateSCCManifest pins the shared SCC identity gate: the
// pinned commits' real manifests pass, and a body that is not the one
// SecurityContextConstraints it claims to be — wrong kind, wrong
// apiVersion, wrong name, a lost CRD-required field, a second
// document, or garbage — is refused naming the culprit. The writer
// refuses every one of these at regeneration time, so the checker
// must not report them as drift either.
func TestValidateSCCManifest(t *testing.T) {
	restricted := string(upstreamFixture(t, "scc-restricted-v2.yaml"))
	privileged := string(upstreamFixture(t, "scc-privileged.yaml"))

	t.Run("the recorded fixtures pass", func(t *testing.T) {
		for name, body := range map[string]string{
			"restricted-v2": restricted,
			"privileged":    privileged,
		} {
			if err := ValidateSCCManifest([]byte(body), name); err != nil {
				t.Errorf("ValidateSCCManifest(%s): %v", name, err)
			}
		}
	})
	t.Run("a trailing bare separator is tolerated", func(t *testing.T) {
		if err := ValidateSCCManifest([]byte(restricted+"---\n"), "restricted-v2"); err != nil {
			t.Errorf("ValidateSCCManifest(trailing separator): %v", err)
		}
	})
	for name, tc := range map[string]struct {
		body    string
		wantErr string
	}{
		"wrong kind":       {strings.Replace(restricted, "kind: SecurityContextConstraints", "kind: Pod", 1), `kind is "Pod", want "SecurityContextConstraints"`},
		"wrong apiVersion": {strings.Replace(restricted, "apiVersion: security.openshift.io/v1", "apiVersion: v1", 1), `apiVersion is "v1", want "security.openshift.io/v1"`},
		"wrong name":       {strings.Replace(restricted, "name: restricted-v2", "name: other", 1), `named "other", want "restricted-v2"`},
		"lost a CRD-required field": {
			strings.Replace(restricted, "priority:\n", "", 1),
			`carries no "priority" field`,
		},
		"two documents": {restricted + "---\n" + restricted, "more than one YAML document"},
		"garbage":       {"<html>not a manifest</html>\n", "is a scalar, want a mapping"},
		"empty":         {"", "the document is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateSCCManifest([]byte(tc.body), "restricted-v2")
			if err == nil {
				t.Fatalf("ValidateSCCManifest succeeded, want the refusal %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to name %q", err, tc.wantErr)
			}
		})
	}
}
