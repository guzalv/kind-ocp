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
// The settings carry a digest-only images map for consumers with
// restricted networks or their own registries: `images.operator`
// overrides the operator image everywhere it runs — the operator
// Deployment the asset applies and its operand (the same image's
// `controller` subcommand, reached through the CONTROLLER_IMAGE env),
// the synthetic ClusterVersion status's desired image and versionHash,
// and the preconditions the operator blocks on. Every value must be
// an exact digest reference, the same rule the render enforces on its
// own pins — deliberate policy (PLAN §3.2): a drifted tag fails
// silently while a dead digest fails loudly. The override is the
// consumer's trust decision: nothing scans an overridden executable.
// Absent/empty settings keep the compiled pin; Verify asserts the
// effective image, so create and verify must run with the same
// configuration.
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

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/stackrox/kind-ocp/internal/payload"
	"github.com/stackrox/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "service-ca"

// settings is the layer's resolved configuration; unset keys keep the
// compiled pin.
type settings struct {
	// Images is the digest-only override map. The effective image is
	// the override where configured, the compiled pin otherwise.
	Images struct {
		Operator string `yaml:"operator"`
	} `yaml:"images"`
}

// defaultSettings returns the compiled pin as the overlay target:
// only keys present in the config file move.
func defaultSettings() settings {
	var s settings
	s.Images.Operator = OperatorImage
	return s
}

// decodeSettings resolves the layer's configuration. The value must
// be an exact digest reference — the same rule the render enforces on
// its own pin, and deliberate policy (PLAN §3.2): a drifted tag fails
// silently while a dead digest fails loudly. A key set to an empty
// value is refused like any other non-digest ref.
func decodeSettings(env layers.Env) (settings, error) {
	s := defaultSettings()
	if err := env.DecodeSettings(Name, &s); err != nil {
		return settings{}, err
	}
	if !digestRefPattern.MatchString(s.Images.Operator) {
		return settings{}, fmt.Errorf("layer %s: images.operator must be exactly one digest-pinned image reference (repository@sha256:<64 lowercase hex digits>; a floating tag is refused by design — PLAN §3.2), got %q", Name, s.Images.Operator)
	}
	return s, nil
}

// operatorOverrideNote names the configured operator override for a
// failed wait's error: a wait that fails under an override must say
// so, or the failure reads as the pinned build's or the substrate's
// fault. Empty when the configuration keeps the pin.
func (s settings) operatorOverrideNote() string {
	if s.Images.Operator == OperatorImage {
		return ""
	}
	return fmt.Sprintf(" — under the configured images.operator override %q", s.Images.Operator)
}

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

	// clusterVersionName is the config.openshift.io singleton the
	// operator's startup blocks on beside the FeatureGate; the
	// FeatureGate's own name lives in internal/payload, the one
	// builder both layers write it through. configManagedNamespace is
	// where its resource-sync controller publishes the CA bundle copy,
	// and userConfigNamespace the user-config namespace it watches.
	// All are applied by the layer — see the package record in
	// docs/PLAN.md §14 for the behavior with them absent.
	clusterVersionName     = "version"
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

// ValidateSettings checks the layer's section at plan time through the
// same decode Apply runs.
func (Layer) ValidateSettings(env layers.Env) error {
	_, err := decodeSettings(env)
	return err
}

// PinnedImages returns the layer's resolved registry images for
// create's digest preflight: the effective operator image — the
// compiled pin or the configured images.operator override — which the
// operator Deployment and its operand both run. The kind nodes pull
// it at rollout.
func (Layer) PinnedImages(_ context.Context, env layers.Env) ([]layers.PinnedImage, error) {
	s, err := decodeSettings(env)
	if err != nil {
		return nil, err
	}
	return []layers.PinnedImage{{Ref: s.Images.Operator}}, nil
}

// Prerequisites names the layers Apply assumes: the servicecas and
// config CRDs its objects are, and the SCC UID injection its operand
// pods need at admission (a webhook that arrives after the pod was
// created unmutated cannot help it).
func (Layer) Prerequisites() []string {
	// "scc-admission" is sccadmission.Name, spelled literally: importing
	// that package would be a cycle (scc-admission imports this one for
	// its operand namespace).
	return []string{openshiftapicrds.Name, "scc-admission"}
}

