package machineconfig

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/stackrox/kind-ocp/internal/payload"
)

// The render's contract, pinned hermetically: the committed sources
// are the pinned bytes, the committed asset is exactly what rendering
// the sources produces, and every refusal the render owns actually
// refuses. What these tests cannot check — that the committed sources
// are the bytes the pinned upstream commit serves, and that the
// upstream tags still resolve to the pinned digests — is the weekly
// pins-staleness job (tools/check-pins).

// TestSourcesMatchPinnedDigests pins every committed source against
// its recorded digest: a hand-edit or a bad re-fetch fails the build,
// not a create run.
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

// TestRequiredCRDsAreCRDSourcesRows pins the layer's CRD-prerequisite
// list against the openshift-api-crds layer's install table: every
// CRD the operator requires must be a row that layer installs, so the
// two tables cannot drift apart silently — a prerequisite the
// installer does not carry would fail here, not at the operator's
// rollout.
func TestRequiredCRDsAreCRDSourcesRows(t *testing.T) {
	installed := map[string]bool{}
	for _, source := range openshiftapicrds.CRDSources {
		installed[source.Name] = true
	}
	for _, name := range requiredCRDs {
		if !installed[name] {
			t.Errorf("the CRD prerequisite %s is not a row of the openshift-api-crds layer's CRDSources — the layer that installs CRDs and the layer that requires them have drifted apart", name)
		}
	}
}

// TestRenderReproducesCommittedAsset is the regeneration guarantee:
// rendering the committed sources with the pinned images reproduces
// the committed operator asset byte-identically. The committed asset
// is therefore exactly the deterministic render of the pinned
// upstream bytes — no drift between the three is possible without
// failing the build.
func TestRenderReproducesCommittedAsset(t *testing.T) {
	sources, err := sourceManifests()
	if err != nil {
		t.Fatalf("reading the committed sources: %v", err)
	}
	rendered, err := RenderOperatorAsset(sources, OperatorImage, KubeRbacProxyImage)
	if err != nil {
		t.Fatalf("rendering the committed sources: %v", err)
	}
	if string(rendered) != operatorAsset {
		t.Errorf("rendering the committed sources does not reproduce the committed %s byte-identically (%d rendered bytes, %d committed)", assetPath, len(rendered), len(operatorAsset))
	}
	decoded, err := decodeOperatorAsset()
	if err != nil {
		t.Fatalf("decoding the committed asset: %v", err)
	}
	if err := ValidateOperatorAsset(decoded); err != nil {
		t.Errorf("the committed asset failed its own validation: %v", err)
	}
}

// TestPinnedImagesAreDigestPinned pins the image pins' shape: exact
// digest references, never tags (§3.2 never-trust-a-tag).
func TestPinnedImagesAreDigestPinned(t *testing.T) {
	for name, ref := range map[string]string{
		"the operator image":              OperatorImage,
		"the kube-rbac-proxy image":       KubeRbacProxyImage,
		"the kube-rbac-proxy list digest": KubeRbacProxyImageListDigest,
	} {
		if !digestRefPattern.MatchString(ref) && !strings.HasPrefix(ref, "sha256:") {
			t.Errorf("%s %q is not an exact digest reference or a list digest", name, ref)
		}
	}
	if !digestRefPattern.MatchString(OperatorImage) {
		t.Errorf("the pinned operator image %q is not an exact digest reference", OperatorImage)
	}
	if !digestRefPattern.MatchString(KubeRbacProxyImage) {
		t.Errorf("the pinned kube-rbac-proxy image %q is not an exact digest reference", KubeRbacProxyImage)
	}
}

// TestRenderRefusesUndigestedPin proves the render refuses a
// non-digest pinned image: a tag-shaped bump of either pin fails
// here, not at a pod image pull.
func TestRenderRefusesUndigestedPin(t *testing.T) {
	sources, err := sourceManifests()
	if err != nil {
		t.Fatalf("reading the committed sources: %v", err)
	}
	for _, pin := range []string{
		"quay.io/openshift/origin-machine-config-operator:5.2",
		"quay.io/openshift/origin-machine-config-operator",
		"quay.io/openshift/origin-machine-config-operator@sha256:short",
	} {
		if _, err := RenderOperatorAsset(sources, pin, KubeRbacProxyImage); err == nil {
			t.Errorf("rendering with the non-digest operator pin %q succeeded, want refused", pin)
		}
		if _, err := RenderOperatorAsset(sources, OperatorImage, pin); err == nil {
			t.Errorf("rendering with the non-digest kube-rbac-proxy pin %q succeeded, want refused", pin)
		}
	}
}

