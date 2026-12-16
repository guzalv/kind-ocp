// Package platformobjects implements the platform-objects layer: the
// namespaces, config.openshift.io and operator.openshift.io singletons,
// the misc objects some ocp4-cis rules probe, the four control-plane
// ConfigMaps, and the standard set of real
// SecurityContextConstraints (13, nonroot-v2 included — what the
// pinned kube-apiserver-operator commit's bootkube bindata ships) —
// everything the Compliance Operator's api-resource-collector needs
// so ocp4 platform checks evaluate instead of reporting
// NOT-APPLICABLE, and the SCCs a deploying consumer's OpenShift mode
// binds to. It registers after openshift-api-crds: the singletons are
// objects of the real CRDs' kinds and the SCCs only validate against
// the real security.openshift.io CRD.
//
// Three apply semantics carry the corner cases. Singletons that carry
// status get it written through the status subresource — a
// main-resource apply drops status for kinds that serve one — except
// networks.config.openshift.io, the one kind whose real CRD defines
// status as a plain field and serves no subresource; its 404 is the
// known exception, any other kind's 404 is an error. The SCCs install
// with create semantics, never an apply: the real CRD requires twelve
// top-level fields, five nullable, and every update path that merges
// strips explicit `key: null` fields, which then fails CRD validation
// — a plain create sends the object as-is, and a re-run deletes and
// re-creates. The applies run under the layer's own field manager,
// because this layer and config-openshift converge the same
// singletons and under one shared manager the bootstrap's re-run
// would release this layer's fields.
//
// The layer has no settings: everything it applies is embedded.
package platformobjects

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/stackrox/kind-ocp/assets"
	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/stackrox/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "platform-objects"

// sccGVR is the SecurityContextConstraints resource path, fixed by the
// security.openshift.io CRD the openshift-api-crds layer installs; the
// layer owns the CRD that defines the mapping, so no discovery round.
var sccGVR = schema.GroupVersionResource{
	Group:    "security.openshift.io",
	Version:  "v1",
	Resource: "securitycontextconstraints",
}

// objectResources maps every (group, kind) the assets carry to the
// resource name its objects read through — Verify's fixed path table,
// in place of a discovery round per check. TestLoadAssets pins that it
// covers every object in both assets, so an asset change that
// introduces a new kind fails the build until the table grows with it.
var objectResources = map[schema.GroupKind]string{
	{Group: "", Kind: "Namespace"}:                                       "namespaces",
	{Group: "", Kind: "ConfigMap"}:                                       "configmaps",
	{Group: "apps", Kind: "DaemonSet"}:                                   "daemonsets",
	{Group: "rbac.authorization.k8s.io", Kind: "ClusterRole"}:            "clusterroles",
	{Group: "config.openshift.io", Kind: "APIServer"}:                    "apiservers",
	{Group: "config.openshift.io", Kind: "ClusterOperator"}:              "clusteroperators",
	{Group: "config.openshift.io", Kind: "Image"}:                        "images",
	{Group: "config.openshift.io", Kind: "Infrastructure"}:               "infrastructures",
	{Group: "config.openshift.io", Kind: "Network"}:                      "networks",
	{Group: "config.openshift.io", Kind: "OAuth"}:                        "oauths",
	{Group: "operator.openshift.io", Kind: "IngressController"}:          "ingresscontrollers",
	{Group: "operator.openshift.io", Kind: "KubeAPIServer"}:              "kubeapiservers",
	{Group: "operator.openshift.io", Kind: "Network"}:                    "networks",
	{Group: "operator.openshift.io", Kind: "OpenShiftAPIServer"}:         "openshiftapiservers",
	{Group: "security.openshift.io", Kind: "SecurityContextConstraints"}: "securitycontextconstraints",
}

// RequiredSCCFields are every top-level field the pinned
// security.openshift.io SecurityContextConstraints CRD marks required.
// Five are nullable, so they must stay present even when null: that is
// the create-vs-apply gotcha. Verify reads the set off the live
// objects; tools/regenerate checks the same set against the assembled
// asset, and TestRequiredSCCFieldsAgainstPinnedCRD pins the list
// against the pinned module, so a change fails the build, not a
// create run.
var RequiredSCCFields = []string{
	"allowHostDirVolumePlugin",
	"allowHostIPC",
	"allowHostNetwork",
	"allowHostPID",
	"allowHostPorts",
	"allowPrivilegedContainer",
	"allowedCapabilities",
	"defaultAddCapabilities",
	"priority",
	"readOnlyRootFilesystem",
	"requiredDropCapabilities",
	"volumes",
}

// readTimeout bounds Verify's reads.
const readTimeout = 2 * time.Minute

// Layer applies the OpenShift platform objects. It is stateless;
// construct once.
type Layer struct{}

