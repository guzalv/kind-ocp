// Package machineconfig installs the real machine-config-operator —
// rendered verbatim from its own pinned upstream install/ manifests,
// every running image digest-pinned — CVO-less: everything the
// operator needs beyond its own manifests (the global-config
// singletons its ControllerConfig assembly reads, the FeatureGate
// status entry its startup blocks on, the namespaces its controllers
// write into, the pull-secret its template controller requires) is
// applied by the layer itself. It serves the
// machineconfiguration.openshift.io/v1 API plus real MachineConfigPool
// objects: master, worker, and custom pools — the contract StackRox
// Sensor's compliance node-role discovery reads (pools only, never
// node annotations or daemon state).
//
// The pool contract is the bar. The daemon crash-loops on kind's
// Ubuntu-container nodes (its chrooted re-exec is refused before it
// writes a node annotation), so the master pool stays Updating and the
// ClusterOperator's Degraded verdict is recorded, never failed on. The
// machine-config-server never serves: its TLS secret is install-time
// bootstrap content this layer deliberately never seeds — a
// host-network bootstrap server serving ignition is a separate review
// decision, never a rider on a convergence. Fidelity limits are
// recorded with their reasons in PLAN §15.
//
// Trust boundary: the rendered RBAC is upstream's own grant — the
// operator's ServiceAccount is bound to cluster-admin and the daemon
// DaemonSet is privileged by upstream design, because its job is to
// rewrite the node's OS. The managed namespaces are reserved for
// admins on disposable clusters; the daemon's degradation is a
// fidelity limit, not containment.
//
// Unlike service-ca, no ClusterVersion status write: the MCO's
// FeatureGateAccess derives its desired version from the operator's
// own --payload-version whenever that differs from the build marker,
// so the service-ca layer's synthetic status
// stands untouched.
//
// The settings carry a digest-only images map — the escape hatch for
// restricted networks or private registries: images.operator overrides
// the operator image everywhere it runs, images.kubeRbacProxy the
// metrics sidecar. Every value must be an exact digest reference —
// deliberate policy (PLAN §3.2): a drifted tag fails silently while a
// dead digest fails loudly. An override is the consumer's trust
// decision: nothing scans an overridden executable, and a
// kubeRbacProxy override bypasses the recorded brancz security
// decision (PLAN §17). Verify asserts the effective image, so create
// and verify must run with the same configuration.
package machineconfig

import (
	"bytes"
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

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/layers/nodelabels"
	"github.com/stackrox/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/stackrox/kind-ocp/internal/layers/serviceca"
	"github.com/stackrox/kind-ocp/internal/payload"
	"github.com/stackrox/kind-ocp/layers"
)

const Name = "machine-config"

// settings is the layer's resolved configuration; unset keys keep the
// compiled pins.
type settings struct {
	// Images is the digest-only override map: the override where
	// configured, the compiled pin otherwise.
	Images struct {
		Operator      string `yaml:"operator"`
		KubeRbacProxy string `yaml:"kubeRbacProxy"`
	} `yaml:"images"`
}

// defaultSettings returns the compiled pins as the overlay target:
// only keys present in the config file move.
func defaultSettings() settings {
	var s settings
	s.Images.Operator = OperatorImage
	s.Images.KubeRbacProxy = KubeRbacProxyImage
	return s
}

// decodeSettings resolves the layer's configuration. Every value must
// be an exact digest reference — deliberate policy (PLAN §3.2): a
// drifted tag fails silently while a dead digest fails loudly. An
// empty value is refused like any other non-digest ref.
func decodeSettings(env layers.Env) (settings, error) {
	s := defaultSettings()
	if err := env.DecodeSettings(Name, &s); err != nil {
		return settings{}, err
	}
	for _, key := range []struct{ name, value string }{
		{"images.operator", s.Images.Operator},
		{"images.kubeRbacProxy", s.Images.KubeRbacProxy},
	} {
		if !digestRefPattern.MatchString(key.value) {
			return settings{}, fmt.Errorf("layer %s: %s must be exactly one digest-pinned image reference (repository@sha256:<64 lowercase hex digits>; a floating tag is refused by design — PLAN §3.2), got %q", Name, key.name, key.value)
		}
	}
	return s, nil
}

// operatorOverrideNote names the configured operator override in a
// failed wait's error, so a failure under an override does not read as
// the pinned build's or the substrate's fault. Empty when the
// configuration keeps the pin.
func (s settings) operatorOverrideNote() string {
	if s.Images.Operator == OperatorImage {
		return ""
	}
	return fmt.Sprintf(" — under the configured images.operator override %q", s.Images.Operator)
}

