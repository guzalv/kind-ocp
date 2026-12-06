// Package mco is the machine-config-operator CVO-less proof: it
// installs the real origin machine-config-operator on one cluster
// without the cluster-version-operator, with everything the operator
// needs beyond its own manifests pre-created, and proves the pool
// contract live: the machineconfiguration.openshift.io/v1 CRDs are
// served, the master and worker MachineConfigPools exist and are
// managed by the real machine-config-controller (rendered MachineConfigs
// referenced from the pools' configuration), and a custom
// MachineConfigPool targeting a labeled node appears when added and
// disappears when removed. Like the Compliance Operator and pre-layer
// service-ca proofs it is a deployment proof, not a verify check: the
// operator and everything it applied stay on the cluster, it is never
// reachable from the create path (TestNothingImportsTheProofOutsideItsConsumers
// enforces that), and its one consumer is the tagged integration test.
//
// The daemon question this proof exists to answer: the operator
// deploys the full operand set — the machine-config-daemon DaemonSet
// included — and the proof records what the daemon does on kind's
// Ubuntu-container nodes instead of refusing its degradation. The
// daemon cannot manage those nodes (observed live: its re-exec
// chrooted into the node's root filesystem is refused — "failed to
// re-exec: permission denied" — before it ever reaches the
// kube-apiserver or writes a node annotation), the degradation is
// recorded, and the Sensor contract this layer serves reads only the
// pool objects.
package mco

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// fieldManager is the manager the proof's applies run under: distinct
// from every layer's manager, so a proof re-run owns exactly the
// fields it applied and nothing a layer converges.
const fieldManager = kube.FieldManager + "/mco-proof"

// The names of everything the proof installs, applies, or reads.
// Fixed, not options: they are the proof's identity inside one
// cluster, and the upstream operator's own names for its objects.
const (
	// OperatorNamespace is the operator's install namespace — the
	// render's TargetNamespace, applied by the rendered asset.
	OperatorNamespace = "openshift-machine-config-operator"

	// OperatorDeployment is the operator Deployment the rendered
	// asset applies; ControllerDeployment the machine-config-controller
	// Deployment the operator self-applies; DaemonDaemonSet and
	// ServerDaemonSet the two DaemonSets it self-applies.
	OperatorDeployment   = "machine-config-operator"
	ControllerDeployment = "machine-config-controller"
	DaemonDaemonSet      = "machine-config-daemon"
	ServerDaemonSet      = "machine-config-server"

	// ClusterOperatorName is the ClusterOperator the operator's
	// status controller writes; the asset pre-creates it per the
	// upstream manifest.
	ClusterOperatorName = "machine-config"

	// ControllerConfigName is the ControllerConfig singleton the
	// operator renders from the cluster's global configuration —
	// the object the machine-config-controller reconciles pools
	// against, created by the operator itself, not by us.
	ControllerConfigName = "machine-config-controller"

	// MasterPool and WorkerPool are the two MachineConfigPools the
	// operator creates from its own manifests and manages through
	// the machine-config-controller.
	MasterPool = "master"
	WorkerPool = "worker"

	// CustomPool is the custom MachineConfigPool the proof drives
	// through its lifecycle, and CustomPoolNodeLabel the node label
	// its selector targets — an extra role key on the single
	// control-plane node, the arrangement a single-node cluster
	// allows (the node's primary pool stays master; the operator
	// defers a node matching master and a custom pool to master, its
	// own documented single-node behavior).
	CustomPool          = "mco-proof"
	CustomPoolNodeLabel = "node-role.kubernetes.io/mco-proof"

	// configManagedNamespace, userConfigNamespace, and machineAPINamespace
	// are the namespaces the operator's controllers write into that no
	// layer creates: openshift-config-managed receives the merged image
	// registry CA bundle the operator publishes, openshift-config
	// carries the initial kube-apiserver serving CA the operator reads
	// while the cluster has no bootstrap-complete marker, and
	// openshift-machine-api receives the per-pool userdata Secrets
	// syncMachineConfigPools stamps for the machine API — the failure
	// the operator itself reported first on this substrate ("namespaces
	// \"openshift-machine-api\" not found", ClusterOperator reason
	// MachineConfigPoolsFailed), which is why it is here.
	configManagedNamespace = "openshift-config-managed"
	userConfigNamespace    = "openshift-config"
	machineAPINamespace    = "openshift-machine-api"

	// clusterCAConfigMap is the kube-system ConfigMap the operator
	// falls back to for the machine-config-server CA bundle, and
	// initialKubeAPIServerServingCA the openshift-config ConfigMap it
	// reads the kube-apiserver serving CA from before the cluster
	// marks bootstrap complete — kube-system/bootstrap does not exist
	// on this substrate, so the operator takes exactly this path.
	// rootCAKey and kubeCAKey are the two ConfigMaps' data keys.
	clusterCAConfigMap            = "root-ca"
	kubeRootCAConfigMap           = "kube-root-ca.crt"
	rootCAKey                     = "ca.crt"
	kubeCAKey                     = "ca.crt"
	initialKubeAPIServerServingCA = "initial-kube-apiserver-server-ca"
	initialCAKey                  = "ca-bundle.crt"

	// featureGateName is the config.openshift.io singleton whose
	// status carries the proof's FeatureGate entry; the entry is
	// keyed by PayloadVersion, so it coexists with the service-ca
	// layer's own entry (the status list is keyed by version).
	featureGateName = "cluster"

	// serviceCASignerConfigMap is where the service-ca layer
	// publishes its CA — the preflight the operand Services' serving
	// cert annotations depend on (the controller and daemon operand
	// pods mount the secrets those annotations mint).
	serviceCASignerConfigMap = "openshift-service-ca/signing-cabundle"
)

