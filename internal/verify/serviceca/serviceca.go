// Package serviceca is the service-serving-cert CVO-less proof: it
// installs the real origin service-ca-operator on one cluster without
// the cluster-version-operator, with everything the operator needs
// beyond its own manifests pre-created, and proves the annotation
// contract live — an annotated Service yields its named secret with a
// certificate that cryptographically chains to the published CA, and
// an annotated ConfigMap gets the CA bundle injected. Like the
// Compliance Operator proof, it is a deployment proof, not a verify
// check: the operator and everything it applied stay on the cluster,
// it is never reachable from the create path
// (TestNothingImportsTheProofOutsideItsConsumers enforces that), and
// its one consumer is the tagged integration test.
//
// Unlike the compliance proof it is re-runnable: every apply is a
// server-side apply under the proof's own field manager, the CRD is
// created only when absent, and the contract half deletes its own
// throwaway namespace first, so no wait can be satisfied by an earlier
// run's stale state.
package serviceca

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// fieldManager is the manager the proof's applies run under: distinct
// from every layer's manager, so a proof re-run owns exactly the
// fields it applied and nothing a layer converges.
const fieldManager = kube.FieldManager + "/service-ca-proof"

// The names of everything the proof installs or reads. Fixed, not
// options: they are the proof's identity inside one cluster, and the
// upstream operator's own names for its objects.
const (
	// OperatorNamespace is the operator's install namespace and
	// OperandNamespace the operand's — both created by the rendered
	// asset, in the order the CVO itself applies them.
	OperatorNamespace = "openshift-service-ca-operator"
	OperandNamespace  = "openshift-service-ca"

	// OperatorDeployment and OperandDeployment are the two
	// Deployments the proof waits on: the operator the asset applies,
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

	// ProofNamespace is the throwaway namespace the contract half
	// proves the annotations in; ProofService the annotated Service,
	// ProofSecretName the secret its annotation names, and
	// ProofConfigMap the annotated ConfigMap.
	ProofNamespace  = "service-ca-proof"
	ProofService    = "proof"
	ProofSecretName = "proof-serving-cert"
	ProofConfigMap  = "proof-cabundle"

	// clusterVersionName and featureGateName are the two
	// config.openshift.io singletons the operator's startup blocks
	// on; configManagedNamespace is where its resource-sync
	// controller publishes the CA bundle copy, and
	// userConfigNamespace the user-config namespace it watches. All
	// are pre-created by the proof — see the package record in
	// docs/PLAN.md §14 for the behavior with them absent.
	clusterVersionName     = "version"
	featureGateName        = "cluster"
	configManagedNamespace = "openshift-config-managed"
	userConfigNamespace    = "openshift-config"
)

// Wait budgets. Fixed constants, not options: AC-3.1 requires bounded
// waits. The rollout budgets keep headroom for a cold image pull plus
// binfmt emulation — the pinned image is linux/amd64-only, so on an
// arm64 host both pods run under emulation, which the proof must show
// Ready or fail naming.
const (
	preflightTimeout = 2 * time.Minute

	crdEstablishedTimeout = 5 * time.Minute

	operatorRolloutTimeout = 15 * time.Minute
	operandRolloutTimeout  = 15 * time.Minute

	// clusterOperatorTimeout bounds the wait for the operator to
	// report itself: the status controller writes conditions on its
	// sync loop, after the operand deployment it observes is rolled
	// out.
	clusterOperatorTimeout = 5 * time.Minute

	contractTimeout = 5 * time.Minute

	namespaceGoneTimeout = 2 * time.Minute
)

// budgets carries every wait's bound, so the unit tests can drive the
// proof against a fake apiserver with budgets the test can out-live.
type budgets struct {
	preflight, crdEstablished, operatorRollout, operandRollout, clusterOperator, contract, namespaceGone time.Duration
}

