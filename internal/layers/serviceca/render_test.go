package serviceca

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
)

// The render's contract, pinned hermetically: the committed sources
// are the pinned bytes, the committed asset is exactly what rendering
// them produces, and every refusal the render owns actually refuses.
// What these tests cannot check — that the pinned commit's upstream
// bytes are the committed sources and that the release branch moved —
// is the pins-staleness job's service-ca entry (tools/check-pins).

// settingsFor decodes one layers-settings mapping for an Env.
func settingsFor(t *testing.T, settingsYAML string) map[string]yaml.Node {
	t.Helper()
	var m map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(settingsYAML), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// operatorOverride is a shape-valid override digest for the tests: a
// real 64-hex digest on an example repository, different from the
// compiled pin.
var operatorOverride = "quay.io/example/sco@sha256:" + strings.Repeat("0a", 32)

// TestDecodeSettings pins the override surface's value rule: a digest
// ref is accepted, everything else is refused naming the layer and
// key, and an absent section keeps the compiled pin.
func TestDecodeSettings(t *testing.T) {
	t.Run("defaults with no settings section", func(t *testing.T) {
		s, err := decodeSettings(layers.Env{})
		if err != nil {
			t.Fatal(err)
		}
		if s.Images.Operator != OperatorImage {
			t.Errorf("images.operator = %q, want the compiled pin", s.Images.Operator)
		}
	})

	t.Run("a digest override is accepted", func(t *testing.T) {
		env := layers.Env{Settings: settingsFor(t,
			"service-ca:\n  images:\n    operator: "+operatorOverride+"\n")}
		s, err := decodeSettings(env)
		if err != nil {
			t.Fatal(err)
		}
		if s.Images.Operator != operatorOverride {
			t.Errorf("images.operator = %q, want the override", s.Images.Operator)
		}
	})

	// Every non-digest value is refused naming the layer and key:
	// deliberate policy (PLAN §3.2) — a drifted tag fails silently
	// while a dead digest fails loudly. A repo:tag@sha256:… ref is
	// accepted like a bare repo@sha256:… — the digest is the pull
	// spec; the tag is decoration the pattern tolerates.
	for _, tc := range []struct {
		name  string
		value string
	}{
		{"a floating tag", "quay.io/example/sco:5.2"},
		{"a bare repository", "quay.io/example/sco"},
		{"a short digest", "quay.io/example/sco@sha256:0123456789abcdef"},
		{"an uppercase digest", "quay.io/example/sco@sha256:" + strings.Repeat("0A", 32)},
		{"a malformed digest", "quay.io/example/sco@sha256:" + strings.Repeat("zz", 32)},
		{"an empty value", ""},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			yaml := "service-ca:\n  images:\n    operator: \"" + tc.value + "\"\n"
			_, err := decodeSettings(layers.Env{Settings: settingsFor(t, yaml)})
			if err == nil {
				t.Fatalf("decodeSettings(%s) = nil, want the refusal", tc.value)
			}
			if !strings.Contains(err.Error(), Name) || !strings.Contains(err.Error(), "images.operator") {
				t.Errorf("decodeSettings(%s) = %v, want the error naming the layer %q and the key", tc.value, err, Name)
			}
		})
	}

	t.Run("a digest with a tag is accepted like a bare digest", func(t *testing.T) {
		env := layers.Env{Settings: settingsFor(t,
			"service-ca:\n  images:\n    operator: quay.io/example/sco:v1@sha256:"+strings.Repeat("0a", 32)+"\n")}
		s, err := decodeSettings(env)
		if err != nil {
			t.Fatal(err)
		}
		if s.Images.Operator == OperatorImage {
			t.Errorf("images.operator = the compiled pin, want the repo:tag@sha256 override")
		}
	})

	t.Run("an unknown key is refused", func(t *testing.T) {
		_, err := decodeSettings(layers.Env{Settings: settingsFor(t,
			"service-ca:\n  images:\n    operator: "+operatorOverride+"\n  bogus: true\n")})
		if err == nil || !strings.Contains(err.Error(), Name) {
			t.Errorf("decodeSettings(unknown key) = %v, want a refusal naming the layer", err)
		}
	})
}