// Wait budgets. Fixed constants, not options: bounded waits. The
// operand budgets keep headroom for a cold image pull plus binfmt
// emulation (both pinned images are linux/amd64-only; on an arm64
// host every pod runs under emulation) AND for the operator's own
// rollout waits: its syncs apply operands in order and wait on each
// one's rollout, the daemon rollout can block its ten-minute poll
// (the pods never roll out on this substrate — a race: on a fresh
// cluster the poll passes before the kubelet marks the crash-looping
// pod unavailable), and the RequiredPools poll blocks ten minutes
// per master node because the master pool never completes. The
// custom-pool budget bounds the render controller's reaction, not a
// rollout.
const (
	preflightTimeout = 2 * time.Minute

	crdEstablishedTimeout = 5 * time.Minute

	operatorRolloutTimeout = 15 * time.Minute

	// controllerRolloutTimeout bounds the machine-config-controller
	// Deployment: it appears on the operator's second sync (the
	// first sync's daemon rollout wait is a race that can pass
	// quickly or block its ten-minute poll), so the budget carries
	// headroom for the operator's own blocking, not just the
	// rollout.
	controllerRolloutTimeout = 25 * time.Minute

	// controllerConfigTimeout bounds the ControllerConfig's
	// appearance: the operator's safety controllerconfig sync
	// creates it when the daemon sync fails — observed within the
	// first minute on a fresh cluster — and the budget carries
	// headroom for the daemon rollout wait that sync can ride on.
	controllerConfigTimeout = 20 * time.Minute

	// daemonPresentTimeout bounds only the daemon DaemonSet's
	// existence — its pods never roll out on this substrate, and the
	// proof records their state instead of waiting for it.
	daemonPresentTimeout = 10 * time.Minute

	// sidecarReadyTimeout bounds the wait for the kube-rbac-proxy
	// sidecar's start in the daemon pod: the security-sensitive
	// surface the images.json pin renders there. The controller
	// Deployment's own rollout gate requires its sidecar (a rollout
	// needs every container ready), but no rollout gate covers the
	// daemon pod — its daemon container crash-loops — so the proof
	// waits for the sidecar itself.
	sidecarReadyTimeout = 5 * time.Minute

	// poolManagedTimeout bounds the pools' management evidence: the
	// render controller setting the rendered MachineConfig onto the
	// pool's configuration.
	poolManagedTimeout = 15 * time.Minute

	customPoolManagedTimeout = 5 * time.Minute

	poolGoneTimeout = 2 * time.Minute
)

// Options configures one proof run.
type Options struct {
	// KubeconfigPath is the cluster-admin kubeconfig of the cluster to
	// prove. Required.
	KubeconfigPath string

	// Log receives the proof's progress lines. Nil means slog.Default.
	Log *slog.Logger
}

// Prove installs the pinned origin machine-config-operator on the
// cluster behind opts.KubeconfigPath without the CVO and proves the
// MachineConfigPool contract live: the CRDs served, the master and
// worker pools managed by the real machine-config-controller, and a
// custom pool appearing and disappearing with its lifecycle. The
// daemon's degradation on this substrate is recorded, not refused. On
// success the operator and its operands stay on the cluster (a
// deployment proof, not a check); the caller owns the cluster's
// lifecycle around it.
func Prove(ctx context.Context, opts Options) error {
	if opts.KubeconfigPath == "" {
		return errors.New("machine-config proof: KubeconfigPath is required")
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
	preflightCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	served, err := kube.GroupVersionServed(preflightCtx, client.Discovery, "config.openshift.io/v1")
	cancel()
	if err != nil {
		return fmt.Errorf("checking for the config.openshift.io APIs: %w", err)
	}
	if !served {
		return fmt.Errorf("API config.openshift.io/v1 is not served: the operator's FeatureGate and global-config preconditions need the real CRDs — was the full-profile create run first?")
	}
	if err := requireMasterLabeledNode(ctx, client); err != nil {
		return err
	}
	if err := requireServiceCAPublished(ctx, client); err != nil {
		return err
	}

	// The CRDs before the objects of their kinds, in the fixed order
	// of the committed table.
	if err := applyCRDs(ctx, client, log); err != nil {
		return err
	}

	// The CVO-less preconditions before the operator that needs them.
	log.Info("applying the operator's CVO-less preconditions")
	if err := applyPreconditions(ctx, client, log); err != nil {
		return err
	}

	// The rendered operator asset: the pinned commit's own install
	// manifests, every running image digest-pinned, in the CVO's
	// order.
	asset, err := kube.DecodeManifests(strings.NewReader(operatorAsset))
	if err != nil {
		return fmt.Errorf("decoding the committed operator asset (%s): %w", assetPath, err)
	}
	if err := ValidateOperatorAsset([]byte(operatorAsset)); err != nil {
		return fmt.Errorf("the committed operator asset (%s): %w", assetPath, err)
	}
	log.Info("applying the machine-config-operator", "objects", len(asset),
		"image", OperatorImage, "commit", OperatorCommit)
	if err := client.Apply(ctx, fieldManager, asset); err != nil {
		return fmt.Errorf("applying the operator asset: %w", err)
	}
	// The ClusterOperator applies spec-only: the upstream status stub
	// is stripped by the render (its name-less relatedObjects are
	// refused by the real CRD, and the CVO never applies it), and the
	// operator's status controller owns the whole status from its
	// first sync.

	// The operator, then the ControllerConfig and operands it
	// self-applies. The controller and its render work arrive on the
	// operator's second sync — the first sync's daemon rollout wait
	// is a race that can pass quickly on a fresh cluster or block
	// its ten-minute poll — so these waits carry headroom for the
	// operator's own blocking, not just the rollout.
	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperatorNamespace, OperatorDeployment, operatorRolloutTimeout); err != nil {
		return fmt.Errorf("the machine-config-operator Deployment did not roll out (the pinned image is linux/amd64-only; on an arm64 host this is the emulation path — check the pod's events for image pull or qemu failures): %w", err)
	}
	log.Info("the machine-config-operator is running", "namespace", OperatorNamespace)

	if err := waitForControllerConfig(ctx, client); err != nil {
		return err
	}
	log.Info("the operator rendered its ControllerConfig", "name", ControllerConfigName)

	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperatorNamespace, ControllerDeployment, controllerRolloutTimeout); err != nil {
		return fmt.Errorf("the machine-config-controller Deployment did not roll out (the operator applies it on its second sync, after the daemon rollout wait — read the operator pod's log for the apply error): %w", err)
	}
	log.Info("the machine-config-controller is running", "namespace", OperatorNamespace)

	// The daemon question, answered with live evidence: the DaemonSet
	// is deployed (the operator's own work), and its pods' state on
	// this substrate is recorded, not refused.
	daemonState, err := recordDaemonState(ctx, client, log)
	if err != nil {
		return err
	}

	// The pools: the increment's own bar.
	if err := waitForManagedPool(ctx, client, log, MasterPool); err != nil {
		return err
	}
	if err := waitForManagedPool(ctx, client, log, WorkerPool); err != nil {
		return err
	}

	// The custom pool's lifecycle: label, pool, render, remove.
	if err := proveCustomPoolLifecycle(ctx, client, log); err != nil {
		return err
	}

	// The operator's own verdict on the run, recorded: Degraded is
	// expected — the daemon's degradation — and the proof reports it
	// rather than failing on it, because the pool contract above is
	// the bar and the daemon's state is the recorded limit.
	conditions, err := readClusterOperatorConditions(ctx, client)
	if err != nil {
		return fmt.Errorf("reading the ClusterOperator %s: %w", ClusterOperatorName, err)
	}
	log.Info("the ClusterOperator reports", "name", ClusterOperatorName,
		"conditions", renderConditions(conditions), "daemon", daemonState)

	return nil
}