// The names of everything the layer installs, applies, or reads — the
// operator's own names for its objects, fixed rather than options.
const (
	// OperatorNamespace is the render's TargetNamespace, applied by
	// the rendered asset.
	OperatorNamespace = "openshift-machine-config-operator"

	// OperatorDeployment is applied by the rendered asset; the
	// controller and the two DaemonSets the operator self-applies.
	OperatorDeployment   = "machine-config-operator"
	ControllerDeployment = "machine-config-controller"
	DaemonDaemonSet      = "machine-config-daemon"
	ServerDaemonSet      = "machine-config-server"

	// sidecarContainerName is the kube-rbac-proxy container name in
	// every workload the operator renders it into; daemonContainerName
	// is the container whose re-exec crash loop is the evidence the
	// ControllerConfig wait's re-synchronization keys on.
	sidecarContainerName = "kube-rbac-proxy"
	daemonContainerName  = "machine-config-daemon"

	ClusterOperatorName = "machine-config"

	// ControllerConfigName is created by the operator itself, never by
	// the layer: the pinned operator's safety controllerconfig sync
	// re-renders an existing ControllerConfig and refuses to bootstrap
	// one.
	ControllerConfigName = "machine-config-controller"

	MasterPool = "master"
	WorkerPool = "worker"

	// The three namespaces the operator's controllers write into that
	// no other layer creates; openshift-machine-api receives the
	// per-pool userdata Secrets — the operator's own first failure on
	// this substrate when it is absent.
	configManagedNamespace = "openshift-config-managed"
	userConfigNamespace    = "openshift-config"
	machineAPINamespace    = "openshift-machine-api"

	// The operator falls back to these CA ConfigMaps because
	// kube-system/bootstrap does not exist on this substrate; rootCAKey
	// and kubeCAKey are the two ConfigMaps' data keys.
	clusterCAConfigMap            = "root-ca"
	kubeRootCAConfigMap           = "kube-root-ca.crt"
	rootCAKey                     = "ca.crt"
	kubeCAKey                     = "ca.crt"
	initialKubeAPIServerServingCA = "initial-kube-apiserver-server-ca"
	initialCAKey                  = "ca-bundle.crt"

	// serviceCASignerConfigMap is the service-ca layer's published CA;
	// the operand pods mount the secrets its serving-cert annotations
	// mint.
	serviceCASignerConfigMap = "openshift-service-ca/signing-cabundle"

	// pullSecretName is the cluster pull-secret the controller
	// operand's template controller requires; create-only, see
	// ensurePullSecret.
	pullSecretName = "pull-secret"
)