// TestApplyImageOverrides pins the override substitution: an override
// lands at exactly the render's anchored surfaces — the operator
// Deployment's container image and its CONTROLLER_IMAGE env — the
// compiled pin leaves the Deployment entirely, default settings leave
// the asset unchanged, and an asset whose occurrence counts drifted
// is refused rather than half-substituted.
func TestApplyImageOverrides(t *testing.T) {
	surfaces := func(objs []*unstructured.Unstructured) (string, string) {
		t.Helper()
		for _, obj := range objs {
			if obj.GetKind() != "Deployment" || obj.GetName() != OperatorDeployment {
				continue
			}
			image, envValue := "", ""
			containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
			for _, c := range containers {
				container, ok := c.(map[string]any)
				if !ok {
					continue
				}
				if v, _, _ := unstructured.NestedString(container, "image"); v != "" {
					image = v
				}
				env, _, _ := unstructured.NestedSlice(container, "env")
				for _, e := range env {
					entry, ok := e.(map[string]any)
					if !ok {
						continue
					}
					if name, _, _ := unstructured.NestedString(entry, "name"); name == "CONTROLLER_IMAGE" {
						envValue, _ = entry["value"].(string)
					}
				}
			}
			return image, envValue
		}
		t.Fatal("the asset carries no operator Deployment")
		return "", ""
	}

	t.Run("an override reaches both anchored surfaces", func(t *testing.T) {
		objs := decodeAsset(t)
		if err := applyImageOverrides(objs, operatorOverride); err != nil {
			t.Fatalf("applyImageOverrides(override) = %v, want nil", err)
		}
		image, envValue := surfaces(objs)
		if image != operatorOverride {
			t.Errorf("the Deployment's container image = %q, want the override", image)
		}
		if envValue != operatorOverride {
			t.Errorf("the Deployment's CONTROLLER_IMAGE env = %q, want the override", envValue)
		}
		for _, obj := range objs {
			if obj.GetKind() != "Deployment" {
				continue
			}
			b, err := obj.MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), OperatorImage) {
				t.Error("the operator Deployment still carries the compiled pin — the substitution left a surface behind")
			}
		}
	})

	t.Run("default settings leave the asset unchanged", func(t *testing.T) {
		want := decodeAsset(t)
		objs := decodeAsset(t)
		if err := applyImageOverrides(objs, defaultSettings().Images.Operator); err != nil {
			t.Fatalf("applyImageOverrides(default) = %v, want nil", err)
		}
		if !reflect.DeepEqual(objs, want) {
			t.Error("the default path changed the decoded asset, want byte-identical substitution of equal values")
		}
	})

	t.Run("an asset whose anchors drifted is refused", func(t *testing.T) {
		// The CONTROLLER_IMAGE env no longer at the compiled pin:
		// refused.
		driftedEnv := decodeAsset(t)
		mutateDeployment(t, driftedEnv, func(deploy *unstructured.Unstructured) {
			containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
			container := containers[0].(map[string]any)
			env, _, _ := unstructured.NestedSlice(container, "env")
			for _, e := range env {
				entry, ok := e.(map[string]any)
				if !ok {
					continue
				}
				if name, _, _ := unstructured.NestedString(entry, "name"); name == "CONTROLLER_IMAGE" {
					entry["value"] = operatorOverride
				}
			}
			_ = unstructured.SetNestedSlice(container, env, "env")
			_ = unstructured.SetNestedSlice(deploy.Object, containers, "spec", "template", "spec", "containers")
		})
		if err := applyImageOverrides(driftedEnv, operatorOverride); err == nil {
			t.Error("the substitution accepted a drifted CONTROLLER_IMAGE env, want refused")
		}

		// The container image no longer at the compiled pin: refused.
		driftedImage := decodeAsset(t)
		mutateDeployment(t, driftedImage, func(deploy *unstructured.Unstructured) {
			containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
			containers[0].(map[string]any)["image"] = operatorOverride
			_ = unstructured.SetNestedSlice(deploy.Object, containers, "spec", "template", "spec", "containers")
		})
		if err := applyImageOverrides(driftedImage, operatorOverride); err == nil {
			t.Error("the substitution accepted a drifted container image, want refused")
		}

		// A missing Deployment: the substitution cannot know where the
		// override belongs, refused.
		missing := decodeAsset(t)
		kept := missing[:0]
		for _, obj := range missing {
			if obj.GetKind() != "Deployment" {
				kept = append(kept, obj)
			}
		}
		if err := applyImageOverrides(kept, operatorOverride); err == nil {
			t.Error("the substitution accepted an asset without the operator Deployment, want refused")
		}
	})
}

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