// Apply converges the cluster to the layer's desired state: preflight
// the platform objects the operator cannot run without, apply the
// CVO-less preconditions, apply the rendered operator asset under the
// layer's field manager — with the settings' effective image
// substituted into the decoded asset at exactly the render's anchored
// surfaces — wait for both Deployments to roll out, and require the
// ClusterOperator's own verdict — Available=True and Degraded=False,
// both explicit. Re-running converges: every apply is a server-side
// apply, and the waits complete immediately on an already-healthy
// cluster.
func (l Layer) Apply(ctx context.Context, env layers.Env) error {
	s, err := decodeSettings(env)
	if err != nil {
		return err
	}
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}

	if err := preflight(ctx, client); err != nil {
		return err
	}
	if err := applyPreconditions(ctx, client, env.Log, s); err != nil {
		return err
	}

	// The rendered operator asset: the pinned commit's own manifests,
	// both image refs digest-pinned, in the CVO's order — decoded once
	// for the validation, the image-override substitution, and the
	// apply.
	asset, err := kube.DecodeManifests(strings.NewReader(operatorAsset))
	if err != nil {
		return fmt.Errorf("decoding the committed operator asset (%s): %w", assetPath, err)
	}
	if err := ValidateOperatorAsset(asset); err != nil {
		return fmt.Errorf("the committed operator asset (%s): %w", assetPath, err)
	}
	if err := applyImageOverrides(asset, s.Images.Operator); err != nil {
		return fmt.Errorf("substituting the configured image into the operator asset (%s): %w", assetPath, err)
	}
	env.Log.Info("applying the service-ca-operator", "objects", len(asset),
		"image", s.Images.Operator, "commit", OperatorCommit)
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
		return fmt.Errorf("the service-ca-operator Deployment did not roll out (the pinned image is linux/amd64-only; on an arm64 host this is the emulation path — check the pod's events for image pull or qemu failures): %w%s", err, s.operatorOverrideNote())
	}
	env.Log.Info("the service-ca-operator is running", "namespace", OperatorNamespace)

	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperandNamespace, OperandDeployment, operandRolloutTimeout); err != nil {
		return fmt.Errorf("the service-ca operand Deployment did not roll out: %w — the operand sets runAsNonRoot without a UID and the image runs as root, so its pod needs a UID injected at admission (the platform's SCC behavior): the scc-admission layer adds %s to its watched namespaces automatically wherever this layer is applied, so a rollout failure here means the scc-admission layer itself is missing or broken (was it in the profile? is its webhook Deployment Available?) — and read the operator pod's log if the webhook does cover the namespace%s", err, OperandNamespace, s.operatorOverrideNote())
	}
	env.Log.Info("the service-ca operand is running", "namespace", OperandNamespace)

	// The ClusterOperator the way a consumer reads it: conditions
	// observed and recorded, Available required, Degraded explicitly
	// not set.
	conditions, err := waitForClusterOperator(ctx, client)
	if err != nil {
		return fmt.Errorf("%w%s", err, s.operatorOverrideNote())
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
//   - FeatureGate/cluster: the payload-wide status entry for
//     PayloadVersion — internal/payload's one builder, shared with
//     the machine-config layer — registering the gates the operator
//     queries at their Default-featureSet state; the accessor's
//     Enabled panics on an unregistered name, so an entry missing one
//     would crash the operator instead of defaulting it.
//   - openshift-config-managed, the resource-sync destination the
//     operator publishes the CA bundle copy into, and openshift-config,
//     the user-config namespace it watches.
func applyPreconditions(ctx context.Context, client *kube.Client, log *slog.Logger, s settings) error {
	manager := kube.LayerFieldManager(Name)
	if err := client.Apply(ctx, manager, preconditionNamespaces()); err != nil {
		return fmt.Errorf("applying the precondition namespaces: %w", err)
	}
	generation, err := clusterVersionGeneration(ctx, client)
	if err != nil {
		return err
	}
	if err := client.ApplyStatus(ctx, manager, clusterVersionStatus(generation, s.Images.Operator)); err != nil {
		return fmt.Errorf("writing the ClusterVersion %s status: %w", clusterVersionName, err)
	}
	if err := client.Apply(ctx, manager, []*unstructured.Unstructured{payload.FeatureGate()}); err != nil {
		return fmt.Errorf("applying the FeatureGate %s: %w", payload.FeatureGateName, err)
	}
	if err := client.ApplyStatus(ctx, manager, payload.FeatureGateStatus()); err != nil {
		return fmt.Errorf("writing the FeatureGate %s status entry for %s: %w", payload.FeatureGateName, PayloadVersion, err)
	}
	log.Info("applied the operator's CVO-less preconditions",
		"featureGate", payload.FeatureGateName, "clusterVersion", clusterVersionName,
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
// that version rode in on — the effective operator image, the one
// true statement of what this cluster's "payload" is. The real CRD's
// status requires all four fields once a status is written at all, so
// the apply carries the empty availableUpdates list, the observed
// generation of the spec the status describes, and a versionHash
// fingerprint of the payload — the same shape the CVO writes, minus
// the fields it alone can know.
func clusterVersionStatus(generation int64, image string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "ClusterVersion",
		"metadata":   map[string]any{"name": clusterVersionName},
		"status": map[string]any{
			"desired":            map[string]any{"version": PayloadVersion, "image": image},
			"availableUpdates":   []any{},
			"observedGeneration": generation,
			"versionHash":        image,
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
