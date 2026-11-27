package main

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/assets"
	"github.com/guzalv/kind-ocp/internal/layers/platformobjects"
)

// mutatedKASConfig is a valid upstream default configuration whose
// apiServerArguments differ from the recorded fixture's — the shape a
// real upstream change produces, parseable by the same extraction the
// splice uses.
var mutatedKASConfig = []byte("apiVersion: kubecontrolplane.config.openshift.io/v1\nkind: KubeAPIServerConfig\napiServerArguments:\n  some-flag:\n  - \"mutated-value\"\n")

// mutatedKCMConfig is the same shape on the kube-controller-manager
// side: a valid default configuration whose extendedArguments differ
// from the recorded fixture's.
var mutatedKCMConfig = []byte("apiVersion: kubecontrolplane.config.openshift.io/v1\nkind: KubeControllerManagerConfig\nextendedArguments:\n  some-flag:\n  - \"mutated-value\"\n")

// TestCheckPlatformObjectsCurrent pins the all-clear: the recorded
// fixture bytes served at both the pinned commits and upstream HEAD —
// the state where HEAD's commit may have moved but its managed
// content has not — against the real committed assets, is current.
func TestCheckPlatformObjectsCurrent(t *testing.T) {
	tr := &fakeTransport{files: platformUpstreamFiles(t, nil)}
	c := platformTestClient(tr)
	res, err := checkPlatformObjects(context.Background(), c)
	if err != nil {
		t.Fatalf("checkPlatformObjects: %v", err)
	}
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; details %+v", res.state, res.details)
	}
	// Both directions were actually consulted: the pinned commit's
	// bytes and upstream HEAD's.
	if !tr.requested(rawContentURL(platformobjects.KubeAPIServerOperatorRepo, platformobjects.KubeAPIServerOperatorCommit, platformobjects.UpstreamDefaultConfigPath)) {
		t.Error("the pinned upstream bytes were never fetched")
	}
	if !tr.requested(rawContentURL(platformobjects.KubeAPIServerOperatorRepo, upstreamHeadRef, platformobjects.UpstreamDefaultConfigPath)) {
		t.Error("upstream HEAD was never fetched")
	}
}

// TestCheckPlatformObjectsIntegrityDrift pins the integrity direction:
// the pinned commits' upstream bytes differing from the committed
// assets' managed content is drift — make regenerate would rewrite the
// asset. Both refs serve the same mutated bytes, so only the integrity
// comparison can fire (the mutation probe for this checker: flipping
// the upstream content flips the classification from current to
// drifted).
func TestCheckPlatformObjectsIntegrityDrift(t *testing.T) {
	tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
		if path == platformobjects.UpstreamDefaultConfigPath &&
			strings.HasPrefix(string(body), "apiVersion: kubecontrolplane") &&
			strings.Contains(string(body), "apiServerArguments") {
			return mutatedKASConfig
		}
		return body
	})}
	c := platformTestClient(tr)
	res, err := checkPlatformObjects(context.Background(), c)
	if err != nil {
		t.Fatalf("checkPlatformObjects: %v", err)
	}
	if res.state != stateDrifted {
		t.Fatalf("state = %v, want drifted; details %+v", res.state, res.details)
	}
	if len(res.details) != 1 {
		t.Fatalf("details = %+v, want exactly the one integrity drift", res.details)
	}
	d := res.details[0]
	if d.kind != driftContent {
		t.Errorf("drift kind = %q, want a content change", d.kind)
	}
	for _, want := range []string{"openshift-kube-apiserver/config", "apiServerArguments", "make regenerate"} {
		if !strings.Contains(d.text, want) {
			t.Errorf("the integrity drift does not name %q: %s", want, d.text)
		}
	}
}

