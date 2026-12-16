//go:build integration

// Package integration holds kind-ocp's Docker-gated integration tests
// (build tag "integration"), run via `make integration` — or the split
// targets `make integration-core` / `make integration-proofs` that CI
// runs — plus one untagged contract test (ci_contract_test.go) that
// guards the CI configuration itself and runs in `make test` with no
// Docker.
package integration

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/builtin"
	"github.com/guzalv/kind-ocp/internal/kube"
	kindprov "github.com/guzalv/kind-ocp/internal/provider/kind"
	"github.com/guzalv/kind-ocp/kindocp"
	"github.com/guzalv/kind-ocp/layers"
)

// dockerAvailable reports whether the daemon answers `docker info`,
// killed at daemonQueryTimeout when it does not: a wedged daemon is
// unavailable — locally the gate skips, in CI it fails — exactly the
// split requireDocker documents, never an open-ended hang.
func dockerAvailable() bool {
	ctx, cancel := context.WithTimeout(context.Background(), daemonQueryTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "docker", "info").Run() == nil
}

// requireDocker is the suite's Docker gate, and the split is the
// point. Locally, an unavailable daemon skips the test with a clear
// message. In CI — every GitHub Actions runner sets CI=true — an
// unavailable daemon fails it instead: this suite is what the
// integration job exists to run, so a green run that skipped every
// test would be a false pass, indistinguishable in the job log from
// a real one. A skipped CI run is a red run.
func requireDocker(t *testing.T) {
	t.Helper()
	if dockerAvailable() {
		return
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("Docker is not available in CI (CI=%q): the integration suite fails rather than skip — a green run that proved nothing is worse than a red one", os.Getenv("CI"))
	}
	t.Skip("Docker is not available; skipping integration test (local only — under CI this gate is fatal)")
}

// randomPrefix returns a fresh per-test prefix inside this binary's
// run family: kindocp-it-<runToken>-<test>. A fixed, pre-deleted
// prefix hides failures behind leftovers from earlier runs; the
// random per-test part starts every test from provably empty state,
// and the run token — fresh per test binary, KIND_OCP_IT_RUN_TOKEN
// to override — lets the daemon preflight match this run's own
// containers and only this run's: every other kind-ocp-prefixed
// container on the shared daemon is foreign and only warned about.
func randomPrefix(t *testing.T) string {
	t.Helper()
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s-%s-%s", integrationPrefixTag, runToken, hex.EncodeToString(b[:]))
}

// cliBinary builds the kind-ocp CLI for tests that exercise the real
// command-line surface (list's consumer contract, end to end).
func cliBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "kind-ocp")
	// go test runs the test binary from this package's directory.
	build := exec.Command("go", "build", "-o", bin, "../../cmd/kind-ocp")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the CLI: %v (%s)", err, out)
	}
	return bin
}

// kindOcpEnv is the test process environment without KIND_OCP_*
// variables, so the CLI binary reads only its explicit flags.
func kindOcpEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "KIND_OCP_") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// testClient builds a kindocp.Client against a real kind provisioner with an
// isolated prefix and state root.
func testClient(t *testing.T, prefix string) (*diagnosticsClient, *config.Config) {
	t.Helper()
	return testClientAt(t, prefix, filepath.Join(t.TempDir(), "state"), nil, nil)
}

