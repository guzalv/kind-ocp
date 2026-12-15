package serviceca

// The render: the committed upstream sources assembled into the one
// asset the proof applies — the platform-objects regeneration pattern,
// sized for a proof. The sources are the pinned commit's bytes; the
// render is a deterministic transformation of them (fixed order, both
// image refs digest-pinned); the rendered asset is committed beside
// them and the render test proves the two cannot drift: rendering the
// committed sources reproduces the committed asset byte-identically.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// renderOrder is the sources' assembly order — upstream's own filename
// order, the order the CVO applies them in: the operand namespace and
// its NetworkPolicies first (the 0000_10 payload prefix), then the
// operator namespace's objects, the ServiceCA CR before the Deployment
// that reconciles it, and the ClusterOperator last. Every entry must
// exist in the sources; the render refuses an unknown or missing one.
var renderOrder = []string{
	"0000_10_openshift_service-ca_00_namespace.yaml",
	"0000_10_openshift_service-ca_01_networkpolicy.yaml",
	"0000_10_openshift_service-ca_02_networkpolicy_default-deny-all.yaml",
	"00_roles.yaml",
	"01_namespace.yaml",
	"01_networkpolicy_00_service-ca-operator.yaml",
	"01_networkpolicy_01_default-deny-all.yaml",
	"02_service.yaml",
	"03_cm.yaml",
	"03_operator.cr.yaml",
	"04_sa.yaml",
	"05_deploy.yaml",
	"07_clusteroperator.yaml",
}

// deploymentSource is the one source the render rewrites: the operator
// Deployment carrying the two floating image refs.
const deploymentSource = "05_deploy.yaml"

// clusterOperatorSource is the other source the render rewrites: the
// ClusterOperator manifest upstream writes without a spec, which the
// real clusteroperators CRD requires once the object exists at all —
// the CVO's own apply path supplies it on a real cluster, so the
// render supplies the empty spec here, exactly the shape the
// platform-objects layer's ClusterOperator carries.
const clusterOperatorSource = "07_clusteroperator.yaml"

// clusterOperatorSpecAnchor is the exact text the spec splice targets:
// the top of the ClusterOperator's status block.
const clusterOperatorSpecAnchor = "\nstatus:\n  versions:"

// digestRefPattern matches an exact digest-pinned image reference —
// the only shape the rendered asset may carry anywhere an image
// appears. A tag or a bare repository is refused.
var digestRefPattern = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// assetHeader renders the hand-authored header of the assembled
// asset, including the pins it was rendered from. A constant of this
// package, not extracted from a previous file, so it survives even if
// the asset is deleted or corrupted.
func assetHeader() string {
	var b strings.Builder
	b.WriteString("# The service-ca-operator's own manifests, verbatim from the pinned upstream\n")
	b.WriteString("# commit, in the CVO's filename order — except two render rewrites: the\n")
	b.WriteString("# operator Deployment's two image references (the container image and the\n")
	b.WriteString("# CONTROLLER_IMAGE env the operand inherits) are digest-pinned (upstream\n")
	b.WriteString("# floats v4.0, and a floating tag is exactly what a digest pin exists to\n")
	b.WriteString("# refuse), and the ClusterOperator gets the empty spec the real CRD\n")
	b.WriteString("# requires and the CVO's own apply path supplies on a real cluster.\n")
	b.WriteString("#\n")
	b.WriteString("# Rendered from the committed sources by the package's render — do not\n")
	b.WriteString("# hand-edit. Source:\n")
	fmt.Fprintf(&b, "# %s@%s\n", OperatorRepo, OperatorCommit)
	fmt.Fprintf(&b, "# image: %s\n", OperatorImage)
	return b.String()
}

