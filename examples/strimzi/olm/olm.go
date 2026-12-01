// Package olm installs the Strimzi operator on one kind-ocp cluster
// through OLM, from the example's own committed catalog: it stages the
// catalog server in the olm namespace (OLM's global catalog namespace,
// the only one besides the Subscription's own that OLM resolves
// against), applies the CatalogSource, OperatorGroup, and Subscription,
// and waits for the Subscription to resolve exactly the CSV the
// committed catalog publishes, for that ClusterServiceVersion to
// succeed, and for its Deployment to roll out.
//
// A reused cluster passes three pre-apply gates before anything is
// applied. The first reads the live CatalogSource and refuses a
// retained spec.image: the example's CatalogSource renders no image
// (it serves committed bytes through its own pod and points
// spec.address at it), and a server-side apply keeps whatever image
// another manager left — an image the pinned OLM would run its own
// registry pod from, unpinned by this repo, while deleting catalog
// pods by the label the example's serving pod carries. The second is
// the binding gate: the catalog ConfigMap is immutable and the server
// pod's immutable spec carries the stream's SHA-256, so a catalog
// delivery this run cannot verifiably bind to the bytes it assembled —
// a pin bump, a same-version respin that keeps every name the waits
// check, a delivery staged by an older shape, or a surviving install
// whose catalog is gone — is refused with the delete-and-recreate
// remedy instead of reported as converged. The third refuses a live
// Subscription carrying a spec.config the Subscription this example
// renders does not: OLM injects a Subscription config into the
// operator Deployment, replacing the CSV's env values by name (the
// Strimzi image maps are such values) and injecting envFrom sources,
// volumes, and volume mounts beside them, so the retained field is
// the one bypass of every pin the waits check. The rollout wait then
// proves the operator Deployment's effective runtime inputs — every
// container's image, env, envFrom, and volume mounts, and the pod
// spec's volumes — against the committed CSV's declaration, so a
// Deployment still carrying an injection whose spec.config was
// removed — OLM re-renders it away on its next CSV reconcile — cannot
// pass as a converged rollout.
//
// The catalog server carries the CO proof's gotchas whole
// (internal/verify/compliance, PLAN §10): the ConfigMap subPath-mounted
// as a single file inside an otherwise-empty served directory (a whole
// ConfigMap volume's kubelet-managed layout reads as duplicate content
// to opm's walker), the olm.catalogSource pod label against OLM's
// default-deny ingress policy for the olm namespace, and the gRPC
// health probe as the readiness the install waits on. The example's
// catalog is self-assembled — its single channel entry names exactly
// the CSV it embeds — so the resolution wait is tied to that CSV's
// name, with none of the CO proof's channel-head fallback: a
// currentCSV naming any other CSV (a leftover install from another
// bundle on a reused cluster, or an assembly defect) fails the wait
// naming both names, never installing something adjacent.
//
// Every wait is bounded by a fixed budget; a failure names the phase it
// died in and leaves the cluster exactly as it is (kind-ocp delete
// cleans up).
package olm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/guzalv/kind-ocp/examples/strimzi/catalog"
	"github.com/guzalv/kind-ocp/internal/kube"
)

// The names of everything the install owns. Fixed, not options: they
// are the install's identity inside one cluster.
const (
	// OperatorNamespace is where the operator's OperatorGroup,
	// Subscription, and CSV live, and where the example's Kafka
	// workloads land (OwnNamespace mode: the operator watches what it
	// installs beside). Exported because the recipe's summary and its
	// Kafka workloads name it.
	OperatorNamespace = "strimzi"

	// catalogNamespace is OLM's global catalog namespace; the layers'
	// olm layer creates it, and the apply here is a converge.
	catalogNamespace = "olm"

	catalogServerName = "strimzi-kafka-operator-catalog"

	// catalogSourceName names the CatalogSource and the pod label that
	// admits it through OLM's ingress policy; it is the catalog's
	// published package name, so the two cannot drift.
	catalogSourceName = catalog.Package

	operatorGroupName = "strimzi-operators"
	subscriptionName  = "strimzi-kafka-operator-sub"
)