// requiredCRDs are the thirteen CRD prerequisites the operator and its
// controller operand require at startup; three belong to groups other
// than machineconfiguration.openshift.io. The openshift-api-crds layer
// installs them, and the hermetic test pins every name against that
// layer's table so the two cannot drift silently. osimagestreams is
// deliberately absent: its informers are feature-gated off (OSStreams,
// recorded in the FeatureGate entry) and nothing else queries the
// kind — a CRD a gated-off informer never reads is install cost, not
// a prerequisite.
var requiredCRDs = []string{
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

// controllerVersionAnnotation carries the controller build's commit on
// every MachineConfig the render controller generates; the layer
// compares it against OperatorCommit wherever it reads a rendered
// config.
const controllerVersionAnnotation = "machineconfiguration.openshift.io/generated-by-controller-version"

// Wait budgets. Fixed constants, not settings (AC-3.1). Both pinned
// images are linux/amd64-only, so on an arm64 host every pod runs
// under binfmt emulation and every budget carries pull headroom; the
// operator's own syncs also wait on rollouts, and its RequiredPools
// poll blocks ten minutes per master node because the master pool
// never completes.
const (
	preflightTimeout = 2 * time.Minute

	operatorRolloutTimeout = 15 * time.Minute

	// controllerRolloutTimeout carries headroom for the operator's own
	// blocking, not just the rollout: the controller appears only on
	// the operator's second sync, after the daemon rollout wait.
	controllerRolloutTimeout = 25 * time.Minute

	// controllerConfigTimeout carries headroom for the daemon rollout
	// wait the ControllerConfig's creation sits behind.
	controllerConfigTimeout = 20 * time.Minute

	// daemonResyncGrace must expire inside the operator's ten-minute
	// daemon rollout poll — two minutes leaves several
	// re-synchronization attempts inside one ControllerConfig budget.
	// A healthy chain renders the ControllerConfig within the first
	// half minute, so the grace never elapses there.
	daemonResyncGrace = 2 * time.Minute

	daemonPodSelectorLabel = "k8s-app"

	// daemonPresentTimeout bounds only the DaemonSets' existence:
	// their pods never become Ready on this substrate, and the layer
	// records their state instead of waiting for it.
	daemonPresentTimeout = 10 * time.Minute

	// sidecarReadyTimeout bounds the wait for the sidecar's start in
	// the daemon pod: no rollout gate covers that pod (its daemon
	// container crash-loops), so the layer waits for the sidecar
	// itself. Ready means running — the sidecar carries no readiness
	// probe at the pinned commit; provenance is checked by image
	// comparison in Verify, not by this wait.
	sidecarReadyTimeout = 5 * time.Minute

	poolManagedTimeout = 15 * time.Minute

	imagePullTimeout = 10 * time.Minute
)

// Layer installs the machine-config machinery. It is stateless;
// construct once.
type Layer struct{}

func (Layer) Name() string { return Name }

// ValidateSettings checks the layer's section at plan time through the
// same decode Apply runs.
func (Layer) ValidateSettings(env layers.Env) error {
	_, err := decodeSettings(env)
	return err
}

// PinnedImages returns the layer's effective images for create's
// digest preflight; the kind nodes pull both at rollout.
func (Layer) PinnedImages(_ context.Context, env layers.Env) ([]layers.PinnedImage, error) {
	s, err := decodeSettings(env)
	if err != nil {
		return nil, err
	}
	return []layers.PinnedImage{
		{Ref: s.Images.Operator},
		{Ref: s.Images.KubeRbacProxy},
	}, nil
}

// Prerequisites names the layers Apply assumes.
func (Layer) Prerequisites() []string {
	return []string{openshiftapicrds.Name, nodelabels.Name, serviceca.Name}
}

// Apply converges the cluster to the layer's desired state: preflight
// the platform objects the operator cannot run without, apply the
// CVO-less preconditions, apply the rendered operator asset with the
// settings' effective images substituted at exactly the render's
// anchored surfaces, wait for the operator, its controller, and the
// master and worker pools to be managed — each pool's rendered
// MachineConfig generated by exactly the pinned controller commit —
// and record what the daemon and server operands do on this substrate
// (expected, never refused). Re-running converges: every apply is a
// server-side apply, and the waits complete immediately on an
// already-healthy cluster.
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
	if err := applyPreconditions(ctx, client, env.Log); err != nil {
		return err
	}
	// The node set read once here is final — the create's readiness
	// gate already held the cluster open for the requested node count.
	// The worker count keys the pre-pull; the names are the expected
	// daemon cohort the ControllerConfig wait's re-synchronization
	// requires pod coverage of.
	workers, nodeNames, err := listBootstrapNodes(ctx, client)
	if err != nil {
		return err
	}
	if err := prePullOperandImages(ctx, env, workers, s); err != nil {
		return err
	}

	// Decoded once for the validation, the override substitution, and
	// the apply — the validated bytes are the applied bytes.
	asset, err := decodeOperatorAsset()
	if err != nil {
		return fmt.Errorf("decoding the committed operator asset (%s): %w", assetPath, err)
	}
	if err := ValidateOperatorAsset(asset); err != nil {
		return fmt.Errorf("the committed operator asset (%s): %w", assetPath, err)
	}
	if err := applyImageOverrides(asset, s); err != nil {
		return fmt.Errorf("substituting the configured images into the operator asset (%s): %w", assetPath, err)
	}
	env.Log.Info("applying the machine-config-operator", "objects", len(asset),
		"image", s.Images.Operator, "commit", OperatorCommit)
	if err := client.Apply(ctx, kube.LayerFieldManager(Name), asset); err != nil {
		return fmt.Errorf("applying the operator asset: %w", err)
	}
	// The ClusterOperator applies spec-only: the render strips the
	// upstream status stub, and the operator's status controller owns
	// the whole status from its first sync.

	// The controller and its render work arrive on the operator's
	// second sync — the first sync's daemon rollout wait can block its
	// ten-minute poll — so these waits carry headroom for the
	// operator's own blocking, not just the rollout.
	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperatorNamespace, OperatorDeployment, operatorRolloutTimeout); err != nil {
		return fmt.Errorf("the machine-config-operator Deployment did not roll out (the pinned image is linux/amd64-only; on an arm64 host this is the emulation path — check the pod's events for image pull or qemu failures): %w%s", err, s.operatorOverrideNote())
	}
	env.Log.Info("the machine-config-operator is running", "namespace", OperatorNamespace)

	if err := waitForControllerConfig(ctx, client, env.Log, nodeNames); err != nil {
		return fmt.Errorf("%w%s", err, s.operatorOverrideNote())
	}
	env.Log.Info("the operator rendered its ControllerConfig", "name", ControllerConfigName)

	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperatorNamespace, ControllerDeployment, controllerRolloutTimeout); err != nil {
		return fmt.Errorf("the machine-config-controller Deployment did not roll out (the operator applies it on its second sync, after the daemon rollout wait — read the operator pod's log for the apply error): %w%s", err, s.operatorOverrideNote())
	}
	env.Log.Info("the machine-config-controller is running", "namespace", OperatorNamespace)

	daemonState, err := recordDaemonState(ctx, client, env.Log)
	if err != nil {
		return err
	}

	if err := waitForManagedPool(ctx, client, env.Log, s, MasterPool); err != nil {
		return fmt.Errorf("%w%s", err, s.operatorOverrideNote())
	}
	if err := waitForManagedPool(ctx, client, env.Log, s, WorkerPool); err != nil {
		return fmt.Errorf("%w%s", err, s.operatorOverrideNote())
	}

	// Degraded is expected — the daemon's degradation — and reported
	// rather than failed on: the pool contract is the bar.
	conditions, err := readClusterOperatorConditions(ctx, client)
	if err != nil {
		return fmt.Errorf("reading the ClusterOperator %s: %w", ClusterOperatorName, err)
	}
	env.Log.Info("the ClusterOperator reports", "name", ClusterOperatorName,
		"conditions", renderConditions(conditions), "daemon", daemonState)

	return nil
}

// preflight fails fast — in seconds with the reason, not at a rollout
// wait's timeout — when the platform layers the operator depends on
// are absent.
func preflight(ctx context.Context, client *kube.Client) error {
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
	for _, name := range requiredCRDs {
		crdCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
		crd, err := kube.ReadCRD(crdCtx, client.Dynamic, name)
		cancel()
		if err != nil {
			return fmt.Errorf("reading the %s CRD: %w — it is one of the operator's thirteen CRD prerequisites, installed by the openshift-api-crds layer's table; was that layer applied?", name, err)
		}
		if established, why := kube.CRDEstablished(crd); !established {
			return fmt.Errorf("the %s CRD is not Established (%s) — re-run create to converge the openshift-api-crds layer", name, why)
		}
	}
	return nil
}