// RenderOperatorAsset assembles the sources into the asset the proof
// applies: the header, then every source in renderOrder verbatim —
// except the Deployment, whose two floating image refs (and only
// those) are replaced by pinnedImage — separated by one document
// separator. The output is a pure function of the inputs, so the
// committed asset is reproducible byte-identically from the committed
// sources. Refused, not rendered: a pinnedImage that is not an exact
// digest ref; a Deployment whose floating ref does not appear exactly
// twice; a source that is missing, that carries an extra document, or
// that does not end in a newline (a lost terminal newline would merge
// the separator into the last line and silently change the decode).
func RenderOperatorAsset(sources map[string][]byte, pinnedImage string) ([]byte, error) {
	if !digestRefPattern.MatchString(pinnedImage) {
		return nil, fmt.Errorf("the pinned image %q is not an exact digest reference — the render refuses every non-digest ref", pinnedImage)
	}
	if extra := extraSourceNames(sources); len(extra) > 0 {
		return nil, fmt.Errorf("sources outside the render order (%s) — the pin table and the caller have drifted apart", strings.Join(extra, ", "))
	}
	var b strings.Builder
	b.WriteString(assetHeader())
	for i, name := range renderOrder {
		src, ok := sources[name]
		if !ok {
			return nil, fmt.Errorf("the render order carries no %s source (has the pin table and the caller drifted apart?)", name)
		}
		if len(src) == 0 || src[len(src)-1] != '\n' {
			return nil, fmt.Errorf("the %s source does not end in a newline — a lost terminal newline would merge the document separator into its last line", name)
		}
		doc := src
		if name == deploymentSource {
			count := bytes.Count(doc, []byte(UpstreamFloatingImage))
			if count != 2 {
				return nil, fmt.Errorf("the %s source carries %d occurrences of the floating image ref %q, want exactly 2 (the container image and the CONTROLLER_IMAGE env — has upstream changed its image wiring?)", name, count, UpstreamFloatingImage)
			}
			doc = bytes.ReplaceAll(doc, []byte(UpstreamFloatingImage), []byte(pinnedImage))
		}
		if name == clusterOperatorSource {
			if bytes.HasPrefix(doc, []byte("spec:")) || bytes.Contains(doc, []byte("\nspec:")) {
				return nil, fmt.Errorf("the %s source already carries a spec — the render's empty-spec splice is for the spec-less upstream shape, and a double spec would be invalid; revisit the render", name)
			}
			if count := bytes.Count(doc, []byte(clusterOperatorSpecAnchor)); count != 1 {
				return nil, fmt.Errorf("the %s source carries %d occurrences of the status anchor, want exactly 1 (has upstream changed the manifest's shape?)", name, count)
			}
			doc = bytes.Replace(doc, []byte(clusterOperatorSpecAnchor), []byte("\nspec: {}\nstatus:\n  versions:"), 1)
		}
		if i > 0 {
			b.WriteString("---\n")
		}
		b.Write(doc)
	}
	return []byte(b.String()), nil
}

