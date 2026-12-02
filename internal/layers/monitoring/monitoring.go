// Package monitoring implements the monitoring layer: the
// monitoring.coreos.com/v1 API surface and a real-enough Prometheus
// stack behind it, so a consumer that deploys in OpenShift mode can
// run — the StackRox charts with env.openshift true or unset
// auto-detect the served config.openshift.io/v1 and then apply
// ServiceMonitors and PrometheusRules, which without this layer are
// rejected ("no matches for kind monitoring.coreos.com/v1").
//
// The prometheus operator installs through OLM from the layer's own
// committed catalog (the Strimzi/CO pattern): the pinned
// operatorhub.io bundle's manifests, committed with every floating
// image reference closed to an immutable digest, assembled into a
// file-based catalog served by the pinned opm image, and installed
// with a CatalogSource, OperatorGroup, and Subscription — the CRDs
// riding the CSV the way OLM installs them on a real cluster. One
// kind-scale Prometheus instance in openshift-monitoring — where the
// charts land their ServiceMonitors and PrometheusRules — selects
// every ServiceMonitor and PrometheusRule in every namespace. The
// proof is the layer's own: a tiny exporter it builds from embedded
// source (digest-pinned builder, content-hashed tag), a ServiceMonitor
// and PrometheusRule shaped like the charts' OpenShift mode, and live
// assertions through the Prometheus HTTP API behind the apiserver's
// service proxy: the target scraped and up, the exporter's gauge
// delivered, the rule group loaded, the recording rule evaluated.
//
// It is not cluster-monitoring, and the layer records that honestly:
// no openshift.io/cluster-monitoring selector policy, no Alertmanager,
// no telemetry stack, no user-workload monitoring split, and the proof
// endpoint scrapes plain HTTP where the charts' carry service-ca TLS
// (certificate machinery that exists only in cluster-monitoring). What
// is proven: the CRDs the charts apply exist and accept their objects,
// a ServiceMonitor of the charts' shape is selected and scraped, and a
// PrometheusRule of the charts' shape is loaded and evaluated.
//
// The layer registers after olm (it installs through OLM). It has no
// settings: everything it applies is pinned content or fixed identity,
// and no grounded consumer need has appeared for a knob. A
// layers.monitoring config section with any key is therefore a
// validation error, like any unknown key.
package monitoring

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/catalog"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/guzalv/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "monitoring"

// Wait budgets: fixed constants, not settings.
const (
	// preflightTimeout bounds the pre-apply cluster reads — the
	// discovery check and the three pre-apply gates' reads: a cluster
	// without the olm layer must fail here in seconds, not at a
	// wait's timeout, and a stalled apiserver must not stall the run
	// past the same budget.
	preflightTimeout = 2 * time.Minute

	// waitTimeout bounds each of the cluster waits — the catalog
	// server, the CSV resolution, the CSV phase, the operator
	// rollout, the Prometheus instance, and the scrape proof. Every
	// wait derives its own fresh deadline from this one budget, so no
	// wait can inherit a spent one. The budget carries headroom for
	// cold image pulls on CI runners (the operator, the reloader, and
	// the Prometheus operand are pulled from quay.io on a fresh
	// daemon).
	waitTimeout = 10 * time.Minute

	// verifyReadTimeout bounds each of Verify's reads.
	verifyReadTimeout = 2 * time.Minute
)

// budgets carries the install's wait bound, so the unit tests can
// drive the install against a fake apiserver with a budget the test
// can out-live: wait bounds each cluster wait through a fresh
// deadline per wait.
type budgets struct {
	wait time.Duration
}

func defaultBudgets() budgets {
	return budgets{wait: waitTimeout}
}

// Layer installs the monitoring stack. It is stateless; construct
// once.
type Layer struct{}

// Name returns "monitoring".
func (Layer) Name() string { return Name }

