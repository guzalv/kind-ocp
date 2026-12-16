package machineconfig

// The render: the committed upstream sources assembled into the one
// asset the layer applies — the service-ca layer's pattern. The
// sources are the pinned commit's install/ manifests (the CVO payload
// files); the render is a deterministic transformation of them (fixed
// order, every floating reference replaced by a pin or by an honest
// empty value); the rendered asset is committed beside them and the
// render test proves the two cannot drift: rendering the committed
// sources reproduces the committed asset byte-identically.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/internal/kube"
)

// renderOrder is the sources' assembly order — upstream's own
// filename order, the order the CVO applies them in. Every entry must
// exist in the sources; the render refuses an unknown or missing one.
var renderOrder = []string{
	"0000_80_machine-config_00_clusterreader_clusterrole.yaml",
	"0000_80_machine-config_00_namespace.yaml",
	"0000_80_machine-config_00_rbac.yaml",
	"0000_80_machine-config_00_service.yaml",
	"0000_80_machine-config_02_images.configmap.yaml",
	"0000_80_machine-config_04_deployment.yaml",
	"0000_80_machine-config_05_osimageurl.yaml",
	"0000_80_machine-config_06_clusteroperator.yaml",
}

// placeholderPrefix is the marker URL the CVO replaces at payload
// assembly time; every occurrence the render leaves behind is a
// floating reference the asset refuses to carry.
const placeholderPrefix = "placeholder.url.oc.will.replace.this.org/placeholdernamespace"

// placeholder builds one placeholder image reference by its payload
// tag — the anchors the rewrites below target.
func placeholder(tag string) string {
	return placeholderPrefix + ":" + tag
}

// rewrite is one anchored replacement inside one source: old occurs
// exactly count times, and each occurrence becomes new.
type rewrite struct {
	old   string
	new   string
	count int
}

// rewritesFor builds the render's whole edit, per source, from the
// two pins it runs. Anchored, counted, and refused when an anchor
// moves — the service-ca render's rule. What each rewrite is for:
//
//   - the Deployment: the two floating image refs (the container
//     image and the --operator-image arg) become the operator pin;
//     the payload version becomes PayloadVersion in both places it
//     rides (the --payload-version arg and the RELEASE_VERSION env
//     that prepopulates the same value before flag parsing);
//   - the images ConfigMap: the images.json the operator reads gets
//     the two images this substrate actually runs digest-pinned
//     (every operand pod the operator renders carries one of them),
//     the release version matched to the operator's own, and every
//     on-prem-only image emptied — the operator carries them into the
//     ControllerConfig as data, nothing on platform None ever
//     renders or pulls them, and an empty value is the honest
//     statement where the alternative is a fake URL;
//   - the os-image ConfigMap: the release version matched; the OS
//     image fields emptied — no public origin coreos image exists to
//     pin, nothing on this substrate pulls one, and an empty
//     osImageURL is the operator's own "do not touch the OS" value;
//   - the ClusterOperator: the upstream status stub is stripped — it
//     carries name-less relatedObjects entries the real CRD refuses
//     (relatedObjects[].name is required), the CVO's apply path
//     never writes it, and the operator's own status controller
//     owns the whole status (conditions, versions, relatedObjects)
//     from its first sync. Spec-only is what a real cluster's
//     object starts as.
func rewritesFor(pinnedImage, pinnedKubeRbacProxy string) map[string][]rewrite {
	return map[string][]rewrite{
		"0000_80_machine-config_04_deployment.yaml": {
			{placeholder("machine-config-operator"), pinnedImage, 2},
			{"--payload-version=0.0.1-snapshot", "--payload-version=" + PayloadVersion, 1},
			{`value: "0.0.1-snapshot"`, `value: "` + PayloadVersion + `"`, 1},
		},
		"0000_80_machine-config_02_images.configmap.yaml": {
			{`"releaseVersion": "0.0.1-snapshot"`, `"releaseVersion": "` + PayloadVersion + `"`, 1},
			{`"machineConfigOperator": "` + placeholder("machine-config-operator") + `"`, `"machineConfigOperator": "` + pinnedImage + `"`, 1},
			{`"kubeRbacProxy": "` + placeholder("kube-rbac-proxy") + `"`, `"kubeRbacProxy": "` + pinnedKubeRbacProxy + `"`, 1},
			{`"infraImage": "` + placeholder("pod") + `"`, `"infraImage": ""`, 1},
			{`"keepalivedImage": "` + placeholder("keepalived-ipfailover") + `"`, `"keepalivedImage": ""`, 1},
			{`"corednsImage": "` + placeholder("coredns") + `"`, `"corednsImage": ""`, 1},
			{`"haproxyImage": "` + placeholder("haproxy-router") + `"`, `"haproxyImage": ""`, 1},
			{`"baremetalRuntimeCfgImage": "` + placeholder("baremetal-runtimecfg") + `"`, `"baremetalRuntimeCfgImage": ""`, 1},
			{`"oauthProxy": "` + placeholder("oauth-proxy") + `"`, `"oauthProxy": ""`, 1},
			{`"dockerRegistryImage": "` + placeholder("docker-registry") + `"`, `"dockerRegistryImage": ""`, 1},
		},
		"0000_80_machine-config_05_osimageurl.yaml": {
			{"releaseVersion: 0.0.1-snapshot", "releaseVersion: " + PayloadVersion, 1},
			{`baseOSContainerImage: "` + placeholder("rhel-coreos") + `"`, `baseOSContainerImage: ""`, 1},
			{`baseOSExtensionsContainerImage: "` + placeholder("rhel-coreos-extensions") + `"`, `baseOSExtensionsContainerImage: ""`, 1},
		},
	}
}

