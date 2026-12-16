//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/config"
	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/stackrox/kind-ocp/kindocp"
)

// fetchRegressionLayers is the two layers whose interaction the
// regression covers. It needs neither OLM nor node-labels, so the CRD
// fetch is the failing create's only outbound HTTPS request. The
// four-layer happy path lives in openshift_api_crds_test.go.
var fetchRegressionLayers = []string{"config-openshift", "openshift-api-crds"}

// TestSecondCreateWithoutCacheAndNetwork is the fetch-failure
// regression: after a successful create, a second create with the CRD
// cache removed and the pinned fetch unreachable must fail in
// openshift-api-crds with the fetch error while the cluster keeps the
// real CRDs. Before the fix, config-openshift's server-side apply
// overwrote the real CRDs with placeholders before the fetch failed.
//
// The second create runs as the CLI in a subprocess because the
// unreachability is scoped with proxy environment variables, which
// http.DefaultTransport reads once per process: a fresh process reads
// them fresh, the same way a user's shell would.
func TestSecondCreateWithoutCacheAndNetwork(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	cluster := prefix + "-1"
	stateRoot := filepath.Join(t.TempDir(), "state")

	crdFetch := func(cfg *config.Config) {
		cfg.Profiles = map[string]config.Profile{"crd-fetch": {Layers: fetchRegressionLayers}}
		cfg.Profile = "crd-fetch"
	}
	client, _ := testClientAt(t, prefix, stateRoot, crdFetch, nil)
	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })

	// 1. A successful create; the CRDs are fetched into a cold cache.
	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(records) != 1 || records[0].Status != kindocp.RecordStatusComplete {
		t.Fatalf("records = %+v, want one complete record", records)
	}
	kcPath, err := client.Kubeconfig(ctx, cluster)
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	kubeClient, err := kube.NewClient(kcPath)
	if err != nil {
		t.Fatalf("building kube client: %v", err)
	}
	realCRD, err := kubeClient.Dynamic.Resource(crdGVR).Get(ctx, "infrastructures.config.openshift.io", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the infrastructures CRD: %v", err)
	}
	requireRealCRD(t, realCRD, "infrastructures.config.openshift.io", "after the first create")

	// 2. Remove the layer's cache so the next create must fetch again.
	cacheDir := filepath.Join(client.StateRoot(), "cache", openshiftapicrds.Name)
	if err := os.RemoveAll(cacheDir); err != nil {
		t.Fatalf("removing the CRD cache: %v", err)
	}

	// 3. The second create, as the CLI in a subprocess with the pinned
	// fetch unreachable: a local proxy refuses every request. The
	// two-layer profile means the CRD fetch is the run's only outbound
	// HTTPS request (the kind reuse and the apiserver on 127.0.0.1 are
	// exempt through NO_PROXY).
	bin := buildKindOcp(t)
	cfgFile := writeCreateConfig(t, prefix, stateRoot)
	proxy := newRefusingProxy(t)

	cmd := exec.Command(bin, "create", "--config", cfgFile)
	cmd.Env = append(os.Environ(),
		"HTTPS_PROXY="+proxy.URL,
		"NO_PROXY=localhost,127.0.0.1",
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the second create succeeded with the CRD cache removed and the fetch unreachable;\noutput:\n%s", out)
	}

	output := string(out)
	for _, want := range []string{
		"openshift-api-crds",
		"fetching manifest",
		"https://raw.githubusercontent.com/openshift/api/" + openshiftapicrds.ModuleCommit,
	} {
		if !strings.Contains(output, want) {
			t.Errorf("the second create's output does not mention %q:\n%s", want, output)
		}
	}

	// 5. The cluster kept the real CRDs — the whole point of the fix:
	// the annotation, the root schema's properties, no placeholder
	// root marker.
	surviving, err := kubeClient.Dynamic.Resource(crdGVR).Get(ctx, "infrastructures.config.openshift.io", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-reading the infrastructures CRD after the failed create: %v", err)
	}
	requireRealCRD(t, surviving, "infrastructures.config.openshift.io", "after the failed second create")

	// The singletons and their status survived too.
	infra, err := kubeClient.Dynamic.Resource(configGVR).Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading Infrastructure/cluster after the failed create: %v", err)
	}
	if platformStatus, found, _ := unstructured.NestedMap(infra.Object, "status", "platformStatus"); !found || len(platformStatus) == 0 {
		t.Errorf("Infrastructure/cluster status.platformStatus lost across the failed second create")
	}

	// 6. The record is honestly pending (the run died mid-layer); the
	// cluster is degraded only in that the record did not complete,
	// which a later successful create converges.
	list, err := client.List(ctx)
	if err != nil {
		t.Fatalf("list after the failed create: %v", err)
	}
	if len(list) != 1 || list[0].Status != kindocp.RecordStatusPending {
		t.Errorf("record after the failed create = %+v, want one pending record", list)
	}
	results, err := client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify after the failed create: %v", err)
	}
	var layerCheck *kindocp.CheckResult
	for i := range results {
		if results[i].Check == "layer:openshift-api-crds" {
			layerCheck = &results[i]
		}
	}
	if layerCheck == nil {
		t.Fatalf("verify results carry no layer:openshift-api-crds check: %+v", results)
	}
	if layerCheck.Status != kindocp.StatusPass {
		t.Errorf("layer:openshift-api-crds = %s (%s); the real CRDs survived, so the layer's own check must pass",
			layerCheck.Status, layerCheck.Detail)
	}
}

// buildKindOcp builds the CLI into a scratch directory (the second
// create runs as the real CLI in a subprocess; see the test for why).
func buildKindOcp(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "kind-ocp")
	cmd := exec.Command("go", "build", "-o", bin, "github.com/stackrox/kind-ocp/cmd/kind-ocp")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the kind-ocp CLI: %v:\n%s", err, out)
	}
	return bin
}

// writeCreateConfig writes the subprocess's config: same prefix,
// profile, and state root as the first create, so it reuses (not
// replaces) the cluster.
func writeCreateConfig(t *testing.T, prefix, stateRoot string) string {
	t.Helper()
	content := fmt.Sprintf(`count: 1
prefix: %s
stateRoot: %s
profile: crd-fetch
profiles:
  crd-fetch:
    layers: [%s]
`, prefix, stateRoot, strings.Join(fetchRegressionLayers, ", "))
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// newRefusingProxy starts a local proxy that refuses every request —
// CONNECT tunnels included — without dialing anywhere, so the failing
// create's one outbound HTTPS request fails regardless of upstream
// network policy. Local traffic never reaches it: NO_PROXY exempts
// 127.0.0.1.
func newRefusingProxy(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, fmt.Sprintf("%s %s: no upstream for this test", r.Method, r.Host), http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	return srv
}
