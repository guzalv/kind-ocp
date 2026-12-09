// Package compliance is the Compliance Operator fitness proof: it
// installs a real Compliance Operator on one cluster through OLM and
// proves it works end to end, to real ocp4-cis scan results. It is a
// deployment proof, not a verify check: it leaves the operator and its
// scan on the cluster, is never reachable from the create path
// (TestNothingImportsTheProofOutsideItsConsumers enforces that), and
// its consumers are the tagged integration test and the StackRox
// proof (which installs the operator as one step of its own).
//
// It is one-shot on a fresh cluster: Prove refuses a cluster that
// already carries the proof's serving-cert secret, because every wait
// would be satisfied by the earlier run's stale state. The
// operator-specific gotchas live with the code that needs them: the
// CatalogSource must sit in namespace `olm`, the serving-cert secret
// must exist before the operator can stay up (the platform's service
// ca mints it where the cluster carries one; the proof mints it
// locally where none does), and CSV resolution needs the
// channel-head fallback.
package compliance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/serviceca"
)

// DefaultCatalogServerImage is the digest-pinned image the proof's
// catalog server runs: the pod uses its /bin/opm binary, not the
// upstream catalog baked into it. A floating tag here would float the
// only binary the proof's catalog resolution runs through.
const DefaultCatalogServerImage = "ghcr.io/complianceascode/compliance-operator-catalog@sha256:b5ad7b09f3fa12d99821b7768d6af54eba02e9328feb71c5aee7624401d5a3e8"

// The names of everything the proof installs. Fixed, not options:
// they are the proof's identity inside one cluster.
const (
	// OperatorNamespace is the Compliance Operator's install
	// namespace. The scan's scanner pods set runAsNonRoot without a
	// UID, so the cluster's scc-admission layer must watch this
	// namespace or the proof fails at the scan step; the proof's
	// consumer points the layer's watchedNamespaces here when it
	// creates the clusters. Exported so that linkage cannot drift
	// from the namespace this package installs into.
	OperatorNamespace = "openshift-compliance"

	// catalogNamespace is OLM's global catalog namespace: OLM
	// resolves Subscriptions only against it and the Subscription's
	// own namespace.
	catalogNamespace = "olm"

	catalogSourceName  = "compliance-operator"
	operatorGroupName  = "compliance-operator"
	subscriptionName   = "compliance-operator-sub"
	operatorDeployment = "compliance-operator"

	// servingCertSecret must exist before the operator can stay up:
	// the operator's addMetrics exits when it is absent, and restarts
	// until it appears. Where the cluster carries a live service ca
	// (the full profile), the platform's signer mints it through the
	// annotation contract after the operator's addMetrics creates the
	// annotated metrics Service — the path this proof waits for and
	// validates; where none does, the proof mints it locally before
	// the Subscription.
	servingCertSecret = "compliance-operator-serving-cert"

	// csvNamePrefix is the shape of every ClusterServiceVersion name
	// the compliance-operator package publishes; the CSV fallback
	// selects among these.
	csvNamePrefix = "compliance-operator."

	// profileName is the ocp4-cis profile: a real platform profile
	// whose OVAL checks read the config.openshift.io objects the
	// platform layers install. Node profiles (rhcos4-*) cannot work
	// on kind nodes (BRIEF §6).
	profileName = "ocp4-cis"

	scanSettingName = "kind-ocp-verify"
	bindingName     = "kind-ocp-verify-ocp4-cis"

	// defaultProfileBundles are the bundles the operator creates for
	// its default (OpenShift) platform; the proof waits for both
	// before it binds a scan to a profile only the ocp4 bundle
	// carries.
	defaultProfileBundles = "ocp4 rhcos4"
)

// profileBundleNames returns the ProfileBundles the proof waits on.
func profileBundleNames() []string { return []string{"ocp4", "rhcos4"} }

// operatorsAPI is the API group/version the proof's OLM objects live
// in; the preflight asks for it, so a cluster without the olm layer
// fails in seconds instead of at the CSV wait's timeout.
const operatorsAPI = "operators.coreos.com/v1alpha1"