// TestCheckPlatformObjectsStalenessDrift pins the staleness direction:
// upstream HEAD's managed content differing from the pinned commits'
// is drift — a pin bump would pick it up. Only the HEAD copy is
// mutated, so only the staleness comparison can fire (the mutation
// probe for the other direction).
func TestCheckPlatformObjectsStalenessDrift(t *testing.T) {
	tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
		if atHead && path == platformobjects.UpstreamDefaultConfigPath &&
			strings.HasPrefix(string(body), "apiVersion: kubecontrolplane") &&
			strings.Contains(string(body), "apiServerArguments") {
			return mutatedKASConfig
		}
		return body
	})}
	c := platformTestClient(tr)
	res, err := checkPlatformObjects(context.Background(), c)
	if err != nil {
		t.Fatalf("checkPlatformObjects: %v", err)
	}
	if res.state != stateDrifted {
		t.Fatalf("state = %v, want drifted; details %+v", res.state, res.details)
	}
	if len(res.details) != 1 {
		t.Fatalf("details = %+v, want exactly the one staleness drift", res.details)
	}
	d := res.details[0]
	if d.kind != driftContent {
		t.Errorf("drift kind = %q, want a content change", d.kind)
	}
	for _, want := range []string{"upstream main", "apiServerArguments", "a pin bump would pick it up"} {
		if !strings.Contains(d.text, want) {
			t.Errorf("the staleness drift does not name %q: %s", want, d.text)
		}
	}
}

// TestCheckPlatformObjectsSCCDrift pins the byte-exact half: an SCC
// manifest that differs on either side is drift naming the SCC, and
// the committed sccs.yaml asset is checked against the pinned bytes as
// a whole — the suffix shape tools/regenerate writes.
func TestCheckPlatformObjectsSCCDrift(t *testing.T) {
	t.Run("integrity: the committed asset no longer matches the pinned bytes", func(t *testing.T) {
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if strings.HasSuffix(path, "scc-restricted-v2.yaml") {
				return append(body, '#', '\n') // a byte the committed asset does not carry, on both refs
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("checkPlatformObjects: %v", err)
		}
		if res.state != stateDrifted || len(res.details) != 1 {
			t.Fatalf("state = %v details = %+v, want one drifted detail", res.state, res.details)
		}
		for _, want := range []string{"sccs.yaml", "make regenerate"} {
			if !strings.Contains(res.details[0].text, want) {
				t.Errorf("the SCC integrity drift does not name %q: %s", want, res.details[0].text)
			}
		}
	})
	t.Run("staleness: upstream HEAD moved the kube-controller-manager arguments", func(t *testing.T) {
		// Both operators' defaultconfigs share the apiVersion prefix,
		// so the mutation is scoped by its kind line; only the HEAD
		// copy is mutated, so only the staleness comparison can fire.
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if atHead && path == platformobjects.UpstreamDefaultConfigPath &&
				strings.HasPrefix(string(body), "apiVersion: kubecontrolplane") &&
				strings.Contains(string(body), "kind: KubeControllerManagerConfig") {
				return mutatedKCMConfig
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("checkPlatformObjects: %v", err)
		}
		if res.state != stateDrifted || len(res.details) != 1 {
			t.Fatalf("state = %v details = %+v, want one drifted detail", res.state, res.details)
		}
		for _, want := range []string{platformobjects.KubeControllerManagerOperatorRepo, "extendedArguments", "a pin bump would pick it up"} {
			if !strings.Contains(res.details[0].text, want) {
				t.Errorf("the KCM staleness drift does not name %q: %s", want, res.details[0].text)
			}
		}
	})
	t.Run("staleness: upstream HEAD moved an SCC manifest", func(t *testing.T) {
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if atHead && strings.HasSuffix(path, "scc-privileged.yaml") {
				return append(body, '#', '\n')
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("checkPlatformObjects: %v", err)
		}
		if res.state != stateDrifted || len(res.details) != 1 {
			t.Fatalf("state = %v details = %+v, want one drifted detail", res.state, res.details)
		}
		for _, want := range []string{"privileged", "a pin bump would pick it up"} {
			if !strings.Contains(res.details[0].text, want) {
				t.Errorf("the SCC staleness drift does not name %q: %s", want, res.details[0].text)
			}
		}
	})
	t.Run("integrity: the last document's terminal newline is content, not a broken stream", func(t *testing.T) {
		// The boundary the assembly rule draws: only the FIRST
		// document's lost terminal newline breaks the stream (the
		// separator merges into its last line and the pair reports
		// unknown); the LAST document's newline is genuine content —
		// the pair still assembles, so a difference in it is drift,
		// and the drift claims are true: regeneration would rewrite
		// the asset without the newline, and a pin bump would pick
		// the changed bytes up.
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if strings.HasSuffix(path, "scc-privileged.yaml") {
				return bytes.TrimSuffix(body, []byte("\n"))
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("checkPlatformObjects: %v", err)
		}
		if res.state != stateDrifted || len(res.details) != 1 {
			t.Fatalf("state = %v details = %+v, want exactly the one integrity drift (both refs carry the mutation, so the staleness side matches)", res.state, res.details)
		}
		for _, want := range []string{"sccs.yaml", "make regenerate would rewrite it"} {
			if !strings.Contains(res.details[0].text, want) {
				t.Errorf("the last-document integrity drift does not name %q: %s", want, res.details[0].text)
			}
		}
	})
	t.Run("staleness: the last document's terminal newline at HEAD is content", func(t *testing.T) {
		// The staleness half of the same boundary: the HEAD pair
		// still assembles, so the changed last document is ordinary
		// staleness drift — never the unknown an un-assemblable HEAD
		// pair reports.
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if atHead && strings.HasSuffix(path, "scc-privileged.yaml") {
				return bytes.TrimSuffix(body, []byte("\n"))
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("checkPlatformObjects: %v", err)
		}
		if res.state != stateDrifted || len(res.details) != 1 {
			t.Fatalf("state = %v details = %+v, want exactly the one staleness drift (the pinned side is unmodified, so the integrity side matches)", res.state, res.details)
		}
		for _, want := range []string{"privileged", "a pin bump would pick it up"} {
			if !strings.Contains(res.details[0].text, want) {
				t.Errorf("the last-document staleness drift does not name %q: %s", want, res.details[0].text)
			}
		}
	})
}

