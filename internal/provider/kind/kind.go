// Package kind implements provider.Provisioner with kind as a library
// (sigs.k8s.io/kind). This is the only package that knows about kind.
package kind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
	"sigs.k8s.io/kind/pkg/cluster"
	"sigs.k8s.io/kind/pkg/cluster/constants"
	"sigs.k8s.io/kind/pkg/cluster/nodes"
	"sigs.k8s.io/kind/pkg/cluster/nodeutils"
	"sigs.k8s.io/kind/pkg/log"

	"github.com/stackrox/kind-ocp/internal/fscheck"
	"github.com/stackrox/kind-ocp/provider"
)

// Provisioner provisions clusters with kind.
type Provisioner struct {
	prov *cluster.Provider
	log  *slog.Logger

	// docker runs the Docker CLI for the probe path; tests inject a
	// recorder to assert the exact argv without a daemon.
	docker dockerRunner
}

// New returns a kind-based provisioner. It fails fast with a clear error
// when Docker (daemon and CLI) is unavailable: kind drives containers
// through the docker CLI. log receives kind's own progress output.
func New(log *slog.Logger) (*Provisioner, error) {
	if log == nil {
		log = slog.Default()
	}
	if err := dockerAvailable(); err != nil {
		return nil, fmt.Errorf("kind-ocp requires Docker: %w", err)
	}
	return &Provisioner{
		prov: cluster.NewProvider(
			cluster.ProviderWithDocker(),
			cluster.ProviderWithLogger(kindLogger{log: log}),
		),
		log:    log,
		docker: runDocker,
	}, nil
}

// Create implements provider.Provisioner.
func (p *Provisioner) Create(ctx context.Context, opts provider.CreateOptions) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	exists, err := p.exists(opts.Name)
	if err != nil {
		return false, err
	}
	if exists {
		// Reconcile: the kubeconfig may have been lost with a deleted
		// state root.
		if err := p.ExportKubeconfig(ctx, opts.Name, opts.KubeconfigPath); err != nil {
			return false, err
		}
		return false, nil
	}

	if err := p.prov.Create(opts.Name,
		cluster.CreateWithV1Alpha4Config(clusterConfig(opts)),
		// Retain failed nodes: kind's default deletes the cluster when
		// any create step errors, discarding the keep-for-debugging
		// contract.
		cluster.CreateWithRetain(true),
		cluster.CreateWithKubeconfigPath(opts.KubeconfigPath),
	); err != nil {
		return false, fmt.Errorf("creating kind cluster: %w", err)
	}
	if err := verifyKubeconfig(opts.KubeconfigPath); err != nil {
		return false, err
	}
	return true, nil
}

// Delete implements provider.Provisioner. On the name-only path,
// deleting a missing cluster is a no-op.
//
// With expectedContainerID set, the removal never goes through kind's
// name-resolving path: one docker ps selects the cluster's node
// containers by kind's labels as full immutable IDs (stopped ones
// included — kind lists stopped clusters, and they stay deletable), the
// selection must contain the verified control-plane container or the
// removal refuses with provider.ErrTargetReplaced, and exactly those
// IDs are removed — docker rm -f -v, kind's own node-removal command —
// with no second lookup between the validation and the removal, so a
// same-name replacement after the verification can never be removed
// behind the verified identity. The selection, the removal, and the
// confirmation are bound to one Docker connection, resolved once up
// front and pinned onto every call: --context with the active
// context's name, resolved exactly as the CLI itself resolves it (a
// set DOCKER_HOST resolves to the default context, whose endpoint
// and TLS settings the CLI then reads from the inherited
// environment), a pin that carries the context's own CA, client
// credentials, and TLS verification settings. Each unpinned invocation resolves the
// active context on its own, and a context change between two of
// them could reroute the rm to a daemon that removes a different
// object and still echoes the requested IDs — the CLI prints the
// argument it was given, not the identity it removed. An empty
// selection is that same refusal, never a no-op: the verification
// that found the target resolved its context on its own too, so a
// selection that reports nothing after it means the removal bound
// to a different connection than the verification did, or the target
// was removed mid-run; the caller keeps its state for a re-run.
// Both the verified ID and every selected
// ID must be full container IDs; a truncated ID is a prefix, and the
// docker CLI resolves a prefix to whichever container matches, so the
// removal refuses rather than act on one (a record written by an older
// kind-ocp carries a truncated binding). Nothing kubeconfig-shaped
// runs on this path: kubeconfigPath is unused. The removal's own
// report is gated twice, never trusted on its exit status: docker rm
// prints each container it removes, so its stdout must acknowledge
// every removed ID — a forced removal of containers the daemon does
// not know exits zero and prints nothing — and exactly one fresh
// selection on the same pinned connection must report none of the
// removed IDs before the deletion reports success: that read, not
// the echo, is the verdict. An unacknowledged ID, a selection that
// still reports one, errors, or carries a line that is not a full
// container ID is a plain error, not the ErrTargetReplaced refusal
// (the target was proven and the removal accepted, just not
// confirmed), and the caller's records survive it for a re-run.
//
// With expectedContainerID empty — the recovery path, whose caller
// waived the ownership proof — kubeconfigPath is the explicit
// kubeconfig path kind's own delete attempts its kubeconfig work on
// first — locking it, reading it, and stripping the deleted cluster's
// entries — before removing the nodes, which go even when that work
// fails (the saved error is returned afterwards). kind falls back to
// $KUBECONFIG or ~/.kube/config when the path is empty, so callers
// must pass an explicit path whose file kind-ocp does not own.
func (p *Provisioner) Delete(ctx context.Context, name string, kubeconfigPath string, expectedContainerID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expectedContainerID != "" {
		return p.deleteVerified(ctx, name, expectedContainerID)
	}
	exists, err := p.exists(name)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if err := p.prov.Delete(name, kubeconfigPath); err != nil {
		return fmt.Errorf("deleting kind cluster %s: %w", name, err)
	}
	return nil
}

