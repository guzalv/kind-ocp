// Package machineconfig implements the machine-config layer: the real
// origin machine-config-operator — rendered verbatim from its own
// pinned upstream install/ manifests, every running image
// digest-pinned — installed CVO-less, with everything the operator
// needs beyond its own manifests (the global-config singletons its
// ControllerConfig assembly reads, the FeatureGate status entry its
// startup blocks on, the namespaces its controllers write into, the
// pull-secret its template controller requires) applied by the layer
// itself. What it serves is the machineconfiguration.openshift.io/v1
// API plus real MachineConfigPool objects: the master and worker
// pools the operator creates and its machine-config-controller
// renders, and custom pools any consumer creates — the contract
// StackRox Sensor's compliance node-role discovery reads (it consumes
// only the pool objects, never node annotations or daemon state).
//
// The daemon question, answered in the layer's design the way the
// pre-layer probe answered it live: deploy and degrade. The operator
// deploys the full operand set — the machine-config-daemon and
// machine-config-server DaemonSets are its own applies — and the
// daemon crash-loops on kind's Ubuntu-container nodes (observed
// live: its re-exec chrooted into the node's root filesystem is
// refused — "failed to re-exec: permission denied" — before it ever
// reaches the kube-apiserver or writes a node annotation). The
// degradation is recorded, never refused: the pool contract is the
// bar, and the master pool stays Updating at updated=0 forever
// because an annotation-less node counts as unavailable for updates.
// The server pod never leaves ContainerCreating: its TLS secret is
// install-time bootstrap content the in-cluster rotator mints only
// where the machine API exists, and this layer never seeds that
// secret to force the rollout — a host-network bootstrap server
// serves ignition that can include a bootstrap credential, so its
// review is a separate decision that never rides in on a layer
// convergence.
//
// Trust boundary, read before deploying anything into the managed
// namespaces: the rendered RBAC is upstream's own grant — the
// operator's ServiceAccount is bound to cluster-admin, and the daemon
// DaemonSet is privileged by upstream design (hostPID, hostNetwork,
// and a writable hostPath mount of the node's root filesystem,
// running as root) because its job is to rewrite the node's OS. The
// managed namespaces (openshift-machine-config-operator, the six
// on-prem infra namespaces the asset carries, openshift-config,
// openshift-config-managed, and openshift-machine-api) are reserved
// for admins on disposable clusters — nothing about them is tenant
// isolation. The daemon's degradation on this substrate is a fidelity
// limit, not containment: the refusal it dies at is an accident of
// the container node's permissions, not a security control, and must
// never be treated as one.
//
// No SCC-admission dependency: the operator Deployment sets its own
// runAsUser (65534), and the controller, daemon, and server pods run
// as root by upstream design (the required-scc annotations are
// advisory), so no pod needs a UID injected at admission. And unlike
// the service-ca layer, no ClusterVersion status write: the MCO's
// FeatureGateAccess derives its desired version from the operator's
// own --payload-version whenever that differs from the build marker,
// so the service-ca layer's synthetic status stands untouched.
//
// Fidelity limits, recorded with their reasons in PLAN §15: the
// daemon never manages a node (node annotations and the MCD state
// never exist; the master pool stays Updating); the machine-config
// -server never serves; the rendered MachineConfigs are real operator
// output but nothing applies them to nodes; the OS-image fields and
// the images.json's on-prem-only images are empty.
//
// The layer's settings carry a digest-only images map — the escape
// hatch for consumers with restricted networks or their own
// registries: `images.operator` overrides the operator image
// everywhere it runs (the Deployment, the --operator-image arg, the
// images.json that drives every operand the operator self-applies,
// the pre-pull), `images.kubeRbacProxy` the metrics sidecar (the
// images.json entry the operator renders into its controller and
// daemon operand pods and every rendered node MachineConfig's
// on-node kube-rbac-proxy-crio pod — which is why the pools' rendered
// MachineConfig names move with the sidecar pin). Every value must be
// an exact digest reference, the same rule the render enforces on its
// own pins: deliberate policy (PLAN §3.2) — a drifted tag fails
// silently while a dead digest fails loudly. The override is the
// consumer's trust decision: nothing scans an overridden executable,
// and a kubeRbacProxy override bypasses the recorded brancz security
// decision (PLAN §17 — the brancz pin exists to keep a reachable-CVE
// x/net set out of the metrics sidecar). Absent/empty settings keep
// the compiled pins; Verify asserts the effective image, so create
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

	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/nodelabels"
	"github.com/guzalv/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/guzalv/kind-ocp/internal/layers/serviceca"
	"github.com/guzalv/kind-ocp/internal/payload"
	"github.com/guzalv/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "machine-config"