// extraSourceNames names the source-set entries the render order does
// not carry, in its own fixed (sorted) order: a caller fetching more
// than the set is a drift between the two, refused rather than
// silently dropped.
func extraSourceNames(sources map[string][]byte) []string {
	set := make(map[string]bool, len(renderOrder))
	for _, name := range renderOrder {
		set[name] = true
	}
	var extra []string
	for name := range sources {
		if !set[name] {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	return extra
}

// ValidateOperatorAsset checks the decoded asset the way the writer
// means it: the objects are exactly the expected sequence in order,
// and the operator Deployment carries the pinned image wiring — one
// container, no init containers, its image and its single
// CONTROLLER_IMAGE env both exactly the pinned digest. This is the
// belt-and-braces read of the rendered bytes: the render already
// refuses to produce a non-digest output, and this check refuses one
// regardless of how the bytes came to be, so a hand-edit or a tooling
// regression fails here instead of at a pod image pull.
func ValidateOperatorAsset(objs []*unstructured.Unstructured) error {
	want := expectedObjects()
	if len(objs) != len(want) {
		return fmt.Errorf("the operator asset carries %d objects, want %d", len(objs), len(want))
	}
	for i, obj := range objs {
		w := want[i]
		if obj.GetKind() != w.kind || obj.GetName() != w.name || obj.GetNamespace() != w.namespace {
			return fmt.Errorf("the operator asset's object %d is %s %s, want %s %s", i+1, obj.GetKind(), objectRef(obj), w.kind, wantRef(w))
		}
		if obj.GetKind() != "Deployment" {
			continue
		}
		if err := validateDeploymentImages(obj); err != nil {
			return err
		}
	}
	return nil
}

// objectRefLike is one expected object: kind, name, and namespace
// (empty for cluster-scoped kinds).
type objectRefLike struct {
	kind      string
	name      string
	namespace string
}

// expectedObjects is the object sequence the assembled asset must
// decode to, in render order — the render's structural contract, so an
// upstream reordering or a dropped manifest fails the build, not a
// proof run.
func expectedObjects() []objectRefLike {
	return []objectRefLike{
		{kind: "Namespace", name: "openshift-service-ca"},
		{kind: "NetworkPolicy", name: "service-ca", namespace: "openshift-service-ca"},
		{kind: "NetworkPolicy", name: "default-deny-all", namespace: "openshift-service-ca"},
		{kind: "ClusterRoleBinding", name: "system:openshift:operator:service-ca-operator"},
		{kind: "Namespace", name: "openshift-service-ca-operator"},
		{kind: "NetworkPolicy", name: "service-ca-operator", namespace: "openshift-service-ca-operator"},
		{kind: "NetworkPolicy", name: "default-deny-all", namespace: "openshift-service-ca-operator"},
		{kind: "Service", name: "metrics", namespace: "openshift-service-ca-operator"},
		{kind: "ConfigMap", name: "service-ca-operator-config", namespace: "openshift-service-ca-operator"},
		{kind: "ServiceCA", name: "cluster"},
		{kind: "ServiceAccount", name: "service-ca-operator", namespace: "openshift-service-ca-operator"},
		{kind: "Deployment", name: "service-ca-operator", namespace: "openshift-service-ca-operator"},
		{kind: "ClusterOperator", name: "service-ca"},
	}
}

// validateDeploymentImages reads one decoded Deployment and enforces
// the pinned image wiring: exactly one container and no init
// containers (the upstream shape the render knows), and both image
// paths — the container's image and the single CONTROLLER_IMAGE env
// the operand inherits — exactly the pinned digest. Equality to the
// pin subsumes the digest shape (a test pins OperatorImage's own
// shape), so a tag or a different digest fails here; a second
// container, a second CONTROLLER_IMAGE, or an init container is a
// shape change upstream might make, refused rather than silently
// passed.
func validateDeploymentImages(obj *unstructured.Unstructured) error {
	if init, found, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "initContainers"); found && len(init) > 0 {
		return fmt.Errorf("the operator Deployment %s carries %d init containers, want none (the pinned upstream shape)", objectRef(obj), len(init))
	}
	containers, found, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
	if err != nil || !found || len(containers) != 1 {
		return fmt.Errorf("the operator Deployment %s carries %d containers, want exactly 1 (the pinned upstream shape)", objectRef(obj), len(containers))
	}
	container, ok := containers[0].(map[string]any)
	if !ok {
		return fmt.Errorf("the operator Deployment %s's container 0 is not an object", objectRef(obj))
	}
	image, _, _ := unstructured.NestedString(container, "image")
	if image != OperatorImage {
		return fmt.Errorf("the operator Deployment %s's container image %q is not the pinned %q", objectRef(obj), image, OperatorImage)
	}
	env, found, err := unstructured.NestedSlice(container, "env")
	if err != nil || !found {
		return fmt.Errorf("the operator Deployment %s carries no env", objectRef(obj))
	}
	controllerImageEntries := 0
	for _, e := range env {
		entry, ok := e.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(entry, "name")
		if name != "CONTROLLER_IMAGE" {
			continue
		}
		controllerImageEntries++
		value, _, _ := unstructured.NestedString(entry, "value")
		if value != OperatorImage {
			return fmt.Errorf("the operator Deployment %s's CONTROLLER_IMAGE env %q is not the pinned %q", objectRef(obj), value, OperatorImage)
		}
	}
	if controllerImageEntries != 1 {
		return fmt.Errorf("the operator Deployment %s carries %d CONTROLLER_IMAGE env entries, want exactly 1 (has upstream changed its image wiring?)", objectRef(obj), controllerImageEntries)
	}
	return nil
}

// applyImageOverrides rewrites the decoded asset's image surfaces onto
// the effective image from the layer's settings — the override half of
// the digest-pin discipline. The committed asset is the rendered
// default; an override lands at exactly the surfaces the render pins,
// anchored the same way: each surface must carry exactly the compiled
// pin, so an asset whose shape drifted fails the substitution instead
// of floating an override past a surface it did not reach. The
// surfaces: the operator Deployment's container image and its
// CONTROLLER_IMAGE env — the one path the operand takes its image
// from, so both the operator and its self-applied controller run the
// effective image. Default settings are the compiled pin, so the
// default path substitutes equal values and changes nothing.
func applyImageOverrides(objs []*unstructured.Unstructured, image string) error {
	deployment := false
	for _, obj := range objs {
		if obj.GetKind() != "Deployment" || obj.GetName() != OperatorDeployment || obj.GetNamespace() != OperatorNamespace {
			continue
		}
		deployment = true
		if err := overrideOperatorDeploymentImages(obj, image); err != nil {
			return err
		}
	}
	if !deployment {
		return fmt.Errorf("the decoded asset carries no %s Deployment — the substitution's anchors and the asset have drifted apart", OperatorDeployment)
	}
	return nil
}

// overrideOperatorDeploymentImages rewrites the operator Deployment's
// two image surfaces — the container image and the CONTROLLER_IMAGE
// env — refusing anything but exactly one occurrence of the compiled
// pin on each. NestedFieldNoCopy, not the Nested* accessors: those
// deep-copy, and the rewritten values must land in the object that
// gets applied.
func overrideOperatorDeploymentImages(obj *unstructured.Unstructured, image string) error {
	rawContainers, _, err := unstructured.NestedFieldNoCopy(obj.Object, "spec", "template", "spec", "containers")
	if err != nil {
		return fmt.Errorf("reading the %s Deployment's containers: %w", OperatorDeployment, err)
	}
	containers, ok := rawContainers.([]any)
	if !ok {
		return fmt.Errorf("reading the %s Deployment's containers: not a list", OperatorDeployment)
	}
	imageSurfaces, envSurfaces := 0, 0
	for _, c := range containers {
		container, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if current, _, _ := unstructured.NestedString(container, "image"); current == OperatorImage {
			imageSurfaces++
			container["image"] = image
		}
		rawEnv, _, err := unstructured.NestedFieldNoCopy(container, "env")
		if err != nil {
			return fmt.Errorf("reading the %s Deployment's container env: %w", OperatorDeployment, err)
		}
		env, ok := rawEnv.([]any)
		if !ok {
			continue
		}
		for _, e := range env {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			if name, _, _ := unstructured.NestedString(entry, "name"); name != "CONTROLLER_IMAGE" {
				continue
			}
			envSurfaces++
			if value, _, _ := unstructured.NestedString(entry, "value"); value != OperatorImage {
				return fmt.Errorf("the %s Deployment's CONTROLLER_IMAGE env carries %q, want exactly the compiled pin %q — the substitution's anchor and the asset have drifted apart", OperatorDeployment, value, OperatorImage)
			}
			entry["value"] = image
		}
	}
	if imageSurfaces != 1 {
		return fmt.Errorf("the %s Deployment carries %d containers with the image %q, want exactly 1 — the substitution's anchor and the asset have drifted apart", OperatorDeployment, imageSurfaces, OperatorImage)
	}
	if envSurfaces != 1 {
		return fmt.Errorf("the %s Deployment carries %d CONTROLLER_IMAGE env entries, want exactly 1 — the substitution's anchor and the asset have drifted apart", OperatorDeployment, envSurfaces)
	}
	return nil
}

// objectRef renders one object reference for error messages:
// "kind namespace/name" for namespaced objects, "kind name" otherwise.
func objectRef(obj *unstructured.Unstructured) string {
	if ns := obj.GetNamespace(); ns != "" {
		return obj.GetKind() + " " + ns + "/" + obj.GetName()
	}
	return obj.GetKind() + " " + obj.GetName()
}

// wantRef renders one expected object reference for error messages.
func wantRef(w objectRefLike) string {
	if w.namespace != "" {
		return w.kind + " " + w.namespace + "/" + w.name
	}
	return w.kind + " " + w.name
}

// sha256Hex is the digest the pin tables and tests read.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
