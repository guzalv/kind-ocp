// Command stackrox deploys StackRox Central on cluster 1 of a kind-ocp
// prefix and Sensor on clusters 2..N, connected over a NodePort service
// on the shared kind network — the multi-cluster counterpart of the
// Compliance Operator proof. It is deliberately not product
// functionality (BRIEF §6): kind-ocp creates clusters, this deploys
// third-party software on top, driving kind-ocp through its public
// surface exactly as an outside consumer would (a package main, so
// nothing can import it; only internal/fscheck and the shared Central
// connection in internal/centralapi come from inside the module).
//
// Beyond Docker it needs the helm CLI (v3+) and network access to the
// StackRox chart repository and registry. Charts are verified against
// recorded SHA-256 digests, so a chart bump is an image bump (see
// charts.go). Values overrides (--central-values, --sensor-values)
// may point the releases at other images; an override inside a tree
// the run rewrites or on a multiply-linked file is refused — it would
// not survive the run that accepted it. Secrets (the admin password,
// the cluster registration secret) live only in 0600 files under a
// verified 0700 work directory beside the state root, reach helm
// through values files (never argv), and are never logged.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/centralapi"
)

// Phase timeouts: fixed budgets, so a stalled phase fails with a clear
// error instead of hanging.
const (
	// helmTimeout bounds one helm upgrade --install, including the
	// rollout wait; cold Central image pulls land here.
	helmTimeout = 15 * time.Minute

	// centralReadyTimeout bounds the wait for Central's API after the
	// deployment reported Available.
	centralReadyTimeout = 5 * time.Minute

	// clustersHealthyTimeout bounds the wait for every Sensor cluster
	// to report HEALTHY.
	clustersHealthyTimeout = 10 * time.Minute
)