// testClientAt is testClient with a caller-chosen state root (for tests
// that need two clients over the same root), an optional config tweak
// applied before the client snapshots the config, and an optional layer
// registry (nil: the builtin one). The client is the suite's
// diagnosticsClient: a failing test's cleanup captures the live
// cluster state into the log before Delete removes it.
func testClientAt(t *testing.T, prefix, stateRoot string, tweak func(*config.Config), reg *layers.Registry) (*diagnosticsClient, *config.Config) {
	t.Helper()

	count := 1
	prefixCopy := prefix
	profileCopy := "minimal"
	cfg, err := config.Resolve(config.Flags{
		Prefix:  &prefixCopy,
		Count:   &count,
		Profile: &profileCopy,
	}, config.Env{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateRoot = stateRoot
	if tweak != nil {
		tweak(cfg)
	}
	if reg == nil {
		reg = builtin.NewRegistry()
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	prov, err := kindprov.New(log)
	if err != nil {
		t.Fatalf("Docker required for integration tests: %v", err)
	}
	client, err := kindocp.New(kindocp.Options{
		Config:      cfg,
		Registry:    reg,
		Provisioner: prov,
		Log:         log,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &diagnosticsClient{Client: client, t: t, prefix: prefix}, cfg
}

// TestCreateDeleteLifecycle exercises the minimal-profile lifecycle end to
// end on a real Docker daemon: create, list, kubeconfig, verify, delete, and
// — the PoC's stale-state bug — a create after delete starting clean.
func TestCreateDeleteLifecycleMinimal(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	client, cfg := testClient(t, prefix)
	cluster := prefix + "-1"

	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() {
		// Recovery mode: the cleanup must reclaim this test's own
		// clusters whatever shape a failed create left behind — an
		// unbound record or a retain-kept half-created cluster is
		// exactly what plain delete refuses.
		_, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true})
	})

	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(records) != 1 || records[0].Name != cluster {
		t.Fatalf("records = %+v, want one record for %s", records, cluster)
	}
	if records[0].Context != "kind-"+cluster {
		t.Errorf("context = %q, want %q (kind context rule)", records[0].Context, "kind-"+cluster)
	}
	if records[0].Profile != "minimal" || len(records[0].Layers) != 0 {
		t.Errorf("record = %+v, want minimal profile with no layers", records[0])
	}

	kcPath, err := client.Kubeconfig(ctx, cluster)
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	info, err := os.Stat(kcPath)
	if err != nil {
		t.Fatalf("kubeconfig stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("kubeconfig perms = %o, want 0600", perm)
	}

	infos, err := client.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(infos) != 1 || infos[0].Name != cluster ||
		infos[0].State != "running" || !infos[0].Managed || infos[0].Profile != "minimal" {
		t.Fatalf("list = %+v, want one running managed %s", infos, cluster)
	}

	// The real CLI over the same state: list renders the table by
	// default and the same inventory as JSON, and the JSON's kubeconfig
	// is the path the kubeconfig command prints.
	bin := cliBinary(t)
	cliBase := []string{"--config", "", "--prefix", prefix, "--state-root", cfg.StateRoot}
	runCLI := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = kindOcpEnv()
		out, err := cmd.Output()
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				t.Fatalf("kind-ocp %s: %v (%s)", args, err, ee.Stderr)
			}
			t.Fatalf("kind-ocp %s: %v", args, err)
		}
		return string(out)
	}

	table := runCLI(append([]string{"list"}, cliBase...)...)
	var tableNames []string
	for _, line := range strings.Split(strings.TrimSuffix(table, "\n"), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			tableNames = append(tableNames, fields[0])
		}
	}
	if len(tableNames) < 1 || tableNames[0] != "NAME" {
		t.Fatalf("list table = %q, want the header first", table)
	}
	tableNames = tableNames[1:]
	slices.Sort(tableNames)

	jsonOut := runCLI(append([]string{"list", "-o", "json"}, cliBase...)...)
	var jsonClusters []map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &jsonClusters); err != nil {
		t.Fatalf("parsing list -o json output %q: %v", jsonOut, err)
	}
	var jsonNames []string
	for _, c := range jsonClusters {
		jsonNames = append(jsonNames, fmt.Sprint(c["name"]))
	}
	slices.Sort(jsonNames)
	if !slices.Equal(tableNames, jsonNames) {
		t.Errorf("list -o json cluster set = %v, want the table's %v", jsonNames, tableNames)
	}
	if len(jsonClusters) != 1 || jsonClusters[0]["name"] != cluster {
		t.Fatalf("list -o json = %v, want exactly %s", jsonClusters, cluster)
	}
	got := jsonClusters[0]
	// This plus the per-field checks below pins the exact field set.
	if len(got) != 7 {
		t.Errorf("list -o json fields = %v, want exactly seven", got)
	}
	if got["context"] != "kind-"+cluster || got["state"] != "running" ||
		got["record"] != "complete" || got["profile"] != "minimal" {
		t.Errorf("list -o json record = %v, want the running complete minimal %s", got, cluster)
	}
	if layers, ok := got["layers"].([]any); !ok || len(layers) != 0 {
		t.Errorf("list -o json layers = %v, want an empty array", got["layers"])
	}
	jsonKubeconfig, ok := got["kubeconfig"].(string)
	if !ok {
		t.Fatalf("list -o json kubeconfig = %v, want the state copy's path", got["kubeconfig"])
	}
	printed := strings.TrimSuffix(runCLI(append([]string{"kubeconfig", cluster}, cliBase...)...), "\n")
	if jsonKubeconfig != printed {
		t.Errorf("list -o json kubeconfig = %q, want the kubeconfig command's %q", jsonKubeconfig, printed)
	}
	if jsonKubeconfig != kcPath {
		t.Errorf("list -o json kubeconfig = %q, want the client's %q", jsonKubeconfig, kcPath)
	}

	results, err := client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	for _, r := range results {
		if r.Status != kindocp.StatusPass && !singleClusterSkipOK(r) {
			t.Errorf("check %s/%s = %s (%s), want PASS", r.Cluster, r.Check, r.Status, r.Detail)
		}
	}
	if len(results) == 0 {
		t.Fatal("verify produced no results")
	}

	deleted, err := client.Delete(ctx)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !slices.Equal(deleted, []string{cluster}) {
		t.Errorf("deleted = %v, want [%s]", deleted, cluster)
	}
	if _, err := os.Stat(client.StateRoot()); !os.IsNotExist(err) {
		t.Error("state dir must be gone after delete")
	}
	if deleted, err = client.Delete(ctx); err != nil || len(deleted) != 0 {
		t.Errorf("second delete = (%v, %v), want (none, nil)", deleted, err)
	}

	// 6. The PoC's stale-state bug: a create after delete starts clean.
	records, err = client.Create(ctx)
	if err != nil {
		t.Fatalf("re-create after delete: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("re-create records = %+v, want one", records)
	}

	records, err = client.Create(ctx)
	if err != nil {
		t.Fatalf("reconcile create: %v", err)
	}
	if len(records) != 1 || records[0].Name != cluster {
		t.Fatalf("reconcile records = %+v, want one %s", records, cluster)
	}
	if records[0].CreatedAt.IsZero() {
		t.Error("reconcile must carry the original CreatedAt, not zero it")
	}

	cs, err := kube.NewClientset(kcPath)
	if err != nil {
		t.Fatalf("building clientset from %s: %v", kcPath, err)
	}
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing nodes through exported kubeconfig: %v", err)
	}
	if len(nodes.Items) == 0 {
		t.Error("no nodes visible through the exported kubeconfig")
	}

	// 8. A cluster without a matching state record is rejected: a second
	// client over a different state root must refuse to reuse it — and
	// refuse to delete it too, leaving the cluster and this root's
	// records intact. Only the owning root's delete removes it (the
	// wrong-state-root refusal; --recover is the documented override).
	otherClient, _ := testClient(t, prefix)
	if _, err := otherClient.Create(ctx); err == nil ||
		!strings.Contains(err.Error(), "not managed by kind-ocp") {
		t.Fatalf("create through a foreign state root = %v, want an unmanaged-reuse rejection", err)
	}
	if _, err := otherClient.Delete(ctx); err == nil || !errors.Is(err, kindocp.ErrUnproven) {
		t.Fatalf("delete through a foreign state root = %v, want the unproven refusal", err)
	}
	if deleted, err := client.Delete(ctx); err != nil ||
		!slices.Equal(deleted, []string{cluster}) {
		t.Fatalf("delete through the owning root = (%v, %v), want ([%s], nil)", deleted, err, cluster)
	}
}

