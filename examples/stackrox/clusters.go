package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/fscheck"
	"github.com/guzalv/kind-ocp/kindocp"
	"gopkg.in/yaml.v3"
)

// resolveConfig resolves the example's flags through kind-ocp's own
// resolution path. The example never reads a config file or KIND_OCP_*
// environment: it is a recipe with its own shape (always profile
// full), and an ambient config would change what it deploys. --count
// carries the recipe's own default (2, the topology's floor), not
// kind-ocp's, so it always overlays: an explicit zero stays a zero
// the ≥2 guard refuses — never a default in disguise.
//
// sensorWorkers and compliance are the recipe's opt-ins beyond that
// shape, both off at zero: the worker nodes every Sensor cluster is
// created with (Central stays single-node, and kind-ocp refuses a
// reuse whose shape differs, so the flag is part of the cluster
// identity), and the Compliance Operator integration's admission
// scope. Neither changes the default shape.
func resolveConfig(prefix, stateRoot *string, count *int, sensorWorkers int, compliance bool) (*config.Config, error) {
	flags := config.Flags{Count: count}
	if *prefix != "" {
		flags.Prefix = prefix
	}
	if *stateRoot != "" {
		flags.StateRoot = stateRoot
	}
	cfg, err := config.Resolve(flags, config.Env{})
	if err != nil {
		return nil, err
	}
	if sensorWorkers != 0 {
		if sensorWorkers < 0 {
			return nil, fmt.Errorf("--sensor-workers must be 0 or positive, got %d", sensorWorkers)
		}
		if cfg.Clusters == nil {
			cfg.Clusters = map[string]config.ClusterOverride{}
		}
		for i := 2; i <= cfg.Count; i++ {
			cfg.Clusters[fmt.Sprintf("%s-%d", cfg.Prefix, i)] = config.ClusterOverride{Workers: sensorWorkers}
		}
	}
	// The route-shim layer's default watched namespace is
	// consumer-neutral; this recipe's charts release into stackrox,
	// so the scope follows them explicitly.
	var routeShim struct {
		RouteShim yaml.Node `yaml:"route-shim"`
	}
	if err := yaml.Unmarshal([]byte(fmt.Sprintf("route-shim:\n  watchedNamespaces: [%s]\n", stackroxNamespace)), &routeShim); err != nil {
		return nil, err
	}
	cfg.Layers["route-shim"] = routeShim.RouteShim
	if compliance {
		// The scc-admission layer's watched namespaces, scoped for the
		// Compliance Operator integration: the layer's documented
		// default list (the neutral probe namespace and the service-ca
		// operand's, whose pods need a UID injected to run) plus the
		// operator's own namespace, where the scanner pods need the
		// same injection. An override replaces the whole list, so the
		// defaults are spelled out here, not extended. The setting is
		// prefix-wide: kind-ocp applies one layer configuration to
		// every cluster, and the extra namespace is inert on the
		// Central cluster, where nothing creates it.
		var scc struct {
			SCC yaml.Node `yaml:"scc-admission"`
		}
		if err := yaml.Unmarshal([]byte(fmt.Sprintf("scc-admission:\n  watchedNamespaces: [scc-probe, %s, %s]\n", serviceCAOperandNamespace, complianceOperatorNamespace)), &scc); err != nil {
			return nil, err
		}
		cfg.Layers["scc-admission"] = scc.SCC
	}
	return cfg, nil
}

// serviceCAOperandNamespace and complianceOperatorNamespace are the
// namespaces the scc-admission layer's documented default and the
// Compliance Operator's install convention name. The example reaches
// no layer code (package main by design), so the names are spelled
// here like the stackrox names are.
const (
	serviceCAOperandNamespace   = "openshift-service-ca"
	complianceOperatorNamespace = "openshift-compliance"
)

// ensureClusters creates or reuses the prefix's clusters through the
// kind-ocp façade and returns the records plus each cluster's
// kubeconfig path. Reuse is the façade's own reconcile.
func ensureClusters(ctx context.Context, cfg *config.Config, log *slog.Logger) ([]kindocp.Record, map[string]string, error) {
	client, err := kindocp.New(kindocp.Options{Config: cfg, Log: log})
	if err != nil {
		return nil, nil, fmt.Errorf("building the kind-ocp client: %w", err)
	}
	records, err := client.Create(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("creating the clusters (they are kept for debugging; kind-ocp delete cleans up): %w", err)
	}
	kubeconfigs := make(map[string]string, len(records))
	for _, rec := range records {
		path, err := client.Kubeconfig(ctx, rec.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("resolving the kubeconfig for %s: %w", rec.Name, err)
		}
		kubeconfigs[rec.Name] = path
	}
	return records, kubeconfigs, nil
}