// requireMasterLabeledNode fails fast when no node carries the master
// role label the operator and controller Deployments select, before a
// rollout wait can burn its budget on a Deployment that can never
// schedule.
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
// has not published its CA: the operand pods mount serving-cert
// secrets its annotations mint, and without the signer they never
// start.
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

// listBootstrapNodes reads the cluster's node set once at the layer's
// start. Kind's worker nodes carry no role label of their own, so the
// worker split keys on the control-plane label kind's own bootstrap
// sets; every node's name is kept as the expected daemon cohort,
// because the DaemonSet's separately reconciled status is not proof
// the pods cover the nodes the create built.
func listBootstrapNodes(ctx context.Context, client *kube.Client) (workers int, names []string, err error) {
	nodes, err := client.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, nil, fmt.Errorf("listing the cluster's nodes at the layer's start: %w", err)
	}
	for i := range nodes.Items {
		if _, cp := nodes.Items[i].Labels["node-role.kubernetes.io/control-plane"]; !cp {
			workers++
		}
		names = append(names, nodes.Items[i].Name)
	}
	return workers, names, nil
}

// prePullOperandImages pulls the layer's two effective images onto
// every node before the operator's first sync creates the daemon
// DaemonSet. The operator's rollout wait passes only while every
// daemon pod is simultaneously available — each pod is available only
// for the window between its container start and its re-exec crash —
// so every node must start its pod within the same instant, and a pull
// on one node is exactly the stagger that breaks this. A no-op on
// single-node clusters.
func prePullOperandImages(ctx context.Context, env layers.Env, workers int, s settings) error {
	if workers == 0 {
		return nil
	}
	if env.PullImage == nil {
		return fmt.Errorf("this cluster carries %d worker node(s), and the machine-config layer must pre-pull its pinned images onto every node so the operator's daemon rollout can pass (the daemon pods' availability windows must coincide); this runtime provides no node image pull capability — the kind provisioner implements it", workers)
	}
	pullCtx, cancel := context.WithTimeout(ctx, imagePullTimeout)
	defer cancel()
	for _, ref := range []string{s.Images.Operator, s.Images.KubeRbacProxy} {
		if err := env.PullImage(pullCtx, ref); err != nil {
			return fmt.Errorf("pre-pulling %s onto the cluster's nodes: %w", ref, err)
		}
	}
	env.Log.Info("pre-pulled the operator and sidecar images onto every node",
		"operator", s.Images.Operator, "sidecar", s.Images.KubeRbacProxy, "workerNodes", workers)
	return nil
}

// applyPreconditions creates everything the operator requires beyond
// its own manifests — the CVO's own job on a real cluster, done here
// under the layer's field manager:
//
//   - the three namespaces the operator's controllers write into;
//   - Network/cluster (the cluster's service CIDR, from which the
//     operator derives the cluster DNS IP), DNS/cluster (a nil object
//     breaks its ControllerConfig assembly), Scheduler/cluster with
//     mastersSchedulable true — the single node schedules every
//     workload, and the node controller aborts its per-node reconcile
//     without the object — and Image/cluster (the CRD's singular
//     kind), read unconditionally for registry CA bundles;
//   - openshift-config/pull-secret, an empty dockerconfigjson Secret,
//     created only when absent — see ensurePullSecret;
//   - FeatureGate/cluster with the payload-wide status entry —
//     internal/payload's one builder, shared with service-ca — which
//     every deployed operator in the profile blocks on at its
//     Default-feature-set state;
//   - kube-system/root-ca and openshift-config/initial-kube-apiserver-
//     server-ca with the cluster's real CA bytes: the operator reads
//     both while no bootstrap-complete marker exists, and this
//     substrate has none;
//   - the Infrastructure status's apiServerInternalURL, read live from
//     the kubernetes Service's ClusterIP: the base MachineConfig
//     templates render it through urlHost/urlPort, which error on an
//     empty URL. Written under the layer's manager beside the
//     config-openshift layer's platform status.
func applyPreconditions(ctx context.Context, client *kube.Client, log *slog.Logger) error {
	manager := kube.LayerFieldManager(Name)
	if err := client.Apply(ctx, manager, []*unstructured.Unstructured{
		newNamespace(userConfigNamespace), newNamespace(configManagedNamespace), newNamespace(machineAPINamespace),
	}); err != nil {
		return fmt.Errorf("applying the precondition namespaces: %w", err)
	}
	if err := client.Apply(ctx, manager, []*unstructured.Unstructured{
		networkObject(), dnsObject(), imagesObject(), schedulerObject(),
	}); err != nil {
		return fmt.Errorf("applying the global-config preconditions: %w", err)
	}
	if err := ensurePullSecret(ctx, client); err != nil {
		return err
	}
	if err := client.Apply(ctx, manager, []*unstructured.Unstructured{payload.FeatureGate()}); err != nil {
		return fmt.Errorf("applying the FeatureGate %s: %w", payload.FeatureGateName, err)
	}
	if err := client.ApplyStatus(ctx, manager, payload.FeatureGateStatus()); err != nil {
		return fmt.Errorf("writing the FeatureGate %s status entry for %s: %w", payload.FeatureGateName, PayloadVersion, err)
	}
	caBytes, err := readClusterCA(ctx, client)
	if err != nil {
		return err
	}
	if err := client.Apply(ctx, manager, []*unstructured.Unstructured{
		caConfigMap("kube-system", clusterCAConfigMap, rootCAKey, caBytes),
		caConfigMap(userConfigNamespace, initialKubeAPIServerServingCA, initialCAKey, caBytes),
	}); err != nil {
		return fmt.Errorf("applying the CA ConfigMaps the operator reads without a bootstrap marker: %w", err)
	}
	apiURL, err := readInternalAPIURL(ctx, client)
	if err != nil {
		return err
	}
	if err := client.ApplyStatus(ctx, manager, infrastructureStatus(apiURL)); err != nil {
		return fmt.Errorf("writing the Infrastructure apiServerInternalURL status: %w", err)
	}
	log.Info("applied the operator's CVO-less preconditions",
		"featureGate", payload.FeatureGateName, "payloadVersion", PayloadVersion,
		"clusterCA", "kube-system/"+clusterCAConfigMap, "apiServerInternalURL", apiURL)
	return nil
}

