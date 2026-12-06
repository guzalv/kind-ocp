package mco

import (
	"strings"
	"testing"
)

// The render's contract, pinned hermetically: the committed sources
// and CRDs are the pinned bytes, the committed asset is exactly what
// rendering the sources produces, and every refusal the render owns
// actually refuses. What these tests cannot check — that the
// committed sources are the bytes the pinned upstream commit serves —
// is the pins-staleness job, wired in the layer increment.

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

// TestCRDsMatchPinnedDigests pins the committed CRD bytes.
func TestCRDsMatchPinnedDigests(t *testing.T) {
	crds, err := crdManifests()
	if err != nil {
		t.Fatalf("reading the committed CRDs: %v", err)
	}
	if len(crds) != len(CRDDigests) {
		t.Errorf("the CRD directory carries %d files, the pin table %d — the two have drifted apart", len(crds), len(CRDDigests))
	}
	for name, want := range CRDDigests {
		got, ok := crds[name]
		if !ok {
			t.Errorf("the pin table records no %s CRD", name)
			continue
		}
		if digest := sha256Hex(got); digest != want {
			t.Errorf("the committed %s CRD carries sha256:%s, want the pinned sha256:%s", name, digest, want)
		}
	}
	for name := range crds {
		if _, ok := CRDDigests[name]; !ok {
			t.Errorf("the %s CRD file carries no pin-table entry", name)
		}
	}
	if len(crdOrder) != len(CRDDigests) {
		t.Errorf("the CRD apply order carries %d names, the pin table %d — the two have drifted apart", len(crdOrder), len(CRDDigests))
	}
	for _, name := range crdOrder {
		if _, ok := crds[name]; !ok {
			t.Errorf("the CRD apply order names %s, but no committed CRD carries that name", name)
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
	if err := ValidateOperatorAsset(rendered); err != nil {
		t.Errorf("the rendered asset failed its own validation: %v", err)
	}
}

// TestPinnedImagesAreDigestPinned pins the image pins' shape: exact
// digest references, never tags (§3.2 never-trust-a-tag).
func TestPinnedImagesAreDigestPinned(t *testing.T) {
	for name, ref := range map[string]string{
		"the operator image":              OperatorImage,
		"the kube-rbac-proxy image":       KubeRbacProxyImage,
		"the operator list digest":        OperatorImageListDigest,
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

// TestValidateOperatorAssetRefusesTaggedRefs proves the belt-and-braces
// read refuses a floated ref regardless of how the bytes came to be:
// the committed asset with its operator image downgraded to a tag
// fails validation, and so does one with an unemptied on-prem image.
func TestValidateOperatorAssetRefusesTaggedRefs(t *testing.T) {
	tagged := strings.ReplaceAll(operatorAsset, OperatorImage, "quay.io/openshift/origin-machine-config-operator:5.2")
	if err := ValidateOperatorAsset([]byte(tagged)); err == nil {
		t.Errorf("the asset with a tagged operator image validated, want refused")
	}
	unemptied := strings.Replace(operatorAsset, `"infraImage": ""`, `"infraImage": "quay.io/openshift/origin-pod:5.2"`, 1)
	if err := ValidateOperatorAsset([]byte(unemptied)); err == nil {
		t.Errorf("the asset with a tagged on-prem image validated, want refused")
	}
}

// TestFeatureGateStatusRegistersQueriedGates pins the FeatureGate
// entry's coverage: every feature gate the pinned commit's operator,
// controller, and daemon query is registered exactly once, in either
// the enabled or the disabled list. The queried set below is read
// from the pinned commit's source (every Enabled(features.…) call in
// pkg/ and cmd/); library-go's accessor panics on an unregistered
// name, so a dropped gate crashes the operator at its first query.
func TestFeatureGateStatusRegistersQueriedGates(t *testing.T) {
	queried := []string{
		"AdditionalStorageConfig",
		"BGPBasedVIPManagement",
		"ClusterAPIMachineManagement",
		"ConfigurablePKI",
		"CRIOCredentialProviderConfig",
		"GomaxprocsInjection",
		"ImageModeStatusReporting",
		"IrreconcilableMachineConfig",
		"MachineAPIMigration",
		"ManagedBootImagesAWSCAPI",
		"ManagedBootImagesCPMS",
		"OSStreams",
		"TLSGroupPreferences",
		"UnifiedClusterManagedDNSAndLB",
	}
	status := featureGateStatus()
	entries, found := nestedSlice(status.Object, "status", "featureGates")
	if !found || len(entries) != 1 {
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
		items, _ := nestedSlice(entry, list)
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
	if len(enabled)+len(disabled) != len(queried) {
		t.Errorf("the entry registers %d gates, want exactly the %d queried", len(enabled)+len(disabled), len(queried))
	}
}

// nestedSlice reads one nested []any from a map[string]any in tests.
func nestedSlice(obj map[string]any, fields ...string) ([]any, bool) {
	var cur any = obj
	for _, f := range fields {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[f]
		if !ok {
			return nil, false
		}
	}
	s, ok := cur.([]any)
	return s, ok
}

// TestPreconditionObjectsAreWellFormed decodes the proof's authored
// precondition objects and pins their shapes: the Network carries the
// service CIDR, the DNS its base domain, the custom pool both its
// selectors — the shapes the operator's assembly and the upstream
// admission policy require.
func TestPreconditionObjectsAreWellFormed(t *testing.T) {
	network := networkObject()
	if network.GetName() != "cluster" || network.GetKind() != "Network" {
		t.Errorf("the Network precondition is %s %s", network.GetKind(), network.GetName())
	}
	cidr, found := unstructuredNestedString(network.Object, "spec", "serviceNetwork", "0")
	if !found || cidr != "10.96.0.0/12" {
		t.Errorf("the Network precondition's serviceNetwork is %q, want 10.96.0.0/12", cidr)
	}
	dns := dnsObject()
	if dns.GetName() != "cluster" || dns.GetKind() != "DNS" {
		t.Errorf("the DNS precondition is %s %s", dns.GetKind(), dns.GetName())
	}
	custom := customPool()
	if custom.GetName() != CustomPool || custom.GetKind() != "MachineConfigPool" {
		t.Errorf("the custom pool is %s %s", custom.GetKind(), custom.GetName())
	}
	role, found := unstructuredNestedString(custom.Object, "spec", "machineConfigSelector", "matchLabels", "machineconfiguration.openshift.io/role")
	if !found || role != "worker" {
		t.Errorf("the custom pool's machineConfigSelector role is %q, want worker (the upstream admission policy requires worker inheritance)", role)
	}
	label, found := unstructuredNestedString(custom.Object, "spec", "nodeSelector", "matchLabels", CustomPoolNodeLabel)
	if !found || label != "" {
		t.Errorf("the custom pool's nodeSelector does not select the proof's role label at the empty value")
	}
}

// unstructuredNestedString reads one nested string from a
// map[string]any in tests, indexing slices by their numeric field
// names.
func unstructuredNestedString(obj map[string]any, fields ...string) (string, bool) {
	var cur any = obj
	for _, f := range fields {
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[f]
			if !ok {
				return "", false
			}
			cur = v
		case []any:
			idx, ok := 0, false
			for _, c := range f {
				if c < '0' || c > '9' {
					ok = false
					break
				}
				ok = true
			}
			if !ok {
				return "", false
			}
			if idx >= len(node) {
				return "", false
			}
			cur = node[idx]
		default:
			return "", false
		}
	}
	s, ok := cur.(string)
	return s, ok
}