// Apply assembles the committed catalog, builds and loads the proof
// exporter image (digest-pinned builder, content-hashed tag), then
// converges the cluster: the pre-apply gates on a reused cluster, the
// catalog server and the OLM install with their bounded waits, the
// proof objects, and the live scrape proof. Re-running converges:
// identical applies are no-ops, and a pin bump is delete-and-recreate
// by design (the binding gate refuses a delivery this run cannot
// verifiably bind).
func (l Layer) Apply(ctx context.Context, env layers.Env) error {
	if err := decodeSettings(env); err != nil {
		return err
	}
	if env.BuildImage == nil {
		return errors.New("no image-building service: this embedding cannot build images (kindocp binds one for create; Verify environments never do)")
	}
	if env.LoadImage == nil {
		return errors.New("no image-loading service: this embedding cannot load images into the cluster (kindocp binds one for create; Verify environments never do)")
	}

	// The local inputs assemble and validate before the cluster is
	// touched: a run that fails on bad local content must not leave a
	// half-staged catalog behind. One assembly serves the whole
	// install — the stream the server delivers, the CSV identity the
	// resolution wait requires, and the Deployment names and runtime
	// inputs the rollout wait polls — so the delivery and the waits
	// cannot drift apart.
	assembled, err := catalog.Assemble()
	if err != nil {
		return fmt.Errorf("assembling the monitoring catalog: %w", err)
	}
	if len(assembled.CSV.Deployments) == 0 {
		return fmt.Errorf("the pinned CSV %s declares no deployments — the operator would install nothing and no rollout could ever complete", assembled.CSV.Name)
	}

	// One kubeconfig load builds the one client set the whole install
	// uses: every request resolves exactly the cluster that load
	// resolved, and the shared transport refuses redirects — the
	// proof's proxy reads included, a request whose answer must not
	// be followed to a target it did not choose.
	cfg, err := kube.RESTConfig(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("loading the kubeconfig: %w", err)
	}
	client, err := kube.NewNoRedirectClientFromConfig(cfg)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}

	// Preflight: a cluster without the olm layer fails here, in
	// seconds with the reason, not at the CSV wait's timeout.
	if err := preflight(ctx, client); err != nil {
		return err
	}

	// The three pre-apply gates, in the order their findings nest: a
	// retained CatalogSource image would delete the delivery the
	// binding gate reads, and a retained Subscription config is the
	// one field that bypasses every pin the waits check. A refusal
	// applies nothing at all — and nothing has been applied yet.
	if err := applyGates(ctx, client, assembled); err != nil {
		return err
	}

	// The proof exporter image, built and loaded before anything is
	// applied to the cluster: the build goes through the env's
	// image-building service, and which container runtime turns the
	// context into an image is the provider's business, never the
	// layer's.
	ref := imageRef()
	dir, err := materializeContext()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	started := time.Now()
	env.Log.Info("building the monitoring proof exporter image", "ref", ref, "builder", monitoringpins.BuilderImage)
	if err := env.BuildImage(ctx, ref, dir); err != nil {
		return fmt.Errorf("building the monitoring proof exporter image: %w", err)
	}
	env.Log.Info("built the monitoring proof exporter image", "ref", ref, "elapsed", time.Since(started).Round(time.Millisecond))
	if err := env.LoadImage(ctx, ref); err != nil {
		return fmt.Errorf("loading the monitoring proof exporter image into cluster %s: %w", env.ClusterName, err)
	}

	return l.install(ctx, env, client, assembled, ref, defaultBudgets())
}

// preflight refuses a cluster without the olm layer in seconds, not
// at a wait's timeout.
func preflight(ctx context.Context, client *kube.Client) error {
	preflightCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	served, err := kube.GroupVersionServed(preflightCtx, client.Discovery, operatorsAPI)
	cancel()
	if err != nil {
		return fmt.Errorf("checking for OLM: %w", err)
	}
	if !served {
		return fmt.Errorf("API %s is not served: the monitoring layer installs through OLM — was the olm layer applied? (run create with the full profile first)", operatorsAPI)
	}
	return nil
}