// decodeAsset decodes the committed asset for the validator tests.
func decodeAsset(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	objs, err := kube.DecodeManifests(strings.NewReader(operatorAsset))
	if err != nil {
		t.Fatalf("decoding the committed asset: %v", err)
	}
	return objs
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
	renderedObjs, err := kube.DecodeManifests(strings.NewReader(string(rendered)))
	if err != nil {
		t.Fatalf("decoding the rendered asset: %v", err)
	}
	if err := ValidateOperatorAsset(renderedObjs); err != nil {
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
	validate := func(asset string) error {
		t.Helper()
		objs, err := kube.DecodeManifests(strings.NewReader(asset))
		if err != nil {
			t.Fatalf("decoding the mutated asset: %v", err)
		}
		return ValidateOperatorAsset(objs)
	}

	tagged := strings.ReplaceAll(operatorAsset, OperatorImage, "quay.io/openshift/origin-service-ca-operator:v4.0")
	if err := validate(tagged); err == nil {
		t.Error("validating an asset whose image refs carry a tag succeeded, want refused")
	}

	// One ref pinned, one floating: still refused.
	oneFloating := strings.Replace(operatorAsset, "          value: "+OperatorImage, "          value: quay.io/openshift/origin-service-ca-operator:v4.0", 1)
	if err := validate(oneFloating); err == nil {
		t.Error("validating an asset whose CONTROLLER_IMAGE env carries a tag succeeded, want refused")
	}

	// A dropped object changes the sequence: refused.
	dropped := strings.Replace(operatorAsset, "---\napiVersion: operator.openshift.io/v1\nkind: ServiceCA\nmetadata:\n  name: cluster\n  annotations:", "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: not-the-cr\n  annotations:", 1)
	if err := validate(dropped); err == nil {
		t.Error("validating an asset whose object sequence changed succeeded, want refused")
	}

	// A well-formed digest that is not the pin: refused — the
	// validator demands the exact pin, so a stale or foreign digest
	// cannot ride the shape check.
	foreign := strings.ReplaceAll(operatorAsset, OperatorImage, "quay.io/openshift/origin-service-ca-operator@sha256:"+strings.Repeat("0", 64))
	if err := validate(foreign); err == nil {
		t.Error("validating an asset whose image refs carry a digest other than the pin succeeded, want refused")
	}
}

// mutateDeployment applies fn to objs's operator Deployment, failing
// the test when the asset carries none.
func mutateDeployment(t *testing.T, objs []*unstructured.Unstructured, fn func(deploy *unstructured.Unstructured)) {
	t.Helper()
	for _, obj := range objs {
		if obj.GetKind() != "Deployment" {
			continue
		}
		fn(obj)
		return
	}
	t.Fatal("the committed asset carries no Deployment")
}

// TestValidateOperatorAssetRefusesChangedImageWiring pins the pinned
// one-container shape: a second container, an init container, or a
// second CONTROLLER_IMAGE entry is a wiring change the validator
// refuses, not one it silently passes because it only read the first
// container and the first matching env entry.
func TestValidateOperatorAssetRefusesChangedImageWiring(t *testing.T) {
	// A second container: refused.
	objs := decodeAsset(t)
	mutateDeployment(t, objs, func(deploy *unstructured.Unstructured) {
		containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
		if err := unstructured.SetNestedSlice(deploy.Object, append(containers, containers[0]), "spec", "template", "spec", "containers"); err != nil {
			t.Fatal(err)
		}
	})
	if err := ValidateOperatorAsset(objs); err == nil {
		t.Error("an asset with two containers was accepted, want the pinned one-container shape")
	}

	// An init container: refused.
	objs = decodeAsset(t)
	mutateDeployment(t, objs, func(deploy *unstructured.Unstructured) {
		containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
		if err := unstructured.SetNestedSlice(deploy.Object, containers[:1:1], "spec", "template", "spec", "initContainers"); err != nil {
			t.Fatal(err)
		}
	})
	if err := ValidateOperatorAsset(objs); err == nil {
		t.Error("an asset with an init container was accepted, want the pinned no-init-container shape")
	}

	// Two CONTROLLER_IMAGE entries: refused. (NestedSlice returns a
	// deep copy in this apimachinery, so the mutated container is
	// written back through the object.)
	objs = decodeAsset(t)
	mutateDeployment(t, objs, func(deploy *unstructured.Unstructured) {
		containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
		container, ok := containers[0].(map[string]any)
		if !ok {
			t.Fatal("the committed Deployment's container 0 is not an object")
		}
		env, _, _ := unstructured.NestedSlice(container, "env")
		for _, e := range env {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			if name, _, _ := unstructured.NestedString(entry, "name"); name == "CONTROLLER_IMAGE" {
				if err := unstructured.SetNestedSlice(container, append(env, entry), "env"); err != nil {
					t.Fatal(err)
				}
				if err := unstructured.SetNestedSlice(deploy.Object, containers, "spec", "template", "spec", "containers"); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
		t.Fatal("the committed Deployment carries no CONTROLLER_IMAGE env entry")
	})
	if err := ValidateOperatorAsset(objs); err == nil {
		t.Error("an asset with two CONTROLLER_IMAGE entries was accepted, want exactly one")
	}
}