// requireMasterLabeledNode fails fast when no node carries the master
// role label the operator and controller Deployments select: the
// node-labels layer's contract, checked before a rollout wait can
// burn its budget on a Deployment that can never schedule.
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
	return fmt.Errorf("no node carries the node-role.kubernetes.io/master label the operator and controller Deployments select — was the node-labels layer applied?")
}

// requireServiceCAPublished fails fast when the service-ca operator
// has not published its CA: the operator's operand Services carry
// serving-cert annotations, and the controller and daemon operand
// pods mount the secrets those annotations mint — without the signer
// the pods never start and the rollout waits burn their budgets.
func requireServiceCAPublished(ctx context.Context, client *kube.Client) error {
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	parts := strings.SplitN(serviceCASignerConfigMap, "/", 2)
	_, err := client.Clientset.CoreV1().ConfigMaps(parts[0]).Get(ctx, parts[1], metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("the service-ca CA bundle %s is not published: the operand pods mount serving-cert secrets the annotations on the operator's own Services mint — was the service-ca layer applied? (%w)", serviceCASignerConfigMap, err)
	}
	return nil
}

// applyCRDs installs the thirteen CRDs the operator and its
// controller operand require at startup — created only when absent,
// like the bootstrap's own CRD writes — and waits for them to reach
// Established: the machineconfiguration objects the operator's
// informers must sync, the operator knob object, and the two
// config.openshift.io kinds no other layer serves. The order is the
// committed table's fixed order.
func applyCRDs(ctx context.Context, client *kube.Client, log *slog.Logger) error {
	crds, err := crdManifests()
	if err != nil {
		return fmt.Errorf("reading the committed CRDs: %w", err)
	}
	if len(crds) != len(CRDDigests) {
		return fmt.Errorf("the CRD directory carries %d files, the pin table %d — the two have drifted apart", len(crds), len(CRDDigests))
	}
	names := crdOrder
	for _, name := range names {
		bytes, ok := crds[name]
		if !ok {
			return fmt.Errorf("the CRD %s is named in the apply order but missing from the committed directory — the pin table and the order have drifted apart", name)
		}
		if want, ok := CRDDigests[name]; !ok {
			return fmt.Errorf("the CRD %s carries no pin-table entry", name)
		} else if got := sha256Hex(bytes); got != want {
			return fmt.Errorf("the committed %s CRD carries sha256:%s, want the pinned sha256:%s — the CRD bytes and the pin have drifted apart", name, got, want)
		}
		decoded, err := kube.DecodeManifests(strings.NewReader(string(bytes)))
		if err != nil || len(decoded) != 1 || decoded[0].GetKind() != "CustomResourceDefinition" || decoded[0].GetName() != name {
			return fmt.Errorf("the committed %s CRD manifest does not decode as the %s CustomResourceDefinition", name, name)
		}
		created, err := client.CreateAbsentCRD(ctx, decoded[0])
		if err != nil {
			return fmt.Errorf("creating the %s CRD: %w", name, err)
		}
		if !created {
			log.Info("the CRD is already present; leaving it as installed", "name", name)
		}
	}
	if err := kube.WaitForCRDsEstablished(ctx, client.Dynamic, crdEstablishedTimeout, crdOrder); err != nil {
		return fmt.Errorf("the machineconfiguration CRDs did not reach Established: %w", err)
	}
	log.Info("the machineconfiguration CRDs are served", "count", len(crdOrder))
	return nil
}

// crdOrder is the CRDs' fixed apply order — the CRDDigests table's
// declaration order, restated so both cannot drift apart silently.
var crdOrder = []string{
	"machineconfigpools.machineconfiguration.openshift.io",
	"machineconfigs.machineconfiguration.openshift.io",
	"controllerconfigs.machineconfiguration.openshift.io",
	"kubeletconfigs.machineconfiguration.openshift.io",
	"containerruntimeconfigs.machineconfiguration.openshift.io",
	"machineosconfigs.machineconfiguration.openshift.io",
	"machineosbuilds.machineconfiguration.openshift.io",
	"pinnedimagesets.machineconfiguration.openshift.io",
	"machineconfignodes.machineconfiguration.openshift.io",
	"internalreleaseimages.machineconfiguration.openshift.io",
	"machineconfigurations.operator.openshift.io",
	"dnses.config.openshift.io",
	"nodes.config.openshift.io",
}