// TestRenderRefusesChangedUpstreamAnchors proves the render refuses a
// source whose anchored rewrite target moved: each mutation below
// breaks exactly one anchor, and the render names it instead of
// silently rendering a half-rewritten manifest.
func TestRenderRefusesChangedUpstreamAnchors(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string][]byte)
	}{
		{
			name: "the Deployment's floating image ref appears once",
			mutate: func(s map[string][]byte) {
				s["0000_80_machine-config_04_deployment.yaml"] = replaceOnce(t,
					string(s["0000_80_machine-config_04_deployment.yaml"]),
					placeholder("machine-config-operator"), "quay.io/other/operator:v1")
			},
		},
		{
			name: "the Deployment's payload-version arg is gone",
			mutate: func(s map[string][]byte) {
				s["0000_80_machine-config_04_deployment.yaml"] = replaceOnce(t,
					string(s["0000_80_machine-config_04_deployment.yaml"]),
					"--payload-version=0.0.1-snapshot", "--payload-version=9.9.9")
			},
		},
		{
			name: "the images.json kube-rbac-proxy anchor is gone",
			mutate: func(s map[string][]byte) {
				s["0000_80_machine-config_02_images.configmap.yaml"] = replaceOnce(t,
					string(s["0000_80_machine-config_02_images.configmap.yaml"]),
					placeholder("kube-rbac-proxy"), "quay.io/other/proxy:v1")
			},
		},
		{
			name: "the os-image ConfigMap's releaseVersion anchor is gone",
			mutate: func(s map[string][]byte) {
				s["0000_80_machine-config_05_osimageurl.yaml"] = replaceOnce(t,
					string(s["0000_80_machine-config_05_osimageurl.yaml"]),
					"releaseVersion: 0.0.1-snapshot", "releaseVersion: 9.9.9")
			},
		},
		{
			name: "the ClusterOperator's status anchor is gone",
			mutate: func(s map[string][]byte) {
				s["0000_80_machine-config_06_clusteroperator.yaml"] = replaceOnce(t,
					string(s["0000_80_machine-config_06_clusteroperator.yaml"]),
					"status:\n  versions:", "status:\n  other:")
			},
		},
		{
			name: "the ClusterOperator's spec block is gone",
			mutate: func(s map[string][]byte) {
				s["0000_80_machine-config_06_clusteroperator.yaml"] = replaceOnce(t,
					string(s["0000_80_machine-config_06_clusteroperator.yaml"]),
					"spec: {}", "specOther: {}")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated, err := sourceManifests()
			if err != nil {
				t.Fatalf("re-reading the committed sources: %v", err)
			}
			tc.mutate(mutated)
			if _, err := RenderOperatorAsset(mutated, OperatorImage, KubeRbacProxyImage); err == nil {
				t.Fatalf("rendering the mutated sources succeeded, want refused")
			}
		})
	}
}

// replaceOnce replaces exactly one occurrence of old in s, failing
// the test when the anchor is absent — a mutation whose anchor
// already moved tests nothing.
func replaceOnce(t *testing.T, s, old, new string) []byte {
	t.Helper()
	if !strings.Contains(s, old) {
		t.Fatalf("the mutation anchor %q is not present", old)
	}
	i := strings.Index(s, old)
	return []byte(s[:i] + new + s[i+len(old):])
}

// TestRenderRefusesMissingAndExtraSources proves the render refuses
// a source set that does not match the render order exactly.
func TestRenderRefusesMissingAndExtraSources(t *testing.T) {
	sources, err := sourceManifests()
	if err != nil {
		t.Fatalf("reading the committed sources: %v", err)
	}
	missing := map[string][]byte{}
	for k, v := range sources {
		if k == "0000_80_machine-config_06_clusteroperator.yaml" {
			continue
		}
		missing[k] = v
	}
	if _, err := RenderOperatorAsset(missing, OperatorImage, KubeRbacProxyImage); err == nil {
		t.Errorf("rendering with a missing source succeeded, want refused")
	}
	extra := map[string][]byte{}
	for k, v := range sources {
		extra[k] = v
	}
	extra["0000_90_machine-config_00_servicemonitor.yaml"] = []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: extra\n")
	if _, err := RenderOperatorAsset(extra, OperatorImage, KubeRbacProxyImage); err == nil {
		t.Errorf("rendering with an extra source succeeded, want refused")
	}
}

