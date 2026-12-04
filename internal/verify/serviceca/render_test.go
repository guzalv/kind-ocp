package serviceca

import (
	"strings"
	"testing"
)

// The render's contract, pinned hermetically: the committed sources
// are the pinned bytes, the committed asset is exactly what rendering
// them produces, and every refusal the render owns actually refuses.
// What these tests cannot check — that the committed sources are the
// bytes the pinned upstream commit serves — is the pins-staleness
// job, wired in the layer increment.

// TestSourcesMatchPinnedDigests pins every committed source against
// its recorded digest: a hand-edit or a bad re-fetch fails the build,
// not a proof run.
func TestSourcesMatchPinnedDigests(t *testing.T) {
	sources, err := sourceManifests()
	if err != nil {
		t.Fatalf("reading the committed sources: %v", err)
	}
	if len(sources) != len(SourceDigests) {
		t.Errorf("the sources directory carries %d files, the pin table %d — the two have drifted apart", len(sources), len(SourceDigests))
	}
	for name, want := range SourceDigests {
		got, ok := sources[name]
		if !ok {
			t.Errorf("the pin table records no %s source file", name)
			continue
		}
		if digest := sha256Hex(got); digest != want {
			t.Errorf("the %s source carries sha256:%s, want the pinned sha256:%s", name, digest, want)
		}
	}
	for name := range sources {
		if _, ok := SourceDigests[name]; !ok {
			t.Errorf("the %s source file carries no pin-table entry", name)
		}
	}
}

// TestServiceCASCRDMatchesPinnedDigest pins the committed CRD bytes.
func TestServiceCASCRDMatchesPinnedDigest(t *testing.T) {
	if got := sha256Hex([]byte(servicecasCRD)); got != ServiceCASCRDDigest {
		t.Errorf("the committed servicecas CRD carries sha256:%s, want the pinned sha256:%s", got, ServiceCASCRDDigest)
	}
}

// TestRenderReproducesCommittedAsset is the regeneration guarantee:
// rendering the committed sources with the pinned image reproduces
// the committed operator asset byte-identically. The committed asset
// is therefore exactly the deterministic render of the pinned
// upstream bytes — no drift between the three is possible without
// failing the build.
func TestRenderReproducesCommittedAsset(t *testing.T) {
	sources, err := sourceManifests()
	if err != nil {
		t.Fatalf("reading the committed sources: %v", err)
	}
	rendered, err := RenderOperatorAsset(sources, OperatorImage)
	if err != nil {
		t.Fatalf("rendering the committed sources: %v", err)
	}
	if string(rendered) != operatorAsset {
		t.Errorf("rendering the committed sources does not reproduce the committed %s byte-identically (%d rendered bytes, %d committed)", assetPath, len(rendered), len(operatorAsset))
	}
	if err := ValidateOperatorAsset(rendered); err != nil {
		t.Errorf("the rendered asset failed its own validation: %v", err)
	}
}

// TestOperatorImageIsDigestPinned pins the image pin's shape: an
// exact digest reference, never a tag (§3.2 never-trust-a-tag).
func TestOperatorImageIsDigestPinned(t *testing.T) {
	if !digestRefPattern.MatchString(OperatorImage) {
		t.Errorf("the pinned operator image %q is not an exact digest reference", OperatorImage)
	}
}

// TestRenderRefusesUndigestedPin proves the render refuses a
// non-digest pinned image: a tag-shaped bump of OperatorImage fails
// here, not at a pod image pull.
func TestRenderRefusesUndigestedPin(t *testing.T) {
	sources, err := sourceManifests()
	if err != nil {
		t.Fatalf("reading the committed sources: %v", err)
	}
	for _, pin := range []string{
		"quay.io/openshift/origin-service-ca-operator:v4.0",
		"quay.io/openshift/origin-service-ca-operator",
		"quay.io/openshift/origin-service-ca-operator@sha256:short",
	} {
		if _, err := RenderOperatorAsset(sources, pin); err == nil {
			t.Errorf("rendering with the non-digest pin %q succeeded, want refused", pin)
		}
	}
}