// pullSecretFixture is the exact content of the empty pull-secret: a
// dockerconfigjson with an empty auths map — the true statement of a
// substrate that pulls from public registries with no credentials,
// and what an empty map renders into every node's registries.conf.
var pullSecretFixture = []byte(`{"auths":{}}`)

// ensurePullSecret creates the cluster pull-secret only when absent
// and never overwrites one that exists: upstream embeds the secret's
// contents verbatim in every node's MachineConfig ignition, so a
// forced apply would overwrite a real credential, and adopting
// unknown bytes would smuggle them into that ignition. An existing
// secret is accepted exactly when it is the fixture this layer creates
// — including the winner of a create race, read back and held to the
// same check. Any deviation is refused without printing the secret's
// data.
func ensurePullSecret(ctx context.Context, client *kube.Client) error {
	existing, err := client.Clientset.CoreV1().Secrets(userConfigNamespace).Get(ctx, pullSecretName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("reading the %s/%s pull-secret: %w", userConfigNamespace, pullSecretName, err)
		}
		if _, createErr := client.Clientset.CoreV1().Secrets(userConfigNamespace).Create(ctx, newPullSecretFixture(), metav1.CreateOptions{}); createErr == nil {
			return nil
		} else if !apierrors.IsAlreadyExists(createErr) {
			return fmt.Errorf("creating the %s/%s pull-secret fixture: %w", userConfigNamespace, pullSecretName, createErr)
		}
		// A concurrent writer created the secret between the read and
		// the create; hold it to the same fixture check below.
		existing, err = client.Clientset.CoreV1().Secrets(userConfigNamespace).Get(ctx, pullSecretName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("re-reading the %s/%s pull-secret a concurrent create left behind: %w — re-run create", userConfigNamespace, pullSecretName, err)
		}
	}
	if err := pullSecretIsFixture(existing); err != nil {
		return fmt.Errorf("the %s/%s pull-secret already exists and is not the empty fixture this layer creates: %w — the layer never overwrites an existing pull-secret (upstream embeds its contents verbatim in every node's MachineConfig ignition); delete it first or pre-create exactly the empty fixture", userConfigNamespace, pullSecretName, err)
	}
	return nil
}

func newPullSecretFixture() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: userConfigNamespace, Name: pullSecretName},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: pullSecretFixture},
	}
}

// pullSecretIsFixture reports whether an existing pull-secret is
// exactly the fixture this layer creates, naming every deviation
// without quoting the secret's data.
func pullSecretIsFixture(secret *corev1.Secret) error {
	if secret.Type != corev1.SecretTypeDockerConfigJson {
		return fmt.Errorf("its type is %s, want %s", secret.Type, corev1.SecretTypeDockerConfigJson)
	}
	if len(secret.Data) != 1 {
		return fmt.Errorf("it carries %d data keys, want exactly one (%s)", len(secret.Data), corev1.DockerConfigJsonKey)
	}
	data, ok := secret.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return fmt.Errorf("it carries no %s key", corev1.DockerConfigJsonKey)
	}
	if !bytes.Equal(data, pullSecretFixture) {
		return errors.New("its content differs from the empty auths map (its bytes are deliberately not quoted here)")
	}
	return nil
}

func newNamespace(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   map[string]any{"name": name},
	}}
}

// networkObject builds the Network singleton with the service CIDR
// the cluster actually runs (kind's default, never overridden here).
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

// schedulerObject builds the Scheduler singleton the node controller
// requires (its per-node reconcile aborts without it, leaving every
// pool's machine count at zero). mastersSchedulable is true — the
// single-node substrate's own truth: this node schedules every
// workload, and the node controller cordons master nodes when it is
// false.
func schedulerObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "Scheduler",
		"metadata":   map[string]any{"name": "cluster"},
		"spec":       map[string]any{"mastersSchedulable": true},
	}}
}

// imagesObject builds the Images singleton the operator reads for
// registry CA bundles; the kind is Image — the CRD's singular name,
// not Images.
func imagesObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "Image",
		"metadata":   map[string]any{"name": "cluster"},
		"spec":       map[string]any{},
	}}
}

// readInternalAPIURL reads the in-cluster API address from the
// kubernetes Service — the endpoint pods actually use.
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
// carrying the internal API URL. The JSON field is
// apiServerInternalURI — the historical spelling, not the Go field's
// URL.
func infrastructureStatus(apiURL string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "Infrastructure",
		"metadata":   map[string]any{"name": "cluster"},
		"status":     map[string]any{"apiServerInternalURI": apiURL},
	}}
}