func defaultBudgets() budgets {
	return budgets{
		preflight:       preflightTimeout,
		crdEstablished:  crdEstablishedTimeout,
		operatorRollout: operatorRolloutTimeout,
		operandRollout:  operandRolloutTimeout,
		clusterOperator: clusterOperatorTimeout,
		contract:        contractTimeout,
		namespaceGone:   namespaceGoneTimeout,
	}
}

// Options configures one proof run.
type Options struct {
	// KubeconfigPath is the cluster-admin kubeconfig of the cluster to
	// prove. Required.
	KubeconfigPath string

	// Log receives the proof's progress lines. Nil means slog.Default.
	Log *slog.Logger
}

// Prove installs the pinned origin service-ca-operator on the cluster
// behind opts.KubeconfigPath without the CVO and proves the service
// serving-cert annotation contract live: the operator and operand
// Deployments Ready, the ClusterOperator reporting Available, a
// Service annotated serving-cert-secret-name yielding its named
// secret with a certificate chaining to the published CA, and a
// ConfigMap annotated inject-cabundle getting the CA bundle injected.
// On success the operator and its operand stay on the cluster (a
// deployment proof, not a check); the caller owns the cluster's
// lifecycle around it.
func Prove(ctx context.Context, opts Options) error {
	return prove(ctx, opts, defaultBudgets())
}

func prove(ctx context.Context, opts Options, b budgets) error {
	if opts.KubeconfigPath == "" {
		return errors.New("service-ca proof: KubeconfigPath is required")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	// One kubeconfig load builds the one client set the whole proof
	// uses: every request resolves exactly the cluster that load
	// resolved, and the shared transport refuses redirects.
	cfg, err := kube.RESTConfig(opts.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("loading the kubeconfig: %w", err)
	}
	client, err := kube.NewNoRedirectClientFromConfig(cfg)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}

	// Preflight: a cluster without the platform layers fails here, in
	// seconds with the reason, not at a rollout wait's timeout.
	preflightCtx, cancel := context.WithTimeout(ctx, b.preflight)
	served, err := kube.GroupVersionServed(preflightCtx, client.Discovery, "config.openshift.io/v1")
	cancel()
	if err != nil {
		return fmt.Errorf("checking for the config.openshift.io APIs: %w", err)
	}
	if !served {
		return fmt.Errorf("API config.openshift.io/v1 is not served: the operator's FeatureGate and ClusterVersion preconditions need the real CRDs — was the full-profile create run first?")
	}
	if err := requireMasterLabeledNode(ctx, client, b.preflight); err != nil {
		return err
	}

	// The servicecas CRD before the ServiceCA CR that is its kind.
	if err := applyServiceCASCRD(ctx, client, log, b.crdEstablished); err != nil {
		return err
	}

	// The CVO-less preconditions before the operator that needs them:
	// the FeatureGate/ClusterVersion pair the operator's startup
	// blocks on, and the namespaces its controllers write into.
	log.Info("applying the operator's CVO-less preconditions",
		"featureGate", featureGateName, "clusterVersion", clusterVersionName,
		"payloadVersion", PayloadVersion)
	if err := applyFeatureGatePreconditions(ctx, client); err != nil {
		return err
	}

	// The rendered operator asset: the pinned commit's own manifests,
	// both image refs digest-pinned, in the CVO's order.
	asset, err := kube.DecodeManifests(strings.NewReader(operatorAsset))
	if err != nil {
		return fmt.Errorf("decoding the committed operator asset (%s): %w", assetPath, err)
	}
	if err := ValidateOperatorAsset([]byte(operatorAsset)); err != nil {
		return fmt.Errorf("the committed operator asset (%s): %w", assetPath, err)
	}
	log.Info("applying the service-ca-operator", "objects", len(asset),
		"image", OperatorImage, "commit", OperatorCommit)
	if err := client.Apply(ctx, fieldManager, asset); err != nil {
		return fmt.Errorf("applying the operator asset: %w", err)
	}
	// The ClusterOperator's status travels through the subresource
	// the real CRD serves; a main-resource apply drops it.
	for _, obj := range asset {
		if obj.GetKind() != "ClusterOperator" {
			continue
		}
		if err := client.ApplyStatus(ctx, fieldManager, statusOnly(obj)); err != nil {
			return fmt.Errorf("applying the %s status: %w", obj.GetName(), err)
		}
	}

	// The operator, then the operand it self-applies from bindata.
	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperatorNamespace, OperatorDeployment, b.operatorRollout); err != nil {
		return fmt.Errorf("the service-ca-operator Deployment did not roll out (the pinned image is linux/amd64-only; on an arm64 host this is the emulation path — check the pod's events for image pull or qemu failures): %w", err)
	}
	log.Info("the service-ca-operator is running", "namespace", OperatorNamespace)

	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperandNamespace, OperandDeployment, b.operandRollout); err != nil {
		return fmt.Errorf("the service-ca operand Deployment did not roll out (the operator applies it from its own bindata — read the operator pod's log for the apply error): %w", err)
	}
	log.Info("the service-ca operand is running", "namespace", OperandNamespace)

	// The ClusterOperator the way a consumer reads it: conditions
	// observed and recorded, Available required.
	conditions, err := waitForClusterOperator(ctx, client, b.clusterOperator)
	if err != nil {
		return err
	}
	log.Info("the ClusterOperator reports", "name", ClusterOperatorName, "conditions", conditions)

	return proveContract(ctx, client, log, b)
}