// applyPreconditions creates everything the operator requires beyond
// its own manifests — the CVO's own job on a real cluster, done here
// under the proof's field manager:
//
//   - the three namespaces the operator's controllers write into
//     (openshift-config, openshift-config-managed, and
//     openshift-machine-api, which receives the per-pool userdata
//     Secrets the pool sync stamps);
//   - Network/cluster with the cluster's service CIDR (the operator
//     derives the cluster DNS IP from it; kind's default, which this
//     provider never overrides);
//   - DNS/cluster (real clusters carry one; the operator embeds it in
//     the ControllerConfig and a nil object breaks its assembly);
//   - Scheduler/cluster with mastersSchedulable true — the node
//     controller aborts its per-node reconcile without the object,
//     and the single node of this substrate schedules every workload,
//     the single-node-cluster truth;
//   - Image/cluster (the operator reads it unconditionally for
//     registry CA bundles; the kind is Image, the CRD's singular
//     name);
//   - FeatureGate/cluster with a status entry for PayloadVersion
//     registering every gate the operator queries, at its
//     Default-feature-set state;
//   - kube-system/root-ca and openshift-config/initial-kube-apiserver-server-ca
//     with the cluster's real kube CA bytes — the operator reads both
//     while no bootstrap-complete marker exists, and this substrate
//     has none;
//   - openshift-config/pull-secret, an empty dockerconfigjson Secret —
//     the controller operand's template controller fails its whole
//     ControllerConfig sync without it, and this substrate pulls
//     public images with no credentials, which is what an empty
//     auths map states;
//   - the Infrastructure status's apiServerInternalURL, read live from
//     the kubernetes Service's ClusterIP — the config-openshift
//     layer's status write carries no URL, and every role's base
//     MachineConfig template renders it through urlHost/urlPort,
//     which error on an empty URL. Written under the proof's manager
//     through the status subresource, the service-ca probe's
//     ClusterVersion arrangement.
func applyPreconditions(ctx context.Context, client *kube.Client, log *slog.Logger) error {
	if err := client.Apply(ctx, fieldManager, []*unstructured.Unstructured{
		newNamespace(userConfigNamespace), newNamespace(configManagedNamespace), newNamespace(machineAPINamespace),
	}); err != nil {
		return fmt.Errorf("applying the precondition namespaces: %w", err)
	}
	if err := client.Apply(ctx, fieldManager, []*unstructured.Unstructured{
		networkObject(), dnsObject(), imagesObject(), schedulerObject(), pullSecretObject(),
	}); err != nil {
		return fmt.Errorf("applying the global-config preconditions: %w", err)
	}
	if err := client.Apply(ctx, fieldManager, []*unstructured.Unstructured{featureGate()}); err != nil {
		return fmt.Errorf("applying the FeatureGate %s: %w", featureGateName, err)
	}
	if err := client.ApplyStatus(ctx, fieldManager, featureGateStatus()); err != nil {
		return fmt.Errorf("writing the FeatureGate %s status entry for %s: %w", featureGateName, PayloadVersion, err)
	}
	caBytes, err := readClusterCA(ctx, client)
	if err != nil {
		return err
	}
	if err := client.Apply(ctx, fieldManager, []*unstructured.Unstructured{
		caConfigMap("kube-system", clusterCAConfigMap, rootCAKey, caBytes),
		caConfigMap(userConfigNamespace, initialKubeAPIServerServingCA, initialCAKey, caBytes),
	}); err != nil {
		return fmt.Errorf("applying the CA ConfigMaps the operator reads without a bootstrap marker: %w", err)
	}
	apiURL, err := readInternalAPIURL(ctx, client)
	if err != nil {
		return err
	}
	if err := client.ApplyStatus(ctx, fieldManager, infrastructureStatus(apiURL)); err != nil {
		return fmt.Errorf("writing the Infrastructure apiServerInternalURL status: %w", err)
	}
	log.Info("applied the operator's CVO-less preconditions",
		"featureGate", featureGateName, "payloadVersion", PayloadVersion,
		"clusterCA", "kube-system/"+clusterCAConfigMap, "apiServerInternalURL", apiURL)
	return nil
}

// newNamespace builds one namespace apply.
func newNamespace(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   map[string]any{"name": name},
	}}
}

// networkObject builds the Network singleton the operator's
// ControllerConfig assembly requires: the service CIDR the cluster
// actually runs, which this provider's kind configuration always
// leaves at kind's default.
func networkObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "Network",
		"metadata":   map[string]any{"name": "cluster"},
		"spec":       map[string]any{"serviceNetwork": []any{"10.96.0.0/12"}},
	}}
}

// dnsObject builds the DNS singleton the operator embeds in the
// ControllerConfig; the base domain is the cluster's own.
func dnsObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "DNS",
		"metadata":   map[string]any{"name": "cluster"},
		"spec":       map[string]any{"baseDomain": "cluster.local"},
	}}
}

// schedulerObject builds the Scheduler singleton the controller
// operand's node controller requires: its per-node reconcile aborts
// without the object ("getting scheduler config failed: cluster
// scheduler couldn't be found"), leaving every pool's machine count
// at zero. mastersSchedulable is true — the single-node substrate's
// own truth, the value a real single-node cluster carries: this node
// schedules every workload, and the node controller cordons master
// nodes when it is false.
func schedulerObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "Scheduler",
		"metadata":   map[string]any{"name": "cluster"},
		"spec":       map[string]any{"mastersSchedulable": true},
	}}
}

// imagesObject builds the Images singleton the operator reads for
// registry CA bundles; an empty spec is its state on a cluster with
// no registry configuration, which this substrate is. The kind is
// Image — the CRD's singular name — not Images.
func imagesObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "Image",
		"metadata":   map[string]any{"name": "cluster"},
		"spec":       map[string]any{},
	}}
}