// openWorkDir prepares the example's private work directory, where the
// chart archives are extracted and the secret values files are
// written. It sits beside kind-ocp's state root, and deliberately
// neither inside it (`kind-ocp delete` removes that tree, credentials
// included) nor under the system temporary directory (a predictable
// path there has substitutable parents, and tmp reaping would
// invalidate the reused admin password).
//
// The two trees cannot overlap, and no comparison enforces that — the
// construction does. The state root is resolved first, and the
// workspace is derived from it: the resolved state base's own sibling,
// holding one per-prefix directory, entered through the same walk the
// state store uses (fscheck.WalkDirNames) with alias following
// disabled, so a symlink at the workspace base or leaf is refused
// outright. That closes the case-insensitive hole a spelling check
// cannot: on macOS volumes, `State` and `state` are one directory
// while remaining two strings, so an alias at the workspace base
// naming the state root in the other case pointed the credentials
// into the tree `kind-ocp delete` removes.
func openWorkDir(cfg *config.Config) (string, error) {
	stateBase, err := fscheck.ResolveDir(cfg.StateRoot)
	if err != nil {
		return "", fmt.Errorf("resolving the kind-ocp state root %s: %w", cfg.StateRoot, err)
	}
	anchorNames := fscheck.PathNames(filepath.Dir(stateBase))
	names := append(anchorNames, workDirBaseName(stateBase), cfg.Prefix)
	resolved, err := fscheck.WalkDirNames(names, len(anchorNames), fscheck.WalkOptions{Create: true})
	if err != nil {
		return "", fmt.Errorf("preparing the work directory beside the state root %s: %w", stateBase, err)
	}
	return resolved, nil
}

// workDirSuffix names the workspace beside the state root: the state
// base's own name with this suffix.
const workDirSuffix = "-stackrox-example"

// workDirBaseName names the work directory's base for a state base.
// This is the one derivation of the workspace's name — openWorkDir's
// creating walk and the startup override check (workspaceBase) both
// name the workspace through it, so the tree the check refuses and
// the tree the run rewrites are the same tree.
func workDirBaseName(stateBase string) string {
	return filepath.Base(stateBase) + workDirSuffix
}

// stateBaseCandidate names the state base without requiring or
// creating anything: the resolved state base when it exists, its
// absolute spelling when it does not. Callers compare by directory
// identity (os.Stat + os.SameFile), which follows alias spellings on
// both sides.
func stateBaseCandidate(stateRoot string) string {
	if base, err := fscheck.ResolveDir(stateRoot); err == nil {
		return base
	}
	base, _ := filepath.Abs(stateRoot)
	return base
}

// workspaceBase names the work directory's base for a state root — the
// tree the run rewrites — without requiring or creating anything. The
// startup override check compares against it by directory identity.
func workspaceBase(stateRoot string) string {
	base := stateBaseCandidate(stateRoot)
	return filepath.Join(filepath.Dir(base), workDirBaseName(base))
}

// stateTreePath names this run's per-prefix kind-ocp state directory —
// <state root>/<prefix>, the tree the façade opens and the run
// rewrites, which `kind-ocp delete` removes outright — without
// requiring or creating anything.
func stateTreePath(stateRoot, prefix string) string {
	return filepath.Join(stateBaseCandidate(stateRoot), prefix)
}

// refuseValuesOverrideInTree refuses a values override inside one tree
// the run rewrites. Containment is by directory identity, never by a
// string prefix: on a case-insensitive volume (macOS, a supported
// platform) two spellings that differ by case are one directory while
// remaining two strings — exactly the shape a prefix comparison would
// pass. A tree that does not exist matches nothing: no file can be
// inside it.
func refuseValuesOverrideInTree(path, tree, what string) error {
	treeInfo, err := os.Stat(tree)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("checking %s %s: %w", what, tree, err)
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if fi, err := os.Stat(dir); err == nil && os.SameFile(fi, treeInfo) {
			return fmt.Errorf(
				"the values file %s is inside %s %s, which the run rewrites — the run would overwrite it; keep values files outside it",
				path, what, tree)
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

// restConfigFor loads a kubeconfig the way an outside consumer does:
// the explicit path, no ambient context merging.
func restConfigFor(kubeconfigPath string) (*rest.Config, error) {
	loadingRules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfigPath}
	restConfig, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("loading kubeconfig %s: %w", kubeconfigPath, err)
	}
	return restConfig, nil
}

func clientsetFor(kubeconfigPath string) (kubernetes.Interface, *rest.Config, error) {
	restConfig, err := restConfigFor(kubeconfigPath)
	if err != nil {
		return nil, nil, err
	}
	cs, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("building a client for %s: %w", kubeconfigPath, err)
	}
	return cs, restConfig, nil
}

// The chart-mandated names of the objects the example reads back (not
// choices of this example).
const (
	stackroxNamespace   = "stackrox"
	centralServiceName  = "central"
	centralExposureName = "central-loadbalancer"
	centralPodLabel     = "app=central"
	centralPodPort      = 8443

	// centralTLSSecretName is the secret the chart's pre-install hook
	// writes: Central's serving certificate, its key, and the CA that
	// signed them (ca.pem), read through the authenticated Kubernetes
	// API to verify the port-forwarded Central.
	centralTLSSecretName = "central-tls"

	// centralTLSCAKey is the CA entry inside the central-tls secret.
	centralTLSCAKey = "ca.pem"

	// centralTLSServerName is the DNS name the chart's generated
	// serving certificate carries. The client dials the forwarded
	// loopback address but verifies the certificate against this name,
	// so a certificate without Central's identity does not pass.
	centralTLSServerName = "central.stackrox.svc"
)