// TestSameNameReplacementRejected exercises the same-name replacement
// hazard on a real daemon: a cluster deleted through one state root
// and re-created under the same name through another must not be
// trusted by the first root's record. The record is bound to the
// cluster instance (kube-system UID); verify fails it explicitly and
// create refuses to reuse it.
func TestSameNameReplacementRejected(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	cluster := prefix + "-1"

	clientA, _ := testClient(t, prefix)
	if _, err := clientA.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = clientA.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })
	if _, err := clientA.Create(ctx); err != nil {
		t.Fatalf("create under root A: %v", err)
	}

	// Delete the cluster through a foreign root B, then re-create the
	// same name under it; root A's state is untouched. B cannot prove
	// it owns A's cluster, so its plain delete refuses and leaves both
	// the cluster and A's records intact — the recovery option is what
	// removes it.
	clientB, _ := testClient(t, prefix)
	if _, err := clientB.Delete(ctx); err == nil || !errors.Is(err, kindocp.ErrUnproven) {
		t.Fatalf("plain delete through the foreign root B = %v, want the unproven refusal", err)
	}
	if _, err := clientB.Delete(ctx, kindocp.DeleteOptions{Recover: true}); err != nil {
		t.Fatalf("recover delete through root B: %v", err)
	}
	t.Cleanup(func() { _, _ = clientB.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })
	if _, err := clientB.Create(ctx); err != nil {
		t.Fatalf("re-create under root B: %v", err)
	}

	results, err := clientA.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	var instanceFail int
	for _, r := range results {
		if r.Check == "instance-id" && r.Status == kindocp.StatusFail {
			instanceFail++
		}
		// The replacement cluster also skips the cross-cluster check:
		// its record failed verification, and this prefix holds one
		// cluster — both are the check's designed SKIP reasons.
		if r.Status != kindocp.StatusPass && r.Check != "instance-id" &&
			!(r.Check == "cross-cluster-nodeport" && r.Status == kindocp.StatusSkipped) {
			t.Errorf("unexpected FAIL/PASS-less check %s = %s (%s)", r.Check, r.Status, r.Detail)
		}
	}
	if instanceFail != 1 {
		t.Fatalf("instance-id FAIL count = %d, want 1 (results: %v)", instanceFail, results)
	}

	if _, err := clientA.Create(ctx); err == nil ||
		!strings.Contains(err.Error(), "different instance") {
		t.Fatalf("create through root A = %v, want a different-instance rejection", err)
	}

	// A's record is bound to the replaced-away instance, so plain
	// delete refuses; the recovery option removes the replacement.
	if _, err := clientA.Delete(ctx); err == nil || !errors.Is(err, kindocp.ErrUnproven) {
		t.Fatalf("plain delete through root A = %v, want the unproven refusal", err)
	}
	if deleted, err := clientA.Delete(ctx, kindocp.DeleteOptions{Recover: true}); err != nil ||
		!slices.Equal(deleted, []string{cluster}) {
		t.Fatalf("recover delete through root A = (%v, %v), want ([%s], nil)", deleted, err, cluster)
	}
}