// deleteVerified removes the cluster's node containers by the immutable
// IDs one selection reports, gated on that same selection proving the
// verified control-plane container is among them — the deletion never
// resolves a name, so the objects removed are the objects validated.
// The selection, the removal, and the confirmation are bound to one
// Docker connection: resolveDockerPin resolves the active context's
// name once and pinnedDockerRunner pins --context with it onto every
// call, which keeps the context's own TLS material — because an
// unpinned invocation resolves the active context on its own, the
// context store can change between two calls, and the CLI echoes the
// rm's argument after a successful remove response — an rm rerouted
// to another daemon can remove a different object there and still
// satisfy the acknowledgment check below. An empty selection is
// that same gate refusing, never a no-op: the verification that
// found the target resolved its context on its own too, so a
// selection that reports nothing after it means the removal bound
// to a different connection than the verification did, or the target
// was removed mid-run — the caller keeps its state and re-runs.
// Every ID involved must be full: a truncated ID is a prefix, and the
// docker CLI resolves a prefix to whichever container matches, so a
// truncated verified binding or a truncated selection line refuses
// rather than remove by prefix.
// The removal is then confirmed, never trusted on its exit status: a
// zero exit from docker rm is the daemon accepting the removal, not
// completing it. The CLI prints each argument it removes to stdout,
// so the rm's own output must acknowledge every requested ID — a
// forced removal of containers the daemon does not know exits zero
// and prints nothing — and exactly one fresh selection on the same
// pinned connection runs after it, in which none of the removed IDs
// may appear: that read, not the echo, is the verdict. An
// unacknowledged ID, a surviving ID,
// a selection that errors, or a line that is not a full container ID
// (a prefix cannot prove absence) refuses with a plain error — not
// provider.ErrTargetReplaced: the target was proven and the removal
// accepted, just not confirmed — so the caller's records survive
// while the removal is unconfirmed.
func (p *Provisioner) deleteVerified(ctx context.Context, name, expectedContainerID string) error {
	run := p.dockerRun()
	if !isFullContainerID(expectedContainerID) {
		return fmt.Errorf("refusing to delete cluster %s: its verified control-plane container %q is not a full container ID "+
			"(a truncated ID resolves as a prefix to whichever container matches, so the removal cannot be bound to the verified container; "+
			"a record written by an older kind-ocp carries one — remove the cluster through the recovery path)",
			name, expectedContainerID)
	}
	// The selection, the removal, and the confirmation must answer
	// from one daemon: a rerouted rm still echoes its arguments after
	// a successful remove response, so only the shared connection
	// makes the checks below mean one daemon.
	pin, err := resolveDockerPin(ctx, run)
	if err != nil {
		return fmt.Errorf("refusing to delete cluster %s: cannot resolve the Docker connection to bind the removal to: %w", name, err)
	}
	run = pinnedDockerRunner(run, pin)
	ids, err := nodeContainerIDs(ctx, run, name)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !isFullContainerID(id) {
			return fmt.Errorf("refusing to delete cluster %s: its node-container selection reported %q, which is not a full container ID "+
				"(the selection runs with --no-trunc; a truncated ID resolves as a prefix, and the removal never removes by prefix)",
				name, id)
		}
	}
	if !slices.Contains(ids, expectedContainerID) {
		return fmt.Errorf("refusing to delete cluster %s: its verified control-plane container %s is not among the node containers the removal selected — an empty selection is this same refusal, never a no-op "+
			"(the cluster was replaced or removed after it was verified, or the active Docker context changed between the verification and this removal: the verification and this removal each resolved the active context on their own, so this selection may have bound to a different daemon than the verification did; "+
			"select the DOCKER_HOST or docker context the cluster was created in and re-run): %w",
			name, expectedContainerID, provider.ErrTargetReplaced)
	}
	args := make([]string, 0, len(ids)+3)
	// kind's own node-removal flags: force the removal now, delete the
	// anonymous volumes.
	args = append(args, "rm", "-f", "-v")
	args = append(args, ids...)
	out, err := run(ctx, args...)
	if err != nil {
		return fmt.Errorf("removing the node containers of cluster %s: %w", name, err)
	}
	// The rm's zero exit is the daemon accepting the removal, not
	// completing it: a container can still be listed (a removal in
	// progress, a wedged force-removal). Reporting verified deletion
	// on that exit alone would let the caller erase the state records
	// while the containers live on, so one fresh selection of the same
	// labels must confirm every removed ID is gone. One read, no
	// bounded wait: the re-run this refusal prescribes is a remedy,
	// never a promise that the removal completes by then; one that
	// never completes is exactly the shape that must refuse.
	remaining, err := nodeContainerIDs(ctx, run, name)
	if err != nil {
		return err
	}
	for _, id := range remaining {
		if !isFullContainerID(id) {
			return fmt.Errorf("refusing to report cluster %s deleted: the removal's confirmation selection reported %q, which is not a full container ID "+
				"(the selection runs with --no-trunc; a truncated ID is a prefix that can be one of the removed containers, so their removal cannot be confirmed) — "+
				"the removal was accepted but not confirmed; re-run delete, and inspect the daemon (docker ps -a) if the containers remain",
				name, id)
		}
	}
	// The rm's own stdout is the daemon's per-removal acknowledgment:
	// the CLI prints each argument only after a successful remove
	// response, while a forced removal of containers the daemon does
	// not know exits zero and prints nothing. The echo is the
	// argument, not the removed identity, so it counts only on the
	// connection every call here is pinned to — on another daemon it
	// could acknowledge a removal this daemon never did.
	var acknowledged []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if id := strings.TrimSpace(line); id != "" {
			acknowledged = append(acknowledged, id)
		}
	}
	var unacknowledged []string
	for _, id := range ids {
		if !slices.Contains(acknowledged, id) {
			unacknowledged = append(unacknowledged, id)
		}
	}
	if len(unacknowledged) > 0 {
		return fmt.Errorf("refusing to report cluster %s deleted: the Docker daemon accepted the removal command but did not acknowledge removing its node containers (%s) "+
			"— docker rm prints each container it removes, so these removals are unconfirmed, not proven done "+
			"(a forced removal of containers the daemon does not know exits zero and prints nothing — containers removed out of band mid-run, or a removal that has not reached them) "+
			"— the removal was not confirmed; re-run delete, and inspect the daemon (docker ps -a) if the containers remain",
			name, strings.Join(unacknowledged, ", "))
	}
	var survivors []string
	for _, id := range remaining {
		if slices.Contains(ids, id) {
			survivors = append(survivors, id)
		}
	}
	if len(survivors) > 0 {
		return fmt.Errorf("refusing to report cluster %s deleted: the Docker daemon accepted the removal but still lists its node containers (%s) "+
			"— a zero exit from docker rm is the daemon accepting the removal, not completing it "+
			"(a removal in progress, or one that stalled); re-run delete, and inspect the daemon (docker ps -a) if the containers remain",
			name, strings.Join(survivors, ", "))
	}
	return nil
}

