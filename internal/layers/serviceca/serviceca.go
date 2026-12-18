// Package serviceca installs the real origin service-ca-operator
// CVO-less: its own pinned upstream manifests (both image refs
// digest-pinned), plus the objects the operator needs beyond them —
// the FeatureGate/ClusterVersion status pair its startup blocks on
// (synthetic, in the CVO's shape) and the namespaces its controllers
// write into. The operand mints serving certificates for Services
// annotated serving-cert-secret-name and injects the CA bundle into
// ConfigMaps annotated inject-cabundle: the annotation contract a
// deploying consumer's OpenShift mode depends on. The servicecas CRD
// is the openshift-api-crds layer's; this layer refuses to run before
// it is Established.
//
// The operand Deployment sets runAsNonRoot without a UID and its image
// has no USER directive, so its pod needs a UID injected at admission
// — the scc-admission layer's job; its default watchedNamespaces
// covers the operand namespace, and an override that drops
// openshift-service-ca fails this layer's operand rollout naming the
// cause. The operator Deployment carries an explicit runAsUser and
// needs nothing.
//
// Both namespaces are admin-only: upstream's own ClusterRoleBinding
// is a cluster-admin grant, and the operand mounts the cluster's
// service signing key with cluster-wide Secret read/write. The
// NetworkPolicies allow all egress to the API server, and the SCC UID
// injection is a runAsUser default, not restricted-v2 — the condition
// CVE-2026-92828 (OCPBUGS-111304) tracks; reserve both namespaces for
// managed components.
//
// Fidelity limits (PLAN §14): CA rotation is untested, the
// FeatureGate/ClusterVersion status is synthetic, and the 0000_90
// cluster-monitoring manifests stay unapplied.
//
// `images.operator` overrides the operator image everywhere it runs
// (Deployment, CONTROLLER_IMAGE env, synthetic ClusterVersion status,
// preconditions). It must be an exact digest reference — a drifted
// tag fails silently while a dead digest fails loudly (PLAN §3.2) —
// and nothing scans an overridden executable. Absent settings keep
// the compiled pin; Verify asserts the effective image.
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
	// Images is the digest-only override map: the override where
	// configured, the compiled pin otherwise.
	Images struct {
		Operator string `yaml:"operator"`
	} `yaml:"images"`
}

func defaultSettings() settings {
	var s settings
	s.Images.Operator = OperatorImage
	return s
}

// decodeSettings resolves the layer's configuration; the operator
// image must be an exact digest reference — a drifted tag fails
// silently while a dead digest fails loudly (PLAN §3.2).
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

// operatorOverrideNote names the configured operator override in a
// failed wait's error, so a failure under an override does not read
// as the pinned build's fault. Empty when the configuration keeps the
// pin.
func (s settings) operatorOverrideNote() string {
	if s.Images.Operator == OperatorImage {
		return ""
	}
	return fmt.Sprintf(" — under the configured images.operator override %q", s.Images.Operator)
}

// The names of everything the layer installs or reads — the
// operator's own names for its objects, fixed.
const (
	OperatorNamespace = "openshift-service-ca-operator"
	OperandNamespace  = "openshift-service-ca"

	OperatorDeployment = "service-ca-operator"
	OperandDeployment  = "service-ca"

	ClusterOperatorName = "service-ca"

	// SigningCABundleConfigMap is where the operator publishes the CA
	// bundle (name fixed by the operator's api constants);
	// SigningCABundleKey is its data key.
	SigningCABundleConfigMap = "signing-cabundle"
	SigningCABundleKey       = "ca-bundle.crt"

	// clusterVersionName is the singleton the operator's startup blocks
	// on beside the FeatureGate (whose name lives in internal/payload,
	// the one builder both layers write it through).
	// configManagedNamespace and userConfigNamespace are the namespaces
	// its controllers write into; all are applied by the layer (see
	// PLAN §14 for the behavior with them absent).
	clusterVersionName     = "version"
	configManagedNamespace = "openshift-config-managed"
	userConfigNamespace    = "openshift-config"
)