// TestInterruptedCreateReplacementRejected exercises the
// interrupted-create replacement hazard on a real daemon: a create
// that dies before the cluster identity is recorded (here: a
// readiness timeout that fires before the first poll can answer)
// leaves an unbound pending record. A same-named replacement cluster
// — deleted and re-created through another state root — must not be
// adopted by the retry, verify must fail the record explicitly, and
// delete recovers.
func TestInterruptedCreateReplacementRejected(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	cluster := prefix + "-1"
	stateRootA := filepath.Join(t.TempDir(), "state-a")

	// Root A: the interrupted create. The readiness timeout is already
	// expired when the wait starts, so the run dies after the pending
	// record is written but before the identity is bound.
	nanoTimeout := func(cfg *config.Config) { cfg.Timeouts.NodeReady = time.Nanosecond }
	clientA, _ := testClientAt(t, prefix, stateRootA, nanoTimeout, nil)
	if _, err := clientA.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = clientA.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })
	if _, err := clientA.Create(ctx); err == nil ||
		!strings.Contains(err.Error(), "waiting for nodes Ready") {
		t.Fatalf("create under root A = %v, want a readiness timeout", err)
	}

	// Delete the cluster through a foreign root B and re-create the same
	// name under it; root A's state is untouched. B cannot prove
	// ownership of A's interrupted cluster, so its plain delete
	// refuses; the recovery option removes it.
	clientB, _ := testClient(t, prefix)
	if _, err := clientB.Delete(ctx); err == nil || !errors.Is(err, kindocp.ErrUnproven) {
		t.Fatalf("plain delete through the foreign root B = %v, want the unproven refusal", err)
	}
	if _, err := clientB.Delete(ctx, kindocp.DeleteOptions{Recover: true}); err != nil {
		t.Fatalf("recover delete through root B: %v", err)
	}
	t.Cleanup(func() { _, _ = clientB.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })
	if _, err := clientB.Create(ctx); err != nil {
		t.Fatalf("re-create under root B: %v", err)
	}

	// The retry must not adopt the replacement — nor anything else
	// carrying the name.
	retryA, _ := testClientAt(t, prefix, stateRootA, nil, nil)
	_, err := retryA.Create(ctx)
	if err == nil || !strings.Contains(err.Error(), "not bound to a cluster instance") {
		t.Fatalf("retry through root A = %v, want an unbound-record rejection", err)
	}
	if !strings.Contains(err.Error(), "delete and re-create") {
		t.Errorf("error %q must point at the recovery path", err)
	}

	results, err := retryA.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	var instanceFail, layerChecks int
	for _, r := range results {
		if r.Check == "instance-id" && r.Status == kindocp.StatusFail {
			instanceFail++
		}
		if strings.HasPrefix(r.Check, "layer:") {
			layerChecks++
		}
	}
	if instanceFail != 1 {
		t.Fatalf("instance-id FAIL count = %d, want 1 (results: %v)", instanceFail, results)
	}
	if layerChecks != 0 {
		t.Errorf("layer checks ran against an unverified cluster: %v", results)
	}

	// Delete through A: the unbound record proves nothing, so plain
	// delete refuses; the recovery option removes the cluster by
	// generated name.
	if _, err := retryA.Delete(ctx); err == nil || !errors.Is(err, kindocp.ErrUnproven) {
		t.Fatalf("plain delete through root A = %v, want the unproven refusal", err)
	}
	if deleted, err := retryA.Delete(ctx, kindocp.DeleteOptions{Recover: true}); err != nil ||
		!slices.Equal(deleted, []string{cluster}) {
		t.Fatalf("recover delete through root A = (%v, %v), want ([%s], nil)", deleted, err, cluster)
	}
}

