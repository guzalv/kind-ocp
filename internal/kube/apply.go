package kube

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
)

// FieldManager is the prefix of the field managers kind-ocp's layers
// server-side apply under (LayerFieldManager appends the layer's name).
// There is no default manager: the manager is the caller's ownership
// identity. Force is set on every apply so a re-run after a partial
// failure re-acquires any field another manager took over.
const FieldManager = "kind-ocp"

// LayerFieldManager returns the field manager one layer's applies run
// under. Per-layer managers matter because a manager's re-apply
// releases only the fields that manager itself previously owned: under
// one shared manager, an earlier layer's re-run would strip a later
// layer's fields from a shared object (a spec-less re-apply emptied a
// filled-in spec, which the real CRD then rejected as spec: null).
// Per-layer, each layer owns exactly the fields it applies, and the
// last layer to write a shared field still wins (force).
func LayerFieldManager(layer string) string {
	return FieldManager + "/" + layer
}

// Client bundles the typed clientset, the dynamic client for
// server-side apply, and discovery. The fields are interfaces so tests
// can substitute fakes.
type Client struct {
	Clientset kubernetes.Interface
	Dynamic   dynamic.Interface
	Discovery discovery.DiscoveryInterface
}

// NewClient builds a Client for a kubeconfig file path, which passes
// the same privacy verification as every other kubeconfig load.
func NewClient(kubeconfigPath string) (*Client, error) {
	cfg, err := RESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building clientset: %w", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building dynamic client: %w", err)
	}
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building discovery client: %w", err)
	}
	return &Client{Clientset: cs, Dynamic: dyn, Discovery: disc}, nil
}

// NewNoRedirectClientFromConfig builds a Client for an already-loaded
// REST config whose every client shares one http.Client refusing
// redirects — for callers that must send some request exactly once.
// One load builds one client set, so no part of the work can point at
// a replacement cluster or drift from the rest. See refuseRedirects
// and noRedirectHTTPClient.
func NewNoRedirectClientFromConfig(cfg *rest.Config) (*Client, error) {
	httpClient, err := noRedirectHTTPClient(cfg)
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("building clientset: %w", err)
	}
	dyn, err := dynamic.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("building dynamic client: %w", err)
	}
	disc, err := discovery.NewDiscoveryClientForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("building discovery client: %w", err)
	}
	return &Client{Clientset: cs, Dynamic: dyn, Discovery: disc}, nil
}

// Apply server-side applies objects in the given order, under the
// field manager the caller supplies (see LayerFieldManager).
// Server-side apply is required because the ClusterServiceVersion CRD
// is too large for the client-side last-applied-configuration
// annotation, and apply-configurations for schema-less custom
// resources do not exist. An empty object list is an error, not a
// no-op: it means the manifest or release layout changed under
// kind-ocp. Apply sets no deadline of its own; the waits that follow
// an apply carry their own timeouts.
func (c *Client) Apply(ctx context.Context, fieldManager string, objs []*unstructured.Unstructured) error {
	if len(objs) == 0 {
		return errors.New("applying: no objects")
	}
	if fieldManager == "" {
		return errors.New("applying: no field manager")
	}
	mapper, err := c.restMapper(ctx)
	if err != nil {
		return err
	}
	for _, obj := range objs {
		if err := applyObject(ctx, c.Dynamic, mapper, fieldManager, obj); err != nil {
			return err
		}
	}
	return nil
}

// ApplyStatus server-side applies one object's status through the
// status subresource, with the same force semantics as Apply: a CRD
// with the status subresource enabled ignores status writes on the
// main resource, so status must go through the subresource.
func (c *Client) ApplyStatus(ctx context.Context, fieldManager string, obj *unstructured.Unstructured) error {
	if obj == nil {
		return errors.New("applying status: no object")
	}
	if fieldManager == "" {
		return errors.New("applying status: no field manager")
	}
	mapper, err := c.restMapper(ctx)
	if err != nil {
		return err
	}
	return applyStatusObject(ctx, c.Dynamic, mapper, fieldManager, obj)
}