// operatorsAPI is the API group/version the OLM objects live in; the
// preflight asks for it, so a cluster without the olm layer fails in
// seconds instead of at the CSV wait's timeout.
const operatorsAPI = "operators.coreos.com/v1alpha1"

// Wait budgets. Fixed constants, not options: bounded waits (AC-3.1),
// with headroom for cold image pulls on CI runners. The unit tests
// drive the install through the budgets struct below instead.
const (
	// preflightTimeout bounds the pre-apply cluster reads — the
	// discovery check and the three pre-apply gates' reads:
	// a cluster without the olm layer must fail here in seconds, not
	// at a wait's timeout, and a stalled apiserver must not stall the
	// run past the same budget.
	preflightTimeout = 2 * time.Minute

	// waitTimeout bounds each of the four cluster waits — the catalog
	// server, the CSV resolution, the CSV phase, and the rollout. Every
	// wait derives its own fresh deadline from this one budget, so no
	// wait can inherit a spent one.
	waitTimeout = 10 * time.Minute
)

// budgets carries the install's wait bounds, so the unit tests can
// drive the install against a fake apiserver with budgets the test
// can out-live: preflight bounds the pre-apply cluster reads (the
// discovery check and the pre-apply gates), wait bounds each cluster
// wait through a fresh deadline per wait.
type budgets struct {
	preflight time.Duration
	wait      time.Duration
}

func defaultBudgets() budgets {
	return budgets{preflight: preflightTimeout, wait: waitTimeout}
}

// Options configures one install run.
type Options struct {
	// KubeconfigPath is the cluster-admin kubeconfig of the cluster to
	// install on. Required.
	KubeconfigPath string

	// Log receives the install's progress lines. Nil means slog.Default.
	Log *slog.Logger
}

// Install installs the Strimzi operator on the cluster behind
// opts.KubeconfigPath through OLM and waits until it runs: the
// Subscription resolved exactly the CSV the committed catalog
// publishes, that CSV Succeeded, and every Deployment it declares
// rolled out. The operator and its objects stay on the cluster; the
// caller owns the cluster's lifecycle around it. Re-running is a
// converge: the applies are server-side applies of the same content
// under the same field manager, and the waits are already satisfied.
func Install(ctx context.Context, opts Options) error {
	return install(ctx, opts, defaultBudgets())
}

