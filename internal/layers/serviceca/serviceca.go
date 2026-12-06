// Package serviceca implements the service-ca layer: the real origin
// service-ca-operator — rendered verbatim from its own pinned
// upstream manifests, both image refs digest-pinned — installed
// CVO-less, with everything the operator needs beyond its own
// manifests (the FeatureGate/ClusterVersion status pair its startup
// blocks on, the namespaces its controllers write into) applied by
// the layer itself. Its operand mints service serving certificates
// for Services annotated serving-cert-secret-name and injects the CA
// bundle into ConfigMaps annotated inject-cabundle: the annotation
// contract a deploying consumer's OpenShift mode depends on.
//
// The CVO's missing job, done here: the operator's startup blocks on
// library-go's FeatureGateAccess until a FeatureGate/cluster status
// entry matches the version the ClusterVersion status reports, so the
// layer writes both — synthetic status in the CVO's shape (desired
// version and payload image = the layer's pins), the honest statement
// of what this substrate carries. The servicecas CRD is the
// openshift-api-crds layer's (its CRDSources table); this layer
// refuses to run before it is Established.
//
// The operand Deployment the operator self-applies from bindata sets
// runAsNonRoot without a UID and the image has no USER directive, so
// its pod must get a UID injected at admission — the platform's SCC
// behavior. The scc-admission layer provides it, and its default
// watchedNamespaces covers the operand namespace for exactly that
// reason; a consumer overriding watchedNamespaces must keep
// openshift-service-ca in the list or this layer's operand rollout
// fails, naming this cause. The operator Deployment itself carries an
// explicit runAsUser and needs nothing.
//
// Both service-ca namespaces are admin-only, the boundary a real
// cluster draws: the operator's ClusterRoleBinding is upstream's own
// cluster-admin grant, and the operand mounts the cluster's service
// signing key while holding cluster-wide Secret read/write and
// webhook-configuration update permissions. Nothing about the
// namespaces is tenant isolation — the upstream NetworkPolicies
// (included verbatim) allow all egress to the API server, and the SCC
// UID injection is a runAsUser default, not restricted-v2 enforcement.
// That grant is deliberate upstream design, and it is the condition
// CVE-2026-92828 (OCPBUGS-111304) tracks; reserve both namespaces for
// managed components.
//
// Fidelity limits, recorded in PLAN §14: CA rotation (the automated
// 13-month rotation and intermediate-CA bridge) is untested; the
// FeatureGate/ClusterVersion status is synthetic (the CVO's shape,
// not its content); the operator's three 0000_90 cluster-monitoring
// manifests stay unapplied (they serve the real cluster-monitoring
// stack's label-based selection, which this substrate does not run).
//
// The layer has no settings: the pins are its content, and everything
// it applies is embedded.
package serviceca

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "service-ca"

// The names of everything the layer installs or reads. Fixed, not
// options: they are the operator's own names for its objects.
const (
	// OperatorNamespace is the operator's install namespace and
	// OperandNamespace the operand's — both created by the rendered
	// asset, in the order the CVO itself applies them.
	OperatorNamespace = "openshift-service-ca-operator"
	OperandNamespace  = "openshift-service-ca"

	// OperatorDeployment and OperandDeployment are the two
	// Deployments the layer waits on: the operator the asset applies,
	// and the operand the operator self-applies from its bindata.
	OperatorDeployment = "service-ca-operator"
	OperandDeployment  = "service-ca"

	// ClusterOperatorName is the ClusterOperator the operator's
	// status controller writes; the asset pre-creates it per the
	// upstream manifest.
	ClusterOperatorName = "service-ca"

	// SigningCABundleConfigMap is where the operator publishes the CA
	// bundle (name fixed by the operator's own api constants), in the
	// operand's namespace; SigningCABundleKey is its data key.
	SigningCABundleConfigMap = "signing-cabundle"
	SigningCABundleKey       = "ca-bundle.crt"

	// clusterVersionName and featureGateName are the two
	// config.openshift.io singletons the operator's startup blocks
	// on; configManagedNamespace is where its resource-sync
	// controller publishes the CA bundle copy, and userConfigNamespace
	// the user-config namespace it watches. All are applied by the
	// layer — see the package record in docs/PLAN.md §14 for the
	// behavior with them absent.
	clusterVersionName     = "version"
	featureGateName        = "cluster"
	configManagedNamespace = "openshift-config-managed"
	userConfigNamespace    = "openshift-config"
)

