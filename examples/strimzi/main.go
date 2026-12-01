// Command strimzi installs the Strimzi Kafka operator on every cluster
// of a kind-ocp prefix, through OLM, from the example's own pinned
// community catalog — a recipe for a workload unrelated to StackRox
// and the Compliance Operator, proving the substrate serves the
// general OCP-reliant audience. It is deliberately not product
// functionality: kind-ocp creates clusters, this deploys third-party
// software on top, driving kind-ocp through its public surface
// exactly as an outside consumer would (a package main, so nothing
// can import it).
//
// The catalog is this repo's committed content: the digest-pinned
// OperatorHub community-operators bundle's manifests, served by a
// digest-pinned opm image the run stages in the olm namespace, so OLM
// resolves the Subscription against exactly the bytes committed here.
// A reused catalog server is bound to those bytes before anything is
// applied — an immutable ConfigMap plus the stream's SHA-256 in the
// pod's immutable spec — so a cluster staged from different bytes (a
// pin bump, or a same-version respin that keeps every name) is
// refused with the delete-and-recreate remedy instead of reported as
// converged.
// The run waits until the Subscription resolves exactly the CSV those
// bytes publish, that ClusterServiceVersion Succeeded, and its
// Deployment rolled out, then deploys the workloads: the source Kafka
// on cluster 1 and, on every cluster 2..N, a target Kafka plus one
// MirrorMaker 2 replicating from it over the shared kind network, each
// with a bounded Ready wait. A reused cluster passes an adoption gate
// before any workload apply — the gate runs per cluster, ahead of that
// cluster's own apply, not as one transaction across them: a live
// Kafka, MirrorMaker 2, or node pool carrying an image override, an
// operand stanza, or a pod template the recipe never renders — a field
// another manager owns, which the apply would keep — is refused
// (whoever manages the stanza removes it in place, or the demo starts
// from a clean disposable cluster) rather than reported as converged,
// and so is a foreign node pool labeled for the run's Kafka, which
// the operator would reconcile into it. The run then proves itself —
// the readiness gate: a run-unique topic and a bounded set of
// run-unique messages produced on cluster 1's source Kafka, and a
// consumer on every target cluster reading exactly this run's messages
// from that cluster's own Kafka within a bounded wait, the end-to-end
// cross-cluster proof, re-proven with fresh messages by every re-run —
// and prints what it proved and
// the exact cleanup command.
//
// Beyond Docker it needs network access to the image registries the
// pins name. The example creates no credentials at all — the transport
// is the clusters' own shared kind network. Failures exit non-zero
// naming the cluster, the phase, and the cause; the clusters are left
// in place for debugging (kind-ocp delete cleans up).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/examples/strimzi/olm"
	"github.com/guzalv/kind-ocp/examples/strimzi/proof"
	"github.com/guzalv/kind-ocp/examples/strimzi/workload"
	"github.com/guzalv/kind-ocp/internal/shell"
	"github.com/guzalv/kind-ocp/kindocp"
)