// pullSecretObject builds the cluster pull-secret Secret the
// controller operand's template controller requires: type
// kubernetes.io/dockerconfigjson, carrying an empty auths map — the
// true statement of a substrate that pulls its images from public
// registries with no credentials, which is what the empty map renders
// into every node's registries.conf.
func pullSecretObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"namespace": userConfigNamespace, "name": "pull-secret"},
		"type":       "kubernetes.io/dockerconfigjson",
		"data":       map[string]any{".dockerconfigjson": base64Std(`{"auths":{}}`)},
	}}
}

// readInternalAPIURL reads the cluster's in-cluster API address from
// the kubernetes Service — the endpoint pods actually use — and
// renders it as the URL the base MachineConfig templates expect.
func readInternalAPIURL(ctx context.Context, client *kube.Client) (string, error) {
	svc, err := client.Clientset.CoreV1().Services("default").Get(ctx, "kubernetes", metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading the default/kubernetes Service for the internal API URL: %w", err)
	}
	if svc.Spec.ClusterIP == "" {
		return "", fmt.Errorf("the default/kubernetes Service carries no ClusterIP")
	}
	var port int32
	for _, p := range svc.Spec.Ports {
		if p.Name == "https" || len(svc.Spec.Ports) == 1 {
			port = p.Port
			break
		}
	}
	if port == 0 {
		return "", fmt.Errorf("the default/kubernetes Service carries no https port")
	}
	return fmt.Sprintf("https://%s:%d", svc.Spec.ClusterIP, port), nil
}

// infrastructureStatus builds the Infrastructure status-only apply
// carrying the internal API URL: one field, under the proof's
// manager, beside the platform status the config-openshift layer
// writes under its own. The JSON field is apiServerInternalURI — the
// Go field the operator's templates read is APIServerInternalURL,
// but the serialized name carries the historical URI spelling.
func infrastructureStatus(apiURL string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "Infrastructure",
		"metadata":   map[string]any{"name": "cluster"},
		"status":     map[string]any{"apiServerInternalURI": apiURL},
	}}
}

// base64Std encodes one string as the data values of Secret applies.
func base64Std(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

// featureGate builds the FeatureGate singleton's main-resource
// apply: the Default feature set (""), what a real cluster carries
// unless an admin opts into a preview set. The service-ca layer
// applies the same object; server-side apply under two managers
// converges the same fields.
func featureGate() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "FeatureGate",
		"metadata":   map[string]any{"name": featureGateName},
		"spec":       map[string]any{"featureSet": ""},
	}}
}

// featureGateStatus builds the FeatureGate status-only apply: one
// featureGates entry for PayloadVersion registering every gate the
// pinned commit's operator, controller, and daemon query, at its
// Default-feature-set state. The registration is load-bearing, not
// documentation: library-go's featureGate.Enabled panics on a name
// the entry does not carry, and an entry missing one would crash the
// operator at its first query instead of defaulting it.
//
// Two of the ten disabled gates deviate from a real 5.2 SelfManaged
// cluster and are recorded in docs/PLAN.md §15: OSStreams (Default-
// enabled upstream; disabled here because the repo's pinned
// openshift/api — the CRD source this proof commits — predates the
// osimagestreams v1 promotion the gate's informer requires, and the
// OS-stream path serves no consumer of this layer) and
// UnifiedClusterManagedDNSAndLB (enabled upstream through the
// SelfManaged cluster profile; its only effect gates SNO CoreDNS
// rendering, which platform-None and HighlyAvailable never take).
// The entry is keyed by version, so it coexists with the service-ca
// layer's own entry for its payload version.
func featureGateStatus() *unstructured.Unstructured {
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
					gate("TLSGroupPreferences"),
					gate("UnifiedClusterManagedDNSAndLB"),
				},
			}},
		},
	}}
}

// readClusterCA reads the kube CA every namespace's kube-root-ca.crt
// ConfigMap carries — the apiserver's own distribution of the cluster
// CA — so the CA ConfigMaps the proof writes carry the cluster's real
// bytes, not fabricated ones.
func readClusterCA(ctx context.Context, client *kube.Client) ([]byte, error) {
	cm, err := client.Clientset.CoreV1().ConfigMaps("kube-system").Get(ctx, kubeRootCAConfigMap, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading kube-system/%s for the cluster CA: %w", kubeRootCAConfigMap, err)
	}
	ca := cm.Data[kubeCAKey]
	if ca == "" {
		return nil, fmt.Errorf("kube-system/%s carries no %s key", kubeRootCAConfigMap, kubeCAKey)
	}
	return []byte(ca), nil
}

// caConfigMap builds one CA ConfigMap apply with the given bytes.
func caConfigMap(namespace, name, key string, ca []byte) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"namespace": namespace, "name": name},
		"data":       map[string]any{key: string(ca)},
	}}
}

// waitForControllerConfig waits for the ControllerConfig the operator
// renders from the cluster's global configuration — the dependency
// this increment probes live: without a CVO the operator itself
// creates it, on its first sync when the daemon sync fails (the
// safety controllerconfig sync) or as part of applying the
// machine-config-controller.
func waitForControllerConfig(ctx context.Context, client *kube.Client) error {
	return kube.WaitForCondition(ctx, controllerConfigTimeout,
		fmt.Sprintf("the ControllerConfig %s to appear", ControllerConfigName),
		fmt.Sprintf("the ControllerConfig %s never appeared — read the operator pod's log for the render error", ControllerConfigName),
		func(ctx context.Context) (bool, string) {
			_, err := client.Dynamic.Resource(controllerConfigGVR()).Get(ctx, ControllerConfigName, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			return true, ""
		})
}

// controllerConfigGVR is the ControllerConfig resource path, fixed by
// the CRD the proof installs.
func controllerConfigGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "controllerconfigs"}
}