// settings is the layer's resolved configuration; unset keys keep the
// compiled pins.
type settings struct {
	// Images is the digest-only override map. The effective image is
	// the override where configured, the compiled pin otherwise.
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
// be an exact digest reference — the same rule the render enforces on
// its own pins, and deliberate policy (PLAN §3.2): a drifted tag
// fails silently while a dead digest fails loudly. A key set to an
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

// The names of everything the layer installs, applies, or reads.
// Fixed, not options: they are the operator's own names for its
// objects.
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

	// sidecarContainerName is the kube-rbac-proxy metrics sidecar's
	// container name in every workload the operator renders it into;
	// the template checks and the live-pod checks both address it by
	// this name.
	sidecarContainerName = "kube-rbac-proxy"

	// daemonContainerName is the daemon container's name in the daemon
	// DaemonSet's pods — the container whose re-exec crash loop on this
	// substrate is the evidence the ControllerConfig wait's
	// re-synchronization requires before it restarts anything.
	daemonContainerName = "machine-config-daemon"

	// ClusterOperatorName is the ClusterOperator the operator's
	// status controller writes; the asset pre-creates it per the
	// upstream manifest.
	ClusterOperatorName = "machine-config"

	// ControllerConfigName is the ControllerConfig singleton the
	// operator renders from the cluster's global configuration —
	// the object the machine-config-controller reconciles pools
	// against, created by the operator itself, never by the layer.
	ControllerConfigName = "machine-config-controller"

	// MasterPool and WorkerPool are the two MachineConfigPools the
	// operator creates from its own manifests and manages through
	// the machine-config-controller.
	MasterPool = "master"
	WorkerPool = "worker"

	// configManagedNamespace, userConfigNamespace, and machineAPINamespace
	// are the namespaces the operator's controllers write into that no
	// other layer creates: openshift-config-managed receives the merged
	// image registry CA bundle the operator publishes, openshift-config
	// carries the initial kube-apiserver serving CA the operator reads
	// while the cluster has no bootstrap-complete marker, and
	// openshift-machine-api receives the per-pool userdata Secrets
	// syncMachineConfigPools stamps for the machine API — the failure
	// the operator itself reported first on this substrate ("namespaces
	// \"openshift-machine-api\" not found", ClusterOperator reason
	// MachineConfigPoolsFailed).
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

	// serviceCASignerConfigMap is where the service-ca layer
	// publishes its CA — the preflight the operand Services' serving
	// cert annotations depend on (the controller and daemon operand
	// pods mount the secrets those annotations mint).
	serviceCASignerConfigMap = "openshift-service-ca/signing-cabundle"

	// pullSecretName is the cluster pull-secret Secret the controller
	// operand's template controller requires; see ensurePullSecret
	// for the create-only discipline around it.
	pullSecretName = "pull-secret"
)

// requiredCRDs are the thirteen CRD prerequisites the operator and
// its controller operand require at startup: the
// machineconfiguration kinds their informers must sync, the operator
// knob object, and the two config.openshift.io kinds no other
// consumer serves. Three of the thirteen belong to groups other than
// machineconfiguration.openshift.io (dnses and nodes are config
// group; machineconfigurations is operator group). The
// openshift-api-crds layer installs them (its CRDSources table); the
// hermetic test pins every name here against that table so the two
// cannot drift apart silently. Deliberately absent: osimagestreams —
// the pinned operator's informers for it are feature-gated behind
// OSStreams (kept disabled, recorded in the FeatureGate entry), and
// nothing else queries the kind; the pinned openshift/api serves its
// v1, but a CRD a gated-off informer never reads is install cost,
// not a prerequisite.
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