// mutatedAsset decodes the committed asset and hands one decoded
// object to a mutation, for the validator's refusal tests: the
// belt-and-braces read must refuse a floated ref regardless of how
// the bytes came to be.
func mutatedAsset(t *testing.T, mutate func(objs []*unstructured.Unstructured)) []*unstructured.Unstructured {
	t.Helper()
	objs, err := decodeOperatorAsset()
	if err != nil {
		t.Fatalf("decoding the committed asset: %v", err)
	}
	mutate(objs)
	return objs
}

// TestApplyImageOverrides pins the override substitution: an override
// lands at exactly the render's anchored surfaces — the operator
// Deployment's container image and --operator-image arg, and the
// images.json's machineConfigOperator and kubeRbacProxy entries — the
// compiled pins leave the asset entirely, default settings leave it
// unchanged, and an asset whose occurrence counts drifted is refused
// rather than half-substituted.
func TestApplyImageOverrides(t *testing.T) {
	// containerOf returns the named Deployment's container maps, the
	// house pattern for reading a decoded pod template: apimachinery's
	// Nested* accessors take no array indices, so the slice is read
	// whole and indexed here.
	containersOf := func(obj *unstructured.Unstructured) []map[string]any {
		t.Helper()
		raw, _, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
		if err != nil {
			t.Fatalf("reading the %s Deployment's containers: %v", OperatorDeployment, err)
		}
		containers := make([]map[string]any, 0, len(raw))
		for _, c := range raw {
			container, ok := c.(map[string]any)
			if !ok {
				t.Fatalf("the %s Deployment's container is not an object", OperatorDeployment)
			}
			containers = append(containers, container)
		}
		return containers
	}
	deploymentImage := func(objs []*unstructured.Unstructured) (string, string) {
		t.Helper()
		for _, obj := range objs {
			if obj.GetKind() != "Deployment" || obj.GetName() != OperatorDeployment {
				continue
			}
			image, arg := "", ""
			for _, container := range containersOf(obj) {
				if name, _, _ := unstructured.NestedString(container, "name"); name != "machine-config-operator" {
					continue
				}
				image, _, _ = unstructured.NestedString(container, "image")
				args, _, _ := unstructured.NestedStringSlice(container, "args")
				for _, a := range args {
					if strings.HasPrefix(a, "--operator-image=") {
						arg = strings.TrimPrefix(a, "--operator-image=")
					}
				}
			}
			return image, arg
		}
		t.Fatal("the asset carries no operator Deployment")
		return "", ""
	}
	imagesJSON := func(objs []*unstructured.Unstructured) string {
		t.Helper()
		for _, obj := range objs {
			if obj.GetKind() == "ConfigMap" && obj.GetName() == imagesConfigMapName {
				raw, _, _ := unstructured.NestedString(obj.Object, "data", "images.json")
				return raw
			}
		}
		t.Fatal("the asset carries no images ConfigMap")
		return ""
	}

	t.Run("an override reaches every anchored surface", func(t *testing.T) {
		s := defaultSettings()
		s.Images.Operator, s.Images.KubeRbacProxy = operatorOverride, sidecarOverride
		objs := mutatedAsset(t, func(objs []*unstructured.Unstructured) {
			if err := applyImageOverrides(objs, s); err != nil {
				t.Fatalf("applyImageOverrides(override) = %v, want nil", err)
			}
		})
		if image, arg := deploymentImage(objs); image != operatorOverride || arg != operatorOverride {
			t.Errorf("the Deployment's image/arg = %q/%q, want the override %q on both", image, arg, operatorOverride)
		}
		raw := imagesJSON(objs)
		if !strings.Contains(raw, `"machineConfigOperator": "`+operatorOverride+`"`) {
			t.Errorf("the images.json's machineConfigOperator entry does not carry the override")
		}
		if !strings.Contains(raw, `"kubeRbacProxy": "`+sidecarOverride+`"`) {
			t.Errorf("the images.json's kubeRbacProxy entry does not carry the override")
		}
		if strings.Contains(raw, OperatorImage) || strings.Contains(raw, KubeRbacProxyImage) {
			t.Errorf("the images.json still carries a compiled pin — the substitution left a surface behind")
		}
	})

	t.Run("default settings leave the asset unchanged", func(t *testing.T) {
		want, err := decodeOperatorAsset()
		if err != nil {
			t.Fatalf("decoding the committed asset: %v", err)
		}
		objs := mutatedAsset(t, func(objs []*unstructured.Unstructured) {
			if err := applyImageOverrides(objs, defaultSettings()); err != nil {
				t.Fatalf("applyImageOverrides(default) = %v, want nil", err)
			}
		})
		if !reflect.DeepEqual(objs, want) {
			t.Error("the default path changed the decoded asset, want byte-identical substitution of equal values")
		}
	})

	t.Run("an asset whose anchors drifted is refused", func(t *testing.T) {
		s := defaultSettings()
		s.Images.Operator, s.Images.KubeRbacProxy = operatorOverride, sidecarOverride

		// The images.json's machineConfigOperator entry no longer at
		// the compiled pin: the anchored count misses, refused.
		driftedJSON := mutatedAsset(t, func(objs []*unstructured.Unstructured) {
			for _, obj := range objs {
				if obj.GetKind() != "ConfigMap" || obj.GetName() != imagesConfigMapName {
					continue
				}
				raw, _, _ := unstructured.NestedString(obj.Object, "data", "images.json")
				_ = unstructured.SetNestedField(obj.Object, strings.Replace(raw,
					`"machineConfigOperator": "`+OperatorImage+`"`,
					`"machineConfigOperator": "`+operatorOverride+`"`, 1), "data", "images.json")
			}
		})
		if err := applyImageOverrides(driftedJSON, s); err == nil {
			t.Error("the substitution accepted an images.json whose anchor count drifted, want refused")
		}

		// The --operator-image arg no longer at the compiled pin:
		// refused.
		driftedArg := mutatedAsset(t, func(objs []*unstructured.Unstructured) {
			for _, obj := range objs {
				if obj.GetKind() != "Deployment" || obj.GetName() != OperatorDeployment {
					continue
				}
				containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
				for _, c := range containers {
					container := c.(map[string]any)
					if name, _, _ := unstructured.NestedString(container, "name"); name != "machine-config-operator" {
						continue
					}
					args, _, _ := unstructured.NestedStringSlice(container, "args")
					for i, a := range args {
						if strings.HasPrefix(a, "--operator-image=") {
							args[i] = "--operator-image=" + operatorOverride
						}
					}
					_ = unstructured.SetNestedStringSlice(container, args, "args")
				}
				_ = unstructured.SetNestedSlice(obj.Object, containers, "spec", "template", "spec", "containers")
			}
		})
		if err := applyImageOverrides(driftedArg, s); err == nil {
			t.Error("the substitution accepted a drifted --operator-image arg, want refused")
		}

		// A missing surface: the substitution cannot know where the
		// override belongs, refused.
		decode := func(t *testing.T) []*unstructured.Unstructured {
			t.Helper()
			objs, err := decodeOperatorAsset()
			if err != nil {
				t.Fatalf("decoding the committed asset: %v", err)
			}
			return objs
		}
		drop := func(objs []*unstructured.Unstructured, name string) []*unstructured.Unstructured {
			out := make([]*unstructured.Unstructured, 0, len(objs))
			for _, obj := range objs {
				if obj.GetName() != name {
					out = append(out, obj)
				}
			}
			return out
		}
		for _, missing := range []string{OperatorDeployment, imagesConfigMapName} {
			if err := applyImageOverrides(drop(decode(t), missing), s); err == nil {
				t.Errorf("the substitution accepted an asset without the %s, want refused", missing)
			}
		}
	})
}