func main() {
	cfg, err := parseFlags(os.Args[1:], os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			// A help request is a successful exit that prints
			// nothing but the usage: the usage is the answer, and
			// nothing deploys.
			return
		}
		fail(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := deploy(ctx, cfg, log); err != nil {
		fail(err)
	}
}

// parseFlags parses the command line into the run's configuration,
// through the ≥2 guard: one parse-to-validation path, so an explicit
// --count 0 cannot hide behind the unset default. A help request
// writes the usage to helpOutput and returns flag.ErrHelp, which main
// turns into a successful exit — the flag set's own error output is
// discarded so failures report through one path.
func parseFlags(args []string, helpOutput io.Writer) (*config.Config, error) {
	flags := flag.NewFlagSet("strimzi-example", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	prefix := flags.String("prefix", "", "cluster name prefix (default kind-ocp)")
	count := flags.Int("count", config.DefaultCount, "number of clusters; the operator installs on every one")
	stateRoot := flags.String("state-root", "", "kind-ocp state root (default $XDG_STATE_HOME/kind-ocp)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(helpOutput)
			flags.Usage()
		}
		return nil, err
	}
	cfg, err := resolveConfig(*prefix, *stateRoot, *count)
	if err != nil {
		return nil, err
	}
	if err := requireEveryCluster(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "strimzi example: %v\n", err)
	os.Exit(1)
}

// requireEveryCluster refuses a count below two: the example's
// topology replicates from a source Kafka on cluster 1 to target
// clusters 2..N, so a single cluster cannot carry it.
func requireEveryCluster(cfg *config.Config) error {
	if cfg.Count < 2 {
		return fmt.Errorf("--count must be at least 2: the example puts the source Kafka on cluster 1 and replicates to clusters 2..N (got %d)", cfg.Count)
	}
	return nil
}

// deploy runs the whole recipe. Each phase's errors name the phase and
// the cluster; the clusters are kind-ocp clusters and stay in place on
// failure (kind-ocp delete cleans up every failure path).
func deploy(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	records, kubeconfigs, err := ensureClusters(ctx, cfg, log)
	if err != nil {
		return err
	}

	// The operator on every cluster: the source Kafka runs on cluster
	// 1, the targets and MirrorMaker 2 on 2..N, and neither runs
	// without its operator.
	for _, rec := range records {
		log.Info("installing the Strimzi operator", "cluster", rec.Name)
		if err := olm.Install(ctx, olm.Options{KubeconfigPath: kubeconfigs[rec.Name], Log: log}); err != nil {
			return fmt.Errorf("installing the Strimzi operator on %s: %w", rec.Name, err)
		}
	}

	// The workloads: the source Kafka on cluster 1 first — every
	// MirrorMaker 2 replicates from it — then the target Kafka and
	// MirrorMaker 2 on every cluster 2..N. requireEveryCluster has
	// already refused a prefix with fewer than two clusters.
	names := cfg.ClusterNames()
	source, targets := names[0], names[1:]
	log.Info("deploying the source Kafka", "cluster", source)
	bootstrap, err := workload.DeploySource(ctx, workload.Options{KubeconfigPath: kubeconfigs[source], Log: log})
	if err != nil {
		return fmt.Errorf("deploying the source Kafka on %s: %w", source, err)
	}
	for _, name := range targets {
		log.Info("deploying the target Kafka and MirrorMaker 2", "cluster", name)
		if err := workload.DeployTarget(ctx, workload.Options{
			KubeconfigPath:  kubeconfigs[name],
			SourceBootstrap: bootstrap,
			Log:             log,
		}); err != nil {
			return fmt.Errorf("deploying the Kafka workloads on %s: %w", name, err)
		}
	}

	// The readiness gate — the end-to-end cross-cluster proof: a
	// run-unique topic and message set produced on cluster 1's source
	// Kafka, then a consumer on every target cluster reading exactly
	// this run's messages from that cluster's own Kafka. A converging
	// re-run re-proves the gate with its own new messages.
	log.Info("proving cross-cluster replication", "cluster", source)
	run, err := proof.Produce(ctx, proof.Options{KubeconfigPath: kubeconfigs[source], Log: log})
	if err != nil {
		return fmt.Errorf("producing this run's messages on the source Kafka on %s: %w", source, err)
	}
	for _, name := range targets {
		log.Info("proving cross-cluster replication", "cluster", name)
		if err := proof.Consume(ctx, proof.Options{KubeconfigPath: kubeconfigs[name], Log: log}, run); err != nil {
			return fmt.Errorf("consuming this run's messages from the target Kafka on %s: %w", name, err)
		}
	}

	printSummary(cfg, records, kubeconfigs, source, targets, run)
	return nil
}

func printSummary(cfg *config.Config, records []kindocp.Record, kubeconfigs map[string]string, source string, targets []string, run proof.Result) {
	fmt.Fprintf(os.Stderr, "\nThe Strimzi operator is running on every cluster (%s), installed through OLM from the example's pinned catalog\n", joinNames(records))
	fmt.Fprintf(os.Stderr, "The Kafka workloads are Ready: the source Kafka on %s, and a target Kafka plus one MirrorMaker 2 replicating from it on %s (PLAINTEXT over the shared kind network; internal listeners elsewhere)\n",
		source, strings.Join(targets, " "))
	fmt.Fprintf(os.Stderr, "Proved end-to-end: %d messages on the run-unique topic %s, produced to %s's source Kafka, replicated by MirrorMaker 2, and read back — exactly this run's messages — from every target cluster's own Kafka (%s)\n",
		len(run.Messages), run.Topic, source, strings.Join(targets, " "))
	for _, rec := range records {
		fmt.Fprintf(os.Stderr, "  %s: kubectl --kubeconfig %s -n %s get csv,kafka,kafkanodepool,kafkamirrormaker2\n",
			rec.Name, shell.Quote(kubeconfigs[rec.Name]), olm.OperatorNamespace)
	}
	fmt.Fprintf(os.Stderr, "Cleanup: %s\n", deleteCommand(cfg))
}