// flakyLayer fails its first Apply and succeeds afterwards, so a create can
// be interrupted mid-layer on a real daemon (the builtin registry has no
// layers to fail yet).
type flakyLayer struct {
	failFirst bool
	applied   int
}

func (l *flakyLayer) Name() string { return "it-flaky" }

func (l *flakyLayer) Apply(_ context.Context, _ layers.Env) error {
	l.applied++
	if l.failFirst {
		l.failFirst = false
		return errors.New("flaky layer: first apply fails by design")
	}
	return nil
}

func (l *flakyLayer) Verify(_ context.Context, _ layers.Env) error { return nil }

// TestLayerFailureRetryConvergesSameInstance is the interrupted-create
// companion: a create interrupted mid-layer (after the
// identity is bound, before completion) must converge on a retry against
// the same instance, with the binding preserved.
func TestLayerFailureRetryConvergesSameInstance(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	cluster := prefix + "-1"

	flaky := &flakyLayer{failFirst: true}
	reg := layers.NewRegistry()
	if err := reg.Register(flaky); err != nil {
		t.Fatal(err)
	}
	fullProfile := func(cfg *config.Config) { cfg.Profile = "full" }
	client, _ := testClientAt(t, prefix, filepath.Join(t.TempDir(), "state"), fullProfile, reg)
	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })

	if _, err := client.Create(ctx); err == nil ||
		!strings.Contains(err.Error(), "layer it-flaky") {
		t.Fatalf("create = %v, want the layer failure", err)
	}

	kc, err := client.Kubeconfig(ctx, cluster)
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	cs, err := kube.NewClientset(kc)
	if err != nil {
		t.Fatalf("clientset: %v", err)
	}
	instanceBefore, err := kube.ClusterInstanceID(ctx, cs)
	if err != nil {
		t.Fatalf("reading the live instance: %v", err)
	}

	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(records) != 1 || records[0].Status != kindocp.RecordStatusComplete {
		t.Fatalf("retry records = %+v, want one complete record", records)
	}
	if records[0].InstanceID == "" || records[0].InstanceID != instanceBefore {
		t.Fatalf("retry record instanceID = %q, want the pre-retry instance %q", records[0].InstanceID, instanceBefore)
	}
	if flaky.applied != 2 {
		t.Errorf("layer applied %d times, want 2 (failed apply + retry)", flaky.applied)
	}

	results, err := client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	for _, r := range results {
		if r.Status != kindocp.StatusPass && !singleClusterSkipOK(r) {
			t.Errorf("check %s/%s = %s (%s), want PASS", r.Cluster, r.Check, r.Status, r.Detail)
		}
	}
}