// TestValidateOperatorAssetRefusesTaggedRefs proves the
// belt-and-braces read refuses a floated ref in every field it
// advertises: the operator image downgraded to a tag, an unemptied
// on-prem image, a tagged init-container image, and a non-digest
// os-image field.
func TestValidateOperatorAssetRefusesTaggedRefs(t *testing.T) {
	deployment := func(objs []*unstructured.Unstructured) *unstructured.Unstructured {
		for _, obj := range objs {
			if obj.GetKind() == "Deployment" {
				return obj
			}
		}
		t.Fatal("the asset carries no Deployment")
		return nil
	}
	tagged := mutatedAsset(t, func(objs []*unstructured.Unstructured) {
		d := deployment(objs)
		containers, _, _ := unstructured.NestedSlice(d.Object, "spec", "template", "spec", "containers")
		containers[0].(map[string]any)["image"] = "quay.io/openshift/origin-machine-config-operator:5.2"
		_ = unstructured.SetNestedSlice(d.Object, containers, "spec", "template", "spec", "containers")
	})
	if err := ValidateOperatorAsset(tagged); err == nil {
		t.Errorf("the asset with a tagged operator image validated, want refused")
	}
	unemptied := mutatedAsset(t, func(objs []*unstructured.Unstructured) {
		for _, obj := range objs {
			if obj.GetKind() == "ConfigMap" && obj.GetName() == "machine-config-operator-images" {
				raw, _, _ := unstructured.NestedString(obj.Object, "data", "images.json")
				_ = unstructured.SetNestedField(obj.Object, strings.Replace(raw, `"infraImage": ""`, `"infraImage": "quay.io/openshift/origin-pod:5.2"`, 1), "data", "images.json")
			}
		}
	})
	if err := ValidateOperatorAsset(unemptied); err == nil {
		t.Errorf("the asset with a tagged on-prem image validated, want refused")
	}
	taggedInit := mutatedAsset(t, func(objs []*unstructured.Unstructured) {
		d := deployment(objs)
		_ = unstructured.SetNestedField(d.Object, []any{
			map[string]any{"name": "init", "image": "quay.io/openshift/origin-machine-config-operator:5.2"},
		}, "spec", "template", "spec", "initContainers")
	})
	if err := ValidateOperatorAsset(taggedInit); err == nil {
		t.Errorf("the asset with a tagged init-container image validated, want refused")
	}
	osImage := mutatedAsset(t, func(objs []*unstructured.Unstructured) {
		for _, obj := range objs {
			if obj.GetKind() == "ConfigMap" && obj.GetName() == "machine-config-osimageurl" {
				_ = unstructured.SetNestedField(obj.Object, "quay.io/openshift/rhel-coreos:5.2", "data", "baseOSContainerImage")
			}
		}
	})
	if err := ValidateOperatorAsset(osImage); err == nil {
		t.Errorf("the asset with a non-digest os-image field validated, want refused")
	}
	emptyOSImage := mutatedAsset(t, func(objs []*unstructured.Unstructured) {
		for _, obj := range objs {
			if obj.GetKind() == "ConfigMap" && obj.GetName() == "machine-config-osimageurl" {
				_ = unstructured.SetNestedField(obj.Object, "", "data", "osImageURL")
			}
		}
	})
	if err := ValidateOperatorAsset(emptyOSImage); err != nil {
		t.Errorf("the asset with an emptied os-image field failed validation (%v), want accepted — the empty value is the render's own output", err)
	}
}