// TestSCCsIntegrityComparesTheWholeStream pins the SCC integrity rule
// against the real committed asset and the recorded fixture bytes:
// the comparison is the writer's own validated assembly, whole-file,
// so a document prepended to the managed stream is drift — the suffix
// the old comparison read still matched — and the unchanged stream is
// not.
func TestSCCsIntegrityComparesTheWholeStream(t *testing.T) {
	pinned := pinnedSCCFixtures(t)
	pinnedAsset, err := platformobjects.AssembleSCCsAsset(pinned["restricted-v2"], pinned["privileged"])
	if err != nil {
		t.Fatalf("the recorded fixtures do not assemble: %v", err)
	}
	t.Run("a document prepended to the managed stream", func(t *testing.T) {
		prepended := "apiVersion: security.openshift.io/v1\nkind: SecurityContextConstraints\nmetadata:\n  name: extra\n---\n" +
			string(pinnedAsset)
		detail, differs := sccsIntegrityDetail(prepended, pinnedAsset)
		if !differs {
			t.Fatal("a prepended document was accepted, want integrity drift")
		}
		for _, want := range []string{"sccs.yaml", "make regenerate"} {
			if !strings.Contains(detail.text, want) {
				t.Errorf("the integrity drift does not name %q: %s", want, detail.text)
			}
		}
	})
	t.Run("the unchanged stream", func(t *testing.T) {
		if _, differs := sccsIntegrityDetail(assets.PlatformObjectsSCCs, pinnedAsset); differs {
			t.Fatal("the unchanged committed asset was flagged, want current")
		}
	})
}