// Wait budgets. Fixed constants, not settings (AC-3.1). The rollout
// budgets keep headroom for a cold image pull plus binfmt emulation —
// the pinned image is linux/amd64-only, so on an arm64 host both pods
// run under emulation, which the waits must show Ready or fail
// naming.
const (
	preflightTimeout = 2 * time.Minute

	operatorRolloutTimeout = 15 * time.Minute
	operandRolloutTimeout  = 15 * time.Minute

	// clusterOperatorTimeout bounds the wait for the operator to
	// report itself: the status controller writes conditions on its
	// sync loop, after the operand deployment it observes is rolled
	// out.
	clusterOperatorTimeout = 5 * time.Minute
)

// Layer installs the service-serving-cert machinery. It is stateless;
// construct once.
type Layer struct{}

// Name returns "service-ca".
func (Layer) Name() string { return Name }

// Apply converges the cluster to the layer's desired state: preflight
// the platform objects the operator cannot run without, apply the
// CVO-less preconditions, apply the rendered operator asset under the
// layer's field manager, wait for both Deployments to roll out, and
// require the ClusterOperator's own verdict — Available=True and
// Degraded=False, both explicit. Re-running converges: every apply is
// a server-side apply, and the waits complete immediately on an
// already-healthy cluster.
func (l Layer) Apply(ctx context.Context, env layers.Env) error {
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}

	if err := preflight(ctx, client); err != nil {
		return err
	}
	if err := applyPreconditions(ctx, client, env.Log); err != nil {
		return err
	}

	// The rendered operator asset: the pinned commit's own manifests,
	// both image refs digest-pinned, in the CVO's order — decoded once
	// for both the validation and the apply.
	asset, err := kube.DecodeManifests(strings.NewReader(operatorAsset))
	if err != nil {
		return fmt.Errorf("decoding the committed operator asset (%s): %w", assetPath, err)
	}
	if err := ValidateOperatorAsset(asset); err != nil {
		return fmt.Errorf("the committed operator asset (%s): %w", assetPath, err)
	}
	env.Log.Info("applying the service-ca-operator", "objects", len(asset),
		"image", OperatorImage, "commit", OperatorCommit)
	if err := client.Apply(ctx, kube.LayerFieldManager(Name), asset); err != nil {
		return fmt.Errorf("applying the operator asset: %w", err)
	}
	// The ClusterOperator's status travels through the subresource
	// the real CRD serves; a main-resource apply drops it.
	for _, obj := range asset {
		if obj.GetKind() != "ClusterOperator" {
			continue
		}
		if err := client.ApplyStatus(ctx, kube.LayerFieldManager(Name), statusOnly(obj)); err != nil {
			return fmt.Errorf("applying the %s status: %w", obj.GetName(), err)
		}
	}

	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperatorNamespace, OperatorDeployment, operatorRolloutTimeout); err != nil {
		return fmt.Errorf("the service-ca-operator Deployment did not roll out (the pinned image is linux/amd64-only; on an arm64 host this is the emulation path — check the pod's events for image pull or qemu failures): %w", err)
	}
	env.Log.Info("the service-ca-operator is running", "namespace", OperatorNamespace)

	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperandNamespace, OperandDeployment, operandRolloutTimeout); err != nil {
		return fmt.Errorf("the service-ca operand Deployment did not roll out: %w — the operand sets runAsNonRoot without a UID and the image runs as root, so its pod needs a UID injected at admission (the platform's SCC behavior): keep %s in the scc-admission layer's watchedNamespaces (the full profile's default does; an override that drops it is the first suspect), and read the operator pod's log if the webhook does cover the namespace", err, OperandNamespace)
	}
	env.Log.Info("the service-ca operand is running", "namespace", OperandNamespace)

	// The ClusterOperator the way a consumer reads it: conditions
	// observed and recorded, Available required, Degraded explicitly
	// not set.
	conditions, err := waitForClusterOperator(ctx, client)
	if err != nil {
		return err
	}
	env.Log.Info("the ClusterOperator reports", "name", ClusterOperatorName, "conditions", conditions)
	return nil
}