// resolveDockerPin returns the argv that binds every verified-removal
// call to one Docker connection: --context with the active context's
// name, resolved exactly as the CLI itself resolves it (DOCKER_HOST
// and DOCKER_CONTEXT included — a set DOCKER_HOST makes the CLI
// resolve "default", whose endpoint and TLS settings it then reads
// from the inherited environment). --context overrides the CLI's own
// resolution on every call, the context store's current entry
// included, and keeps what an endpoint-only -H pin drops: the named
// context's own CA, client credentials, and TLS verification
// settings, which the CLI loads from the context store on every
// call — -H pins the endpoint as a plaintext address, and a TLS
// context's daemon is unreachable that way. The name, not the
// context's definition, is frozen: a context edited in the store
// mid-run, an endpoint re-point included, is followed. An empty
// name is an error, never a pin: the CLI silently ignores
// --context "", which would un-bind the calls it was meant to bind.
func resolveDockerPin(ctx context.Context, run dockerRunner) ([]string, error) {
	out, err := run(ctx, "context", "inspect", "--format", "{{.Name}}")
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(string(out))
	if name == "" {
		return nil, errors.New("the current docker context reports no name")
	}
	return []string{"--context", name}, nil
}

// pinnedDockerRunner routes every invocation to one connection. The
// pinned --context overrides the CLI's own selection of the active
// context — the store's current entry, DOCKER_CONTEXT, and
// DOCKER_HOST included — so a change of that selection mid-run
// (`docker context use`) cannot move a call to another daemon. The
// pin selects the context by name and does not freeze its
// definition: an edit of the selected context in the store, an
// endpoint re-point included, is followed on every call.
func pinnedDockerRunner(run dockerRunner, pin []string) dockerRunner {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		return run(ctx, slices.Concat(pin, args)...)
	}
}

// listDeadline bounds the cluster listing. kind's own ListClusters
// runs `docker ps -a` with no context, so a daemon that stalls would
// hold every List caller open with no cancellation; a healthy
// listing is sub-second, and ten seconds is a floor no reachable
// daemon needs.
const listDeadline = 10 * time.Second