func main() {
	prefix := flag.String("prefix", "", "cluster name prefix (default kind-ocp)")
	count := flag.Int("count", 2, "number of clusters; Central on 1, Sensor on 2..N")
	stateRoot := flag.String("state-root", "", "kind-ocp state root (default $XDG_STATE_HOME/kind-ocp)")
	centralValues := flag.String("central-values", "", "optional helm values file overlaid on the generated Central values (helm merges later files over earlier ones)")
	sensorValues := flag.String("sensor-values", "", "optional helm values file overlaid on every cluster's generated Sensor values (later files win)")
	sensorWorkers := flag.Int("sensor-workers", 0, "worker nodes on every Sensor cluster (cluster 2..N); Central stays single-node, and 0 keeps every cluster single-node (the default shape)")
	compliance := flag.Bool("compliance", false, "prepare the clusters for the Compliance Operator integration: the scc-admission layer's watched namespaces gain openshift-compliance (the operator's scanner pods need a UID injected to run). The example itself never installs the operator.")
	flag.Parse()

	// The recipe always uses the full profile (the OpenShift layers are
	// the point); only prefix, count, and state root are exposed, through
	// kind-ocp's own precedence chain.
	cfg, err := resolveConfig(prefix, stateRoot, count, *sensorWorkers, *compliance)
	if err != nil {
		fail(err)
	}
	if cfg.Count < 2 {
		fail(fmt.Errorf("--count must be at least 2: the example puts Central on cluster 1 and Sensor on clusters 2..N (got %d)", cfg.Count))
	}
	// The values overrides are validated before the clusters are touched
	// (a bad path is a startup error, not a mid-deploy one), including a
	// path inside either tree the run rewrites and a multiply-linked
	// (hard-linked) file: all refused before anything runs.
	overrides, err := checkValuesOverrides(*centralValues, *sensorValues, cfg.StateRoot, cfg.Prefix)
	if err != nil {
		fail(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := deploy(ctx, cfg, log, overrides); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "stackrox example: %v\n", err)
	os.Exit(1)
}

// deploy runs the whole recipe. Each phase's errors name the phase; the
// clusters are kind-ocp clusters and stay in place on failure (kind-ocp
// delete cleans up every failure path). overrides are passed to helm
// after the generated values files, so the user's keys win where the
// two disagree.
func deploy(ctx context.Context, cfg *config.Config, log *slog.Logger, overrides valuesOverrides) error {
	records, kubeconfigs, err := ensureClusters(ctx, cfg, log)
	if err != nil {
		return err
	}

	work, err := openWorkDir(cfg)
	if err != nil {
		return err
	}
	password, err := loadOrCreateAdminPassword(work)
	if err != nil {
		return err
	}

	helm, err := newHelmRunner()
	if err != nil {
		return err
	}

	centralChart, securedChart, err := fetchCharts(ctx, work)
	if err != nil {
		return err
	}
	log.Info("charts fetched and verified", "central", centralChart.version, "secured", securedChart.version)

	centralCluster := records[0].Name
	sensorClusters := make([]string, 0, len(records)-1)
	for _, rec := range records[1:] {
		sensorClusters = append(sensorClusters, rec.Name)
	}

	// Phase 1: Central on cluster 1, NodePort-exposed.
	centralKubeconfig := kubeconfigs[centralCluster]
	log.Info("deploying Central", "cluster", centralCluster)
	valuesPath, err := writeCentralValues(work, password)
	if err != nil {
		return err
	}
	if err := helm.upgradeInstall(ctx, centralChart.dir, centralKubeconfig, valuesPath, overrides.central, helmTimeout); err != nil {
		return fmt.Errorf("deploying Central on %s: %w", centralCluster, err)
	}
	log.Info("Central deployed", "cluster", centralCluster)

	// Phase 2: the Sensors' endpoint — the central cluster's node address
	// on the shared kind network plus Central's NodePort.
	centralCS, centralRestConfig, err := clientsetFor(centralKubeconfig)
	if err != nil {
		return err
	}
	endpoint, err := centralEndpoint(ctx, centralCS)
	if err != nil {
		return fmt.Errorf("discovering the Central endpoint on %s: %w", centralCluster, err)
	}
	log.Info("Central endpoint for Sensors", "endpoint", endpoint)

	// Phase 3: a cluster registration secret from Central's own API,
	// via a localhost port-forward (the Docker network's node addresses
	// are not host-reachable on every platform). The calls run under
	// the forward's context and verify Central's TLS (see
	// internal/centralapi), so the admin password only reaches the
	// peer the chart's CA issued.
	caPEM, err := centralapi.CAPEM(ctx, centralCS)
	if err != nil {
		return fmt.Errorf("reading Central's serving CA on %s: %w", centralCluster, err)
	}
	pf, err := centralapi.StartPortForward(ctx, centralCS, centralRestConfig)
	if err != nil {
		return fmt.Errorf("port-forwarding to Central on %s: %w", centralCluster, err)
	}
	defer pf.Close()
	apiBase, apiCtx, err := pf.AwaitReady()
	if err != nil {
		return fmt.Errorf("port-forwarding to Central on %s: %w", centralCluster, err)
	}

	api, err := newCentralAPI(apiBase, password, caPEM)
	if err != nil {
		return err
	}
	if err := waitForCentral(apiCtx, api, centralReadyTimeout, log); err != nil {
		return err
	}
	crsName := "kind-ocp-example-" + cfg.Prefix
	crsManifest, err := api.generateCRS(apiCtx, crsName, log)
	if err != nil {
		return fmt.Errorf("generating the cluster registration secret: %w", err)
	}
	log.Info("generated cluster registration secret", "name", crsName)

	// Phase 4: Sensor on every remaining cluster, registered under its
	// cluster name against the shared endpoint.
	for _, name := range sensorClusters {
		log.Info("deploying Sensor", "cluster", name)
		valuesPath, err := writeSensorValues(work, name, endpoint, crsManifest)
		if err != nil {
			return err
		}
		if err := helm.upgradeInstall(ctx, securedChart.dir, kubeconfigs[name], valuesPath, overrides.sensor, helmTimeout); err != nil {
			return fmt.Errorf("deploying Sensor on %s: %w", name, err)
		}
		log.Info("Sensor deployed", "cluster", name)
	}

	// Phase 5: the proof — every Sensor cluster registered and HEALTHY in
	// Central: a workload pod on cluster N reached Central's NodePort on
	// cluster 1 and stays connected.
	if err := waitForHealthyClusters(apiCtx, api, sensorClusters, clustersHealthyTimeout, log); err != nil {
		return err
	}

	printSummary(cfg, work, centralCluster, endpoint, centralKubeconfig, sensorClusters)
	return nil
}

func printSummary(cfg *config.Config, work, centralCluster, endpoint, centralKubeconfig string, sensorClusters []string) {
	fmt.Fprintf(os.Stderr, "\nStackRox is up: Central on %s at %s, Sensor on %s\n",
		centralCluster, endpoint, joinQuoted(sensorClusters))
	fmt.Fprintf(os.Stderr, "Admin password (not printed): %s\n", filepath.Join(work, adminPasswordFile))
	fmt.Fprintf(os.Stderr, "Central UI: kubectl --kubeconfig %s -n %s port-forward svc/%s 8443:443, then https://localhost:8443\n",
		shellQuote(centralKubeconfig), centralapi.Namespace, centralServiceName)
	fmt.Fprintf(os.Stderr, "Cleanup: %s\n", deleteCommand(cfg))
}