// controllerVersionAnnotation is the annotation the render controller
// stamps on every MachineConfig it generates, carrying the controller
// build's commit — the pinned provenance the layer compares against
// OperatorCommit wherever it reads a rendered config.
const controllerVersionAnnotation = "machineconfiguration.openshift.io/generated-by-controller-version"

// Wait budgets. Fixed constants, not settings (AC-3.1). The operand
// budgets keep headroom for a cold image pull plus binfmt emulation
// (both pinned images are linux/amd64-only; on an arm64 host every
// pod runs under emulation) AND for the operator's own rollout waits:
// its syncs apply operands in order and wait on each one's rollout,
// the daemon rollout can block its ten-minute poll (the pods never
// roll out on this substrate — a race: on a fresh cluster the poll
// passes before the kubelet marks the crash-looping pod unavailable),
// and the RequiredPools poll blocks ten minutes per master node
// because the master pool never completes.
const (
	preflightTimeout = 2 * time.Minute

	operatorRolloutTimeout = 15 * time.Minute

	// controllerRolloutTimeout bounds the machine-config-controller
	// Deployment: it appears on the operator's second sync (the
	// first sync's daemon rollout wait is a race that can pass
	// quickly or block its ten-minute poll), so the budget carries
	// headroom for the operator's own blocking, not just the
	// rollout.
	controllerRolloutTimeout = 25 * time.Minute

	// controllerConfigTimeout bounds the ControllerConfig's
	// appearance. On this substrate it is created only by the
	// controller sync that runs after the operator's daemon rollout
	// wait passes — the pinned operator's safety controllerconfig sync
	// re-renders an existing ControllerConfig and refuses when none
	// exists — so the budget carries headroom for the daemon rollout
	// wait the chain can block on, not just the render.
	controllerConfigTimeout = 20 * time.Minute

	// daemonResyncGrace is how long the ControllerConfig wait
	// tolerates a missing ControllerConfig before re-synchronizing
	// the daemon pods, and it re-arms after every attempt. A healthy
	// chain renders the ControllerConfig within the first half
	// minute of the operator running, so the grace never elapses
	// there. It exists for the chain that is stuck in the operator's
	// daemon rollout wait (see waitForControllerConfig): the grace
	// must expire inside that wait's ten-minute poll, and two
	// minutes leaves several re-synchronization attempts inside one
	// ControllerConfig budget.
	daemonResyncGrace = 2 * time.Minute

	// daemonPodSelectorLabel is the machine-config-daemon DaemonSet's
	// own pod selector (k8s-app=machine-config-daemon), read from the
	// pinned commit's daemonset manifest. The re-synchronization
	// lists by it and then keeps only the pods the DaemonSet controls
	// by UID, so a same-label pod the DaemonSet does not own is never
	// deleted.
	daemonPodSelectorLabel = "k8s-app"

	// daemonPresentTimeout bounds only the two operand DaemonSets'
	// existence — their pods never become Ready on this substrate
	// (the DaemonSet controller still replaces them on template
	// drift), and the layer records their state instead of waiting
	// for it.
	daemonPresentTimeout = 10 * time.Minute

	// sidecarReadyTimeout bounds the wait for the kube-rbac-proxy
	// sidecar's start in the daemon pod: the security-sensitive
	// surface the images.json pin renders there. The controller
	// Deployment's own rollout gate requires its sidecar (a rollout
	// needs every container ready), but no rollout gate covers the
	// daemon pod — its daemon container crash-loops — so the layer
	// waits for the sidecar itself. Ready here means running (the
	// sidecar carries no readiness probe at the pinned commit); the
	// pin's provenance is checked by image comparison in Verify,
	// not by this wait.
	sidecarReadyTimeout = 5 * time.Minute

	// poolManagedTimeout bounds the pools' management evidence: the
	// render controller setting the rendered MachineConfig onto the
	// pool's configuration.
	poolManagedTimeout = 15 * time.Minute

	// imagePullTimeout bounds the pre-pull of the layer's pinned
	// images onto worker-bearing clusters' nodes: one registry fetch
	// per node for each of the two images, with the same headroom the
	// kubelet's own pulls would consume inside the rollout budgets.
	imagePullTimeout = 10 * time.Minute
)