// requireMasterLabeledNode fails fast when no node carries the master
// role label both Deployments select: the node-labels layer's
// contract, checked before a rollout wait can burn its budget on a
// Deployment that can never schedule.
func requireMasterLabeledNode(ctx context.Context, client *kube.Client, budget time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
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

// applyServiceCASCRD installs the servicecas CRD from the committed
// openshift/api manifest — created only when absent, like the
// bootstrap's own CRD writes — and waits for it to reach Established:
// the ServiceCA CR apply that follows is refused until the apiserver
// serves the kind.
func applyServiceCASCRD(ctx context.Context, client *kube.Client, log *slog.Logger, budget time.Duration) error {
	if got := sha256Hex([]byte(servicecasCRD)); got != ServiceCASCRDDigest {
		return fmt.Errorf("the committed %s carries sha256:%s, want the pinned sha256:%s — the CRD bytes and the pin have drifted apart", "manifests/servicecas.crd.yaml", got, ServiceCASCRDDigest)
	}
	crd, err := kube.DecodeManifests(strings.NewReader(servicecasCRD))
	if err != nil || len(crd) != 1 || crd[0].GetKind() != "CustomResourceDefinition" || crd[0].GetName() != ServiceCASCRDName {
		return fmt.Errorf("the committed servicecas CRD manifest does not decode as the %s CustomResourceDefinition", ServiceCASCRDName)
	}
	created, err := client.CreateAbsentCRD(ctx, crd[0])
	if err != nil {
		return fmt.Errorf("creating the %s CRD: %w", ServiceCASCRDName, err)
	}
	if !created {
		log.Info("the servicecas CRD is already present; leaving it as installed", "name", ServiceCASCRDName)
	}
	if err := kube.WaitForCRDsEstablished(ctx, client.Dynamic, budget, []string{ServiceCASCRDName}); err != nil {
		return fmt.Errorf("the %s CRD did not reach Established: %w", ServiceCASCRDName, err)
	}
	return nil
}

// applyFeatureGatePreconditions creates the two objects the
// operator's startup blocks on and the two namespaces its controllers
// write into — the CVO's own job on a real cluster, done here under
// the proof's field manager:
//
//   - ClusterVersion/version status: the FeatureGate accessor derives
//     its desired version from status.desired.version, so the
//     spec-only singleton the config-openshift layer applies gets its
//     status written through the subresource.
//   - FeatureGate/cluster: a status entry for PayloadVersion with the
//     two gates the operator queries registered as disabled — their
//     Default-featureSet state on a real 4.22 cluster, and the
//     accessor's Enabled panics on an unregistered name, so an empty
//     entry would crash the operator instead of defaulting it.
//   - openshift-config-managed, the resource-sync destination the
//     operator publishes the CA bundle copy into, and openshift-config,
//     the user-config namespace it watches.
func applyFeatureGatePreconditions(ctx context.Context, client *kube.Client) error {
	if err := client.Apply(ctx, fieldManager, preconditionNamespaces()); err != nil {
		return fmt.Errorf("applying the precondition namespaces: %w", err)
	}
	generation, err := clusterVersionGeneration(ctx, client)
	if err != nil {
		return err
	}
	if err := client.ApplyStatus(ctx, fieldManager, clusterVersionStatus(generation)); err != nil {
		return fmt.Errorf("writing the ClusterVersion %s status: %w", clusterVersionName, err)
	}
	if err := client.Apply(ctx, fieldManager, []*unstructured.Unstructured{featureGate()}); err != nil {
		return fmt.Errorf("applying the FeatureGate %s: %w", featureGateName, err)
	}
	if err := client.ApplyStatus(ctx, fieldManager, featureGateStatus()); err != nil {
		return fmt.Errorf("writing the FeatureGate %s status: %w", featureGateName, err)
	}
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

// featureGateStatus builds the FeatureGate status-only apply: one
// featureGates entry for PayloadVersion with both gates the operator
// queries disabled — their state under the Default feature set.
func featureGateStatus() *unstructured.Unstructured {
	gate := func(name string) map[string]any { return map[string]any{"name": name} }
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "FeatureGate",
		"metadata":   map[string]any{"name": featureGateName},
		"status": map[string]any{
			"featureGates": []any{map[string]any{
				"version":  PayloadVersion,
				"enabled":  []any{},
				"disabled": []any{gate("ShortCertRotation"), gate("ConfigurablePKI")},
			}},
		},
	}}
}