// readClusterCA reads the kube CA every namespace's kube-root-ca.crt
// ConfigMap carries — the apiserver's own distribution — so the CA
// ConfigMaps the layer writes carry the cluster's real bytes, not
// fabricated ones.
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

func caConfigMap(namespace, name, key string, ca []byte) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"namespace": namespace, "name": name},
		"data":       map[string]any{key: string(ca)},
	}}
}

// waitForControllerConfig waits for the ControllerConfig the operator
// renders. Without a CVO the operator itself creates it, in the sync
// that runs only after its daemon rollout wait passes — and that wait
// is a race the chain can lose: it passes only while every daemon pod
// is simultaneously available (the pods carry no readiness probe, so a
// pod is Ready exactly while its containers run), and once
// CrashLoopBackOff staggers the nodes' windows apart they never
// coincide again, so nothing past the daemon sync is ever applied. The
// re-synchronization below deletes the daemon pods when — and only
// when — the rollout is demonstrably stuck, restarting them together
// (pre-pulled images, so no pull stagger) and recreating the
// coinciding window; the DaemonSet — the operator's own — recreates
// the pods, so nothing is authored by anything but the operator. The
// controller Deployment's absence is part of the stuck verdict: it
// appears only after the daemon rollout wait passes, and the daemon
// pods sit in CrashLoopBackOff through its own rollout exactly as a
// stuck rollout's do.
func waitForControllerConfig(ctx context.Context, client *kube.Client, log *slog.Logger, expectedNodes []string) error {
	return waitForControllerConfigResync(ctx, client, log, expectedNodes, daemonResyncGrace, controllerConfigTimeout)
}

// waitForControllerConfigResync is waitForControllerConfig with the
// expected daemon cohort, the re-synchronization grace, and the
// deadline injectable for hermetic tests. The deadline is real: every
// API call runs under the poll's deadline context, a condition
// reported met after the deadline is rejected, and the
// re-synchronization — a mutation inside the observation — re-checks
// the deadline before entering recovery and before every delete (see
// resyncStuckDaemonPods).
func waitForControllerConfigResync(ctx context.Context, client *kube.Client, log *slog.Logger, expectedNodes []string, grace, timeout time.Duration) error {
	lastResync := time.Now()
	return kube.WaitForCondition(ctx, timeout,
		"the ControllerConfig "+ControllerConfigName,
		fmt.Sprintf("the ControllerConfig %s never appeared — read the operator pod's log for the render error", ControllerConfigName),
		func(ctx context.Context) (bool, string) {
			_, err := client.Dynamic.Resource(controllerConfigGVR()).Get(ctx, ControllerConfigName, metav1.GetOptions{})
			switch {
			case err == nil:
				return true, ""
			case !apierrors.IsNotFound(err):
				return false, fmt.Sprintf("reading the ControllerConfig %s: %v", ControllerConfigName, err)
			}
			// NotFound: the ControllerConfig has not appeared yet.
			if time.Since(lastResync) >= grace && !kube.PastDeadline(ctx) {
				// Re-arm before the attempt so a failing one retries at
				// grace cadence, not every poll tick.
				lastResync = time.Now()
				if problem := resyncStuckDaemonPods(ctx, client, log, expectedNodes); problem != "" {
					return false, problem
				}
			}
			return false, err.Error()
		})
}