// preflight fails fast when the platform layers the operator depends
// on are absent — in seconds with the reason, not at a rollout wait's
// timeout: the config.openshift.io APIs its FeatureGate and
// ClusterVersion preconditions need, the master node label both
// Deployments select, and the servicecas CRD its ServiceCA CR needs.
func preflight(ctx context.Context, client *kube.Client) error {
	preflightCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	served, err := kube.GroupVersionServed(preflightCtx, client.Discovery, "config.openshift.io/v1")
	cancel()
	if err != nil {
		return fmt.Errorf("checking for the config.openshift.io APIs: %w", err)
	}
	if !served {
		return fmt.Errorf("API config.openshift.io/v1 is not served: the operator's FeatureGate and ClusterVersion preconditions need the real CRDs — was the full-profile create run first?")
	}
	if err := requireMasterLabeledNode(ctx, client); err != nil {
		return err
	}
	crdCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	crd, err := kube.ReadCRD(crdCtx, client.Dynamic, ServiceCASCRDName)
	if err != nil {
		return fmt.Errorf("reading the %s CRD: %w — it is the openshift-api-crds layer's table that installs it; was that layer applied?", ServiceCASCRDName, err)
	}
	if established, why := kube.CRDEstablished(crd); !established {
		return fmt.Errorf("the %s CRD is not Established (%s) — re-run create to converge the openshift-api-crds layer", ServiceCASCRDName, why)
	}
	return nil
}

// requireMasterLabeledNode fails fast when no node carries the master
// role label both Deployments select: the node-labels layer's
// contract, checked before a rollout wait can burn its budget on a
// Deployment that can never schedule.
func requireMasterLabeledNode(ctx context.Context, client *kube.Client) error {
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	nodes, err := client.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing the nodes: %w", err)
	}
	for i := range nodes.Items {
		if v, ok := nodes.Items[i].Labels["node-role.kubernetes.io/master"]; ok && v == "" {
			return nil
		}
	}
	return fmt.Errorf("no node carries the node-role.kubernetes.io/master label both service-ca Deployments select — was the node-labels layer applied?")
}

// applyPreconditions creates the two objects the operator's startup
// blocks on and the two namespaces its controllers write into — the
// CVO's own job on a real cluster, done here under the layer's field
// manager:
//
//   - ClusterVersion/version status: the FeatureGate accessor derives
//     its desired version from status.desired.version, so the
//     spec-only singleton the config-openshift layer applies gets its
//     status written through the subresource.
//   - FeatureGate/cluster: a status entry for PayloadVersion with the
//     three gates the operator queries registered as disabled — their
//     Default-featureSet state on a real 5.2 cluster, and the
//     accessor's Enabled panics on an unregistered name, so an entry
//     missing one would crash the operator instead of defaulting it.
//   - openshift-config-managed, the resource-sync destination the
//     operator publishes the CA bundle copy into, and openshift-config,
//     the user-config namespace it watches.
func applyPreconditions(ctx context.Context, client *kube.Client, log *slog.Logger) error {
	manager := kube.LayerFieldManager(Name)
	if err := client.Apply(ctx, manager, preconditionNamespaces()); err != nil {
		return fmt.Errorf("applying the precondition namespaces: %w", err)
	}
	generation, err := clusterVersionGeneration(ctx, client)
	if err != nil {
		return err
	}
	if err := client.ApplyStatus(ctx, manager, clusterVersionStatus(generation)); err != nil {
		return fmt.Errorf("writing the ClusterVersion %s status: %w", clusterVersionName, err)
	}
	if err := client.Apply(ctx, manager, []*unstructured.Unstructured{featureGate()}); err != nil {
		return fmt.Errorf("applying the FeatureGate %s: %w", featureGateName, err)
	}
	if err := client.ApplyStatus(ctx, manager, FeatureGateStatus()); err != nil {
		return fmt.Errorf("writing the FeatureGate %s status: %w", featureGateName, err)
	}
	log.Info("applied the operator's CVO-less preconditions",
		"featureGate", featureGateName, "clusterVersion", clusterVersionName,
		"payloadVersion", PayloadVersion)
	return nil
}

// clusterVersionGeneration reads the ClusterVersion's current
// metadata.generation: the CRD's status requires observedGeneration,
// and the honest value is the generation the status describes.
func clusterVersionGeneration(ctx context.Context, client *kube.Client) (int64, error) {
	live, err := client.Dynamic.Resource(clusterVersionGVR()).Get(ctx, clusterVersionName, metav1.GetOptions{})
	if err != nil {
		return 0, fmt.Errorf("reading the ClusterVersion %s: %w", clusterVersionName, err)
	}
	generation, found, err := unstructured.NestedInt64(live.Object, "metadata", "generation")
	if err != nil || !found || generation == 0 {
		return 0, fmt.Errorf("the ClusterVersion %s carries no metadata.generation", clusterVersionName)
	}
	return generation, nil
}