// waitForClusterOperator waits until the ClusterOperator carries
// conditions, then requires Available=True and Degraded=False — the
// operator's own verdict on its CVO-less run — and returns the
// conditions as observed for the record.
func waitForClusterOperator(ctx context.Context, client *kube.Client, budget time.Duration) (string, error) {
	var observed string
	err := kube.WaitForCondition(ctx, budget,
		fmt.Sprintf("the ClusterOperator %s to report conditions", ClusterOperatorName),
		fmt.Sprintf("the ClusterOperator %s reported no conditions", ClusterOperatorName),
		func(ctx context.Context) (bool, string) {
			live, err := readClusterOperator(ctx, client)
			if err != nil {
				return false, err.Error()
			}
			conditions, found, err := unstructured.NestedSlice(live.Object, "status", "conditions")
			if err != nil {
				return false, err.Error()
			}
			if !found || len(conditions) == 0 {
				return false, "no status.conditions yet: the operator's status controller has not synced"
			}
			observed = renderConditions(conditions)
			if available, why := conditionStatus(conditions, "Available"); !available {
				return false, "Available is not True: " + why
			}
			if degraded, why := conditionStatus(conditions, "Degraded"); degraded {
				return false, "Degraded is True: " + why
			}
			return true, ""
		})
	if err != nil {
		return observed, err
	}
	return observed, nil
}

// clusterVersionGVR is the ClusterVersion resource path, fixed by the
// config.openshift.io CRD the openshift-api-crds layer installs.
func clusterVersionGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusterversions"}
}

// clusterOperatorGVR is the ClusterOperator resource path, fixed by
// the config.openshift.io CRD the openshift-api-crds layer installs;
// the layer owns the CRD that defines the mapping, so no discovery
// round.
func clusterOperatorGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusteroperators"}
}