// machineConfigPoolGVR is the MachineConfigPool resource path, fixed
// by the CRD the proof installs.
func machineConfigPoolGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "machineconfigpools"}
}

// machineConfigGVR is the MachineConfig resource path, fixed by the
// CRD the proof installs.
func machineConfigGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "machineconfigs"}
}

// waitForManagedPool waits until one pool is managed: it exists, its
// spec.configuration names a rendered MachineConfig that exists and
// was generated by the pinned controller version, and its
// spec.configuration.source carries the fragments the render came
// from — logging the pool's status the way a consumer reads it. The
// status counts and conditions are the node controller's writes over
// nodes the daemon never reports, recorded for the record, not
// required here.
func waitForManagedPool(ctx context.Context, client *kube.Client, log *slog.Logger, pool string) error {
	rendered, err := waitManagedPoolConfig(ctx, client, pool, poolManagedTimeout)
	if err != nil {
		return err
	}
	state := poolState(ctx, client, pool)
	log.Info("the MachineConfigPool is managed", "pool", pool, "renderedConfig", rendered, "state", state)
	return nil
}

// waitManagedPoolConfig is waitForManagedPool's condition, returning
// the rendered MachineConfig's name for the lifecycle that follows.
func waitManagedPoolConfig(ctx context.Context, client *kube.Client, pool string, budget time.Duration) (string, error) {
	var rendered string
	err := kube.WaitForCondition(ctx, budget,
		fmt.Sprintf("the MachineConfigPool %s to be managed", pool),
		fmt.Sprintf("the MachineConfigPool %s was never managed — the render controller did not set its rendered MachineConfig", pool),
		func(ctx context.Context) (bool, string) {
			live, err := client.Dynamic.Resource(machineConfigPoolGVR()).Get(ctx, pool, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			name, found, err := unstructured.NestedString(live.Object, "spec", "configuration", "name")
			if err != nil {
				return false, err.Error()
			}
			if !found || name == "" {
				return false, "spec.configuration.name is empty (the render controller has not rendered the pool yet)"
			}
			source, _, _ := unstructured.NestedSlice(live.Object, "spec", "configuration", "source")
			if len(source) == 0 {
				return false, "spec.configuration.source is empty (the render controller has not rendered the pool yet)"
			}
			mc, err := client.Dynamic.Resource(machineConfigGVR()).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			annotations := mc.GetAnnotations()
			if annotations == nil || annotations["machineconfiguration.openshift.io/generated-by-controller-version"] == "" {
				return false, fmt.Sprintf("the rendered MachineConfig %s carries no generated-by-controller-version annotation", name)
			}
			rendered = name
			return true, ""
		})
	if err != nil {
		return "", err
	}
	return rendered, nil
}

// poolState reads one pool's status the way a consumer reads it, for
// the record: the node counts and conditions the node controller
// maintains.
func poolState(ctx context.Context, client *kube.Client, pool string) string {
	live, err := client.Dynamic.Resource(machineConfigPoolGVR()).Get(ctx, pool, metav1.GetOptions{})
	if err != nil {
		return "unreadable: " + err.Error()
	}
	machineCount, _, _ := unstructured.NestedInt64(live.Object, "status", "machineCount")
	ready, _, _ := unstructured.NestedInt64(live.Object, "status", "readyMachineCount")
	updated, _, _ := unstructured.NestedInt64(live.Object, "status", "updatedMachineCount")
	degraded, _, _ := unstructured.NestedInt64(live.Object, "status", "degradedMachineCount")
	var conditions []string
	raw, _, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
	for _, c := range raw {
		condition, ok := c.(map[string]any)
		if !ok {
			continue
		}
		t, _, _ := unstructured.NestedString(condition, "type")
		s, _, _ := unstructured.NestedString(condition, "status")
		if t != "" {
			conditions = append(conditions, t+"="+s)
		}
	}
	return fmt.Sprintf("machines=%d ready=%d updated=%d degraded=%d conditions=[%s]",
		machineCount, ready, updated, degraded, strings.Join(conditions, ","))
}

// recordDaemonState waits for the machine-config-daemon DaemonSet the
// operator deploys and records what its pods do on this substrate —
// the increment's live answer to the daemon question. The pods are
// not waited on: the daemon cannot manage kind's Ubuntu-container
// nodes (observed live: it re-execs chrooted into the node's root
// filesystem and dies at the exec — "failed to re-exec: permission
// denied" — before it ever reaches the kube-apiserver or writes a
// single node annotation), and the proof's bar is the pool objects,
// not the node state. The daemon pod's sidecar is the one exception,
// required rather than recorded: the kube-rbac-proxy container is the
// security-sensitive surface the images.json pin renders (the security
// round's repin), it is independent of the daemon container's crash
// loop, and one that never starts means the pinned sidecar image or
// the rendered flags are wrong. The server operand's pod is recorded
// beside it: its TLS secret is install-time bootstrap content on real
// clusters, and the in-cluster rotator that would mint it runs only
// where the machine API exists, so the pod never leaves
// ContainerCreating on this substrate.
func recordDaemonState(ctx context.Context, client *kube.Client, log *slog.Logger) (string, error) {
	for _, ds := range []string{DaemonDaemonSet, ServerDaemonSet} {
		if err := kube.WaitForCondition(ctx, daemonPresentTimeout,
			fmt.Sprintf("the %s DaemonSet to appear", ds),
			fmt.Sprintf("the %s DaemonSet never appeared — read the operator pod's log for the apply error", ds),
			func(ctx context.Context) (bool, string) {
				_, err := client.Clientset.AppsV1().DaemonSets(OperatorNamespace).Get(ctx, ds, metav1.GetOptions{})
				if err != nil {
					return false, err.Error()
				}
				return true, ""
			}); err != nil {
			return "", err
		}
	}
	if err := requireDaemonSidecar(ctx, client); err != nil {
		return "", err
	}
	observed, err := recordOperandPodState(ctx, client, DaemonDaemonSet)
	if err != nil {
		return "", err
	}
	serverState, err := recordOperandPodState(ctx, client, ServerDaemonSet)
	if err != nil {
		return "", err
	}
	// The daemon's node-side state is half the evidence: whether the
	// node carries the MCD's annotations at all — it does not, because
	// the daemon dies before its node writer starts.
	nodes, err := client.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing the nodes for the daemon state: %w", err)
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		state, mcdState := node.Annotations["machineconfiguration.openshift.io/desiredConfig"], node.Annotations["machineconfiguration.openshift.io/state"]
		if state == "" && mcdState == "" {
			observed += fmt.Sprintf(" node=%s has no MCD annotations", node.Name)
		} else {
			observed += fmt.Sprintf(" node=%s desiredConfig=%s mcdState=%s", node.Name, state, mcdState)
		}
	}
	log.Info("the machine-config-daemon and machine-config-server operands are deployed; their state on this substrate is recorded",
		"daemonset", DaemonDaemonSet, "observed", observed, "server", serverState)
	return observed + " server: " + serverState, nil
}

