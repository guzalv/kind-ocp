package main

import (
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