// Layer installs the machine-config machinery. It is stateless;
// construct once.
type Layer struct{}

// Name returns "machine-config".
func (Layer) Name() string { return Name }

// ValidateSettings checks the layer's section at plan time through the
// same decode Apply runs.
func (Layer) ValidateSettings(env layers.Env) error {
	_, err := decodeSettings(env)
	return err
}

// Prerequisites names the layers Apply assumes: the config and
// machineconfiguration CRDs, the master node label the operand's node
// controller needs, and the service-ca signer that mints the
// serving-cert secrets the operand pods mount.
func (Layer) Prerequisites() []string {
	return []string{openshiftapicrds.Name, nodelabels.Name, serviceca.Name}
}

// Apply converges the cluster to the layer's desired state: preflight
// the platform objects the operator cannot run without, apply the
// CVO-less preconditions, apply the rendered operator asset under the
// layer's field manager — with the settings' effective images
// substituted into the decoded asset at exactly the render's anchored
// surfaces — wait for the operator and its controller to
// roll out, record what the daemon and server operands do on this
// substrate (their degradation is expected and recorded, never
// refused), and wait for the master and worker pools to be managed —
// a rendered MachineConfig referenced from each pool's
// spec.configuration, generated by exactly the pinned controller
// commit. Re-running converges: every apply is a server-side apply,
// and the waits complete immediately on an already-healthy cluster.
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
	// The node set read once at the layer's start is the create's own
	// node shape, held for the whole apply: the worker count keys the
	// pre-pull and the worker-bearing flag, and the node names are the
	// expected daemon cohort the ControllerConfig wait's
	// re-synchronization requires its pod coverage of (the recovery
	// runs only on a worker-bearing bootstrap, never on the
	// single-node shape whose behavior stays as recorded). The
	// create's readiness gate has already held the cluster open for
	// the requested node count, so the list is the final node set.
	workers, nodeNames, err := listBootstrapNodes(ctx, client)
	if err != nil {
		return err
	}
	if err := prePullOperandImages(ctx, env, workers, s); err != nil {
		return err
	}

	// The rendered operator asset: the pinned commit's own install
	// manifests, every running image digest-pinned, in the CVO's
	// order — decoded once for the validation, the image-override
	// substitution, and the apply.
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
		return fmt.Errorf("the machine-config-operator Deployment did not roll out (the pinned image is linux/amd64-only; on an arm64 host this is the emulation path — check the pod's events for image pull or qemu failures): %w%s", err, s.operatorOverrideNote())
	}
	env.Log.Info("the machine-config-operator is running", "namespace", OperatorNamespace)

	if err := waitForControllerConfig(ctx, client, env.Log, workers > 0, nodeNames); err != nil {
		return fmt.Errorf("%w%s", err, s.operatorOverrideNote())
	}
	env.Log.Info("the operator rendered its ControllerConfig", "name", ControllerConfigName)

	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperatorNamespace, ControllerDeployment, controllerRolloutTimeout); err != nil {
		return fmt.Errorf("the machine-config-controller Deployment did not roll out (the operator applies it on its second sync, after the daemon rollout wait — read the operator pod's log for the apply error): %w%s", err, s.operatorOverrideNote())
	}
	env.Log.Info("the machine-config-controller is running", "namespace", OperatorNamespace)

	// The daemon question, answered with live evidence: the two
	// DaemonSets are deployed (the operator's own work), and their
	// pods' state on this substrate is recorded, not refused.
	daemonState, err := recordDaemonState(ctx, client, env.Log)
	if err != nil {
		return err
	}

	// The pools: the layer's own bar.
	if err := waitForManagedPool(ctx, client, env.Log, s, MasterPool); err != nil {
		return fmt.Errorf("%w%s", err, s.operatorOverrideNote())
	}
	if err := waitForManagedPool(ctx, client, env.Log, s, WorkerPool); err != nil {
		return fmt.Errorf("%w%s", err, s.operatorOverrideNote())
	}

	// The operator's own verdict on the run, recorded: Degraded is
	// expected — the daemon's degradation — and the layer reports it
	// rather than failing on it, because the pool contract above is
	// the bar and the daemon's state is the recorded fidelity limit.
	conditions, err := readClusterOperatorConditions(ctx, client)
	if err != nil {
		return fmt.Errorf("reading the ClusterOperator %s: %w", ClusterOperatorName, err)
	}
	env.Log.Info("the ClusterOperator reports", "name", ClusterOperatorName,
		"conditions", renderConditions(conditions), "daemon", daemonState)

	return nil
}