// resyncStuckDaemonPods re-synchronizes the daemon pods when — and
// only when — the operator's daemon rollout wait is demonstrably
// stuck: the DaemonSet reports unavailable pods, its pod cohort is
// complete and settled — one active, bound pod it controls by UID on
// each recorded node, each showing the recorded crash loop — and the
// controller Deployment is absent immediately before the first delete.
// A rollout that is merely slow or pending — a recorded node without
// its pod, a pod still scheduling, terminating, terminal, or
// duplicated on one node — is left alone: restarting an incomplete
// cohort staggers the pods further. Deletes are bounded to the
// DaemonSet's own pods twice over: the candidate list keeps only pods
// whose controlling owner reference is this DaemonSet by UID, and each
// delete carries the listed pod's UID as a precondition, so a
// replacement under the same name is never removed. No delete is
// issued past the wait's deadline. Returns a problem string for a
// failed attempt and "" when it succeeded or was correctly inert.
func resyncStuckDaemonPods(ctx context.Context, client *kube.Client, log *slog.Logger, expectedNodes []string) string {
	ds, err := client.Clientset.AppsV1().DaemonSets(OperatorNamespace).Get(ctx, DaemonDaemonSet, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ""
		}
		return fmt.Sprintf("reading the %s DaemonSet: %v", DaemonDaemonSet, err)
	}
	if ds.Status.NumberUnavailable == 0 {
		return ""
	}
	pods, err := client.Clientset.CoreV1().Pods(OperatorNamespace).List(ctx,
		metav1.ListOptions{LabelSelector: daemonPodSelectorLabel + "=" + DaemonDaemonSet})
	if err != nil {
		return fmt.Sprintf("listing the %s DaemonSet's pods: %v", DaemonDaemonSet, err)
	}
	var owned []*corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.Kind != "DaemonSet" || owner.Name != DaemonDaemonSet || owner.UID != ds.UID {
			continue
		}
		owned = append(owned, pod)
	}
	if len(owned) == 0 {
		return ""
	}
	// The complete cohort: every owned pod active, bound, and alone on
	// its node, covering every recorded node. The DaemonSet's own
	// status is not consulted for coverage: an undercount there must
	// not authorize a partial restart, and an equal count on the wrong
	// nodes is still an incomplete cohort. A pod on a node outside the
	// recorded set restarts with the cohort — skipping it would
	// stagger the very restart this exists to synchronize.
	nodes := map[string]bool{}
	for _, pod := range owned {
		if !daemonCrashLoopEvidence(pod) {
			// Still progressing on at least one node; a synchronized
			// restart now would stagger the pods.
			return ""
		}
		if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			// The kubelet no longer restarts a terminal pod's
			// containers, so its crash-loop verdict is stale; the
			// cohort is mid-transition.
			return ""
		}
		if pod.DeletionTimestamp != nil || pod.Spec.NodeName == "" || nodes[pod.Spec.NodeName] {
			return ""
		}
		nodes[pod.Spec.NodeName] = true
	}
	for _, expected := range expectedNodes {
		if !nodes[expected] {
			// A recorded node has no settled pod; the rollout is not
			// complete yet.
			return ""
		}
	}
	// The stage gate, read as the last call before the first delete:
	// this Deployment appears only after the operator's daemon rollout
	// wait passes, so its presence ends the stuck verdict — the
	// missing ControllerConfig is its rollout still in flight. Reading
	// it here is the narrowest window the API offers, not an atomic
	// guard across the two resources.
	_, err = client.Clientset.AppsV1().Deployments(OperatorNamespace).Get(ctx, ControllerDeployment, metav1.GetOptions{})
	switch {
	case err == nil:
		return ""
	case !apierrors.IsNotFound(err):
		return fmt.Sprintf("reading the %s Deployment: %v", ControllerDeployment, err)
	}
	var deleted []string
	for _, pod := range owned {
		if kube.PastDeadline(ctx) {
			// The wait's budget ended mid-attempt; stop mutating.
			break
		}
		uid := pod.UID
		err := client.Clientset.CoreV1().Pods(OperatorNamespace).Delete(ctx, pod.Name,
			metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		switch {
		case err == nil:
			deleted = append(deleted, pod.Name)
		case apierrors.IsNotFound(err):
			// The pod vanished between the list and the delete.
		case apierrors.IsConflict(err):
			// A replacement holds the name; the precondition refused
			// to remove it.
		default:
			return fmt.Sprintf("deleting the daemon pod %s for re-synchronization: %v", pod.Name, err)
		}
	}
	if len(deleted) == 0 {
		return ""
	}
	log.Info("re-synchronized the machine-config-daemon pods (the operator's daemon rollout wait needs their availability windows to coincide; crash-loop backoff staggers them)",
		"deleted", strings.Join(deleted, ", "), "unavailable", ds.Status.NumberUnavailable)
	return ""
}

// daemonCrashLoopEvidence reports whether the pod's daemon container
// carries the kubelet's own crash-loop verdict: waiting in
// CrashLoopBackOff between crashes. A container still creating or
// pulling, running inside its brief available window, or terminated —
// even non-zero — is not evidence: a first failure is the pod's
// window ending, which the operator's own wait may still catch.
func daemonCrashLoopEvidence(pod *corev1.Pod) bool {
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name != daemonContainerName {
			continue
		}
		return cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff"
	}
	return false
}

func controllerConfigGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "controllerconfigs"}
}

func machineConfigPoolGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "machineconfigpools"}
}

func machineConfigGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "machineconfigs"}
}

// waitForManagedPool waits until one pool is managed and logs its
// status the way a consumer reads it; the status counts and conditions
// are the node controller's writes over nodes the daemon never reports
// — recorded, never required.
func waitForManagedPool(ctx context.Context, client *kube.Client, log *slog.Logger, s settings, pool string) error {
	rendered, err := waitManagedPoolConfig(ctx, client, s, pool, poolManagedTimeout)
	if err != nil {
		return err
	}
	state := poolState(ctx, client, pool)
	log.Info("the MachineConfigPool is managed", "pool", pool, "renderedConfig", rendered, "state", state)
	return nil
}