// TestFeatureGateStatusRegistersQueriedGates pins the FeatureGate
// entry's coverage: every feature gate the pinned commit's operator,
// controller, and daemon query is registered exactly once, in either
// the enabled or the disabled list. The queried set below is read
// from the pinned commit's source (every Enabled(features.…) call in
// pkg/ and cmd/); library-go's accessor panics on an unregistered
// name, so a dropped gate crashes the operator at its first query.
// The entry is internal/payload's one shared builder — this test is
// this layer's half of the contract (the service-ca layer's test
// pins its own operator's two gates against the same entry).
func TestFeatureGateStatusRegistersQueriedGates(t *testing.T) {
	queried := []string{
		"AdditionalStorageConfig",
		"BootImageSkewEnforcement",
		"ConfigurablePKI",
		"CRIOCredentialProviderConfig",
		"ImageModeStatusReporting",
		"IrreconcilableMachineConfig",
		"ManagedBootImagesCPMS",
		"NoRegistryClusterInstall",
		"OSStreams",
		"SigstoreImageVerification",
	}
	status := payload.FeatureGateStatus()
	entries, found, err := unstructured.NestedSlice(status.Object, "status", "featureGates")
	if err != nil || !found || len(entries) != 1 {
		t.Fatalf("the FeatureGate status does not carry exactly one entry")
	}
	entry, ok := entries[0].(map[string]any)
	if !ok {
		t.Fatalf("the FeatureGate status entry is not an object")
	}
	if entry["version"] != PayloadVersion {
		t.Errorf("the FeatureGate entry's version is %v, want the payload version %s", entry["version"], PayloadVersion)
	}
	count := func(list string) map[string]int {
		out := map[string]int{}
		items, _, _ := unstructured.NestedSlice(entry, list)
		for _, i := range items {
			gate, ok := i.(map[string]any)
			if !ok {
				t.Fatalf("the %s list carries a non-object entry", list)
			}
			out[gate["name"].(string)]++
		}
		return out
	}
	enabled, disabled := count("enabled"), count("disabled")
	for _, gate := range queried {
		n := enabled[gate] + disabled[gate]
		if n != 1 {
			t.Errorf("the queried gate %s is registered %d times (enabled=%d disabled=%d), want exactly once", gate, n, enabled[gate], disabled[gate])
		}
	}
	if len(enabled)+len(disabled) != len(queried)+1 {
		t.Errorf("the entry registers %d gates, want the payload-wide %d (the MCO's %d plus the service-ca operator's ShortCertRotation — its other one overlaps)", len(enabled)+len(disabled), len(queried)+1, len(queried))
	}
}