func install(ctx context.Context, opts Options, b budgets) error {
	if opts.KubeconfigPath == "" {
		return errors.New("strimzi install: KubeconfigPath is required")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	// The local inputs assemble and validate before the cluster is
	// touched: a run that fails on bad local content must not leave a
	// half-staged catalog behind. One assembly serves the whole
	// install — the stream the server delivers, the CSV identity the
	// resolution wait requires, and the Deployment names the rollout
	// wait polls — so the delivery and the waits cannot drift apart.
	assembled, err := catalog.Assemble()
	if err != nil {
		return fmt.Errorf("assembling the example's catalog: %w", err)
	}
	if err := checkDeployments(assembled.CSV); err != nil {
		return err
	}

	// One kubeconfig load builds the one client set the whole install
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

	// Preflight: a cluster without the olm layer fails here, in
	// seconds with the reason, not at the CSV wait's timeout.
	preflightCtx, cancel := context.WithTimeout(ctx, b.preflight)
	served, err := kube.GroupVersionServed(preflightCtx, client.Discovery, operatorsAPI)
	cancel()
	if err != nil {
		return fmt.Errorf("checking for OLM: %w", err)
	}
	if !served {
		return fmt.Errorf("API %s is not served: the Strimzi example installs through OLM — was the olm layer applied? (run create with the full profile first)", operatorsAPI)
	}

	// The CatalogSource-image gate, first of the pre-apply gates: a
	// live CatalogSource carrying a spec.image this run's render does
	// not carry keeps the field through every re-apply, and the harm
	// it does — OLM deleting the example's catalog server to run its
	// own unpinned registry pod — is exactly what the delivery gates
	// below would otherwise report as their own finding. A refusal
	// applies nothing at all.
	imageCtx, cancel := context.WithTimeout(ctx, b.preflight)
	imageErr := refuseRetainedCatalogSourceImage(imageCtx, client.Dynamic)
	cancel()
	if imageErr != nil {
		return imageErr
	}

	// The binding gate, before anything is applied: a reused catalog
	// delivery must be verifiably bound to the bytes this run
	// assembled, and a delivery that is gone entirely must have no
	// install surviving beside it. A refusal applies nothing at all,
	// and the catalog ConfigMap's immutability means no apply can
	// ever relabel an old snapshot as the current catalog — the two
	// properties together are what make the waits below a proof
	// rather than an observation of names.
	bindingCtx, cancel := context.WithTimeout(ctx, b.preflight)
	bindingErr := verifyCatalogBinding(bindingCtx, client, assembled)
	cancel()
	if bindingErr != nil {
		return bindingErr
	}

	// The Subscription-config gate, before anything is applied too: a
	// live Subscription carrying a spec.config this run's render does
	// not carry is the one field that could bypass every pin below —
	// OLM injects it into the operator Deployment, replacing the
	// CSV's env values by name, and a server-side apply keeps the
	// field. A refusal applies nothing at all.
	configCtx, cancel := context.WithTimeout(ctx, b.preflight)
	configErr := refuseRetainedSubscriptionConfig(configCtx, client.Dynamic)
	cancel()
	if configErr != nil {
		return configErr
	}

	// The namespaces before anything that lives in them: the olm
	// namespace is a converge on clusters the layers built, the
	// operator namespace is a create — either way the applies that
	// follow keep their failure modes in the waits, not in a
	// REST-mapping error.
	if err := client.Apply(ctx, FieldManager, namespaceObjects()); err != nil {
		return fmt.Errorf("applying the example's namespaces: %w", err)
	}

	// The catalog before the install that resolves against it: a
	// catalog opm refuses to load, or an image the node cannot pull,
	// fails at the wait below with the pod's own state as the reason.
	log.Info("staging the example's catalog", "server", catalogServerName, "namespace", catalogNamespace)
	if err := client.Apply(ctx, FieldManager, catalogObjects(assembled)); err != nil {
		return fmt.Errorf("applying the example's catalog server: %w", err)
	}
	if err := waitForCatalogServer(ctx, client.Clientset, b.wait); err != nil {
		return err
	}

	log.Info("installing the Strimzi operator through OLM", "catalog", catalogAddress(), "namespace", OperatorNamespace)
	if err := client.Apply(ctx, FieldManager, installObjects()); err != nil {
		return fmt.Errorf("applying the Strimzi operator install objects: %w", err)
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
			return fmt.Errorf("the Strimzi operator's Deployment %s did not roll out with the committed CSV's runtime inputs: %w", deployment.Name, err)
		}
	}
	log.Info("the Strimzi operator is running", "csv", csv)
	return nil
}

// checkDeployments refuses a validated CSV whose install strategy
// deploys nothing the rollout wait could poll or the runtime-input
// proof could compare: OLM creates the CSV's deployments under the
// names the CSV declares, and the proof walks the declared containers
// by name, so those names are the wait's whole polling and comparison
// set.
func checkDeployments(csv catalog.Validated) error {
	if len(csv.Deployments) == 0 {
		return fmt.Errorf("the pinned CSV %s declares no deployments — the operator would install nothing and no rollout could ever complete", csv.Name)
	}
	for _, deployment := range csv.Deployments {
		if deployment.Name == "" {
			return fmt.Errorf("the pinned CSV %s declares a deployment with no name — the rollout wait would poll nothing", csv.Name)
		}
		pod := deployment.Spec.Template.Spec
		if len(pod.Containers) == 0 && len(pod.InitContainers) == 0 {
			return fmt.Errorf("the pinned CSV %s declares the deployment %s with no containers — the rollout proof would compare no runtime inputs", csv.Name, deployment.Name)
		}
		for _, group := range []struct {
			noun       string
			containers []corev1.Container
		}{
			{"container", pod.Containers},
			{"init container", pod.InitContainers},
		} {
			for _, container := range group.containers {
				if container.Name == "" {
					return fmt.Errorf("the pinned CSV %s declares a nameless %s of the deployment %s — the rollout proof keys containers by name", csv.Name, group.noun, deployment.Name)
				}
			}
		}
	}
	return nil
}