// preflight fails fast when the platform layers the operator depends
// on are absent — in seconds with the reason, not at a rollout wait's
// timeout: the config.openshift.io APIs its global-config
// preconditions need, the master node label the operator and
// controller Deployments select, the service-ca CA bundle the operand
// Services' serving-cert annotations mint secrets from, and the
// thirteen CRD prerequisites the operator and its controller operand
// require Established (the openshift-api-crds layer's table installs
// them).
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

// listBootstrapNodes reads the cluster's node set once at the layer's
// start: the worker count (every node without kind's control-plane
// role — kind's worker nodes carry no role label of their own, so the
// role split keys on the control-plane label kind's own bootstrap
// sets) and every node's name. The names are the expected daemon
// cohort: the ControllerConfig wait's re-synchronization holds its
// pod-coverage requirement to them, because the daemon DaemonSet's
// status is reconciled separately from the node set the create built
// and is not proof the pods cover those nodes.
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
// every node of a worker-bearing cluster, before the operator's first
// sync can create the daemon DaemonSet. The operator's own rollout wait
// passes only while every daemon pod is simultaneously available, and
// each daemon pod on this substrate is available only for the window
// between its container start and its re-exec crash (the recorded
// fidelity limit) — so every node must start its pod within the same
// instant or the wait never passes and the chain past the daemon sync
// is never applied. A pull on one node is exactly the stagger that
// breaks this, so the images are pulled onto every node first; the
// first coincidence is still a race, recovered by the
// ControllerConfig wait's re-synchronization (see
// waitForControllerConfig). On single-node clusters the pre-pull is a
// no-op.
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
//   - openshift-config/pull-secret, an empty dockerconfigjson Secret,
//     created only when absent — see ensurePullSecret;
//   - FeatureGate/cluster with the payload-wide status entry for
//     PayloadVersion — internal/payload's one builder, shared with the
//     service-ca layer, registering every gate either deployed
//     operator in the profile queries at its Default-feature-set
//     state;
//   - kube-system/root-ca and openshift-config/initial-kube-apiserver-server-ca
//     with the cluster's real kube CA bytes — the operator reads both
//     while no bootstrap-complete marker exists, and this substrate
//     has none;
//   - the Infrastructure status's apiServerInternalURL, read live from
//     the kubernetes Service's ClusterIP — the config-openshift
//     layer's status write carries no URL, and every role's base
//     MachineConfig template renders it through urlHost/urlPort,
//     which error on an empty URL. Written under the layer's manager
//     through the status subresource, beside the config-openshift
//     layer's platform status.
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

// pullSecretFixture is the exact content of the empty pull-secret the
// layer creates: a dockerconfigjson with an empty auths map, the true
// statement of a substrate that pulls its images from public
// registries with no credentials — and what an empty map renders
// into every node's registries.conf.
var pullSecretFixture = []byte(`{"auths":{}}`)

// ensurePullSecret creates the cluster pull-secret only when it is
// absent, and never overwrites one that exists: the secret's
// contents are embedded verbatim in every node's MachineConfig
// ignition (upstream templates/common/_base/files/pull-secret.yaml),
// so a forced apply here would overwrite a real credential, and
// silently adopting a non-fixture secret would smuggle unknown bytes
// into that ignition. An existing secret is accepted exactly when it
// is the fixture this layer creates — a re-run's own write, or the
// winner of a create race: AlreadyExists proves only that someone
// won the race, not what landed, so the winner is read back and held
// to the same fixture check before bootstrap continues. Anything
// else — a populated secret, a different type, different or extra
// keys — is refused without printing its data.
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
		// A concurrent writer created the secret between the read
		// and the create; read what landed and hold it to the same
		// fixture check below.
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

// newPullSecretFixture builds the empty pull-secret this layer
// creates: the dockerconfigjson type, one data key, the empty auths
// map.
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
// carrying the internal API URL: one field, under the layer's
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