// List implements provider.Provisioner. It does not go through kind's
// ListClusters — that path ignores its context, so a stalled daemon
// would block the caller indefinitely. Instead one context-aware
// `docker ps` performs kind's own selection (every node container by
// the cluster label, stopped ones included, the cluster name read
// from the label) under a short deadline beside the caller's context,
// and the names are deduplicated and sorted the way kind deduplicates
// them. The label value is the cluster name verbatim: kind's own
// existence check compares it untrimmed, and every consumer of this
// list must see the same name kind's create path sees. Callers that
// classify create plans by this list get a fast listing error instead
// of a hang or a guess.
func (p *Provisioner) List(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	listCtx, cancel := context.WithTimeout(ctx, listDeadline)
	defer cancel()
	run := p.dockerRun()
	out, err := run(listCtx, "ps", "-a",
		"--filter", "label="+kindClusterLabel,
		"--format", fmt.Sprintf("{{.Label %q}}", kindClusterLabel))
	if err != nil {
		return nil, fmt.Errorf("listing kind clusters: %w", err)
	}
	seen := make(map[string]bool)
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		// No trimming: a name with whitespace is a different cluster
		// name to kind's own exists, and reporting it under a spelling
		// it never had would let callers skip a cluster the provider
		// then provisions. Empty lines are docker's trailing newline
		// and label values no kind cluster carries.
		if line == "" || seen[line] {
			continue
		}
		seen[line] = true
		names = append(names, line)
	}
	slices.Sort(names)
	return names, nil
}

// ExportKubeconfig implements provider.Provisioner. The exported file is
// verified private before it is considered written. An exporter failure
// returns a fixed diagnostic, never the upstream error text: kind's
// exporter parses the node's admin.conf with a YAML parser whose
// diagnostics quote the input, and that input is credential material —
// the delete proof's restricted reader refuses such fields once loaded,
// but a forwarded error would surface them before any reader runs. The
// upstream detail is dropped at this boundary entirely, log included:
// the CLI renders this provider's log on the same stderr as its
// refusals, so a logged detail would surface there verbatim. The
// returned error keeps the cluster name and the operator's next step.
func (p *Provisioner) ExportKubeconfig(ctx context.Context, name string, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.prov.ExportKubeConfig(name, path, false); err != nil {
		return fmt.Errorf("exporting kubeconfig for %s: kind's exporter failed "+
			"(its error text is not forwarded because it can quote the cluster's node configuration) — "+
			"the export was not written; inspect the control-plane container with kind or docker to recover the cause", name)
	}
	if err := verifyKubeconfig(path); err != nil {
		return err
	}
	return nil
}

// LoadImage implements provider.ImageLoader (the kind runtime imports
// images without a registry): the library-driven port of `kind load
// docker-image`. It resolves the image's ID on the local daemon,
// saves it into a tar once, then imports that tar with containerd on
// every node not already carrying the image under the exact reference
// — kind's own load path, so an image loaded here is
// indistinguishable from one loaded by the CLI, and a re-load is a
// no-op.
func (p *Provisioner) LoadImage(ctx context.Context, cluster string, imageRef string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	imageID, err := localImageID(imageRef)
	if err != nil {
		return fmt.Errorf("loading image %s into cluster %s: not present on the local Docker daemon: %w", imageRef, cluster, err)
	}
	nodeList, err := p.prov.ListInternalNodes(cluster)
	if err != nil {
		return fmt.Errorf("loading image %s: listing the nodes of cluster %s: %w", imageRef, cluster, err)
	}
	if len(nodeList) == 0 {
		return fmt.Errorf("loading image %s: no kind nodes found for cluster %q", imageRef, cluster)
	}
	var needing []nodes.Node
	for _, node := range nodeList {
		// Any lookup error (an unknown image ID included) resolves on
		// the load path.
		if tags, err := nodeutils.ImageTags(node, imageID); err == nil && tags[imageRef] {
			continue
		}
		needing = append(needing, node)
	}
	if len(needing) == 0 {
		return nil
	}
	tar, err := os.CreateTemp("", "kind-ocp-image-*.tar")
	if err != nil {
		return fmt.Errorf("loading image %s: %w", imageRef, err)
	}
	tarPath := tar.Name()
	defer func() { _ = os.Remove(tarPath) }()
	if err := tar.Close(); err != nil {
		return fmt.Errorf("loading image %s: %w", imageRef, err)
	}
	if err := dockerSave(ctx, imageRef, tarPath); err != nil {
		return fmt.Errorf("loading image %s: %w", imageRef, err)
	}
	for _, node := range needing {
		f, err := os.Open(tarPath)
		if err != nil {
			return fmt.Errorf("loading image %s into node %s: %w", imageRef, node.String(), err)
		}
		err = nodeutils.LoadImageArchive(node, f)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("loading image %s into node %s: %w (was the image built for the node's platform?)", imageRef, node.String(), err)
		}
	}
	return nil
}

// BuildImage implements provider.ImageBuilder: one docker build against
// the daemon LoadImage later imports from, so the reference this tags is
// the one the cluster's nodes receive. --provenance=false keeps the
// built image single-platform regardless of the daemon's image store, so
// the save/import path stays the simple one.
func (p *Provisioner) BuildImage(ctx context.Context, ref, contextDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ref == "" || contextDir == "" {
		return fmt.Errorf("building an image: no reference or no context directory")
	}
	run := p.dockerRun()
	if _, err := run(ctx, "build", "--provenance=false", "-t", ref, contextDir); err != nil {
		return fmt.Errorf("building the image %s from %s: %w", ref, contextDir, err)
	}
	return nil
}