// TestPreconditionObjectsAreWellFormed decodes the layer's authored
// precondition objects and pins their shapes: the Network carries
// the service CIDR, the DNS its base domain, the Scheduler its
// single-node truth, the Image its singular kind — the shapes the
// operator's assembly requires.
func TestPreconditionObjectsAreWellFormed(t *testing.T) {
	network := networkObject()
	if network.GetName() != "cluster" || network.GetKind() != "Network" {
		t.Errorf("the Network precondition is %s %s", network.GetKind(), network.GetName())
	}
	serviceNetwork, found, err := unstructured.NestedSlice(network.Object, "spec", "serviceNetwork")
	if err != nil || !found || len(serviceNetwork) != 1 || serviceNetwork[0] != "10.96.0.0/12" {
		t.Errorf("the Network precondition's serviceNetwork is %v, want [10.96.0.0/12]", serviceNetwork)
	}
	dns := dnsObject()
	if dns.GetName() != "cluster" || dns.GetKind() != "DNS" {
		t.Errorf("the DNS precondition is %s %s", dns.GetKind(), dns.GetName())
	}
	scheduler := schedulerObject()
	if scheduler.GetName() != "cluster" || scheduler.GetKind() != "Scheduler" {
		t.Errorf("the Scheduler precondition is %s %s", scheduler.GetKind(), scheduler.GetName())
	}
	schedulable, found, err := unstructured.NestedBool(scheduler.Object, "spec", "mastersSchedulable")
	if err != nil || !found || !schedulable {
		t.Errorf("the Scheduler precondition's mastersSchedulable is %v, want true (the single-node substrate's own truth)", schedulable)
	}
	image := imagesObject()
	if image.GetName() != "cluster" || image.GetKind() != "Image" {
		t.Errorf("the Image precondition is %s %s (the kind is the CRD's singular name)", image.GetKind(), image.GetName())
	}
}

// TestProvenanceProblem pins the one comparison the layer makes of a
// rendered MachineConfig wherever it reads one: the
// generated-by-controller-version annotation must name exactly the
// pinned operator commit — nonempty is not enough, which is what a
// provenance claim means. Under an images.operator override the
// refusal also names the override and the same-build requirement.
func TestProvenanceProblem(t *testing.T) {
	mc := func(version string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "machineconfiguration.openshift.io/v1",
			"kind":       "MachineConfig",
			"metadata":   map[string]any{"name": "rendered-master-deadbeef"},
		}}
		if version != "" {
			obj.SetAnnotations(map[string]string{controllerVersionAnnotation: version})
		}
		return obj
	}
	if why := provenanceProblem(mc(OperatorCommit), defaultSettings()); why != "" {
		t.Errorf("the rendered config generated by the pinned commit reported %q, want accepted", why)
	}
	for _, version := range []string{"", "0000000000000000000000000000000000000000"} {
		if why := provenanceProblem(mc(version), defaultSettings()); why == "" {
			t.Errorf("the rendered config generated by controller version %q was accepted, want refused", version)
		} else if !strings.Contains(why, OperatorCommit) {
			t.Errorf("the refusal does not name the pinned commit: %s", why)
		} else if strings.Contains(why, "images.operator") {
			t.Errorf("the refusal under default settings names an images.operator override that is not configured: %s", why)
		}
	}
	// A mirror's build of the pinned commit passes under the override;
	// any other build's render is refused naming the override, the
	// same-build requirement, and both commits.
	s := defaultSettings()
	s.Images.Operator = operatorOverride
	if why := provenanceProblem(mc(OperatorCommit), s); why != "" {
		t.Errorf("the rendered config generated by the pinned commit under an operator override reported %q, want accepted (a mirror's build)", why)
	}
	why := provenanceProblem(mc("0000000000000000000000000000000000000000"), s)
	if why == "" {
		t.Fatal("the rendered config generated by another commit under an operator override was accepted, want refused")
	}
	for _, want := range []string{"images.operator", operatorOverride, OperatorCommit} {
		if !strings.Contains(why, want) {
			t.Errorf("the provenance refusal under an operator override does not name %q: %s", want, why)
		}
	}
}