// clusterOperatorSource is the source whose upstream status stub the
// render strips; clusterOperatorStatusAnchor is the exact text the
// strip targets — the top of the status block, which is the file's
// last block.
const (
	clusterOperatorSource       = "0000_80_machine-config_06_clusteroperator.yaml"
	clusterOperatorStatusAnchor = "\nstatus:\n  versions:"
)

// digestRefPattern matches an exact digest-pinned image reference —
// the only shape the rendered asset may carry where an image runs. A
// tag or a bare repository is refused.
var digestRefPattern = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// assetHeader renders the hand-authored header of the assembled
// asset, including the pins it was rendered from. A constant of this
// package, not extracted from a previous file, so it survives even if
// the asset is deleted or corrupted.
func assetHeader() string {
	var b strings.Builder
	b.WriteString("# The machine-config-operator's own install manifests (the CVO payload\n")
	b.WriteString("# files), verbatim from the pinned upstream commit, in the CVO's filename\n")
	b.WriteString("# order — except the render's anchored rewrites: every image this\n")
	b.WriteString("# substrate runs is digest-pinned (upstream floats CVO placeholders,\n")
	b.WriteString("# and a floating ref is exactly what a digest pin exists to refuse),\n")
	b.WriteString("# every version-matched surface carries the payload version, the\n")
	b.WriteString("# images no platform-None cluster renders are emptied rather than\n")
	b.WriteString("# faked, and the ClusterOperator's status stub is stripped (its\n")
	b.WriteString("# name-less relatedObjects are refused by the real CRD; the\n")
	b.WriteString("# operator's status controller owns the status).\n")
	b.WriteString("#\n")
	b.WriteString("# Rendered from the committed sources by the package's render — do not\n")
	b.WriteString("# hand-edit. Source:\n")
	fmt.Fprintf(&b, "# %s@%s\n", OperatorRepo, OperatorCommit)
	fmt.Fprintf(&b, "# image: %s\n", OperatorImage)
	fmt.Fprintf(&b, "# kube-rbac-proxy: %s\n", KubeRbacProxyImage)
	return b.String()
}