// CheckBuildPrereq implements provider.BuildPrereqChecker: `docker
// build` resolves the buildx CLI plugin at invocation, so `docker
// buildx version` — the same resolution, DOCKER_CONFIG included, no
// daemon needed — names a missing plugin before any cluster exists
// instead of failing every BuildImage mid-run.
func (p *Provisioner) CheckBuildPrereq(ctx context.Context) error {
	run := p.dockerRun()
	if _, err := run(ctx, "buildx", "version"); err != nil {
		// A canceled context is the caller's, not a missing plugin.
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("the buildx CLI plugin is not discoverable (docker buildx version failed): %w — install it (https://github.com/docker/buildx#installing)", err)
	}
	return nil
}

// PullImage implements provider.ImagePuller: one crictl pull per node
// container, through the node's own containerd — the runtime the
// kubelet pulls from — so a pod referencing the image starts without
// pull delay on any node. Node containers resolve through kind's
// labels like the control-plane lookup; the typed reference arrives
// as crictl's own argv element, never through a shell. Idempotent:
// crictl reports an up-to-date image as success.
func (p *Provisioner) PullImage(ctx context.Context, cluster string, imageRef string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if imageRef == "" {
		return fmt.Errorf("pulling an image onto the nodes of %s: no reference", cluster)
	}
	run := p.dockerRun()
	ids, err := clusterNodeContainerIDs(ctx, run, cluster)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := run(ctx, "exec", id, "crictl", "pull", imageRef); err != nil {
			return fmt.Errorf("pulling %s onto a node of cluster %s: %w", imageRef, cluster, err)
		}
	}
	return nil
}

// clusterNodeContainerIDs resolves every node container of a cluster
// through kind's labels, in one context-aware docker ps.
func clusterNodeContainerIDs(ctx context.Context, run dockerRunner, cluster string) ([]string, error) {
	out, err := run(ctx, "ps",
		"--filter", "label="+kindClusterLabel+"="+cluster,
		"--format", "{{.ID}}")
	if err != nil {
		return nil, fmt.Errorf("looking up the node containers of cluster %s: %w", cluster, err)
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if id := strings.TrimSpace(line); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no running node containers found for kind cluster %q", cluster)
	}
	return ids, nil
}