// Name returns "platform-objects".
func (Layer) Name() string { return Name }

// ValidateSettings refuses any section: the layer has no settings, so
// any key under layers.platform-objects is a typo or a stale knob,
// not a silently ignored one.
func (Layer) ValidateSettings(env layers.Env) error {
	var s struct{}
	return env.DecodeSettings(Name, &s)
}

// Prerequisites names the layer Apply assumes: the SCCs it applies
// validate only against the real SCC CRD, openshift-api-crds'.
func (Layer) Prerequisites() []string {
	return []string{openshiftapicrds.Name}
}

// Apply converges the cluster to the layer's desired state: server-side
// apply the objects asset in document order (namespaces first), write
// the status-bearing singletons' status — through the status
// subresource where the kind serves one — then install the standard
// SCC set with create semantics, deleting and re-creating an existing
// one so the nulls the CRD requires survive.
func (l Layer) Apply(ctx context.Context, env layers.Env) error {
	objects, sccs, err := loadAssets()
	if err != nil {
		return err
	}
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}

	env.Log.Info("applying the platform objects",
		"objects", len(objects), "sccs", len(sccs))
	manager := kube.LayerFieldManager(Name)
	if err := client.Apply(ctx, manager, objects); err != nil {
		return fmt.Errorf("applying the platform objects: %w", err)
	}
	for _, obj := range objects {
		if _, carriesStatus := obj.Object["status"]; !carriesStatus {
			continue
		}
		if err := client.ApplyStatus(ctx, manager, statusObject(obj)); err != nil {
			if apierrors.IsNotFound(err) && statusTravelsInMainResource(obj) {
				// The one kind known to serve no status subresource;
				// the main apply above already carried the status.
				env.Log.Info("status travels in the main resource for this kind; no status subresource to write",
					"kind", obj.GetKind(), "name", obj.GetName())
				continue
			}
			return fmt.Errorf("writing the %s/%s status: %w", obj.GetKind(), obj.GetName(), err)
		}
	}

	recreated, err := applySCCs(ctx, client, sccs)
	if err != nil {
		return err
	}
	env.Log.Info("installed the SecurityContextConstraints",
		"sccs", len(sccs), "recreated", recreated)
	return nil
}

// applySCCs installs the SCCs with create semantics: an AlreadyExists
// means delete and re-create, never an update — every update path
// that merges strips the CRD-required nulls (see the package doc). It
// reports how many SCCs it re-created.
func applySCCs(ctx context.Context, client *kube.Client, sccs []*unstructured.Unstructured) (recreated int, err error) {
	for _, scc := range sccs {
		name := scc.GetName()
		if _, err := client.Dynamic.Resource(sccGVR).Create(ctx, scc, metav1.CreateOptions{}); err == nil {
			continue
		} else if !apierrors.IsAlreadyExists(err) {
			return recreated, fmt.Errorf("creating the SecurityContextConstraints %s: %w", name, err)
		}
		if err := client.Dynamic.Resource(sccGVR).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return recreated, fmt.Errorf("deleting the SecurityContextConstraints %s for re-create: %w", name, err)
		}
		// SCCs carry no finalizers, so the delete completes before it
		// returns and the create cannot race a lingering object.
		if _, err := client.Dynamic.Resource(sccGVR).Create(ctx, scc, metav1.CreateOptions{}); err != nil {
			return recreated, fmt.Errorf("re-creating the SecurityContextConstraints %s after its delete: %w (does the live object carry a finalizer?)", name, err)
		}
		recreated++
	}
	return recreated, nil
}

// Verify checks the layer's postconditions and mutates nothing: every
// object in the assets is readable, the four ConfigMaps carry the data
// keys they apply, the status-bearing singletons carry a populated
// status, and every SCC carries the fields the CRD requires even when
// null.
func (l Layer) Verify(ctx context.Context, env layers.Env) error {
	return l.verify(ctx, env, readTimeout)
}

// verify is Verify with an explicit read budget, so the bounded-read
// regression test can drive it short.
func (l Layer) verify(ctx context.Context, env layers.Env, readBudget time.Duration) error {
	objects, sccs, err := loadAssets()
	if err != nil {
		return err
	}
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	// The reads run under a deadline context: the caller's context can
	// be unbounded (the CLI passes context.Background).
	readCtx, cancel := context.WithTimeout(ctx, readBudget)
	defer cancel()
	all := make([]*unstructured.Unstructured, 0, len(objects)+len(sccs))
	all = append(all, objects...)
	all = append(all, sccs...)
	var problems []string
	for _, obj := range all {
		if problem := checkObject(readCtx, client, obj); problem != "" {
			problems = append(problems, problem)
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%d of %d platform objects failed their check: %s (was the %s layer applied?)",
			len(problems), len(objects)+len(sccs), strings.Join(problems, "; "), Name)
	}
	return nil
}