// readClusterCA reads the kube CA every namespace's kube-root-ca.crt
// ConfigMap carries — the apiserver's own distribution of the cluster
// CA — so the CA ConfigMaps the layer writes carry the cluster's real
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
// the pre-layer probe established live: without a CVO the operator
// itself creates it, as part of the machine-config-controller sync
// that runs only after its daemon rollout wait passes (the pinned
// operator's safety controllerconfig sync re-renders an existing
// ControllerConfig and refuses when none exists, so it cannot
// bootstrap one — read at the pinned commit).
//
// On a worker-bearing bootstrap the wait carries the daemon-pod
// re-synchronization, because the operator's daemon rollout wait is a
// race the chain can lose: the wait polls the daemon DaemonSet every
// second for up to ten minutes and passes only while
// status.numberUnavailable is zero — every daemon pod simultaneously
// Ready — and the daemon pods carry no readiness probe (the pinned
// manifest has none), so a pod is Ready exactly while its containers
// run: from the kubelet starting them to the kubelet observing the
// daemon container's re-exec crash. Once CrashLoopBackOff staggers the
// nodes' windows apart they never coincide again, so the wait cannot
// pass and the operands past the daemon sync are never applied. The
// re-synchronization deletes the daemon pods when — and only when —
// the rollout is demonstrably stuck (see resyncStuckDaemonPods),
// which restarts them together — pre-pulled images, so no pull
// stagger — and recreates the coinciding window. The deletion changes
// no operator object: the DaemonSet — the operator's own — recreates
// the pods, the kubelet genuinely starts them, and the daemon
// genuinely crashes again; nothing about the pools or the rendered
// configs is authored by anything but the operator.
//
// The stuck verdict is staged, not merely settled: the operator's
// syncs apply the operands in order, so the controller Deployment
// appears only after the daemon rollout wait passes, and the
// ControllerConfig only after that Deployment's own rollout — an
// interval in which the daemon pods sit in CrashLoopBackOff exactly
// as a stuck rollout's do. The re-synchronization therefore also
// requires the controller Deployment's absence; present, it proves
// the daemon stage has passed, and the wait keeps waiting for the
// ControllerConfig instead of restarting pods whose rollout the
// chain has already cleared.
func waitForControllerConfig(ctx context.Context, client *kube.Client, log *slog.Logger, workerBearing bool, expectedNodes []string) error {
	return waitForControllerConfigResync(ctx, client, log, workerBearing, expectedNodes, daemonResyncGrace, controllerConfigTimeout)
}