// Wait budgets. Fixed constants, not options: AC-3.1 requires bounded
// waits, and the integration test that needs short budgets drives
// prove through the budgets struct below instead. The values keep the
// PoC's headroom for cold image pulls on CI runners.
const (
	preflightTimeout = 2 * time.Minute

	// catalogServerTimeout covers the pinned image's pull on a cold
	// node plus opm loading the committed catalog.
	catalogServerTimeout = 10 * time.Minute

	// csvResolveTimeout and csvSucceededTimeout are two waits under
	// two fresh deadlines (BRIEF §7.4).
	csvResolveTimeout   = 10 * time.Minute
	csvSucceededTimeout = 10 * time.Minute

	rolloutTimeout       = 10 * time.Minute
	profileBundleTimeout = 10 * time.Minute
	bindingReadyTimeout  = 2 * time.Minute

	// servingCertTimeout bounds the platform path's wait for the
	// signer-minted secret: the operator's first start (a cold image
	// pull included) plus the one restart its addMetrics design
	// incurs until the platform's signer answers, so it keeps the
	// same headroom the service-ca layer gives a cold operand
	// rollout.
	servingCertTimeout = 15 * time.Minute

	// scanResultsTimeout keeps the headroom the PoC's fifteen-minute
	// Central-side results window carried.
	scanResultsTimeout = 20 * time.Minute
)

// budgets carries every wait's bound, so the unit tests can drive the
// proof against a fake apiserver with budgets the test can out-live.
type budgets struct {
	preflight, catalogServer, csvResolve, csvSucceeded, rollout, profileBundle, bindingReady, servingCert, scanResults time.Duration
}