// recordOperandPodState reads one operand's DaemonSet counters and
// the container states of its pods — the current state, the waiting
// state a crash-loop presents, and the last termination, which is
// where the daemon's fatal error actually lands.
func recordOperandPodState(ctx context.Context, client *kube.Client, daemonSet string) (string, error) {
	ds, err := client.Clientset.AppsV1().DaemonSets(OperatorNamespace).Get(ctx, daemonSet, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading the %s DaemonSet: %w", daemonSet, err)
	}
	pods, err := client.Clientset.CoreV1().Pods(OperatorNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "k8s-app=" + daemonSet,
	})
	if err != nil {
		return "", fmt.Errorf("listing the %s pods: %w", daemonSet, err)
	}
	var states []string
	for i := range pods.Items {
		pod := &pods.Items[i]
		state := fmt.Sprintf("%s phase=%s", pod.Name, pod.Status.Phase)
		for j := range pod.Status.ContainerStatuses {
			cs := &pod.Status.ContainerStatuses[j]
			switch {
			case cs.State.Waiting != nil:
				state += fmt.Sprintf(" %s=waiting(%s: %s)", cs.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message)
			case cs.State.Terminated != nil:
				state += fmt.Sprintf(" %s=terminated(%s: %s)", cs.Name, cs.State.Terminated.Reason, cs.State.Terminated.Message)
			case cs.Ready:
				state += fmt.Sprintf(" %s=ready", cs.Name)
			default:
				state += fmt.Sprintf(" %s=running", cs.Name)
			}
			if cs.LastTerminationState.Terminated != nil {
				state += fmt.Sprintf(" %s lastTermination(%s: %s)", cs.Name, cs.LastTerminationState.Terminated.Reason, cs.LastTerminationState.Terminated.Message)
			}
		}
		states = append(states, state)
	}
	return fmt.Sprintf("desired=%d ready=%d available=%d pods=[%s]",
		ds.Status.DesiredNumberScheduled, ds.Status.NumberReady, ds.Status.NumberAvailable, strings.Join(states, "; ")), nil
}

// requireDaemonSidecar waits for the kube-rbac-proxy container in the
// machine-config-daemon pod to become ready. The controller
// Deployment's rollout gate already requires its sidecar — a rollout
// needs every container of its pods ready — but no rollout gate can
// cover the daemon pod, whose daemon container crash-loops on this
// substrate; the sidecar itself has no reason to fail (it is
// independent of the daemon's re-exec), so its start is the proof's
// standing operand-compatibility check on the pinned sidecar image:
// a version whose flags or config the operator's rendering no longer
// matches fails here, at the pod, not silently in the metrics path.
func requireDaemonSidecar(ctx context.Context, client *kube.Client) error {
	return kube.WaitForCondition(ctx, sidecarReadyTimeout,
		"the machine-config-daemon pod's kube-rbac-proxy container to become ready",
		"the daemon pod's kube-rbac-proxy sidecar never became ready — the pinned sidecar image or the flags the operator renders for it are wrong; read the pod's container statuses and its events",
		func(ctx context.Context) (bool, string) {
			pods, err := client.Clientset.CoreV1().Pods(OperatorNamespace).List(ctx, metav1.ListOptions{
				LabelSelector: "k8s-app=" + DaemonDaemonSet,
			})
			if err != nil {
				return false, err.Error()
			}
			if len(pods.Items) == 0 {
				return false, "no machine-config-daemon pod is scheduled yet"
			}
			for i := range pods.Items {
				for j := range pods.Items[i].Status.ContainerStatuses {
					cs := &pods.Items[i].Status.ContainerStatuses[j]
					if cs.Name != "kube-rbac-proxy" {
						continue
					}
					if cs.Ready {
						return true, ""
					}
					if cs.State.Waiting != nil {
						return false, fmt.Sprintf("kube-rbac-proxy=waiting(%s: %s)", cs.State.Waiting.Reason, cs.State.Waiting.Message)
					}
					if cs.State.Terminated != nil {
						return false, fmt.Sprintf("kube-rbac-proxy=terminated(%s: %s)", cs.State.Terminated.Reason, cs.State.Terminated.Message)
					}
					return false, "kube-rbac-proxy is running but not ready"
				}
			}
			return false, "the daemon pod carries no kube-rbac-proxy container (has the operator's rendering changed?)"
		})
}