// TestRenderRefusesChangedUpstreamRefs proves the render refuses a
// Deployment whose floating refs do not appear exactly twice: an
// upstream change to the image wiring fails the build instead of
// silently leaving a ref floating.
func TestRenderRefusesChangedUpstreamRefs(t *testing.T) {
	sources, err := sourceManifests()
	if err != nil {
		t.Fatalf("reading the committed sources: %v", err)
	}
	deploy := string(sources[deploymentSource])

	// A different floating tag: zero matches, refused.
	changed := map[string][]byte{}
	for name, b := range sources {
		changed[name] = b
	}
	changed[deploymentSource] = []byte(strings.ReplaceAll(deploy, UpstreamFloatingImage, "quay.io/openshift/origin-service-ca-operator:v4.1"))
	if _, err := RenderOperatorAsset(changed, OperatorImage); err == nil {
		t.Error("rendering a Deployment whose floating ref changed to v4.1 succeeded, want refused")
	}

	// A third occurrence: three matches, refused.
	changed[deploymentSource] = []byte(deploy + "  image: " + UpstreamFloatingImage + "\n")
	if _, err := RenderOperatorAsset(changed, OperatorImage); err == nil {
		t.Error("rendering a Deployment with three floating refs succeeded, want refused")
	}
}

// TestRenderRefusesClusterOperatorWithSpec proves the empty-spec
// splice refuses a source that already carries one: a double spec
// would be invalid YAML, so the render demands the spec-less upstream
// shape it knows how to splice.
func TestRenderRefusesClusterOperatorWithSpec(t *testing.T) {
	sources, err := sourceManifests()
	if err != nil {
		t.Fatalf("reading the committed sources: %v", err)
	}
	changed := map[string][]byte{}
	for name, b := range sources {
		changed[name] = b
	}
	src := string(sources[clusterOperatorSource])
	changed[clusterOperatorSource] = []byte("spec: {}\n" + src)
	if _, err := RenderOperatorAsset(changed, OperatorImage); err == nil {
		t.Error("rendering a ClusterOperator source that already carries a spec succeeded, want refused")
	}
	broken := map[string][]byte{}
	for name, b := range sources {
		broken[name] = b
	}
	broken[clusterOperatorSource] = []byte(replaceOnce(t, src, clusterOperatorSpecAnchor, "\nstatus:\n  conditions:"))
	if _, err := RenderOperatorAsset(broken, OperatorImage); err == nil {
		t.Error("rendering a ClusterOperator source whose status anchor moved succeeded, want refused")
	}
}

// replaceOnce is strings.Replace for test inputs, failing the test on
// a pattern that does not match (a mutation that never bites proves
// nothing).
func replaceOnce(t *testing.T, s, old, new string) string {
	t.Helper()
	if !strings.Contains(s, old) {
		t.Fatalf("the mutation anchor %q does not appear in the input", old)
	}
	return strings.Replace(s, old, new, 1)
}

// TestRenderRefusesMissingAndExtraSources proves the render refuses a
// source set that has drifted from the render order in either
// direction.
func TestRenderRefusesMissingAndExtraSources(t *testing.T) {
	sources, err := sourceManifests()
	if err != nil {
		t.Fatalf("reading the committed sources: %v", err)
	}
	dropped := map[string][]byte{}
	for name, b := range sources {
		if name != deploymentSource {
			dropped[name] = b
		}
	}
	if _, err := RenderOperatorAsset(dropped, OperatorImage); err == nil {
		t.Error("rendering without the Deployment source succeeded, want refused")
	}
	extra := map[string][]byte{}
	for name, b := range sources {
		extra[name] = b
	}
	extra["99_extra.yaml"] = []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: extra\n")
	if _, err := RenderOperatorAsset(extra, OperatorImage); err == nil {
		t.Error("rendering with a source outside the render order succeeded, want refused")
	}
}

// TestValidateOperatorAssetRefusesTaggedRefs proves the belt-and-braces
// read refuses non-digest image references regardless of how the bytes
// came to be: the container image and the CONTROLLER_IMAGE env are
// both gated, on the decoded object.
func TestValidateOperatorAssetRefusesTaggedRefs(t *testing.T) {
	tagged := strings.ReplaceAll(operatorAsset, OperatorImage, "quay.io/openshift/origin-service-ca-operator:v4.0")
	if err := ValidateOperatorAsset([]byte(tagged)); err == nil {
		t.Error("validating an asset whose image refs carry a tag succeeded, want refused")
	}

	// One ref pinned, one floating: still refused.
	oneFloating := strings.Replace(operatorAsset, "          value: "+OperatorImage, "          value: quay.io/openshift/origin-service-ca-operator:v4.0", 1)
	if err := ValidateOperatorAsset([]byte(oneFloating)); err == nil {
		t.Error("validating an asset whose CONTROLLER_IMAGE env carries a tag succeeded, want refused")
	}

	// A dropped object changes the sequence: refused.
	dropped := strings.Replace(operatorAsset, "---\napiVersion: operator.openshift.io/v1\nkind: ServiceCA\nmetadata:\n  name: cluster\n  annotations:", "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: not-the-cr\n  annotations:", 1)
	if err := ValidateOperatorAsset([]byte(dropped)); err == nil {
		t.Error("validating an asset whose object sequence changed succeeded, want refused")
	}
}