// Wait budgets: fixed constants, not settings (AC-3.1). The rollout
// budgets keep headroom for a cold image pull plus binfmt emulation —
// the pinned image is linux/amd64-only, so on an arm64 host both pods
// run under emulation.
const (
	preflightTimeout = 2 * time.Minute

	operatorRolloutTimeout = 15 * time.Minute
	operandRolloutTimeout  = 15 * time.Minute

	// clusterOperatorTimeout bounds the wait for the operator's status
	// controller to write its conditions after the rollout.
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

// PinnedImages returns the effective operator image for create's
// digest preflight: the operator Deployment and its operand both run
// it, and the kind nodes pull it at rollout.
func (Layer) PinnedImages(_ context.Context, env layers.Env) ([]layers.PinnedImage, error) {
	s, err := decodeSettings(env)
	if err != nil {
		return nil, err
	}
	return []layers.PinnedImage{{Ref: s.Images.Operator}}, nil
}

// Prerequisites names the layers Apply assumes: the servicecas and
// config CRDs, and the SCC UID injection its operand pods need at
// admission (a webhook that arrives after the pod was created
// unmutated cannot help it).
func (Layer) Prerequisites() []string {
	// "scc-admission" is sccadmission.Name, spelled literally: importing
	// that package would be a cycle (scc-admission imports this one).
	return []string{openshiftapicrds.Name, "scc-admission"}
}

// Apply converges the cluster to the layer's desired state: preflight,
// apply the CVO-less preconditions, apply the rendered operator asset
// with the effective image substituted at the render's anchored
// surfaces, wait for both Deployments, and require the ClusterOperator
// verdict — Available=True and Degraded=False, both explicit.
// Re-running converges: every apply is server-side, and the waits
// complete immediately on a healthy cluster.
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

	// Decoded once for validation, image-override substitution, and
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
	// The ClusterOperator's status travels through the subresource;
	// a main-resource apply drops it.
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

	conditions, err := waitForClusterOperator(ctx, client)
	if err != nil {
		return fmt.Errorf("%w%s", err, s.operatorOverrideNote())
	}
	env.Log.Info("the ClusterOperator reports", "name", ClusterOperatorName, "conditions", conditions)
	return nil
}

// preflight fails fast when the platform layers the operator depends
// on are absent — in seconds with the reason, not at a rollout wait's
// timeout: the config.openshift.io APIs, the master node label both
// Deployments select, and the servicecas CRD.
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
// label both Deployments select — the node-labels layer's contract,
// checked before a rollout wait can burn its budget.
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

// applyPreconditions creates the objects the operator's startup blocks
// on and the namespaces its controllers write into — the CVO's job on
// a real cluster, done here under the layer's field manager:
//
//   - ClusterVersion/version status: the FeatureGate accessor derives
//     its desired version from status.desired.version.
//   - FeatureGate/cluster: the payload-wide status entry for
//     PayloadVersion, registering the gates the operator queries; the
//     accessor's Enabled panics on an unregistered name, so an entry
//     missing one would crash the operator instead of defaulting it.
//   - openshift-config-managed and openshift-config.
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
// metadata.generation: the CRD's status requires observedGeneration.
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

// clusterVersionStatus builds the ClusterVersion status-only apply.
// The real CRD's status requires all four fields once a status is
// written at all — the CVO's shape, minus the fields it alone can
// know.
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
// conditions and the operator's verdict is healthy, returning the
// conditions as observed for the record.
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

// clusterOperatorGVR and clusterVersionGVR are the resource paths the
// openshift-api-crds layer's CRDs fix; the layer owns the CRDs, so no
// discovery round.
func clusterOperatorGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusteroperators"}
}

func clusterVersionGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusterversions"}
}

// ReadClusterOperatorConditions and ClusterOperatorHealth give the
// integration test an independent read of the operator's verdict.
// config.openshift.io is a CRD group, not one the typed clientset
// serves, so both read through the dynamic client.
func ReadClusterOperatorConditions(ctx context.Context, kubeconfigPath string) ([]any, error) {
	client, err := kube.NewClient(kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("building Kubernetes clients: %w", err)
	}
	return readClusterOperatorConditions(ctx, client)
}

// ClusterOperatorHealth reads one decoded condition set the way a
// consumer reads the ClusterOperator: Available must be True, and
// Degraded must be explicitly False — an absent or Unknown Degraded
// is not health, and a check that treats silence as health passes a
// cluster whose signer is failing. Returns "" when both hold.
func ClusterOperatorHealth(conditions []any) string {
	return clusterOperatorHealth(conditions)
}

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

// clusterOperatorHealth reads one decoded condition set: Available
// must be True, Degraded explicitly False (an absent or Unknown
// Degraded is not health). Returns "" when both hold, else the
// reason.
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