// proveCustomPoolLifecycle drives the custom pool through its
// lifecycle: label the control-plane node with the custom role key,
// create the pool, wait for the render controller to manage it,
// delete it, and wait for both the pool and its rendered
// MachineConfig to be gone — the garbage collection of the rendered
// config was observed live on this substrate (the render controller's
// own collection policy is a documented no-op upstream, but the
// rendered object carries the pool's owner reference, so the
// apiserver removes it with the pool). The node's primary pool stays
// master throughout: the operator defers a node matching master and a
// custom pool to master, its own documented single-node behavior, so
// the custom pool's machine count is zero — the pool object and its
// rendered config are what the consumer reads.
func proveCustomPoolLifecycle(ctx context.Context, client *kube.Client, log *slog.Logger) error {
	node, err := controlPlaneNode(ctx, client)
	if err != nil {
		return err
	}
	if err := labelNode(ctx, client, node, CustomPoolNodeLabel, true); err != nil {
		return err
	}
	defer func() {
		if err := labelNode(context.Background(), client, node, CustomPoolNodeLabel, false); err != nil {
			log.Error("removing the custom pool's node label failed; the label lingers on the node", "node", node, "label", CustomPoolNodeLabel, "error", err)
		}
	}()

	if err := client.Apply(ctx, fieldManager, []*unstructured.Unstructured{customPool()}); err != nil {
		return fmt.Errorf("applying the custom MachineConfigPool %s: %w", CustomPool, err)
	}
	rendered, err := waitManagedPoolConfig(ctx, client, CustomPool, customPoolManagedTimeout)
	if err != nil {
		return err
	}

	if err := client.Dynamic.Resource(machineConfigPoolGVR()).Delete(ctx, CustomPool, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("deleting the custom MachineConfigPool %s: %w", CustomPool, err)
	}
	if err := kube.WaitForCondition(ctx, poolGoneTimeout,
		fmt.Sprintf("the custom MachineConfigPool %s to disappear", CustomPool),
		fmt.Sprintf("the custom MachineConfigPool %s is still present after deletion", CustomPool),
		func(ctx context.Context) (bool, string) {
			_, err := client.Dynamic.Resource(machineConfigPoolGVR()).Get(ctx, CustomPool, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, ""
			}
			if err != nil {
				return false, err.Error()
			}
			return false, "the pool is still present"
		}); err != nil {
		return err
	}
	if err := kube.WaitForCondition(ctx, poolGoneTimeout,
		fmt.Sprintf("the custom pool's rendered MachineConfig %s to disappear", rendered),
		fmt.Sprintf("the rendered MachineConfig %s outlived its deleted pool", rendered),
		func(ctx context.Context) (bool, string) {
			_, err := client.Dynamic.Resource(machineConfigGVR()).Get(ctx, rendered, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, ""
			}
			if err != nil {
				return false, err.Error()
			}
			return false, "the rendered MachineConfig is still present"
		}); err != nil {
		return err
	}
	log.Info("the custom MachineConfigPool appeared, was managed, and disappeared with its rendered config",
		"pool", CustomPool, "renderedConfig", rendered)
	return nil
}

// controlPlaneNode names the cluster's single control-plane node.
func controlPlaneNode(ctx context.Context, client *kube.Client) (string, error) {
	nodes, err := client.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing the nodes: %w", err)
	}
	for i := range nodes.Items {
		if _, ok := nodes.Items[i].Labels["node-role.kubernetes.io/master"]; ok {
			return nodes.Items[i].Name, nil
		}
	}
	return "", fmt.Errorf("no control-plane node found")
}

// labelNode adds or removes one node label through a merge patch —
// the same field either way, so a failed removal leaves a state the
// next run's add converges.
func labelNode(ctx context.Context, client *kube.Client, node, label string, add bool) error {
	value := any("")
	if !add {
		value = nil
	}
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"labels": map[string]any{label: value}},
	})
	if err != nil {
		return fmt.Errorf("building the node %s label patch: %w", node, err)
	}
	if _, err := client.Clientset.CoreV1().Nodes().Patch(ctx, node, typesMergePatch, body, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("patching the node %s label %s: %w", node, label, err)
	}
	return nil
}

// customPool builds the custom MachineConfigPool the proof drives:
// a worker-inheriting pool (the upstream admission policy requires
// every custom pool's machineConfigSelector to match the worker
// role) selecting the proof's own role label on the control-plane
// node.
func customPool() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "machineconfiguration.openshift.io/v1",
		"kind":       "MachineConfigPool",
		"metadata":   map[string]any{"name": CustomPool},
		"spec": map[string]any{
			"machineConfigSelector": map[string]any{
				"matchLabels": map[string]any{"machineconfiguration.openshift.io/role": "worker"},
			},
			"nodeSelector": map[string]any{
				"matchLabels": map[string]any{CustomPoolNodeLabel: ""},
			},
		},
	}}
}

// readClusterOperatorConditions reads the live ClusterOperator's
// conditions — a CRD group, not one the typed clientset serves.
func readClusterOperatorConditions(ctx context.Context, client *kube.Client) ([]any, error) {
	live, err := client.Dynamic.Resource(clusterOperatorGVR()).Get(ctx, ClusterOperatorName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	conditions, _, err := unstructured.NestedSlice(live.Object, "status", "conditions")
	if err != nil {
		return nil, err
	}
	return conditions, nil
}

// clusterOperatorGVR is the ClusterOperator resource path, fixed by
// the config.openshift.io CRD the openshift-api-crds layer installs.
func clusterOperatorGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusteroperators"}
}

// renderConditions renders one decoded condition set for the log.
func renderConditions(conditions []any) string {
	var parts []string
	for _, c := range conditions {
		condition, ok := c.(map[string]any)
		if !ok {
			continue
		}
		t, _, _ := unstructured.NestedString(condition, "type")
		s, _, _ := unstructured.NestedString(condition, "status")
		reason, _, _ := unstructured.NestedString(condition, "reason")
		if t != "" {
			parts = append(parts, fmt.Sprintf("%s=%s(%s)", t, s, reason))
		}
	}
	return strings.Join(parts, ",")
}

// typesMergePatch is the strategic-merge-free patch type used for the
// node label writes.
const typesMergePatch = "application/merge-patch+json"