func defaultBudgets() budgets {
	return budgets{
		preflight:     preflightTimeout,
		catalogServer: catalogServerTimeout,
		csvResolve:    csvResolveTimeout,
		csvSucceeded:  csvSucceededTimeout,
		rollout:       rolloutTimeout,
		profileBundle: profileBundleTimeout,
		bindingReady:  bindingReadyTimeout,
		servingCert:   servingCertTimeout,
		scanResults:   scanResultsTimeout,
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

// Prove installs the Compliance Operator on the cluster behind
// opts.KubeconfigPath and proves it works end to end, to real ocp4-cis
// scan results: at least one PASS and one FAIL ComplianceCheckResult,
// which proves the platform layers the OVAL checks read are in place.
// On success the operator, its objects, and the scan's results stay on
// the cluster (a deployment proof, not a check); the caller owns the
// cluster's lifecycle around it. Prove is one-shot: it refuses a
// cluster that already carries the proof's serving-cert secret,
// because every wait would be satisfied by that earlier run's stale
// state.
func Prove(ctx context.Context, opts Options) error {
	return prove(ctx, opts, defaultBudgets())
}

func prove(ctx context.Context, opts Options, b budgets) error {
	if opts.KubeconfigPath == "" {
		return errors.New("compliance proof: KubeconfigPath is required")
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

	// The one-shot guard, before anything else: a cluster that
	// carries the serving-cert secret has carried this proof before,
	// and every wait below would be satisfied by that run's stale
	// state.
	if err := requireFreshCluster(ctx, client.Clientset); err != nil {
		return err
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
		return fmt.Errorf("API %s is not served: the compliance proof installs through OLM — was the olm layer applied? (run create with the full profile first)", operatorsAPI)
	}

	// The catalog is assembled and validated before the one-shot
	// marker is created: a proof that fails on bad local input must
	// not leave a cluster that refuses a corrected retry.
	catalogObjects, err := catalogObjects()
	if err != nil {
		return fmt.Errorf("assembling the proof's catalog: %w", err)
	}

	// The serving-cert path is decided by the cluster, not an option:
	// a live service ca (its published signing bundle) is the thing
	// that mints the operator's serving-cert secret on a real
	// cluster, and the proof exists to exercise exactly that
	// annotation contract. A nil bundle means no service ca — the
	// proof mints the secret itself so the operator can start.
	serviceCAPEM, err := serviceCASigningBundle(ctx, client.Clientset)
	if err != nil {
		return err
	}

	// The serving-cert secret before the Subscription that starts the
	// operator: the operator's addMetrics exits when the secret is
	// absent. On the platform path the signer mints it only after the
	// operator has started, so there the proof waits for it below,
	// between the CSV resolution and its Succeeded; on the local path
	// it must exist first. The namespaces come first so the create
	// has somewhere to land.
	if err := client.Apply(ctx, fieldManager, namespaceObjects()); err != nil {
		return fmt.Errorf("applying the proof's namespaces: %w", err)
	}
	if serviceCAPEM == nil {
		log.Info("creating the operator's serving-cert secret", "namespace", OperatorNamespace)
		if err := createServingCert(ctx, client.Clientset); err != nil {
			return err
		}
	} else {
		log.Info("the platform's service ca will mint the operator's serving-cert secret",
			"namespace", OperatorNamespace, "signingBundle", serviceca.SigningCABundleConfigMap)
	}

	// The catalog before the install that resolves against it: a
	// catalog opm refuses to load, or an image the node cannot pull,
	// fails at the wait below with the pod's own state as the reason.
	log.Info("staging the proof's catalog", "server", catalogServerName, "namespace", catalogNamespace)
	if err := client.Apply(ctx, fieldManager, catalogObjects); err != nil {
		return fmt.Errorf("applying the proof's catalog server: %w", err)
	}
	if err := waitForCatalogServer(ctx, client.Clientset, b.catalogServer); err != nil {
		return err
	}

	log.Info("installing the Compliance Operator through OLM", "catalog", catalogAddress(), "operatorNamespace", OperatorNamespace)
	if err := client.Apply(ctx, fieldManager, installObjects()); err != nil {
		return fmt.Errorf("applying the Compliance Operator install objects: %w", err)
	}

	// Two waits under two fresh deadlines: the PoC reused one
	// deadline across both, and the second wait could inherit the
	// first's spent budget (BRIEF §7.4).
	csv, err := waitForResolvedCSV(ctx, client.Dynamic, log, b.csvResolve)
	if err != nil {
		return err
	}
	// The platform path's own wait, between the CSV resolution and
	// the CSV's Succeeded: the signer mints the secret only once the
	// operator's addMetrics has created the annotated metrics
	// Service, which requires OLM to have resolved and installed the
	// Subscription's CSV, so this one wait covers the operator's
	// first start and its one restart. After the resolution, so a
	// Subscription that never resolves keeps the resolution wait's
	// own diagnostic instead of a serving-cert timeout; before
	// Succeeded, because the CSV cannot reach Succeeded while the
	// operator restart-loops without the secret — a signer that
	// never answers must fail here, in this wait's words, not at the
	// CSV wait's. No fallback to a local mint on timeout — the
	// fallback is what masked the annotation path.
	if serviceCAPEM != nil {
		if err := waitForPlatformServingCert(ctx, client.Clientset, serviceCAPEM, b.servingCert); err != nil {
			return err
		}
	}
	if err := waitForCSVSucceeded(ctx, client.Dynamic, csv, b.csvSucceeded); err != nil {
		return err
	}
	if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, OperatorNamespace, operatorDeployment, b.rollout); err != nil {
		return fmt.Errorf("the Compliance Operator's Deployment did not roll out: %w", err)
	}
	log.Info("the Compliance Operator is running", "csv", csv)

	for _, pb := range profileBundleNames() {
		if err := waitForProfileBundle(ctx, client.Dynamic, pb, b.profileBundle); err != nil {
			return err
		}
	}
	log.Info("the default ProfileBundles are VALID", "bundles", defaultProfileBundles)

	log.Info("running one ocp4-cis scan", "profile", profileName)
	if err := client.Apply(ctx, fieldManager, scanObjects()); err != nil {
		return fmt.Errorf("applying the proof's scan objects: %w", err)
	}
	if err := waitForBindingReady(ctx, client.Dynamic, b.bindingReady); err != nil {
		return err
	}
	return waitForScanResults(ctx, client.Dynamic, log, b.scanResults)
}