// TestFailedCreateCleanupLeavesNothing is the create-failure orphan
// fix's proof, read from the orphan's side. The cleanup every
// cluster-creating test registers must fire on a create that FAILS
// too — proved here by letting the child subtest's registered cleanup
// itself perform the delete, then asserting from the parent, after
// the child returns and its cleanup has run, that nothing is left
// from three independent views: docker's own container listing
// (stopped containers included, kindocp's inventory not consulted),
// the state tree on disk, and the client's listed clusters. With no
// manual delete anywhere, those views pass only if the registered
// cleanup really reclaimed.
//
// The child drives the costliest shape to leak — the cluster is up
// and its record bound when flakyLayer's first apply kills the run —
// and asserts non-vacuity before returning: a create that failed
// before provisioning anything would make every "nothing remains"
// view in the parent pass for free. The raw state root is the
// parent's TempDir for the same reason: had the child owned it, its
// TempDir cleanup would wipe the per-prefix state dir the parent
// judges, regardless of the delete.
func TestFailedCreateCleanupLeavesNothing(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	cluster := prefix + "-1"
	stateRoot := filepath.Join(t.TempDir(), "state")

	flaky := &flakyLayer{failFirst: true}
	reg := layers.NewRegistry()
	if err := reg.Register(flaky); err != nil {
		t.Fatal(err)
	}
	fullProfile := func(cfg *config.Config) { cfg.Profile = "full" }
	client, _ := testClientAt(t, prefix, stateRoot, fullProfile, reg)

	t.Run("create fails; the registered cleanup reclaims", func(t *testing.T) {
		// The registration shape this test exists to prove: BEFORE
		// the create it guards, so the failure just provoked cannot
		// orphan it. This cleanup, not any manual delete, is what the
		// parent's three views below judge.
		t.Cleanup(func() {
			deleted, err := client.Delete(ctx)
			if err != nil {
				t.Errorf("the registered cleanup's delete: %v", err)
				return
			}
			if !slices.Equal(deleted, []string{cluster}) {
				t.Errorf("the registered cleanup's delete = %v, want [%s]", deleted, cluster)
			}
		})

		if _, err := client.Create(ctx); err == nil ||
			!strings.Contains(err.Error(), "layer it-flaky") {
			t.Fatalf("create = %v, want the it-flaky layer failure", err)
		}

		// Non-vacuity: the failed create left the costliest shape
		// behind — a running cluster with an honest pending record, a
		// state tree, and a docker container — or the registered
		// cleanup would have nothing to reclaim and the parent would
		// prove nothing.
		infos, err := client.List(ctx)
		if err != nil {
			t.Fatalf("list after the failed create: %v", err)
		}
		if len(infos) != 1 || infos[0].Name != cluster || infos[0].State != "running" ||
			!infos[0].Managed || infos[0].Status != kindocp.RecordStatusPending {
			t.Fatalf("list after the failed create = %+v, want one running managed pending %s", infos, cluster)
		}
		if _, err := os.Stat(client.StateRoot()); err != nil {
			t.Fatalf("the failed create left no state tree to reclaim: %v", err)
		}
		out, err := dockerOutput(ctx, "ps", "-a", "--format", "{{.Names}}", "--filter", "name="+prefix)
		if err != nil {
			t.Fatalf("listing containers under %s: %v", prefix, err)
		}
		if live := strings.Fields(out); len(live) == 0 {
			t.Fatalf("the failed create left no docker container under %s — the registered cleanup would prove nothing", prefix)
		} else {
			t.Logf("the failed create left %s, the shape the registered cleanup must reclaim", strings.Join(live, ", "))
		}
	})

	// The child has returned, so its registered cleanup has fired.
	// State goes by the client's own per-prefix dir — the directory
	// the delete reclaims — not the raw input root: that raw root is
	// test scaffolding under the parent's TempDir, and Delete leaves
	// it (correctly) standing.
	if _, err := os.Stat(client.StateRoot()); !os.IsNotExist(err) {
		t.Errorf("the state dir must be gone after the child's registered cleanup (stat err = %v)", err)
	}
	assertNoLeftoverContainers(t, prefix)
	infos, err := client.List(ctx)
	if err != nil {
		t.Fatalf("list after the child's registered cleanup: %v", err)
	}
	if len(infos) != 0 {
		t.Errorf("list after the child's registered cleanup = %+v, want no clusters", infos)
	}
}