// preconditionNamespaces builds the two namespaces the operator
// writes into that no layer creates.
func preconditionNamespaces() []*unstructured.Unstructured {
	newNamespace := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata":   map[string]any{"name": name},
		}}
	}
	return []*unstructured.Unstructured{newNamespace(userConfigNamespace), newNamespace(configManagedNamespace)}
}

// clusterVersionStatus builds the ClusterVersion status-only apply:
// the payload version the FeatureGate entry matches, and the image
// that version rode in on — the digest-pinned operator image, the one
// true statement of what this cluster's "payload" is. The real CRD's
// status requires all four fields once a status is written at all, so
// the apply carries the empty availableUpdates list, the observed
// generation of the spec the status describes, and a versionHash
// fingerprint of the payload — the same shape the CVO writes, minus
// the fields it alone can know.
func clusterVersionStatus(generation int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "ClusterVersion",
		"metadata":   map[string]any{"name": clusterVersionName},
		"status": map[string]any{
			"desired":            map[string]any{"version": PayloadVersion, "image": OperatorImage},
			"availableUpdates":   []any{},
			"observedGeneration": generation,
			"versionHash":        OperatorImage,
		},
	}}
}

// featureGate builds the FeatureGate singleton's main-resource apply:
// the Default feature set (""), what a real cluster carries unless an
// admin opts into a preview set.
func featureGate() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "FeatureGate",
		"metadata":   map[string]any{"name": featureGateName},
		"spec":       map[string]any{"featureSet": ""},
	}}
}

// FeatureGateStatus builds the FeatureGate status-only apply: one
// featureGates entry for PayloadVersion with the payload-wide gate
// set — every gate any 5.2.0 operator in the profile queries —
// registered at its Default-feature-set state. The registration is
// load-bearing, not documentation: library-go's featureGate.Enabled
// panics on a name the entry does not carry, and the pinned commit's
// starter queries ShortCertRotation and ConfigurablePKI while its
// config observer queries TLSGroupPreferences — a gate dropped here
// crashes the operator at its first sync instead of defaulting it.
// Beside the three this operator queries, the entry carries the
// machine-config layer's operator's fourteen gates: both layers'
// operators read the SAME version-keyed entry, and server-side apply
// of the status.featureGates list is all-or-nothing — the last
// writer takes the whole list — so the two layers must write the
// same union or whichever applies last crashes the other's operator
// on its next gate query. A hermetic test in the machine-config
// layer pins the two entries to the same gate set.
func FeatureGateStatus() *unstructured.Unstructured {
	gate := func(name string) map[string]any { return map[string]any{"name": name} }
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "FeatureGate",
		"metadata":   map[string]any{"name": featureGateName},
		"status": map[string]any{
			"featureGates": []any{map[string]any{
				"version": PayloadVersion,
				"enabled": []any{
					gate("AdditionalStorageConfig"),
					gate("CRIOCredentialProviderConfig"),
					gate("IrreconcilableMachineConfig"),
					gate("ManagedBootImagesCPMS"),
				},
				"disabled": []any{
					gate("BGPBasedVIPManagement"),
					gate("ClusterAPIMachineManagement"),
					gate("ConfigurablePKI"),
					gate("GomaxprocsInjection"),
					gate("ImageModeStatusReporting"),
					gate("MachineAPIMigration"),
					gate("ManagedBootImagesAWSCAPI"),
					gate("OSStreams"),
					gate("ShortCertRotation"),
					gate("TLSGroupPreferences"),
					gate("UnifiedClusterManagedDNSAndLB"),
				},
			}},
		},
	}}
}

// waitForClusterOperator waits until the ClusterOperator carries
// conditions, then requires the operator's own verdict on its CVO-less
// run — Available=True and Degraded=False, both explicit — and returns
// the conditions as observed for the record.
func waitForClusterOperator(ctx context.Context, client *kube.Client) (string, error) {
	var observed string
	err := kube.WaitForCondition(ctx, clusterOperatorTimeout,
		fmt.Sprintf("the ClusterOperator %s to report conditions", ClusterOperatorName),
		fmt.Sprintf("the ClusterOperator %s reported no conditions", ClusterOperatorName),
		func(ctx context.Context) (bool, string) {
			conditions, err := readClusterOperatorConditions(ctx, client)
			if err != nil {
				return false, err.Error()
			}
			observed = renderConditions(conditions)
			if why := clusterOperatorHealth(conditions); why != "" {
				return false, why
			}
			return true, ""
		})
	if err != nil {
		return observed, err
	}
	return observed, nil
}