// applyGates runs the three pre-apply gates, in the order their
// findings nest: a retained CatalogSource image would delete the
// delivery the binding gate reads, and a retained Subscription config
// is the one field that bypasses every pin the waits check. A refusal
// applies nothing at all.
func applyGates(ctx context.Context, client *kube.Client, assembled *catalog.Assembled) error {
	gateCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	imageErr := refuseRetainedCatalogSourceImage(gateCtx, client.Dynamic)
	cancel()
	if imageErr != nil {
		return imageErr
	}
	gateCtx, cancel = context.WithTimeout(ctx, preflightTimeout)
	bindingErr := verifyCatalogBinding(gateCtx, client, assembled)
	cancel()
	if bindingErr != nil {
		return bindingErr
	}
	gateCtx, cancel = context.WithTimeout(ctx, preflightTimeout)
	configErr := refuseRetainedSubscriptionConfig(gateCtx, client.Dynamic)
	cancel()
	return configErr
}

// install is the cluster side of Apply after the gates: the catalog
// server, the OLM install, the proof objects, and the live proof.
// Separate so the unit tests can drive it against a fake apiserver
// without Docker (the image build and load are the only parts of
// Apply that touch the host).
func (l Layer) install(ctx context.Context, env layers.Env, client *kube.Client, assembled *catalog.Assembled, exporterImage string, b budgets) error {
	manager := kube.LayerFieldManager(Name)

	// The namespaces before anything that lives in them: the olm
	// namespace is a converge on clusters the layers built, the other
	// two are this layer's creates — either way the applies that
	// follow keep their failure modes in the waits, not in a
	// REST-mapping error.
	if err := client.Apply(ctx, manager, namespaceObjects()); err != nil {
		return fmt.Errorf("applying the monitoring layer's namespaces: %w", err)
	}

	// The catalog before the install that resolves against it: a
	// catalog opm refuses to load, or an image the node cannot pull,
	// fails at the wait below with the pod's own state as the reason.
	env.Log.Info("staging the monitoring layer's catalog", "server", catalogServerName, "namespace", catalogNamespace)
	if err := client.Apply(ctx, manager, catalogObjects(assembled)); err != nil {
		return fmt.Errorf("applying the monitoring layer's catalog server: %w", err)
	}
	if err := waitForCatalogServer(ctx, client.Clientset, b.wait); err != nil {
		return err
	}

	env.Log.Info("installing the prometheus operator through OLM", "catalog", catalogAddress(), "namespace", proofNamespace)
	if err := client.Apply(ctx, manager, installObjects()); err != nil {
		return fmt.Errorf("applying the prometheus operator install objects: %w", err)
	}
	csv, err := waitForResolvedCSV(ctx, client.Dynamic, assembled.CSV.Name, b.wait)
	if err != nil {
		return err
	}
	if err := waitForCSVSucceeded(ctx, client.Dynamic, csv, b.wait); err != nil {
		return err
	}
	for _, deployment := range assembled.CSV.Deployments {
		if err := waitForOperatorDeployment(ctx, client.Clientset, deployment, assembled.CSV.Name, b.wait); err != nil {
			return fmt.Errorf("the prometheus operator's Deployment %s did not roll out with the committed CSV's runtime inputs: %w", deployment.Name, err)
		}
	}
	env.Log.Info("the prometheus operator is running", "csv", csv)

	// The proof objects and the instance, then the live proof. The
	// exporter Deployment carries the local image reference; the
	// ServiceMonitor and PrometheusRule are the charts' OpenShift-mode
	// shapes; the Prometheus instance is kind-scale and
	// digest-pinned.
	env.Log.Info("applying the monitoring proof objects", "prometheus", prometheusName, "namespace", proofNamespace)
	if err := client.Apply(ctx, manager, proofObjects(exporterImage)); err != nil {
		return fmt.Errorf("applying the monitoring layer's proof objects: %w", err)
	}
	if err := waitForPrometheusAvailable(ctx, client.Dynamic, b.wait); err != nil {
		return err
	}
	if err := waitForScrapeProof(ctx, client.Clientset, b.wait); err != nil {
		return err
	}
	env.Log.Info("the monitoring proof passed: the exporter is scraped, the rule group is loaded and evaluated")
	return nil
}