// checkObject reads one asset object live and returns "" when it
// passes its checks, or the failure named.
func checkObject(ctx context.Context, client *kube.Client, obj *unstructured.Unstructured) string {
	ref := objectRef(obj)
	gvr, err := gvrFor(obj)
	if err != nil {
		return fmt.Sprintf("%s: %v", ref, err)
	}
	resource := client.Dynamic.Resource(gvr)
	var ri dynamic.ResourceInterface = resource
	if ns := obj.GetNamespace(); ns != "" {
		ri = resource.Namespace(ns)
	}
	live, err := ri.Get(ctx, obj.GetName(), metav1.GetOptions{})
	if err != nil {
		return fmt.Sprintf("%s: %v", ref, err)
	}
	if _, carriesStatus := obj.Object["status"]; carriesStatus {
		if status, found, _ := unstructured.NestedMap(live.Object, "status"); !found || len(status) == 0 {
			return fmt.Sprintf("%s carries no populated status: the status write did not happen or was lost — re-run create", ref)
		}
	}
	if obj.GetKind() == "ConfigMap" {
		data, found, _ := unstructured.NestedMap(live.Object, "data")
		if !found {
			return fmt.Sprintf("%s carries no data", ref)
		}
		wantData, _, _ := unstructured.NestedMap(obj.Object, "data")
		for key := range wantData {
			got, found := data[key]
			gotString, isString := got.(string)
			if !found || !isString || gotString == "" {
				return fmt.Sprintf("%s is missing its %q data key", ref, key)
			}
		}
	}
	if obj.GetKind() == "SecurityContextConstraints" {
		for _, field := range RequiredSCCFields {
			if _, present := live.Object[field]; !present {
				return fmt.Sprintf("%s is missing its %q field, which the CRD requires — an update path may have stripped an explicit null; re-run create to delete and re-create it", ref, field)
			}
		}
	}
	return ""
}

// gvrFor resolves one asset object's resource path through the fixed
// kind table — the mapping a REST mapper would give, without a
// discovery round per object.
func gvrFor(obj *unstructured.Unstructured) (schema.GroupVersionResource, error) {
	gvk := obj.GroupVersionKind()
	resource, ok := objectResources[gvk.GroupKind()]
	if !ok {
		return schema.GroupVersionResource{}, fmt.Errorf("no resource path known for %s %s", gvk.Kind, objectRef(obj))
	}
	return gvk.GroupVersion().WithResource(resource), nil
}

// statusTravelsInMainResource reports whether one asset object's kind
// is known to serve no status subresource: the real
// networks.config.openshift.io CRD, which defines status as a plain
// schema field. For every other kind a 404 on the status write stays
// an error — mistaking a missing object or subresource for
// convergence is exactly what Verify exists to catch.
func statusTravelsInMainResource(obj *unstructured.Unstructured) bool {
	gvk := obj.GroupVersionKind()
	return gvk.Group == "config.openshift.io" && gvk.Kind == "Network"
}

// statusObject builds the status-only apply for one object: the
// subresource ignores every other field.
func statusObject(obj *unstructured.Unstructured) *unstructured.Unstructured {
	metadata := map[string]any{"name": obj.GetName()}
	if ns := obj.GetNamespace(); ns != "" {
		metadata["namespace"] = ns
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": obj.GetAPIVersion(),
		"kind":       obj.GetKind(),
		"metadata":   metadata,
		"status":     obj.Object["status"],
	}}
}

// loadAssets decodes the layer's embedded manifests. Their structural
// contract is fixed by the embedded bytes, not runtime input, so
// TestLoadAssets pins it against the decoded output: an accidental
// asset change fails the build, not a create run.
func loadAssets() (objects, sccs []*unstructured.Unstructured, err error) {
	objects, err = kube.DecodeManifests(strings.NewReader(assets.PlatformObjectsObjects))
	if err != nil {
		return nil, nil, fmt.Errorf("decoding the platform-objects asset: %w", err)
	}
	sccs, err = kube.DecodeManifests(strings.NewReader(assets.PlatformObjectsSCCs))
	if err != nil {
		return nil, nil, fmt.Errorf("decoding the SecurityContextConstraints asset: %w", err)
	}
	return objects, sccs, nil
}

// objectRef renders an object reference for error messages:
// "kind namespace/name" for namespaced objects, "kind name" otherwise.
func objectRef(obj *unstructured.Unstructured) string {
	if ns := obj.GetNamespace(); ns != "" {
		return obj.GetKind() + " " + ns + "/" + obj.GetName()
	}
	return obj.GetKind() + " " + obj.GetName()
}