// readClusterOperator reads the live ClusterOperator through the
// dynamic client: config.openshift.io is a CRD group, not one the
// typed clientset serves.
func readClusterOperator(ctx context.Context, client *kube.Client) (*unstructured.Unstructured, error) {
	gvr := clusterOperatorGVR()
	live, err := client.Dynamic.Resource(gvr).Get(ctx, ClusterOperatorName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return live, nil
}

// conditionStatus reads one condition's True/False from the decoded
// status slice, with its reason and message when carried.
func conditionStatus(conditions []any, wantType string) (bool, string) {
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok || cond["type"] != wantType {
			continue
		}
		status, _ := cond["status"].(string)
		reason, _ := cond["reason"].(string)
		message, _ := cond["message"].(string)
		return status == "True", fmt.Sprintf("%s=%s reason=%q message=%q", wantType, status, reason, message)
	}
	return false, wantType + " condition absent"
}

// renderConditions renders the conditions for the proof's log record.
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

// proveContract proves the annotation contract live from a fresh
// namespace: the annotated Service's named secret with a certificate
// chaining to the published CA, and the annotated ConfigMap's injected
// CA bundle. The namespace is deleted first — a leftover from an
// interrupted run must not satisfy the waits with stale state.
func proveContract(ctx context.Context, client *kube.Client, log *slog.Logger, b budgets) error {
	if err := resetProofNamespace(ctx, client, b.namespaceGone); err != nil {
		return err
	}
	log.Info("proving the serving-cert annotation contract",
		"namespace", ProofNamespace, "service", ProofService, "secret", ProofSecretName)
	if err := client.Apply(ctx, fieldManager, contractObjects()); err != nil {
		return fmt.Errorf("applying the proof's contract objects: %w", err)
	}

	crt, key, err := waitForServingSecret(ctx, client, b.contract)
	if err != nil {
		return err
	}
	caPEM, err := readPublishedCA(ctx, client)
	if err != nil {
		return err
	}
	caCerts, err := parseCerts(caPEM, "the published CA bundle")
	if err != nil {
		return fmt.Errorf("the published CA bundle failed to parse: %w", err)
	}
	log.Info("the published service CA", "configmap", OperandNamespace+"/"+SigningCABundleConfigMap, "ca", renderSubjects(caCerts))
	if err := verifyServingSecret(crt, key, caPEM); err != nil {
		return fmt.Errorf("the serving-cert secret the service-ca produced failed verification: %w", err)
	}
	log.Info("the annotated Service yielded its named secret: certificate chains to the published CA",
		"secret", ProofSecretName, "sans", strings.Join(expectedSANs(ProofService, ProofNamespace), ","))

	log.Info("proving the CA-bundle injection contract", "configmap", ProofConfigMap)
	injected, err := waitForInjectedBundle(ctx, client, b.contract)
	if err != nil {
		return err
	}
	if err := verifyInjectedBundle(injected, caPEM, crt); err != nil {
		return fmt.Errorf("the CA bundle the service-ca injected failed verification: %w", err)
	}
	log.Info("the annotated ConfigMap got the service-ca.crt bundle injected: the bundle is the published CA and verifies the serving certificate")
	return nil
}

// resetProofNamespace deletes a leftover proof namespace and waits for
// the name to be free, then creates a fresh one: the contract waits
// must observe this run's objects, not an earlier run's.
func resetProofNamespace(ctx context.Context, client *kube.Client, budget time.Duration) error {
	if err := client.Clientset.CoreV1().Namespaces().Delete(ctx, ProofNamespace, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting a leftover %s namespace: %w", ProofNamespace, err)
	}
	if err := kube.WaitForCondition(ctx, budget,
		fmt.Sprintf("the %s namespace to be gone", ProofNamespace),
		fmt.Sprintf("the %s namespace is still held", ProofNamespace),
		func(ctx context.Context) (bool, string) {
			_, err := client.Clientset.CoreV1().Namespaces().Get(ctx, ProofNamespace, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, ""
			}
			if err != nil {
				return false, err.Error()
			}
			return false, "an object holds the namespace's deletion"
		}); err != nil {
		return err
	}
	_, err := client.Clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: ProofNamespace},
	}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("creating the %s namespace: %w", ProofNamespace, err)
	}
	return nil
}