// RenderOperatorAsset assembles the sources into the asset the layer
// applies: the header, then every source in renderOrder verbatim
// except the rewrites — separated by one document separator. The
// output is a pure function of the inputs, so the committed asset is
// reproducible byte-identically from the committed sources. Refused,
// not rendered: a pinned image that is not an exact digest ref; a
// source outside the render order, missing, carrying an extra
// document, or not ending in a newline (a lost terminal newline would
// merge the separator into the last line and silently change the
// decode); a rewrite anchor that does not appear exactly its counted
// times; and any placeholder the rewrites leave behind.
func RenderOperatorAsset(sources map[string][]byte, pinnedImage, pinnedKubeRbacProxy string) ([]byte, error) {
	if !digestRefPattern.MatchString(pinnedImage) {
		return nil, fmt.Errorf("the pinned image %q is not an exact digest reference — the render refuses every non-digest ref", pinnedImage)
	}
	if !digestRefPattern.MatchString(pinnedKubeRbacProxy) {
		return nil, fmt.Errorf("the pinned kube-rbac-proxy image %q is not an exact digest reference — the render refuses every non-digest ref", pinnedKubeRbacProxy)
	}
	if extra := extraSourceNames(sources); len(extra) > 0 {
		return nil, fmt.Errorf("sources outside the render order (%s) — the pin table and the caller have drifted apart", strings.Join(extra, ", "))
	}
	var b strings.Builder
	b.WriteString(assetHeader())
	rewrites := rewritesFor(pinnedImage, pinnedKubeRbacProxy)
	for i, name := range renderOrder {
		src, ok := sources[name]
		if !ok {
			return nil, fmt.Errorf("the render order carries no %s source (has the pin table and the caller drifted apart?)", name)
		}
		if len(src) == 0 || src[len(src)-1] != '\n' {
			return nil, fmt.Errorf("the %s source does not end in a newline — a lost terminal newline would merge the document separator into its last line", name)
		}
		doc := append([]byte(nil), src...)
		for _, rw := range rewrites[name] {
			if count := bytes.Count(doc, []byte(rw.old)); count != rw.count {
				return nil, fmt.Errorf("the %s source carries %d occurrences of %q, want exactly %d (has upstream changed the manifest's shape?)", name, count, rw.old, rw.count)
			}
			doc = bytes.ReplaceAll(doc, []byte(rw.old), []byte(rw.new))
		}
		if name == clusterOperatorSource {
			if count := bytes.Count(doc, []byte("\nspec: {}")); count != 1 {
				return nil, fmt.Errorf("the %s source carries %d spec blocks, want exactly 1 — revisit the render", name, count)
			}
			if count := bytes.Count(doc, []byte(clusterOperatorStatusAnchor)); count != 1 {
				return nil, fmt.Errorf("the %s source carries %d occurrences of the status anchor, want exactly 1 (has upstream changed the manifest's shape?)", name, count)
			}
			// Truncate at the status anchor's newline: the spec block
			// above it stays, the CRD-refused status stub below goes.
			doc = doc[:bytes.Index(doc, []byte(clusterOperatorStatusAnchor))+1]
		}
		if bytes.Contains(doc, []byte(placeholderPrefix)) {
			return nil, fmt.Errorf("the %s source still carries a CVO placeholder after the render's rewrites — an unrewritten floating ref", name)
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
// means it: the decoded objects are exactly the expected sequence in
// order, and every image reference the asset advertises is an exact
// digest ref or an honest empty value — every Deployment container
// and init container, the images.json's pinned pair (with the
// on-prem-only entries refused when non-empty and undigested), and
// the os-image ConfigMap's image fields. This is the belt-and-braces
// read of the rendered bytes: the render already refuses to produce a
// bad output, and this check refuses one regardless of how the bytes
// came to be, so a hand-edit or a tooling regression fails here
// instead of at a pod image pull.
func ValidateOperatorAsset(objs []*unstructured.Unstructured) error {
	want := expectedObjects()
	if len(objs) != len(want) {
		return fmt.Errorf("the operator asset carries %d objects, want %d", len(objs), len(want))
	}
	for i, obj := range objs {
		w := want[i]
		if obj.GetKind() != w.kind || obj.GetName() != w.name || obj.GetNamespace() != w.namespace {
			return fmt.Errorf("the operator asset's object %d is %s, want %s %s", i+1, objectRef(obj), w.kind, wantRef(w))
		}
		if err := validateObjectImages(obj); err != nil {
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
// decode to, in render order — the render's structural contract, so
// an upstream reordering or a dropped manifest fails the build, not
// a create run.
func expectedObjects() []objectRefLike {
	mcoNS := "openshift-machine-config-operator"
	return []objectRefLike{
		{kind: "ClusterRole", name: "system:openshift:machine-config-operator:cluster-reader"},
		{kind: "Namespace", name: mcoNS},
		{kind: "Namespace", name: "openshift-openstack-infra"},
		{kind: "Namespace", name: "openshift-kni-infra"},
		{kind: "Namespace", name: "openshift-ovirt-infra"},
		{kind: "Namespace", name: "openshift-vsphere-infra"},
		{kind: "Namespace", name: "openshift-nutanix-infra"},
		{kind: "Namespace", name: "openshift-cloud-platform-infra"},
		{kind: "ServiceAccount", name: "machine-config-operator", namespace: mcoNS},
		{kind: "ClusterRoleBinding", name: "custom-account-openshift-machine-config-operator"},
		{kind: "Role", name: "prometheus-k8s", namespace: mcoNS},
		{kind: "RoleBinding", name: "prometheus-k8s", namespace: mcoNS},
		{kind: "Role", name: "host-networking-services", namespace: "openshift-openstack-infra"},
		{kind: "Role", name: "host-networking-services", namespace: "openshift-kni-infra"},
		{kind: "Role", name: "host-networking-services", namespace: "openshift-vsphere-infra"},
		{kind: "Role", name: "host-networking-services", namespace: "openshift-nutanix-infra"},
		{kind: "RoleBinding", name: "host-networking-system-node", namespace: "openshift-openstack-infra"},
		{kind: "ClusterRole", name: "node-credential-providers"},
		{kind: "ClusterRoleBinding", name: "node-credential-providers-binding"},
		{kind: "RoleBinding", name: "host-networking-system-node", namespace: "openshift-kni-infra"},
		{kind: "RoleBinding", name: "host-networking-system-node", namespace: "openshift-vsphere-infra"},
		{kind: "RoleBinding", name: "host-networking-system-node", namespace: "openshift-nutanix-infra"},
		{kind: "Service", name: "machine-config-controller", namespace: mcoNS},
		{kind: "Service", name: "machine-config-daemon", namespace: mcoNS},
		{kind: "Service", name: "machine-config-server", namespace: mcoNS},
		{kind: "Service", name: "kube-rbac-proxy-crio", namespace: mcoNS},
		{kind: "Service", name: "internal-release-image-registry", namespace: mcoNS},
		{kind: "ConfigMap", name: "machine-config-operator-images", namespace: mcoNS},
		{kind: "Deployment", name: "machine-config-operator", namespace: mcoNS},
		{kind: "ConfigMap", name: "machine-config-osimageurl", namespace: mcoNS},
		{kind: "ClusterOperator", name: "machine-config"},
	}
}

// onPremImagesJSONKeys are the images.json entries the render empties
// because no platform-None cluster renders or pulls them; a non-empty
// value must still be an exact digest ref, so a future upstream
// rewrite cannot smuggle a floating ref back through a field nothing
// pulls on this substrate.
var onPremImagesJSONKeys = []string{"infraImage", "keepalivedImage", "corednsImage", "haproxyImage", "baremetalRuntimeCfgImage", "oauthProxy", "dockerRegistryImage"}

// osImageConfigMapKeys are the os-image ConfigMap's data keys that
// carry image references: the two layered-OS payload images the
// render empties (no public origin coreos image exists to pin), and
// the legacy osImageURL (empty upstream already — the operator's own
// "do not touch the OS" value).
var osImageConfigMapKeys = []string{"baseOSContainerImage", "baseOSExtensionsContainerImage", "osImageURL"}

// validateObjectImages reads one decoded object and refuses every
// image reference it advertises when the value is neither an exact
// digest ref nor an honest empty one:
//
//   - every Deployment container and init container image, plus the
//     operator Deployment's --operator-image arg (the second site the
//     operator's own image rides);
//   - the images.json's machineConfigOperator and kubeRbacProxy —
//     the two images the operator renders into its operand pods —
//     with the nine on-prem-only entries refused when non-empty and
//     undigested;
//   - the os-image ConfigMap's image fields, emptied by the render
//     because nothing on this substrate pulls an OS payload.
func validateObjectImages(obj *unstructured.Unstructured) error {
	switch {
	case obj.GetKind() == "Deployment":
		podSpec, found, err := unstructured.NestedMap(obj.Object, "spec", "template", "spec")
		if err != nil || !found {
			return fmt.Errorf("the operator Deployment %s carries no pod spec", objectRef(obj))
		}
		for _, list := range []string{"containers", "initContainers"} {
			entries, _ := podSpec[list].([]any)
			for i, entry := range entries {
				container, ok := entry.(map[string]any)
				if !ok {
					return fmt.Errorf("the operator Deployment %s's %s[%d] is not an object", objectRef(obj), list, i)
				}
				image, _, _ := unstructured.NestedString(container, "image")
				if !digestRefPattern.MatchString(image) {
					return fmt.Errorf("the operator Deployment %s's %s[%d] (%s) image %q is not an exact digest reference", objectRef(obj), list, i, container["name"], image)
				}
				if list != "containers" {
					continue
				}
				args, _ := container["args"].([]any)
				for _, a := range args {
					arg, _ := a.(string)
					if !strings.HasPrefix(arg, "--operator-image=") {
						continue
					}
					value := strings.TrimPrefix(arg, "--operator-image=")
					if !digestRefPattern.MatchString(value) {
						return fmt.Errorf("the operator Deployment %s's --operator-image arg %q is not an exact digest reference", objectRef(obj), value)
					}
				}
			}
		}
		return nil
	case obj.GetKind() == "ConfigMap" && obj.GetName() == "machine-config-operator-images":
		raw, found, err := unstructured.NestedString(obj.Object, "data", "images.json")
		if err != nil || !found {
			return fmt.Errorf("the images ConfigMap %s carries no images.json data", objectRef(obj))
		}
		// The upstream manifest folds the JSON into a block scalar, so
		// the decoded value is one line: parse it as JSON, never by
		// line shape.
		var images map[string]string
		if err := json.Unmarshal([]byte(raw), &images); err != nil {
			return fmt.Errorf("the images.json in %s does not parse as JSON: %w", objectRef(obj), err)
		}
		for _, key := range []string{"machineConfigOperator", "kubeRbacProxy"} {
			value, ok := images[key]
			if !ok {
				return fmt.Errorf("the images.json carries no %s entry (has upstream changed its image wiring?)", key)
			}
			if !digestRefPattern.MatchString(value) {
				return fmt.Errorf("the images.json %s entry %q is not an exact digest reference", key, value)
			}
		}
		for _, key := range onPremImagesJSONKeys {
			value, ok := images[key]
			if !ok {
				return fmt.Errorf("the images.json carries no %s entry (has upstream changed its image wiring?)", key)
			}
			if value != "" && !digestRefPattern.MatchString(value) {
				return fmt.Errorf("the images.json %s entry %q is neither empty nor an exact digest reference — on this substrate the render empties the images no platform-None cluster runs", key, value)
			}
		}
		return nil
	case obj.GetKind() == "ConfigMap" && obj.GetName() == "machine-config-osimageurl":
		for _, key := range osImageConfigMapKeys {
			value, found, err := unstructured.NestedString(obj.Object, "data", key)
			if err != nil || !found {
				return fmt.Errorf("the os-image ConfigMap %s carries no %s key (has upstream changed its shape?)", objectRef(obj), key)
			}
			if value != "" && !digestRefPattern.MatchString(value) {
				return fmt.Errorf("the os-image ConfigMap %s's %s %q is neither empty nor an exact digest reference — no public origin coreos image exists to pin, and the render empties the field rather than faking one", objectRef(obj), key, value)
			}
		}
		return nil
	default:
		return nil
	}
}

// objectRef renders one object reference for error messages:
// "kind namespace/name" for namespaced objects, "kind name" otherwise.
func objectRef(obj *unstructured.Unstructured) string {
	if ns := obj.GetNamespace(); ns != "" {
		return obj.GetKind() + " " + ns + "/" + obj.GetName()
	}
	return obj.GetKind() + " " + obj.GetName()
}

// imagesConfigMapName is the ConfigMap carrying the images.json the
// operator reads — the images it renders into its operand pods.
const imagesConfigMapName = "machine-config-operator-images"

// applyImageOverrides rewrites the decoded asset's image surfaces onto
// the effective images from the layer's settings — the override half
// of the digest-pin discipline. The committed asset is the rendered
// default; an override lands at exactly the surfaces the render pins,
// anchored the same way: each surface must carry exactly the compiled
// default, so an asset whose shape drifted fails the substitution
// instead of floating an override past a surface it did not reach.
// The surfaces: the operator Deployment's container image and
// --operator-image arg, and the images.json's machineConfigOperator
// and kubeRbacProxy — every operand pod the operator renders carries
// one of these images. Default settings are the compiled pins, so the
// default path substitutes equal values and changes nothing.
func applyImageOverrides(objs []*unstructured.Unstructured, s settings) error {
	deployment, imagesJSON := false, false
	for _, obj := range objs {
		switch {
		case obj.GetKind() == "Deployment" && obj.GetName() == OperatorDeployment && obj.GetNamespace() == OperatorNamespace:
			deployment = true
			if err := overrideOperatorDeploymentImage(obj, s.Images.Operator); err != nil {
				return err
			}
		case obj.GetKind() == "ConfigMap" && obj.GetName() == imagesConfigMapName && obj.GetNamespace() == OperatorNamespace:
			imagesJSON = true
			if err := overrideImagesJSON(obj, s); err != nil {
				return err
			}
		}
	}
	if !deployment {
		return fmt.Errorf("the decoded asset carries no %s Deployment — the substitution's anchors and the asset have drifted apart", OperatorDeployment)
	}
	if !imagesJSON {
		return fmt.Errorf("the decoded asset carries no %s ConfigMap — the substitution's anchors and the asset have drifted apart", imagesConfigMapName)
	}
	return nil
}

// overrideOperatorDeploymentImage rewrites the operator Deployment's
// two image surfaces — the container image and the --operator-image
// arg — refusing anything but exactly one occurrence of the compiled
// pin on each.
func overrideOperatorDeploymentImage(obj *unstructured.Unstructured, image string) error {
	rawContainers, _, err := unstructured.NestedFieldNoCopy(obj.Object, "spec", "template", "spec", "containers")
	if err != nil {
		return fmt.Errorf("reading the %s Deployment's containers: %w", OperatorDeployment, err)
	}
	containers, ok := rawContainers.([]any)
	if !ok {
		return fmt.Errorf("reading the %s Deployment's containers: not a list", OperatorDeployment)
	}
	// NestedFieldNoCopy, not the Nested* accessors: those deep-copy,
	// and the rewritten values must land in the object that gets
	// applied.
	imageSurfaces := 0
	argSurfaces := 0
	for _, c := range containers {
		container, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if current, _, _ := unstructured.NestedString(container, "image"); current == OperatorImage {
			imageSurfaces++
			container["image"] = image
		}
		rawArgs, _, err := unstructured.NestedFieldNoCopy(container, "args")
		if err != nil {
			return fmt.Errorf("reading the %s container's args: %w", OperatorDeployment, err)
		}
		args, ok := rawArgs.([]any)
		if !ok {
			continue
		}
		for i, a := range args {
			arg, ok := a.(string)
			if !ok || !strings.HasPrefix(arg, "--operator-image=") {
				continue
			}
			argSurfaces++
			if value := strings.TrimPrefix(arg, "--operator-image="); value != OperatorImage {
				return fmt.Errorf("the %s Deployment's --operator-image arg carries %q, want exactly the compiled pin %q — the substitution's anchor and the asset have drifted apart", OperatorDeployment, value, OperatorImage)
			}
			args[i] = "--operator-image=" + image
		}
	}
	if imageSurfaces != 1 {
		return fmt.Errorf("the %s Deployment carries %d containers with the image %q, want exactly 1 — the substitution's anchor and the asset have drifted apart", OperatorDeployment, imageSurfaces, OperatorImage)
	}
	if argSurfaces != 1 {
		return fmt.Errorf("the %s Deployment carries %d --operator-image args, want exactly 1 — the substitution's anchor and the asset have drifted apart", OperatorDeployment, argSurfaces)
	}
	return nil
}

// overrideImagesJSON rewrites the images.json's two pinned entries —
// machineConfigOperator and kubeRbacProxy — by anchored string
// replacement inside the decoded data value, so every other byte of
// the JSON (upstream's own formatting) is preserved exactly.
func overrideImagesJSON(obj *unstructured.Unstructured, s settings) error {
	raw, found, err := unstructured.NestedString(obj.Object, "data", "images.json")
	if err != nil || !found {
		return fmt.Errorf("the %s ConfigMap carries no images.json data (has upstream changed its image wiring?)", imagesConfigMapName)
	}
	imagesJSON := raw
	for _, entry := range []struct{ key, oldImage, newImage string }{
		{"machineConfigOperator", OperatorImage, s.Images.Operator},
		{"kubeRbacProxy", KubeRbacProxyImage, s.Images.KubeRbacProxy},
	} {
		anchor := `"` + entry.key + `": "` + entry.oldImage + `"`
		if count := strings.Count(imagesJSON, anchor); count != 1 {
			return fmt.Errorf("the images.json carries %d %s entries at the compiled pin, want exactly 1 — the substitution's anchor and the asset have drifted apart", count, entry.key)
		}
		imagesJSON = strings.Replace(imagesJSON, anchor, `"`+entry.key+`": "`+entry.newImage+`"`, 1)
	}
	if err := unstructured.SetNestedField(obj.Object, imagesJSON, "data", "images.json"); err != nil {
		return fmt.Errorf("writing the %s ConfigMap's images.json back: %w", imagesConfigMapName, err)
	}
	return nil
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

// decodeOperatorAsset decodes the committed asset for the apply and
// the validation — one decode, both consumers, so the validated bytes
// are the applied bytes.
func decodeOperatorAsset() ([]*unstructured.Unstructured, error) {
	return kube.DecodeManifests(strings.NewReader(operatorAsset))
}