// Verify checks the layer's postconditions and mutates nothing: a
// live catalog delivery bound to the bytes this binary assembles
// (the server pod present with its named pinned container and the
// content identity, the ConfigMap immutable and matching, no
// retained CatalogSource image or Subscription config), the CSV
// Succeeded, the operator Deployment Available with the committed
// CSV's runtime inputs, the stored scrape RBAC exactly the layer's
// shape, the Prometheus instance present with the pinned image, and —
// the live proof — the exporter scraped and the rule group loaded and
// evaluated through the Prometheus HTTP API.
func (l Layer) Verify(ctx context.Context, env layers.Env) error {
	if err := decodeSettings(env); err != nil {
		return err
	}
	assembled, err := catalog.Assemble()
	if err != nil {
		return fmt.Errorf("assembling the monitoring catalog: %w", err)
	}
	// Same one-load rule as Apply, with the same redirect-refusing
	// transport.
	cfg, err := kube.RESTConfig(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("loading the kubeconfig: %w", err)
	}
	client, err := kube.NewNoRedirectClientFromConfig(cfg)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	return l.verifyCluster(ctx, client, assembled)
}

// verifyCluster is the cluster side of Verify after the client
// construction, separate for the same reason install is: the unit
// tests drive it against a fake apiserver (the kubeconfig load
// refuses a non-private file), so every Verify refusal is a
// regression through the Verify path itself.
func (l Layer) verifyCluster(ctx context.Context, client *kube.Client, assembled *catalog.Assembled) error {
	var problems []string
	readCtx, cancel := context.WithTimeout(ctx, verifyReadTimeout)

	// The delivery: a live, pinned catalog server bound to the bytes
	// this binary assembles. The pre-apply gate reads absence
	// permissively because it is about to stage what is missing;
	// Verify stages nothing, so the requirements are absolute.
	problems = append(problems, catalogDeliveryProblems(readCtx, client, assembled)...)

	// The two retained-field refusals the pre-apply gates take, as
	// Verify findings: a field another manager left on the live
	// objects survives every re-apply, so a PASS must not report a
	// cluster whose CatalogSource would make OLM run an unpinned
	// registry pod or whose Subscription would inject operator inputs
	// the committed catalog never vouched for.
	if err := refuseRetainedCatalogSourceImage(readCtx, client.Dynamic); err != nil {
		problems = append(problems, err.Error())
	}
	if err := refuseRetainedSubscriptionConfig(readCtx, client.Dynamic); err != nil {
		problems = append(problems, err.Error())
	}

	// The CSV.
	csv, err := client.Dynamic.Resource(csvGVR).Namespace(proofNamespace).Get(readCtx, assembled.CSV.Name, metav1.GetOptions{})
	if err != nil {
		problems = append(problems, fmt.Sprintf("reading the %s CSV: %v (was the %s layer applied?)", assembled.CSV.Name, err, Name))
	} else if phase, _, perr := unstructured.NestedString(csv.Object, "status", "phase"); perr != nil {
		problems = append(problems, fmt.Sprintf("reading the %s CSV's status.phase: %v", assembled.CSV.Name, perr))
	} else if phase != "Succeeded" {
		problems = append(problems, fmt.Sprintf("the %s CSV is phase %s, want Succeeded", assembled.CSV.Name, phase))
	}

	// The operator Deployment: Available, and running exactly the
	// committed CSV's runtime inputs.
	for _, deployment := range assembled.CSV.Deployments {
		d, err := client.Clientset.AppsV1().Deployments(proofNamespace).Get(readCtx, deployment.Name, metav1.GetOptions{})
		if err != nil {
			problems = append(problems, fmt.Sprintf("reading the %s Deployment: %v (was the %s layer applied?)", deployment.Name, err, Name))
			continue
		}
		if available, why := kube.DeploymentAvailable(d); !available {
			problems = append(problems, fmt.Sprintf("the %s/%s Deployment is not Available: %s", proofNamespace, deployment.Name, why))
			continue
		}
		expected := servedRuntimeInputs(&deployment.Spec.Template.Spec, assembled.CSV.Name)
		if why := podInputsDifference(&expected, &d.Spec.Template.Spec); why != "" {
			problems = append(problems, fmt.Sprintf("the %s Deployment did not roll out with the committed CSV's runtime inputs: %s%s", deployment.Name, why, injectedInputRemedy))
		}
	}

	// The stored scrape RBAC: the Role and RoleBinding are the
	// Prometheus pods' reach into the workload namespace, so an extra
	// verb or a re-bound Role is drift even though the proof still
	// passes.
	problems = append(problems, rbacDriftProblems(readCtx, client.Clientset)...)

	// The proof exporter Deployment: the locally derived image
	// reference, exactly (the reference this binary's embedded source
	// and builder pin derive — a drifted reference is refused, not
	// probed beside).
	exporter, err := client.Clientset.AppsV1().Deployments(exporterNamespace).Get(readCtx, exporterName, metav1.GetOptions{})
	if err != nil {
		problems = append(problems, fmt.Sprintf("reading the %s/%s Deployment: %v (was the %s layer applied?)", exporterNamespace, exporterName, err, Name))
	} else if available, why := kube.DeploymentAvailable(exporter); !available {
		problems = append(problems, fmt.Sprintf("the %s/%s Deployment is not Available: %s", exporterNamespace, exporterName, why))
	} else if image := exporterContainerImage(exporter); image != imageRef() {
		problems = append(problems, fmt.Sprintf("the exporter image is %q, want exactly the locally built %q — the reference this binary's embedded exporter source and builder pin derive", image, imageRef()))
	}

	// The Prometheus instance: present, with the pinned image.
	prom, err := client.Dynamic.Resource(prometheusGVR).Namespace(proofNamespace).Get(readCtx, prometheusName, metav1.GetOptions{})
	if err != nil {
		problems = append(problems, fmt.Sprintf("reading the %s Prometheus: %v (was the %s layer applied?)", prometheusName, err, Name))
	} else if image, _, ierr := unstructured.NestedString(prom.Object, "spec", "image"); ierr != nil {
		problems = append(problems, fmt.Sprintf("reading the %s Prometheus's spec.image: %v", prometheusName, ierr))
	} else if image != monitoringpins.PrometheusImage {
		problems = append(problems, fmt.Sprintf("the %s Prometheus's spec.image is %q, want the pinned %q", prometheusName, image, monitoringpins.PrometheusImage))
	}

	cancel()
	if len(problems) > 0 {
		return fmt.Errorf("%d monitoring check(s) failed: %s (was the %s layer applied?)", len(problems), strings.Join(problems, "; "), Name)
	}

	// The live proof: read-only, through the Prometheus HTTP API, on
	// a converged cluster — the same four conditions Apply proved,
	// bounded like every other Verify read (a cluster whose scrape
	// needs longer than that to re-converge fails naming the
	// condition, and a re-run passes).
	proofCtx, proofCancel := context.WithTimeout(ctx, verifyReadTimeout)
	defer proofCancel()
	return waitForScrapeProof(proofCtx, client.Clientset, verifyReadTimeout)
}

// decodeSettings resolves the layer's configuration. The layer has
// none: everything it applies is pinned content or fixed identity, so
// any key under layers.monitoring is a validation error naming the
// mistake instead of a silently ignored knob.
func decodeSettings(env layers.Env) error {
	var s struct{}
	return env.DecodeSettings(Name, &s)
}