// contractObjects builds the annotated Service and ConfigMap the
// contract is proven through, shaped the way the consuming charts
// shape theirs.
func contractObjects() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Service",
				"metadata": map[string]any{
					"name":      ProofService,
					"namespace": ProofNamespace,
					"annotations": map[string]any{
						servingCertSecretAnnotation: ProofSecretName,
					},
				},
				"spec": map[string]any{
					"ports":    []any{map[string]any{"name": "https", "port": int64(443), "protocol": "TCP", "targetPort": int64(8443)}},
					"selector": map[string]any{"app": ProofService},
				},
			},
		},
		{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "ConfigMap",
				"metadata": map[string]any{
					"name":      ProofConfigMap,
					"namespace": ProofNamespace,
					"annotations": map[string]any{
						cabundleInjectionAnnotation: "true",
					},
				},
				"data": map[string]any{"placeholder": ""},
			},
		},
	}
}

// waitForServingSecret waits until the annotated Service's named
// secret exists with both TLS keys, and returns their bytes.
func waitForServingSecret(ctx context.Context, client *kube.Client, budget time.Duration) (crt, key []byte, err error) {
	err = kube.WaitForCondition(ctx, budget,
		fmt.Sprintf("the %s secret to be minted", ProofSecretName),
		fmt.Sprintf("the %s secret was not minted", ProofSecretName),
		func(ctx context.Context) (bool, string) {
			secret, err := client.Clientset.CoreV1().Secrets(ProofNamespace).Get(ctx, ProofSecretName, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			crt = secret.Data[corev1.TLSCertKey]
			key = secret.Data[corev1.TLSPrivateKeyKey]
			if len(crt) == 0 || len(key) == 0 {
				return false, "the secret exists but carries no tls.crt/tls.key pair yet"
			}
			return true, ""
		})
	return crt, key, err
}

// readPublishedCA reads the CA bundle the operator publishes: the
// signing-cabundle ConfigMap in the operand namespace, the operand's
// own mounted source of trust.
func readPublishedCA(ctx context.Context, client *kube.Client) ([]byte, error) {
	cm, err := client.Clientset.CoreV1().ConfigMaps(OperandNamespace).Get(ctx, SigningCABundleConfigMap, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading the published CA bundle (%s/%s): %w", OperandNamespace, SigningCABundleConfigMap, err)
	}
	caPEM := []byte(cm.Data[SigningCABundleKey])
	if len(caPEM) == 0 {
		return nil, fmt.Errorf("the published CA bundle %s/%s carries no %q data", OperandNamespace, SigningCABundleConfigMap, SigningCABundleKey)
	}
	return caPEM, nil
}

// waitForInjectedBundle waits until the annotated ConfigMap carries
// the service-ca.crt key, and returns its bytes.
func waitForInjectedBundle(ctx context.Context, client *kube.Client, budget time.Duration) ([]byte, error) {
	var injected []byte
	err := kube.WaitForCondition(ctx, budget,
		fmt.Sprintf("the %s ConfigMap to get its CA bundle injected", ProofConfigMap),
		fmt.Sprintf("the %s ConfigMap got no CA bundle injected", ProofConfigMap),
		func(ctx context.Context) (bool, string) {
			cm, err := client.Clientset.CoreV1().ConfigMaps(ProofNamespace).Get(ctx, ProofConfigMap, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			injected = []byte(cm.Data["service-ca.crt"])
			if len(injected) == 0 {
				return false, "no service-ca.crt key yet: the injector has not reconciled the ConfigMap"
			}
			return true, ""
		})
	return injected, err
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
