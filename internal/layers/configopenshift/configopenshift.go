// Package configopenshift implements the config-openshift layer: the 13
// placeholder config.openshift.io CRDs, the three singletons, and the
// Infrastructure status that lets components probing for OpenShift —
// StackRox Sensor among them — detect the cluster as one. The CRDs are
// deliberate placeholders — every field preserved, status subresource
// enabled — which is all the singletons need; the openshift-api-crds
// layer later supersedes them with the real schemas.
//
// Because of that supersede, Apply bootstraps the placeholder CRDs
// with create-only semantics: an existing CRD (this layer's own
// placeholder, the real openshift/api CRD, or a foreign one) is left
// exactly as it is — server-side applying the placeholders instead
// would overwrite the real CRDs and downgrade a working cluster. The
// singletons and the Infrastructure status stay server-side applies:
// nothing supersedes those objects. The status is written through the
// status subresource (a main-resource apply cannot set status), and
// its platformStatus is the exact input Sensor's OpenShift detection
// reads. The layer waits for Established before applying the
// singletons, so a cold apiserver cannot reject them. It has no
// settings: everything it applies is embedded.
package configopenshift

import (
	"context"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/stackrox/kind-ocp/assets"
	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "config-openshift"

// The API the layer installs: the group every placeholder CRD defines
// and every singleton lives in, and the group/version the singletons
// carry.
const (
	configAPIGroup   = "config.openshift.io"
	configAPIVersion = "config.openshift.io/v1"
)

// infrastructureName is the singleton whose status Apply writes and
// Verify reads: OpenShift's cluster-wide Infrastructure object.
const infrastructureName = "cluster"

// infrastructureGVR is the Infrastructure singleton's resource path,
// fixed by the CRD the layer applies; the layer owns the CRD that
// defines the mapping, so no discovery round.
var infrastructureGVR = schema.GroupVersionResource{
	Group:    configAPIGroup,
	Version:  "v1",
	Resource: "infrastructures",
}

// Wait and read budgets: fixed constants, not settings (AC-3.1).
const (
	// crdEstablishedTimeout bounds the wait for the placeholder CRDs
	// to reach Established; establishment runs on the apiserver's CRD
	// controller, which shares time with a cluster that has just
	// booted.
	crdEstablishedTimeout = 2 * time.Minute

	// readTimeout bounds Verify's read of the Infrastructure singleton.
	readTimeout = 2 * time.Minute
)

// Layer applies the config.openshift.io placeholder API. It is
// stateless; construct once.
type Layer struct{}

// Name returns "config-openshift".
func (Layer) Name() string { return Name }

// ValidateSettings refuses any section: the layer has no settings, so
// any key under layers.config-openshift is a typo or a stale knob, not
// a silently ignored one.
func (Layer) ValidateSettings(env layers.Env) error {
	var s struct{}
	return env.DecodeSettings(Name, &s)
}

// Apply converges the cluster to the layer's desired state: bootstrap
// the placeholder CRDs (created only where absent — see the package
// comment for why), wait for all of them to be Established, apply the
// three singletons, then write the Infrastructure status through the
// status subresource.
func (l Layer) Apply(ctx context.Context, env layers.Env) error {
	crds, singletons, err := loadAssets()
	if err != nil {
		return err
	}

	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	bootstrapped := 0
	for _, crd := range crds {
		created, err := client.CreateAbsentCRD(ctx, crd)
		if err != nil {
			return fmt.Errorf("bootstrapping the config.openshift.io CRDs: %w", err)
		}
		if created {
			bootstrapped++
		}
	}
	env.Log.Info("bootstrapping the config.openshift.io placeholder API",
		"crds", len(crds), "created", bootstrapped, "alreadyPresent", len(crds)-bootstrapped)
	// No singleton may be applied before this passes: the apiserver
	// rejects objects of the CRDs' kinds until the CRDs are
	// established, whichever form of the CRDs is installed.
	if err := kube.WaitForCRDsEstablished(ctx, client.Dynamic, crdEstablishedTimeout, crdNames(crds)); err != nil {
		return fmt.Errorf("waiting for the config.openshift.io CRDs: %w", err)
	}
	if err := client.Apply(ctx, kube.LayerFieldManager(Name), singletons); err != nil {
		return fmt.Errorf("applying the config.openshift.io singletons: %w", err)
	}
	if err := client.ApplyStatus(ctx, kube.LayerFieldManager(Name), infrastructureStatusObject()); err != nil {
		return fmt.Errorf("writing the Infrastructure status: %w", err)
	}
	return nil
}

// Verify checks the layer's postconditions and mutates nothing:
// Infrastructure/cluster is readable and carries status.platformStatus.
func (l Layer) Verify(ctx context.Context, env layers.Env) error {
	return l.verify(ctx, env, readTimeout)
}

// verify is Verify with an explicit read budget, so the bounded-read
// regression test can drive it short.
func (l Layer) verify(ctx context.Context, env layers.Env, readBudget time.Duration) error {
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	// The read runs under a deadline context: the caller's context can
	// be unbounded (the CLI passes context.Background).
	readCtx, cancel := context.WithTimeout(ctx, readBudget)
	infra, err := client.Dynamic.Resource(infrastructureGVR).Get(readCtx, infrastructureName, metav1.GetOptions{})
	cancel()
	if err != nil {
		return fmt.Errorf("reading Infrastructure/%s: %w (are the config-openshift CRDs applied?)",
			infrastructureName, err)
	}
	return checkInfrastructureStatus(infra)
}

// checkInfrastructureStatus reports whether the Infrastructure object
// carries a non-empty status.platformStatus.
func checkInfrastructureStatus(infra *unstructured.Unstructured) error {
	platformStatus, found, err := unstructured.NestedMap(infra.Object, "status", "platformStatus")
	if err != nil {
		return fmt.Errorf("reading Infrastructure/%s status.platformStatus: %w", infrastructureName, err)
	}
	if !found || len(platformStatus) == 0 {
		return fmt.Errorf("the Infrastructure/%s singleton carries no status.platformStatus: the status write did not happen or was lost — re-run create",
			infrastructureName)
	}
	return nil
}

// infrastructureStatusObject builds the object whose status Apply
// converges: the PoC's patch payload, describing the kind cluster's
// shape. Status-only by design — the subresource ignores every other
// field.
func infrastructureStatusObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": configAPIVersion,
		"kind":       "Infrastructure",
		"metadata":   map[string]any{"name": infrastructureName},
		"status": map[string]any{
			"infrastructureName":   "kind",
			"controlPlaneTopology": "HighlyAvailable",
			"platform":             "None",
			"platformStatus":       map[string]any{"type": "None"},
		},
	}}
}

// loadAssets decodes the layer's embedded manifests. Their structural
// contract is fixed by the embedded bytes, not runtime input, so
// TestLoadAssets pins it against the decoded output: an accidental
// asset change fails the build, not a create run.
func loadAssets() (crds, singletons []*unstructured.Unstructured, err error) {
	crds, err = kube.DecodeManifests(strings.NewReader(assets.ConfigOpenshiftCRDs))
	if err != nil {
		return nil, nil, fmt.Errorf("decoding the config-openshift CRD asset: %w", err)
	}
	singletons, err = kube.DecodeManifests(strings.NewReader(assets.ConfigOpenshiftObjects))
	if err != nil {
		return nil, nil, fmt.Errorf("decoding the config-openshift singleton asset: %w", err)
	}
	return crds, singletons, nil
}

// crdNames returns the CRD object names — what the Established wait
// polls, in apply order.
func crdNames(crds []*unstructured.Unstructured) []string {
	names := make([]string, 0, len(crds))
	for _, obj := range crds {
		names = append(names, obj.GetName())
	}
	return names
}