// clusterOperatorGVR is the ClusterOperator resource path, fixed by
// the config.openshift.io CRD the openshift-api-crds layer installs;
// the layer owns the CRD that defines the mapping, so no discovery
// round.
func clusterOperatorGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusteroperators"}
}

// clusterVersionGVR is the ClusterVersion resource path, fixed by the
// config.openshift.io CRD the openshift-api-crds layer installs.
func clusterVersionGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusterversions"}
}

// ReadClusterOperatorConditions reads the live ClusterOperator's
// conditions from a cluster's kubeconfig — config.openshift.io is a
// CRD group, not one the typed clientset serves. Exported for the
// integration test's independent read of the operator's verdict.
func ReadClusterOperatorConditions(ctx context.Context, kubeconfigPath string) ([]any, error) {
	client, err := kube.NewClient(kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("building Kubernetes clients: %w", err)
	}
	return readClusterOperatorConditions(ctx, client)
}

// ClusterOperatorHealth reads one decoded condition set the way a
// consumer reads the ClusterOperator: Available must be True, and
// Degraded must be explicitly False. An absent or Unknown Degraded is
// not health — the operator has not told, and a check that treats
// silence as health passes a cluster whose signer is failing. It
// returns "" when both hold, else the reason. Exported for the
// integration test's independent read of the operator's verdict.
func ClusterOperatorHealth(conditions []any) string {
	return clusterOperatorHealth(conditions)
}

// readClusterOperatorConditions reads the live ClusterOperator's
// conditions through the dynamic client: config.openshift.io is a CRD
// group, not one the typed clientset serves.
func readClusterOperatorConditions(ctx context.Context, client *kube.Client) ([]any, error) {
	live, err := client.Dynamic.Resource(clusterOperatorGVR()).Get(ctx, ClusterOperatorName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	conditions, found, err := unstructured.NestedSlice(live.Object, "status", "conditions")
	if err != nil {
		return nil, err
	}
	if !found || len(conditions) == 0 {
		return nil, fmt.Errorf("no status.conditions yet: the operator's status controller has not synced")
	}
	return conditions, nil
}

// clusterOperatorHealth reads one decoded condition set the way a
// consumer reads the ClusterOperator: Available must be True, and
// Degraded must be explicitly False. An absent or Unknown Degraded is
// not health — the operator has not told, and a check that treats
// silence as health passes a cluster whose signer is failing. It
// returns "" when both hold, else the reason.
func clusterOperatorHealth(conditions []any) string {
	available := conditionEntry(conditions, "Available")
	if available == nil || available["status"] != "True" {
		return "Available is not True: " + renderEntry("Available", available)
	}
	degraded := conditionEntry(conditions, "Degraded")
	if degraded == nil {
		return "the Degraded condition is absent: the operator's status controller has not written its full verdict — not health until it has"
	}
	if status, _ := degraded["status"].(string); status != "False" {
		return "Degraded is not False: " + renderEntry("Degraded", degraded)
	}
	return ""
}

// conditionEntry returns one condition's decoded entry, or nil when
// the set carries no condition of that type.
func conditionEntry(conditions []any, wantType string) map[string]any {
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok || cond["type"] != wantType {
			continue
		}
		return cond
	}
	return nil
}

// renderEntry renders one condition entry for failure messages.
func renderEntry(wantType string, cond map[string]any) string {
	if cond == nil {
		return wantType + " condition absent"
	}
	status, _ := cond["status"].(string)
	reason, _ := cond["reason"].(string)
	message, _ := cond["message"].(string)
	return fmt.Sprintf("%s=%s reason=%q message=%q", wantType, status, reason, message)
}

// renderConditions renders the conditions for the layer's log record.
func renderConditions(conditions []any) string {
	var parts []string
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok {
			continue
		}
		parts = append(parts, fmt.Sprintf("%v=%v", cond["type"], cond["status"]))
	}
	return strings.Join(parts, ",")
}

// statusOnly builds the status-only apply for one object: the
// subresource ignores every other field.
func statusOnly(obj *unstructured.Unstructured) *unstructured.Unstructured {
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