// nodeContainerIDs selects the cluster's node container IDs through
// kind's labels, in one context-aware docker ps over stopped containers
// too: kind lists stopped clusters, and their identities stay
// selectable. The selection runs with --no-trunc, so the IDs are the
// immutable full runtime identities the verified deletion validates
// against and removes — never names, and never prefixes.
func nodeContainerIDs(ctx context.Context, run dockerRunner, cluster string) ([]string, error) {
	out, err := run(ctx, "ps", "-a", "--no-trunc",
		"--filter", "label="+kindClusterLabel+"="+cluster,
		"--format", "{{.ID}}")
	if err != nil {
		return nil, fmt.Errorf("listing the node containers of cluster %s: %w", cluster, err)
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if id := strings.TrimSpace(line); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// ProbeTCPFromNode implements provider.TCPProber: it connects from the
// cluster's control-plane node container, via one non-privileged
// docker exec (a TCP connect needs no privileges; kind's own node exec
// path always adds them). Both Docker invocations run under ctx, and
// each connect attempt is bounded by coreutils timeout inside the
// container, so a silently-dropping endpoint is cut off at two
// seconds. The typed endpoint never reaches a shell: the script is a
// static constant and the address and port arrive as its own argv
// elements; scoped addresses and out-of-range ports are refused before
// Docker is invoked at all.
func (p *Provisioner) ProbeTCPFromNode(ctx context.Context, cluster string, addr netip.Addr, port int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateProbeEndpoint(addr, port); err != nil {
		return err
	}
	run := p.dockerRun()
	containerID, err := controlPlaneContainerID(ctx, run, cluster, false)
	if err != nil {
		return err
	}
	endpoint := netip.AddrPortFrom(addr, uint16(port))
	if _, err := run(ctx, "exec", containerID, "bash", "-c", connectScript, "connect", addr.String(), strconv.Itoa(port)); err != nil {
		return fmt.Errorf("connecting to %s from the control-plane node of cluster %s: %w",
			endpoint, cluster, err)
	}
	return nil
}

// ControlPlaneContainerID implements provider.Provisioner: the Docker
// container ID of the cluster's control-plane node, resolved through
// kind's labels like the probe's control-plane lookup, but over stopped
// containers too — kind lists stopped clusters as candidates, and a
// stopped cluster is still deletable, so its identity must resolve.
// Docker assigns the ID at container creation; nothing the cluster or
// its kubeconfig carries can change it, which is what delete's
// ownership binding needs.
func (p *Provisioner) ControlPlaneContainerID(ctx context.Context, cluster string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	run := p.dockerRun()
	return controlPlaneContainerID(ctx, run, cluster, true)
}

// ControlPlaneAPIEndpoints implements
// provider.ControlPlaneAPIEndpointResolver: the control-plane node's
// addresses on the network Docker recorded the node created on, each
// with kind's internal API port. The lookup is the same one the probe
// connects through, so the corroborated endpoint and the probed node
// are one container; a cluster whose own kubernetes service endpoint
// disagrees with these is refused (stale, tampered with, or not a kind
// creation), never probed anyway.
func (p *Provisioner) ControlPlaneAPIEndpoints(ctx context.Context, cluster string) ([]netip.AddrPort, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	addrs, err := p.controlPlaneNodeAddresses(ctx, cluster)
	if err != nil {
		return nil, err
	}
	endpoints := make([]netip.AddrPort, 0, len(addrs))
	for _, addr := range addrs {
		endpoints = append(endpoints, netip.AddrPortFrom(addr, kindAPIServerInternalPort))
	}
	return endpoints, nil
}

// kindAPIServerInternalPort mirrors kind's internal
// APIServerInternalPort (kind keeps it in an unimportable package):
// the kubeadm bind port kind configures on every cluster it creates,
// which the cluster's own kubernetes service endpoint points at.
// kind's behavior is the contract; the cross-cluster check's endpoint
// corroboration fails loudly on a real cluster if the mirror drifts.
const kindAPIServerInternalPort = 6443

// controlPlaneNodeAddresses returns the addresses Docker reports for
// the cluster's control-plane node on the network it was created on —
// from Docker's own record (HostConfig.NetworkMode, unchanged by
// later attachments), never this process's environment, since
// re-deriving kind's create-time network override from the verify
// shell can only guess. Only the recorded network's entry is read: an
// address on another attachment need not identify the same node, and
// a node missing the recorded network or attachment is an error,
// never a guess.
func (p *Provisioner) controlPlaneNodeAddresses(ctx context.Context, cluster string) ([]netip.Addr, error) {
	run := p.dockerRun()
	containerID, err := controlPlaneContainerID(ctx, run, cluster, false)
	if err != nil {
		return nil, err
	}
	out, err := run(ctx, "inspect", "--format", nodeNetworksFormat, containerID)
	if err != nil {
		return nil, fmt.Errorf("reading the addresses of the control-plane node of cluster %s: %w", cluster, err)
	}
	var inspect dockerNodeNetworks
	if err := json.Unmarshal(out, &inspect); err != nil {
		return nil, fmt.Errorf("reading the addresses of the control-plane node of cluster %s: the docker inspect network fields do not decode: %w", cluster, err)
	}
	if inspect.CreateNetwork == "" {
		return nil, fmt.Errorf("reading the addresses of the control-plane node of cluster %s: docker reports no network it was created on (it is attached to: %s)",
			cluster, describeNetworkNames(inspect.Networks))
	}
	attachment, attached := inspect.Networks[inspect.CreateNetwork]
	if !attached {
		return nil, fmt.Errorf("the control-plane node of cluster %s was created on network %q but is not attached to it (it is attached to: %s)",
			cluster, inspect.CreateNetwork, describeNetworkNames(inspect.Networks))
	}
	var addrs []netip.Addr
	for _, field := range []string{attachment.IPv4, attachment.IPv6} {
		if field == "" {
			continue
		}
		addr, err := netip.ParseAddr(field)
		if err != nil {
			return nil, fmt.Errorf("parsing an address of the control-plane node of cluster %s on network %q: %q is not an IP: %w", cluster, inspect.CreateNetwork, field, err)
		}
		addrs = append(addrs, addr)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("the control-plane node of cluster %s reports no address on the network it was created on (%q)", cluster, inspect.CreateNetwork)
	}
	return addrs, nil
}

// dockerNodeNetworks is what the inspect decodes: the network the
// node was created on and its per-network attachment map.
type dockerNodeNetworks struct {
	// CreateNetwork is Docker's HostConfig.NetworkMode: the --net the
	// container was created with, which Docker leaves unchanged when
	// further attachments are added later.
	CreateNetwork string `json:"mode"`
	// Networks is the per-network attachment map keyed by network name.
	Networks map[string]dockerNetworkAttachment `json:"networks"`
}

// dockerNetworkAttachment is one entry of the inspect network map.
type dockerNetworkAttachment struct {
	IPv4 string `json:"IPAddress"`
	IPv6 string `json:"GlobalIPv6Address"`
}

// nodeNetworksFormat is the docker inspect format emitting, as one
// JSON object, the network the container was created on and its
// per-network attachment map. JSON keeps each address attributable to
// exactly one network: kind's comma-joined template could merge one
// network's IPv6 with the next network's IPv4.
const nodeNetworksFormat = `{"mode":{{json .HostConfig.NetworkMode}},"networks":{{json .NetworkSettings.Networks}}}`

// describeNetworkNames renders the attached network names, sorted for
// a stable message.
func describeNetworkNames(networks map[string]dockerNetworkAttachment) string {
	names := make([]string, 0, len(networks))
	for name := range networks {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// controlPlaneContainerID resolves a cluster's control-plane node
// container through kind's labels, in one context-aware docker ps. The
// lookup runs with --no-trunc, so what it returns is the full
// container ID the runtime assigned — the identity delete's proof
// records and compares; the docker CLI's default truncated form is a
// prefix, and a prefix can resolve to a different container.
// allStates includes stopped containers: kind lists stopped clusters,
// and the delete proof must resolve their identity too, while the probe
// paths need a running node and keep the stricter lookup.
func controlPlaneContainerID(ctx context.Context, run dockerRunner, cluster string, allStates bool) (string, error) {
	args := []string{"ps"}
	if allStates {
		args = append(args, "-a")
	}
	args = append(args, "--no-trunc",
		"--filter", "label="+kindClusterLabel+"="+cluster,
		"--filter", "label="+kindNodeRoleLabel+"="+constants.ControlPlaneNodeRoleValue,
		"--format", "{{.ID}}")
	out, err := run(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("looking up the control-plane container of cluster %s: %w", cluster, err)
	}
	containerID := firstLine(out)
	if containerID == "" {
		return "", fmt.Errorf("no control-plane container found for kind cluster %q", cluster)
	}
	return containerID, nil
}

// The Docker labels kind's provider puts on every node container,
// mirrored here because kind keeps them in an internal package. They
// are kind's stable public contract.
const (
	kindClusterLabel  = "io.x-k8s.kind.cluster"
	kindNodeRoleLabel = "io.x-k8s.kind.role"
)

// fullContainerIDLen is the length of a Docker container ID as the
// daemon assigns it: 64 lowercase hex characters. The docker CLI's
// --format {{.ID}} prints a 12-character prefix unless --no-trunc is
// passed, and a prefix is not an identity: the CLI resolves it to
// whichever container matches, so acting on a prefix can act on a
// different container than the one the caller verified.
const fullContainerIDLen = 64

// isFullContainerID reports whether id is a full Docker container ID.
// Anything else — a truncated prefix, a container name, garbage — fails
// the verified boundary's checks rather than being removed or compared
// as though it named one container.
func isFullContainerID(id string) bool {
	if len(id) != fullContainerIDLen {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// connectScript is the node-side connect: a bounded retry loop around
// bash's /dev/tcp — kind node images are distroless, so no connect
// tool exists — and the retry window exists because kube-proxy needs a
// beat to program a freshly created NodePort. The endpoint is passed
// as argv after the script (bash's quoted "$1"/"$2"), never
// interpolated into it. Each attempt is its own bash under coreutils
// timeout, so the bound reaches the blocked connect itself.
const connectScript = `for i in $(seq 1 20); do
	if timeout 2 bash -c 'exec 3<>/dev/tcp/"$1"/"$2"' connect "$1" "$2" 2>/dev/null; then
		echo connected
		exit 0
	fi
	sleep 1
done
echo "could not connect to $1:$2"
exit 1`

// validateProbeEndpoint refuses endpoints that cannot be probed safely,
// before Docker is invoked at all: a scoped address (its zone is not a
// routable node address) and a port outside the valid range.
func validateProbeEndpoint(addr netip.Addr, port int) error {
	if addr.Zone() != "" {
		return fmt.Errorf("refusing to connect to the scoped address %s: a zone is not a routable node address", addr)
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("refusing to connect to port %d: outside the valid range 1-65535", port)
	}
	return nil
}

// dockerRunner runs one Docker CLI invocation under ctx and returns
// its stdout; a failed invocation's stderr rides in the returned
// error. It is a Provisioner field so the Docker boundary is testable
// without a daemon.
type dockerRunner func(ctx context.Context, args ...string) ([]byte, error)

func runDocker(ctx context.Context, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return out, fmt.Errorf("%w: %s", err, commandTail(exitErr.Stderr))
		}
	}
	return out, err
}

func (p *Provisioner) dockerRun() dockerRunner {
	if p.docker != nil {
		return p.docker
	}
	return runDocker
}

func firstLine(out []byte) string {
	s := strings.TrimSpace(string(out))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

// localImageID resolves an image reference to its local daemon's ID —
// the content identity kind load compares nodes against.
func localImageID(imageRef string) (string, error) {
	out, err := exec.Command("docker", "image", "inspect", "-f", "{{ .Id }}", imageRef).Output()
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return "", errors.New("docker image inspect returned no ID")
	}
	return id, nil
}

func dockerSave(ctx context.Context, imageRef, dest string) error {
	cmd := exec.CommandContext(ctx, "docker", "save", "-o", dest, imageRef)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker save %s: %w: %s", imageRef, err, commandTail(out))
	}
	return nil
}

// commandTail renders the tail of a failed command's output, on one
// line: enough to name the cause without dumping a whole build log.
func commandTail(out []byte) string {
	s := strings.Join(strings.Fields(string(out)), " ")
	if len(s) > 400 {
		s = "…" + s[len(s)-400:]
	}
	return s
}

func (p *Provisioner) exists(name string) (bool, error) {
	names, err := p.prov.List()
	if err != nil {
		return false, fmt.Errorf("listing kind clusters: %w", err)
	}
	for _, n := range names {
		if n == name {
			return true, nil
		}
	}
	return false, nil
}

// verifyKubeconfig verifies what kind actually wrote, without
// repairing it: kind merges into an existing destination and creates
// missing parent directories 0755, so what kind produced — not what
// it was asked to produce — must pass the private, caller-owned,
// non-symlink checks. There is deliberately no corrective chmod: that
// would itself be a write to an unverified file.
func verifyKubeconfig(path string) error {
	if path == "" {
		return nil
	}
	if err := fscheck.CheckPrivateFile(path); err != nil {
		return fmt.Errorf("kubeconfig %s is not a private, caller-owned file: %w", path, err)
	}
	if err := fscheck.CheckManagedDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("kubeconfig directory for %s: %w", path, err)
	}
	return nil
}

// controlPlaneTaintPatch suppresses kubeadm's control-plane taint on
// worker-bearing clusters. kind removes node-role.kubernetes.io/
// control-plane:NoSchedule itself, but only after create and only on
// single-node clusters — and its removal step fails when the taint is
// already absent, so the patch must never apply to the default shape.
// With worker nodes the taint would stay, and OpenShift's operators
// (the service-ca operator among them) tolerate the master-keyed
// taint, not kind's control-plane-keyed one: the substrate's
// control-plane node is the schedulable master the profile schedules
// against — the same truth the machine-config layer's
// mastersSchedulable=true Scheduler object records.
const controlPlaneTaintPatch = `apiVersion: kubeadm.k8s.io/v1beta4
kind: InitConfiguration
nodeRegistration:
  taints: []
`

func clusterConfig(opts provider.CreateOptions) *v1alpha4.Cluster {
	// One control-plane node always first, then the requested worker
	// nodes — all on the same pinned image, so an opt-in worker is
	// byte-identical to the control-plane node except for its role.
	// A negative count is tolerated as zero workers (the loop runs
	// zero iterations, and the max keeps make's capacity
	// non-negative); config.ValidateCreate is what refuses negatives.
	nodes := make([]v1alpha4.Node, 0, max(1, opts.Workers+1))
	nodes = append(nodes, v1alpha4.Node{
		Role:  v1alpha4.ControlPlaneRole,
		Image: opts.NodeImage,
	})
	for i := 0; i < opts.Workers; i++ {
		nodes = append(nodes, v1alpha4.Node{
			Role:  v1alpha4.WorkerRole,
			Image: opts.NodeImage,
		})
	}
	cfg := &v1alpha4.Cluster{
		TypeMeta: v1alpha4.TypeMeta{Kind: "Cluster", APIVersion: "kind.x-k8s.io/v1alpha4"},
		Name:     opts.Name,
		Nodes:    nodes,
	}
	// Only worker-bearing clusters carry the patch: the default shape
	// stays byte-identical to the cluster kind-ocp has always created
	// (where kind itself removes the taint after create).
	if opts.Workers > 0 {
		cfg.KubeadmConfigPatches = []string{controlPlaneTaintPatch}
	}
	return cfg
}

// dockerAvailable names which Docker prerequisite is missing and what
// to do about it: the CLI on PATH, or the daemon's reachability from
// that CLI (DOCKER_HOST names the override in effect, not necessarily
// the endpoint — a Docker context can choose that too). New calls it
// before anything else, so the first failure is this message, not a
// mid-run docker error.
func dockerAvailable() error {
	if _, err := exec.LookPath("docker"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("docker CLI not on PATH — install Docker: https://docs.docker.com/get-docker/")
		}
		// Not a missing binary (a relative PATH entry, a permission
		// gap): the lookup error names the real fix.
		return fmt.Errorf("locating the docker CLI on PATH: %w", err)
	}
	if out, err := exec.Command("docker", "info").CombinedOutput(); err != nil {
		host := os.Getenv("DOCKER_HOST")
		if host == "" {
			host = "unset"
		}
		return fmt.Errorf("the Docker daemon is not reachable from the docker CLI (docker info failed; DOCKER_HOST override %s): %w: %s",
			host, err, commandTail(out))
	}
	return nil
}

// kindLogger adapts *slog.Logger to kind's logging interface; kind's
// default is a no-op logger.
type kindLogger struct{ log *slog.Logger }

func (a kindLogger) Warn(msg string)                  { a.log.Warn(msg) }
func (a kindLogger) Warnf(format string, args ...any) { a.log.Warn(fmt.Sprintf(format, args...)) }
func (a kindLogger) Error(msg string)                 { a.log.Error(msg) }
func (a kindLogger) Errorf(format string, args ...any) {
	a.log.Error(fmt.Sprintf(format, args...))
}

// kindLevelInfo is kind's level for user-facing progress; V(1)+ is
// debug and trace detail.
const kindLevelInfo = log.Level(0)

// V implements kind's log.Logger: kind logs the raw kubeadm config
// (which contains the bootstrap token) at V(2) and the kubeadm
// init/join output at V(3), so everything above level 0 is discarded
// and credential material never reaches the default log.
func (a kindLogger) V(level log.Level) log.InfoLogger {
	if level <= kindLevelInfo {
		return kindInfoLogger(a)
	}
	return log.NoopInfoLogger{}
}

type kindInfoLogger struct{ log *slog.Logger }

func (a kindInfoLogger) Enabled() bool                    { return true }
func (a kindInfoLogger) Info(msg string)                  { a.log.Info(msg) }
func (a kindInfoLogger) Infof(format string, args ...any) { a.log.Info(fmt.Sprintf(format, args...)) }