// TestCheckPlatformObjectsUnknownOnOutage pins the outage rule: a
// fetch that fails after its bounded retries is unknown with the
// reason, never drift and never a failed run.
func TestCheckPlatformObjectsUnknownOnOutage(t *testing.T) {
	files := platformUpstreamFiles(t, nil)
	// Exhaust one pinned fetch's URL so the client exhausts its
	// retries against the missing canned response.
	missing := rawContentURL(platformobjects.KubeAPIServerOperatorRepo, platformobjects.KubeAPIServerOperatorCommit, platformobjects.UpstreamDefaultConfigPath)
	delete(files, missing)
	tr := &fakeTransport{files: files}
	c := platformTestClient(tr)
	res, err := checkPlatformObjects(context.Background(), c)
	if err != nil {
		t.Fatalf("an outage failed the run: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
	}
	if !strings.Contains(res.reason, "fetching the pinned upstream") {
		t.Errorf("the unknown reason does not name the failed fetch: %q", res.reason)
	}
}

// TestCheckPlatformObjectsUnknownOnRejectedBodies pins the
// rejected-input rule end to end: a 200 body that is not the bounded
// YAML the reader accepts, or not the manifest it claims to be, is an
// unknown result naming the refusal — never drift (an unparseable or
// misshapen payload is not a completed comparison), and never a failed
// run. The wrong-name SCC body is valid YAML and a real
// SecurityContextConstraints — only the identity gate catches it,
// which is exactly why the gate runs before the byte comparison.
func TestCheckPlatformObjectsUnknownOnRejectedBodies(t *testing.T) {
	t.Run("an oversized defaultconfig", func(t *testing.T) {
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if path == platformobjects.UpstreamDefaultConfigPath && !atHead {
				return bytes.Repeat([]byte("#"), 256<<10+1)
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("a rejected body failed the run: %v", err)
		}
		if res.state != stateUnknown {
			t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
		}
		if !strings.Contains(res.reason, "past the 262144-byte bound") {
			t.Errorf("the unknown reason does not name the bound: %q", res.reason)
		}
	})
	t.Run("an over-broad mapping at the size cap", func(t *testing.T) {
		// The availability shape, built to fail safely even unguarded:
		// an over-broad mapping of DISTINCT keys (an identical-key
		// body handed to an unguarded map decode would retain one
		// diagnostic per key pair and exhaust memory before any
		// assertion could fail), refused at the breadth bound — never
		// handed to the map decode whose duplicate check is quadratic.
		bomb := &bytes.Buffer{}
		for i := 0; i < 1030; i++ {
			fmt.Fprintf(bomb, "k%d: 1\n", i)
		}
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if path == platformobjects.UpstreamDefaultConfigPath && atHead {
				return bomb.Bytes()
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("a rejected body failed the run: %v", err)
		}
		if res.state != stateUnknown || !strings.Contains(res.reason, "more than 1024 keys") {
			t.Fatalf("state = %v reason = %q, want the breadth-bound unknown", res.state, res.reason)
		}
	})
	t.Run("a garbage body for the pinned SCC", func(t *testing.T) {
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if !atHead && strings.HasSuffix(path, "scc-restricted-v2.yaml") {
				return []byte("<html>an edge error page, served with status 200</html>\n")
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("a rejected body failed the run: %v", err)
		}
		if res.state != stateUnknown {
			t.Fatalf("state = %v, want unknown; a 200 error page is not a completed comparison (details %+v)", res.state, res.details)
		}
		for _, want := range []string{"restricted-v2", "make regenerate would refuse them the same way"} {
			if !strings.Contains(res.reason, want) {
				t.Errorf("the unknown reason does not name %q: %q", want, res.reason)
			}
		}
	})
	t.Run("a valid SCC with the wrong name at upstream HEAD", func(t *testing.T) {
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if atHead && strings.HasSuffix(path, "scc-privileged.yaml") {
				return bytes.Replace(body, []byte("name: privileged"), []byte("name: other"), 1)
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("a rejected body failed the run: %v", err)
		}
		if res.state != stateUnknown {
			t.Fatalf("state = %v, want unknown; a misidentified manifest is not a completed comparison (details %+v)", res.state, res.details)
		}
		for _, want := range []string{`named "other", want "privileged"`, "a pin bump would refuse them the same way"} {
			if !strings.Contains(res.reason, want) {
				t.Errorf("the unknown reason does not name %q: %q", want, res.reason)
			}
		}
	})
	t.Run("the pinned restricted-v2 manifest missing its terminal newline", func(t *testing.T) {
		// The review round's probe: the manifest alone passes the
		// identity gate, but the writer's assembly merges the
		// document separator into its last line and produces one
		// document instead of two — regeneration refuses it. The
		// checker must classify unknown, never drift: reporting
		// "make regenerate would rewrite it" here would claim
		// regeneration does something it would refuse to do.
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if strings.HasSuffix(path, "scc-restricted-v2.yaml") {
				return bytes.TrimSuffix(body, []byte("\n"))
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("a rejected body failed the run: %v", err)
		}
		if res.state != stateUnknown {
			t.Fatalf("state = %v, want unknown; the un-assemblable pair is not a completed comparison (details %+v)", res.state, res.details)
		}
		for _, want := range []string{"do not assemble", "make regenerate would refuse them the same way"} {
			if !strings.Contains(res.reason, want) {
				t.Errorf("the unknown reason does not name %q: %q", want, res.reason)
			}
		}
		if strings.Contains(res.reason, "would rewrite") {
			t.Errorf("the unknown reason claims regeneration would rewrite the asset: %q", res.reason)
		}
	})
	t.Run("the HEAD SCC manifests missing a terminal newline", func(t *testing.T) {
		// The staleness half of the same rule: a pin bump goes
		// through the same validated assembly, so a HEAD pair that
		// does not assemble is unknown too — never "a pin bump would
		// pick it up", which a bump would refuse to do. The first
		// document's terminal newline is what breaks the assembly
		// (the separator merges into its last line); the last
		// document's is only content, and stays ordinary drift.
		tr := &fakeTransport{files: platformUpstreamFiles(t, func(path string, atHead bool, body []byte) []byte {
			if atHead && strings.HasSuffix(path, "scc-restricted-v2.yaml") {
				return bytes.TrimSuffix(body, []byte("\n"))
			}
			return body
		})}
		c := platformTestClient(tr)
		res, err := checkPlatformObjects(context.Background(), c)
		if err != nil {
			t.Fatalf("a rejected body failed the run: %v", err)
		}
		if res.state != stateUnknown {
			t.Fatalf("state = %v, want unknown; an un-assemblable HEAD pair is not a completed comparison (details %+v)", res.state, res.details)
		}
		for _, want := range []string{"upstream HEAD do not assemble", "a pin bump would refuse them the same way"} {
			if !strings.Contains(res.reason, want) {
				t.Errorf("the unknown reason does not name %q: %q", want, res.reason)
			}
		}
		if strings.Contains(res.reason, "would pick it up") {
			t.Errorf("the unknown reason claims a pin bump would pick the content up: %q", res.reason)
		}
	})
}

// TestManagedSplicesMatchTheAssetMarkers pins the cross-source
// agreement: the managed splices this checker compares are exactly the
// BEGIN/END UPSTREAM marker pairs the committed objects.yaml carries,
// each naming its repo's pinned commit. A splice tools/regenerate
// grows without this checker, or a pin bump that leaves a marker
// behind, fails here instead of silently escaping the weekly check.
func TestManagedSplicesMatchTheAssetMarkers(t *testing.T) {
	marker := regexp.MustCompile(`(?m)^.*# BEGIN UPSTREAM: ([^@\s]+)@([0-9a-f]{40}) (\S+) \(([^)]+)\).*$`)
	matches := marker.FindAllStringSubmatch(assets.PlatformObjectsObjects, -1)
	if len(matches) != len(managedSplices) {
		t.Fatalf("the committed objects.yaml carries %d UPSTREAM markers, want the %d managed splices", len(matches), len(managedSplices))
	}
	seen := map[string]bool{}
	for _, m := range matches {
		repo, commit, path, field := m[1], m[2], m[3], m[4]
		want := fmt.Sprintf("%s (%s)", repo, field)
		seen[want] = true
		pinned, err := pinnedOperatorCommit(repo)
		if err != nil {
			t.Errorf("the marker for %s names repo %q, which the pins do not carry: %v", want, repo, err)
			continue
		}
		if commit != pinned {
			t.Errorf("the marker for %s names commit %s, want the pinned %s (make regenerate rewrites the marker with the pin)", want, commit, pinned)
		}
		if path != platformobjects.UpstreamDefaultConfigPath {
			t.Errorf("the marker for %s names path %q, want the pinned %q", want, path, platformobjects.UpstreamDefaultConfigPath)
		}
	}
	for _, s := range managedSplices {
		key := fmt.Sprintf("%s (%s)", s.repo, s.field)
		if !seen[key] {
			t.Errorf("the managed splice %s has no UPSTREAM marker in the committed objects.yaml", key)
		}
	}
}

// TestCommittedArgumentReadsTheRealAsset pins the committed-side
// extraction against the real asset: each managed field reads as the
// map of argument names to value lists the ConfigMap blob carries.
func TestCommittedArgumentReadsTheRealAsset(t *testing.T) {
	for _, s := range managedSplices {
		args, err := committedArgument(assets.PlatformObjectsObjects, s)
		if err != nil {
			t.Fatalf("committedArgument(%s/%s %s): %v", s.namespace, s.name, s.field, err)
		}
		if len(args) == 0 {
			t.Errorf("the %s field of %s/%s read as empty; the real asset carries arguments", s.field, s.namespace, s.name)
		}
	}
}
