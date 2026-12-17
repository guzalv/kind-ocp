package olm

import (
	"slices"
	"strings"
	"testing"
)

// RegistryImages feeds create's digest preflight: the operator image
// the release's Deployments actually pull — the compiled mirror for
// the default release. The configmap-registry image never enters the
// probe set: no built-in target creates a ConfigMap-based
// CatalogSource, so a create never pulls it (the staleness gate still
// resolves the pin).
func TestRegistryImagesCarryTheDeployedOperatorImage(t *testing.T) {
	refs, err := Layer{}.RegistryImages(envWithSettings(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{DefaultOperatorImage}) {
		t.Errorf("RegistryImages = %v, want the compiled operator pin %q", refs, DefaultOperatorImage)
	}

	// A configmap-registry override is not a probe target: the probe
	// set stays the operator image alone.
	const mirror = "quay.io/example/mirror-configmap-registry@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	refs, err = Layer{}.RegistryImages(envWithSettings(t, "olm:\n  configmapRegistryImage: "+mirror+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(refs, []string{DefaultOperatorImage}) {
		t.Errorf("RegistryImages = %v, want the operator pin alone (the configmap-registry override is never pulled)", refs)
	}
	if slices.Contains(refs, mirror) {
		t.Errorf("RegistryImages carries the configmap-registry override %q, which create never pulls", mirror)
	}
}

// An overridden release's probe set is its own verified bytes: the
// release's olm.yaml is fetched, verified against the settings'
// reviewed digest, and its Deployment images read out — so a dead
// operator digest in the selected release is refused before rollout,
// not 15 minutes into it. The fixture mirrors the release layout:
// three Deployments sharing one image (deduplicated), an
// initContainer image, a floating tag (skipped — not a pin), the
// catalog-operator's --configmapServerImage arg (never an image
// field; Apply pins it from the setting), and the CatalogSource Apply
// drops (not a Deployment).
func TestRegistryImagesCarryAnOverriddenReleaseDeploymentImages(t *testing.T) {
	sharedImage := "quay.io/operator-framework/olm:v0.47.0@sha256:" + strings.Repeat("a", 64)
	initImage := "quay.io/operator-framework/olm-init@sha256:" + strings.Repeat("b", 64)
	olmBody := strings.Join([]string{
		"apiVersion: v1",
		"kind: Namespace",
		"metadata:",
		"  name: olm",
		"---",
		"apiVersion: apps/v1",
		"kind: Deployment",
		"metadata:",
		"  name: olm-operator",
		"  namespace: olm",
		"spec:",
		"  template:",
		"    spec:",
		"      containers:",
		"        - name: olm-operator",
		"          image: " + sharedImage,
		"      initContainers:",
		"        - name: kopf",
		"          image: " + initImage,
		"---",
		"apiVersion: apps/v1",
		"kind: Deployment",
		"metadata:",
		"  name: catalog-operator",
		"  namespace: olm",
		"spec:",
		"  template:",
		"    spec:",
		"      containers:",
		"        - name: catalog-operator",
		"          image: " + sharedImage,
		"          args:",
		"            - --configmapServerImage=quay.io/operator-framework/configmap-operator-registry:v1.73.0",
		"        - name: floating",
		"          image: operatorhubio/catalog:latest",
		"---",
		"apiVersion: apps/v1",
		"kind: Deployment",
		"metadata:",
		"  name: packageserver",
		"  namespace: olm",
		"spec:",
		"  template:",
		"    spec:",
		"      containers:",
		"        - name: packageserver",
		"          image: " + sharedImage,
		"---",
		"apiVersion: operators.coreos.com/v1alpha1",
		"kind: CatalogSource",
		"metadata:",
		"  name: operatorhubio-catalog",
		"spec:",
		"  image: operatorhubio/catalog:latest",
		"",
	}, "\n")
	tr := &fileTransport{bodies: map[string]string{olmManifest: olmBody}}
	s := overrideSettings(sha256Hex([]byte("crd bytes unused here")), sha256Hex([]byte(olmBody)))
	refs, err := overrideReleaseImages(nil, tr, s)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{sharedImage, initImage}
	if !slices.Equal(refs, want) {
		t.Errorf("the override's probe set = %v, want the manifest's Deployment images %v (deduplicated; the floating tag, the configmap-registry arg, and the CatalogSource excluded)", refs, want)
	}
	// Only olm.yaml is fetched: the images live there, and a crds.yaml
	// fetch would double the preflight's release reads for nothing.
	if !slices.Equal(tr.requests, []string{
		"https://github.com/operator-framework/operator-lifecycle-manager/releases/download/v0.47.0/olm.yaml",
	}) {
		t.Errorf("requests = %v, want the release's olm.yaml alone", tr.requests)
	}
}

// A preflight that cannot read the selected release holds no verdict:
// the fetch failure is advisory (no probe targets, no refusal — Apply
// refetches with its own bounds), while a digest mismatch of fetched
// bytes is a deterministic settings mistake and refuses.
func TestOverrideReleaseImagesFetchFailureIsAdvisoryAndMismatchRefuses(t *testing.T) {
	// A permanent 404 from the release host: one attempt, then skip.
	tr := &flakyTransport{answers: map[string][]cannedAnswer{}}
	s := overrideSettings(strings.Repeat("c", 64), strings.Repeat("d", 64))
	refs, err := overrideReleaseImages(nil, tr, s)
	if err != nil {
		t.Fatalf("an unreadable release refused the create: %v", err)
	}
	if len(refs) != 0 {
		t.Errorf("the unreadable release contributed probe targets %v, want none", refs)
	}

	// Fetched bytes that fail the reviewed digest: the settings are
	// wrong, and the preflight refuses before anything is provisioned.
	body := "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: olm\n"
	ok := &fileTransport{bodies: map[string]string{olmManifest: body}}
	_, err = overrideReleaseImages(nil, ok, overrideSettings(strings.Repeat("c", 64), sha256Hex([]byte("different bytes"))))
	if err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("overrideReleaseImages(unreviewed bytes) = %v, want a digest mismatch refusal", err)
	}
}