// waitManagedPoolConfig is waitForManagedPool's condition: the pool's
// spec.configuration names a rendered MachineConfig that exists and
// was generated by exactly the pinned controller commit — a config
// rendered by any other controller is drift, not evidence.
func waitManagedPoolConfig(ctx context.Context, client *kube.Client, s settings, pool string, budget time.Duration) (string, error) {
	var rendered string
	err := kube.WaitForCondition(ctx, budget,
		fmt.Sprintf("the MachineConfigPool %s to be managed", pool),
		fmt.Sprintf("the MachineConfigPool %s was never managed — the render controller did not set its rendered MachineConfig", pool),
		func(ctx context.Context) (bool, string) {
			live, err := client.Dynamic.Resource(machineConfigPoolGVR()).Get(ctx, pool, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			managed, name, why := managedPoolConfig(live.Object)
			if !managed {
				return false, why
			}
			mc, err := client.Dynamic.Resource(machineConfigGVR()).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			if why := provenanceProblem(mc, s); why != "" {
				return false, why
			}
			rendered = name
			return true, ""
		})
	if err != nil {
		return "", err
	}
	return rendered, nil
}

// managedPoolConfig reads one live pool's spec for the management
// evidence: whether it holds, the rendered MachineConfig's name, and
// the failure reason when it does not. The exported read
// (ReadPoolProvenance) serves Verify and the integration test.
func managedPoolConfig(pool map[string]any) (managed bool, rendered string, why string) {
	name, found, err := unstructured.NestedString(pool, "spec", "configuration", "name")
	if err != nil {
		return false, "", err.Error()
	}
	if !found || name == "" {
		return false, "", "spec.configuration.name is empty (the render controller has not rendered the pool yet)"
	}
	source, _, _ := unstructured.NestedSlice(pool, "spec", "configuration", "source")
	if len(source) == 0 {
		return false, "", "spec.configuration.source is empty (the render controller has not rendered the pool yet)"
	}
	return true, name, ""
}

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

// recordDaemonState waits for the two operand DaemonSets the operator
// deploys and records what their pods do on this substrate. The pods
// are not waited on: the daemon cannot manage kind's container nodes
// (it dies at its chrooted re-exec before writing a node annotation),
// and the layer's bar is the pool objects, not node state. The daemon
// pod's kube-rbac-proxy sidecar is the one exception, required rather
// than recorded: it is the security-sensitive surface the images.json
// pin renders, independent of the daemon container's crash loop, and
// one that never starts means the pinned sidecar image or the rendered
// flags are wrong. The server pod never leaves ContainerCreating: its
// TLS secret is install-time bootstrap content, and the in-cluster
// rotator that would mint it runs only where the machine API exists.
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
	// The node-side half of the daemon's evidence: whether the node
	// carries the MCD's annotations at all — it does not, because the
	// daemon dies before its node writer starts.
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

// recordOperandPodState reads one operand's DaemonSet counters and its
// pods' container states — the waiting state a crash-loop presents and
// the last termination, where the daemon's fatal error actually lands.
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
// daemon pod to become ready: no rollout gate covers the daemon pod
// (its daemon container crash-loops), so the sidecar's start is the
// layer's standing compatibility check on the pinned sidecar image — a
// version whose flags or config the operator's rendering no longer
// matches fails here, at the pod, not silently in the metrics path.
// Ready means running (no readiness probe at the pinned commit);
// provenance is Verify's image comparison, not this wait.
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
					if cs.Name != sidecarContainerName {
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

func clusterOperatorGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusteroperators"}
}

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

// PoolProvenance is one managed pool's rendered-config evidence, read
// live; exported for the integration test's independent read of the
// pool contract.
type PoolProvenance struct {
	Pool              string
	RenderedConfig    string
	ControllerVersion string
	Sources           int
}

// ReadPoolProvenance reads one pool's management evidence from a
// kubeconfig: the rendered MachineConfig's name, its controller-version
// annotation, and its source count. It errors when the pool is not
// managed or the rendered MachineConfig does not exist; the layer's
// own waits and Verify read the same fields.
func ReadPoolProvenance(ctx context.Context, kubeconfigPath, pool string) (PoolProvenance, error) {
	client, err := kube.NewClient(kubeconfigPath)
	if err != nil {
		return PoolProvenance{}, fmt.Errorf("building Kubernetes clients: %w", err)
	}
	live, err := client.Dynamic.Resource(machineConfigPoolGVR()).Get(ctx, pool, metav1.GetOptions{})
	if err != nil {
		return PoolProvenance{}, fmt.Errorf("reading the MachineConfigPool %s: %w", pool, err)
	}
	managed, rendered, why := managedPoolConfig(live.Object)
	if !managed {
		return PoolProvenance{}, fmt.Errorf("the MachineConfigPool %s is not managed: %s", pool, why)
	}
	mc, err := client.Dynamic.Resource(machineConfigGVR()).Get(ctx, rendered, metav1.GetOptions{})
	if err != nil {
		return PoolProvenance{}, fmt.Errorf("reading the rendered MachineConfig %s: %w", rendered, err)
	}
	source, _, _ := unstructured.NestedSlice(live.Object, "spec", "configuration", "source")
	return PoolProvenance{
		Pool:              pool,
		RenderedConfig:    rendered,
		ControllerVersion: mc.GetAnnotations()[controllerVersionAnnotation],
		Sources:           len(source),
	}, nil
}

// provenanceProblem is the one check the layer makes of a rendered
// MachineConfig: the controller-version annotation must name exactly
// the pinned operator commit — any other controller is drift, not
// evidence. Under an images.operator override the refusal also names
// the same-build requirement: only a build of the pinned commit passes
// (a mirror of the pinned image satisfies it), and a build of any
// other commit renders a valid pool that is refused forever, by
// design.
func provenanceProblem(mc *unstructured.Unstructured, s settings) string {
	version := mc.GetAnnotations()[controllerVersionAnnotation]
	if version != OperatorCommit {
		problem := fmt.Sprintf("the rendered MachineConfig %s carries generated-by-controller-version %q, want exactly the pinned %q — a controller other than the pin rendered it", mc.GetName(), version, OperatorCommit)
		if s.Images.Operator != OperatorImage {
			problem += fmt.Sprintf("; this configuration overrides images.operator with %q: the provenance check passes only for a build of the pinned commit %s (a mirror of the pinned image satisfies it), and a build of any other commit renders a valid pool that is refused forever, by design", s.Images.Operator, OperatorCommit)
		}
		return problem
	}
	return ""
}