// waitForControllerConfigResync is waitForControllerConfig with the
// worker-bearing flag, the expected daemon cohort (the pre-bootstrap
// node list's names), the re-synchronization grace, and the deadline
// injectable for hermetic tests. It is one poll through the kube
// package's shared bounded wait, so the deadline is real: every API
// call runs under the poll's deadline context (a stalled call is
// abandoned at the deadline, never past it), a condition reported met
// after the deadline is rejected, and the re-synchronization — a
// mutation inside the observation — cannot start once the deadline
// has passed: the deadline is re-checked before entering recovery
// (an observation decoded after cancellation must not authorize it)
// and immediately before every delete (see resyncStuckDaemonPods).
func waitForControllerConfigResync(ctx context.Context, client *kube.Client, log *slog.Logger, workerBearing bool, expectedNodes []string, grace, timeout time.Duration) error {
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
			if workerBearing && time.Since(lastResync) >= grace && !kube.PastDeadline(ctx) {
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
// stuck: the DaemonSet exists, reports unavailable pods, and its pod
// cohort is complete and settled — one active, bound pod it controls
// by UID on each node the layer's own pre-bootstrap node list
// recorded (expectedNodes; the create's readiness gate made that
// list the final node set, and the DaemonSet's separately reconciled
// status is not proof the pods cover those nodes), each showing the
// recorded daemon crash loop (see daemonCrashLoopEvidence) — and the
// controller Deployment is absent immediately before the first
// delete. A rollout that is merely slow or pending — a recorded node
// without its pod yet, a pod still scheduling, terminating, in a
// terminal phase, or duplicated on one node, images still pulling —
// is left alone: restarting an incomplete cohort is a partial
// restart, not a re-synchronization, and it would stagger the pods
// further. The grace re-arms for the next attempt. It returns a
// problem string for a failed attempt (a read or delete the wait
// should carry as its observation) and "" when the attempt succeeded
// or was correctly inert.
//
// The deletion is bounded to the DaemonSet's own pods twice over:
// the candidate list keeps only pods whose controlling owner
// reference is this DaemonSet by UID (a same-label foreign pod, an
// orphan, and a pod referencing a replaced DaemonSet are all
// skipped), and each delete carries the listed pod's UID as a
// precondition, so a pod replaced under the same name between the
// list and the delete — the DaemonSet's own replacement, mid-creation
// — is not removed.
//
// No delete is issued past the wait's deadline: the cohort may have
// been read inside the budget and decoded only after cancellation, so
// the deadline is re-checked immediately before each delete; an
// attempt the deadline interrupts stops where it is.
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
	// The complete cohort: every owned pod active (not terminating,
	// not in a terminal phase), bound to a node, and alone on it, and
	// every node the layer's pre-bootstrap list recorded covered by
	// exactly one of them. The DaemonSet's own status is not consulted
	// for coverage: an undercount there must not authorize a partial
	// restart, and an equal count on the wrong nodes is still an
	// incomplete cohort. A pod the DaemonSet owns on a node outside
	// the recorded set is still the DaemonSet's own pod and restarts
	// with the cohort — skipping it would stagger the very restart
	// this exists to synchronize.
	nodes := map[string]bool{}
	for _, pod := range owned {
		if !daemonCrashLoopEvidence(pod) {
			// The rollout is still progressing on at least one node;
			// a synchronized restart now would stagger the pods.
			return ""
		}
		if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			// A terminal pod is inactive: the kubelet no longer
			// restarts its containers, so the crash-loop verdict its
			// status still carries is stale — the pod garbage
			// collector patches the phase to Failed while leaving the
			// rest of the status in place before its own deletion,
			// and the DaemonSet has not replaced the pod yet. The
			// cohort is mid-transition, not settled.
			return ""
		}
		if pod.DeletionTimestamp != nil || pod.Spec.NodeName == "" || nodes[pod.Spec.NodeName] {
			return ""
		}
		nodes[pod.Spec.NodeName] = true
	}
	for _, expected := range expectedNodes {
		if !nodes[expected] {
			// A node the create built has no settled pod on it; the
			// rollout is not complete yet.
			return ""
		}
	}
	// The stage gate, read as the last call before the first delete:
	// the operator applies this Deployment only after its daemon
	// rollout wait passes, so its presence ends the stuck-rollout
	// verdict — the missing ControllerConfig is this Deployment's
	// rollout still in flight, and the daemon pods sit in
	// CrashLoopBackOff through it exactly as a stuck rollout's do.
	// Its absence permits the recovery when the cohort checks above
	// passed; it does not prove the operator is still inside its
	// daemon wait, because the operator can clear that wait before it
	// creates the Deployment — reading it after the cohort reads and
	// immediately before the first delete is the narrowest window the
	// API offers for exactly that gap, not an atomic guard across the
	// two resources.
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
			// The listed pod is gone and a replacement holds the name:
			// the precondition refused to remove the replacement.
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
// CrashLoopBackOff between crashes. A container still being created
// or pulling its image, running inside its brief available window, or
// terminated — even with a non-zero exit — is not evidence: a first
// failure is the pod's window ending, which the operator's own wait
// may still catch, so restarting on it is not the recovery this wait
// exists to perform.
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

// controllerConfigGVR is the ControllerConfig resource path, fixed by
// the CRD the openshift-api-crds layer installs.
func controllerConfigGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "controllerconfigs"}
}

// machineConfigPoolGVR is the MachineConfigPool resource path, fixed
// by the CRD the openshift-api-crds layer installs.
func machineConfigPoolGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "machineconfigpools"}
}

// machineConfigGVR is the MachineConfig resource path, fixed by the
// CRD the openshift-api-crds layer installs.
func machineConfigGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "machineconfigs"}
}