// centralCAPEM returns the CA that roots Central's serving certificate,
// read through the authenticated Kubernetes API from the secret the
// chart's install hook wrote, so the trust in Central's identity is
// anchored where the cluster's own authentication already is, not in
// the tunnel.
func centralCAPEM(ctx context.Context, cs kubernetes.Interface) ([]byte, error) {
	secret, err := cs.CoreV1().Secrets(stackroxNamespace).Get(ctx, centralTLSSecretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading secret %s/%s (the chart's install hook writes it; was Central deployed with the central-services chart?): %w",
			stackroxNamespace, centralTLSSecretName, err)
	}
	caPEM := secret.Data[centralTLSCAKey]
	if len(caPEM) == 0 {
		return nil, fmt.Errorf("secret %s/%s carries no %q entry", stackroxNamespace, centralTLSSecretName, centralTLSCAKey)
	}
	return caPEM, nil
}

// centralEndpoint resolves the address Sensors use to reach Central:
// the central cluster's control-plane node address on the shared kind
// network (every cluster in the prefix attaches to it) plus the
// NodePort of the chart's exposure service.
func centralEndpoint(ctx context.Context, cs kubernetes.Interface) (string, error) {
	addr, err := controlPlaneNodeAddress(ctx, cs)
	if err != nil {
		return "", err
	}
	nodePort, err := centralNodePort(ctx, cs)
	if err != nil {
		return "", err
	}
	if addr.Is4() {
		return fmt.Sprintf("https://%s:%d", addr, nodePort), nil
	}
	return fmt.Sprintf("https://[%s]:%d", addr, nodePort), nil
}

// controlPlaneNodeAddress returns the control-plane node's internal
// address on the kind network. kind-ocp clusters are single-node, so
// exactly one is expected; more than one is not an error (any node's
// address serves the NodePort). IPv4 is preferred so the composed URL
// needs no bracket formatting.
func controlPlaneNodeAddress(ctx context.Context, cs kubernetes.Interface) (netip.Addr, error) {
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "node-role.kubernetes.io/control-plane"})
	if err != nil {
		return netip.Addr{}, fmt.Errorf("listing control-plane nodes: %w", err)
	}
	var v6 netip.Addr
	for _, node := range nodes.Items {
		for _, addr := range node.Status.Addresses {
			if addr.Type != corev1.NodeInternalIP || addr.Address == "" {
				continue
			}
			parsed, err := netip.ParseAddr(addr.Address)
			if err != nil {
				continue
			}
			if parsed.Is4() {
				return parsed, nil
			}
			v6 = parsed
		}
	}
	if v6.IsValid() {
		return v6, nil
	}
	return netip.Addr{}, errors.New("no control-plane node reports an internal address")
}

// centralNodePort reads the NodePort the chart's exposure service
// allocated. The port is not pinned — Kubernetes picks one, and
// reading it back is what makes the recipe re-runnable.
func centralNodePort(ctx context.Context, cs kubernetes.Interface) (int32, error) {
	svc, err := cs.CoreV1().Services(stackroxNamespace).Get(ctx, centralExposureName, metav1.GetOptions{})
	if err != nil {
		return 0, fmt.Errorf("reading service %s/%s (was Central deployed with central.exposure.nodePort.enabled?): %w",
			stackroxNamespace, centralExposureName, err)
	}
	for _, port := range svc.Spec.Ports {
		if port.Port == 443 {
			if port.NodePort == 0 {
				return 0, fmt.Errorf("service %s/%s exposes port 443 without a NodePort", stackroxNamespace, centralExposureName)
			}
			return port.NodePort, nil
		}
	}
	return 0, fmt.Errorf("service %s/%s has no port 443", stackroxNamespace, centralExposureName)
}

// centralPodName finds the running Central pod for the port-forward:
// the forward targets a pod, not the service.
func centralPodName(ctx context.Context, cs kubernetes.Interface) (string, error) {
	pods, err := cs.CoreV1().Pods(stackroxNamespace).List(ctx, metav1.ListOptions{LabelSelector: centralPodLabel})
	if err != nil {
		return "", fmt.Errorf("listing Central pods: %w", err)
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodRunning {
			return pod.Name, nil
		}
	}
	return "", errors.New("no running Central pod found")
}

// apiServerURL normalizes a kubeconfig's server URL for building
// subresource paths.
func apiServerURL(restConfig *rest.Config) (*url.URL, error) {
	u, err := url.Parse(restConfig.Host)
	if err != nil {
		return nil, fmt.Errorf("parsing the API server URL %q: %w", restConfig.Host, err)
	}
	return u, nil
}