// CreateAbsentCRD creates one CustomResourceDefinition only when no CRD
// of its name exists yet, reporting whether it created one. An existing
// CRD is left as it is: a later layer or a foreign owner may install a
// better CRD under the name, and re-running must not replace it with
// the bootstrap content. The CRD resource path is fixed by the API
// (crdGVR), so the create needs no discovery round. Like Apply, it
// sets no deadline of its own.
func (c *Client) CreateAbsentCRD(ctx context.Context, crd *unstructured.Unstructured) (bool, error) {
	if crd == nil {
		return false, errors.New("creating CRD: no object")
	}
	if crd.GetKind() != "CustomResourceDefinition" {
		return false, fmt.Errorf("creating CRD: object is a %s, not a CustomResourceDefinition", crd.GetKind())
	}
	if crd.GetName() == "" {
		return false, errors.New("creating CRD: no metadata.name")
	}
	if _, err := c.Dynamic.Resource(crdGVR).Create(ctx, crd, metav1.CreateOptions{}); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return false, nil
		}
		return false, fmt.Errorf("creating CRD %s: %w", crd.GetName(), err)
	}
	return true, nil
}

// restMapper builds a discovery-backed REST mapper per call: applying
// is how new kinds (CRDs) get installed, so a cached mapper would not
// see the kinds an earlier call in the same run installed.
func (c *Client) restMapper(ctx context.Context) (meta.RESTMapper, error) {
	groupResources, err := restmapper.GetAPIGroupResourcesWithContext(
		ctx, discovery.ToDiscoveryInterfaceWithContext(c.Discovery))
	if err != nil {
		return nil, fmt.Errorf("discovering the server's API resources: %w", err)
	}
	return restmapper.NewDiscoveryRESTMapper(groupResources), nil
}

func applyObject(ctx context.Context, dyn dynamic.Interface, mapper meta.RESTMapper, fieldManager string, obj *unstructured.Unstructured) error {
	ri, err := resourceInterfaceFor(dyn, mapper, obj)
	if err != nil {
		return err
	}
	if _, err := ri.Apply(ctx, obj.GetName(), obj, metav1.ApplyOptions{
		FieldManager: fieldManager,
		Force:        true,
	}); err != nil {
		return fmt.Errorf("applying %s %s: %w", obj.GetKind(), objectRef(obj), err)
	}
	return nil
}

func applyStatusObject(ctx context.Context, dyn dynamic.Interface, mapper meta.RESTMapper, fieldManager string, obj *unstructured.Unstructured) error {
	ri, err := resourceInterfaceFor(dyn, mapper, obj)
	if err != nil {
		return err
	}
	if _, err := ri.ApplyStatus(ctx, obj.GetName(), obj, metav1.ApplyOptions{
		FieldManager: fieldManager,
		Force:        true,
	}); err != nil {
		return fmt.Errorf("applying %s %s status: %w", obj.GetKind(), objectRef(obj), err)
	}
	return nil
}

// resourceInterfaceFor resolves obj's REST mapping, namespace-qualified
// when the kind is namespaced.
func resourceInterfaceFor(dyn dynamic.Interface, mapper meta.RESTMapper, obj *unstructured.Unstructured) (dynamic.ResourceInterface, error) {
	kind, name := obj.GetKind(), obj.GetName()
	if obj.GetAPIVersion() == "" || kind == "" {
		return nil, fmt.Errorf("applying object %q: no apiVersion/kind", objectRef(obj))
	}
	if name == "" {
		return nil, fmt.Errorf("applying %s: no metadata.name", kind)
	}
	gvk := obj.GroupVersionKind()
	mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return nil, fmt.Errorf("mapping %s %q to an API resource: %w (is the CRD defining the kind installed?)",
			kind, name, err)
	}
	resource := dyn.Resource(mapping.Resource)
	if mapping.Scope == meta.RESTScopeNamespace {
		if ns := obj.GetNamespace(); ns != "" {
			return resource.Namespace(ns), nil
		}
		return nil, fmt.Errorf("applying %s %q: namespaced object has no namespace", kind, name)
	}
	return resource, nil
}

func objectRef(obj *unstructured.Unstructured) string {
	if ns := obj.GetNamespace(); ns != "" {
		return ns + "/" + obj.GetName()
	}
	return obj.GetName()
}