// waitForManagedPool waits until one pool is managed: it exists, its
// spec.configuration names a rendered MachineConfig that exists and
// was generated by exactly the pinned controller commit, and its
// spec.configuration.source carries the fragments the render came
// from — logging the pool's status the way a consumer reads it. The
// status counts and conditions are the node controller's writes over
// nodes the daemon never reports, recorded for the record, not
// required here.
func waitForManagedPool(ctx context.Context, client *kube.Client, log *slog.Logger, s settings, pool string) error {
	rendered, err := waitManagedPoolConfig(ctx, client, s, pool, poolManagedTimeout)
	if err != nil {
		return err
	}
	state := poolState(ctx, client, pool)
	log.Info("the MachineConfigPool is managed", "pool", pool, "renderedConfig", rendered, "state", state)
	return nil
}

// waitManagedPoolConfig is waitForManagedPool's condition, returning
// the rendered MachineConfig's name for the lifecycle that follows.
// Managed means the rendered config exists AND was generated by
// exactly the pinned controller commit — the layer claims
// pinned-controller provenance, so a config rendered by any other
// controller is drift, not evidence.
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

// managedPoolConfig reads one live MachineConfigPool's spec for the
// management evidence and returns whether it holds, the rendered
// MachineConfig's name, and the failure reason when it does not.
// Exported pieces of the same read serve Verify and the integration
// test (readPoolProvenance).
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

// recordDaemonState waits for the two operand DaemonSets the operator
// deploys and records what their pods do on this substrate — the
// layer's standing live answer to the daemon question. The pods are
// not waited on: the daemon cannot manage kind's Ubuntu-container
// nodes (observed live: it re-execs chrooted into the node's root
// filesystem and dies at the exec — "failed to re-exec: permission
// denied" — before it ever reaches the kube-apiserver or writes a
// single node annotation), and the layer's bar is the pool objects,
// not the node state. The daemon pod's sidecar is the one exception,
// required rather than recorded: the kube-rbac-proxy container is the
// security-sensitive surface the images.json pin renders, it is
// independent of the daemon container's crash loop, and one that
// never starts means the pinned sidecar image or the rendered flags
// are wrong. The server operand's pod is recorded beside it: its TLS
// secret is install-time bootstrap content on real clusters, and the
// in-cluster rotator that would mint it runs only where the machine
// API exists, so the pod never leaves ContainerCreating on this
// substrate.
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
// independent of the daemon's re-exec), so its start is the layer's
// standing operand-compatibility check on the pinned sidecar image:
// a version whose flags or config the operator's rendering no longer
// matches fails here, at the pod, not silently in the metrics path.
// Ready means running (no readiness probe exists at the pinned
// commit); this is a startup check, not a provenance one — Verify
// compares the live sidecar images against the pin.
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

// PoolProvenance is one managed pool's rendered-config evidence, read
// live: the rendered MachineConfig's name, the controller-version
// annotation it carries, and the number of source MachineConfigs the
// render came from. Exported for the integration test's independent
// read of the pool contract.
type PoolProvenance struct {
	// Pool is the pool's name.
	Pool string
	// RenderedConfig is the pool's spec.configuration.name — the
	// MachineConfig the render controller generated for the pool.
	RenderedConfig string
	// ControllerVersion is the rendered MachineConfig's
	// generated-by-controller-version annotation — the commit of the
	// controller that rendered it.
	ControllerVersion string
	// Sources is the count of the pool's spec.configuration.source
	// entries — the fragments the render came from.
	Sources int
}

// ReadPoolProvenance reads one pool's management evidence from a
// cluster's kubeconfig: the rendered MachineConfig's name, its
// controller-version annotation, and its source count. It returns an
// error when the pool is not managed (no rendered config) or the
// rendered MachineConfig does not exist. Exported for the integration
// test's independent read; the layer's own waits and Verify read the
// same fields.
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
// MachineConfig wherever it reads one: the controller-version
// annotation must name exactly the pinned operator commit — the
// layer claims pinned-controller provenance, so a rendered config
// generated by any other controller is drift, not evidence. Under an
// images.operator override the refusal also names the override and
// the same-build requirement: the check passes only for a build of
// the pinned commit (a mirror of the pinned image satisfies it), so
// a build of any other commit renders a valid pool and is refused
// forever, by design.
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
