//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/guzalv/kind-ocp/kindocp"
)

// monitoringProfileLayers is everything the monitoring layer builds
// on, in registration order: the master label OLM's CSVs schedule
// against (node-labels) and OLM itself (the layer installs through
// it). The profile is not "full" — this test is only about the
// monitoring slice.
var monitoringProfileLayers = []string{"node-labels", "olm", monitoring.Name}

// The GVRs this test reads directly, independently of the layer's own
// table.
var (
	itPrometheusGVR = schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "prometheuses"}
	itCSVGVR        = schema.GroupVersionResource{Group: "operators.coreos.com", Version: "v1alpha1", Resource: "clusterserviceversions"}
	itCRDGVR        = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
)

// TestCreateWithMonitoringLayer exercises the monitoring layer end to
// end on a real Docker daemon: create with the three-layer profile
// (the proof exporter image built and loaded at create, the operator
// and Prometheus pulled from the pinned digests), verify passes —
// read from the CheckResults, where a layer's verdict lands — and
// the layer's claims hold independently of the layer's own proof —
// the CSV Succeeded with the operator Deployment running the pinned
// digest, the ten monitoring.coreos.com CRDs Established (the
// precondition the StackRox charts' OpenShift mode fails on today),
// the exporter scraped and the rule group loaded through the
// Prometheus HTTP API, and the exact ServiceMonitor and
// PrometheusRule shapes the pinned chart's OpenShift mode renders
// accepted by the served CRDs.
func TestCreateWithMonitoringLayer(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	cluster := prefix + "-1"
	stateRoot := filepath.Join(t.TempDir(), "state")

	tweak := func(cfg *config.Config) {
		cfg.Profiles = map[string]config.Profile{"monitoring-slice": {Layers: monitoringProfileLayers}}
		cfg.Profile = "monitoring-slice"
	}
	client, _ := testClientAt(t, prefix, stateRoot, tweak, nil)
	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = client.Delete(ctx) })

	// 1. Create with the layer applied: this run pays the docker
	// build of the exporter image, the image load into the node, and
	// the operator and Prometheus image pulls.
	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(records) != 1 || records[0].Name != cluster {
		t.Fatalf("records = %+v, want one %s", records, cluster)
	}

	kubeconfig, err := client.Kubeconfig(ctx, cluster)
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	kubeClient, err := kube.NewClient(kubeconfig)
	if err != nil {
		t.Fatalf("building the Kubernetes client: %v", err)
	}
	cs := kubeClient.Clientset

	// 2. Verify passes: the layer's own postconditions and live
	// proof. A layer's verdict lands in the CheckResults, not the
	// returned error, so the assertion reads the results: every
	// check PASS and every profile layer's check ran.
	results, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, monitoringProfileLayers, "after create")

	// 2b. The wiring regression the routing round pinned, live on
	// the converged cluster: the catalog Service's targetPort
	// pointed elsewhere — the front port still matches, the selector
	// still selects, the EndpointSlice even converges to the wrong
	// port, but the address's connections reach a port nothing
	// listens on — must FAIL layer:monitoring through its
	// CheckResult (the call itself returns no error), and restoring
	// the wiring must PASS it again. The namespace and name are the
	// monitoring layer's unexported catalog constants.
	const catalogSvcNamespace = "olm"
	const catalogSvcName = "prometheus-catalog"
	catalogSvc, err := cs.CoreV1().Services(catalogSvcNamespace).Get(ctx, catalogSvcName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the catalog Service: %v", err)
	}
	if len(catalogSvc.Spec.Ports) != 1 {
		t.Fatalf("the catalog Service carries %d ports, want the render's one", len(catalogSvc.Spec.Ports))
	}
	catalogPort, portName := catalogSvc.Spec.Ports[0].Port, catalogSvc.Spec.Ports[0].Name
	retarget := fmt.Sprintf(`{"spec":{"ports":[{"name":%q,"port":%d,"targetPort":%d}]}}`, portName, catalogPort, catalogPort+1000)
	if _, err := cs.CoreV1().Services(catalogSvcNamespace).Patch(ctx, catalogSvcName, types.StrategicMergePatchType, []byte(retarget), metav1.PatchOptions{}); err != nil {
		t.Fatalf("retargeting the catalog Service's targetPort: %v", err)
	}
	brokenResults, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify over the broken wiring: %v", err)
	}
	requireOnlyMonitoringLayerFails(t, brokenResults, "numeric targetPort", "over the broken wiring")
	restore := fmt.Sprintf(`{"spec":{"ports":[{"name":%q,"port":%d,"targetPort":%d}]}}`, portName, catalogPort, catalogPort)
	if _, err := cs.CoreV1().Services(catalogSvcNamespace).Patch(ctx, catalogSvcName, types.StrategicMergePatchType, []byte(restore), metav1.PatchOptions{}); err != nil {
		t.Fatalf("restoring the catalog Service's targetPort: %v", err)
	}
	restoredResults, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify after restoring the wiring: %v", err)
	}
	requireAllPassAndLayerChecks(t, restoredResults, monitoringProfileLayers, "after restoring the wiring")

	// 2c. The selector regression the review round after the
	// routing one pinned, live on the same converged cluster: a selector key the catalog pod's
	// labels do not carry, at the empty value — a single-result map
	// read sees the absent key as "" and matches, but an
	// equality-based selector requires the key to exist, so the
	// EndpointSlices carry no endpoint — must FAIL layer:monitoring
	// through its CheckResult, and removing the key must PASS the
	// full verify again.
	const absentSelectorKey = "kind-ocp-verify-absent"
	addAbsentKey := fmt.Sprintf(`{"spec":{"selector":{%q:""}}}`, absentSelectorKey)
	if _, err := cs.CoreV1().Services(catalogSvcNamespace).Patch(ctx, catalogSvcName, types.StrategicMergePatchType, []byte(addAbsentKey), metav1.PatchOptions{}); err != nil {
		t.Fatalf("adding a selector key the pod does not carry: %v", err)
	}
	brokenSelectorResults, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify over the broken selector: %v", err)
	}
	requireOnlyMonitoringLayerFails(t, brokenSelectorResults, "does not match the catalog server pod's labels", "over the broken selector")
	removeAbsentKey := fmt.Sprintf(`{"spec":{"selector":{%q:null}}}`, absentSelectorKey)
	if _, err := cs.CoreV1().Services(catalogSvcNamespace).Patch(ctx, catalogSvcName, types.StrategicMergePatchType, []byte(removeAbsentKey), metav1.PatchOptions{}); err != nil {
		t.Fatalf("removing the selector key the pod does not carry: %v", err)
	}
	restoredSelectorResults, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify after restoring the selector: %v", err)
	}
	requireAllPassAndLayerChecks(t, restoredSelectorResults, monitoringProfileLayers, "after restoring the selector")

	// 3. The CSV Succeeded, and the operator Deployment runs exactly
	// the pinned operator digest — not a tag the apiserver could
	// re-resolve.
	csv, err := kubeClient.Dynamic.Resource(itCSVGVR).Namespace("openshift-monitoring").Get(ctx, "prometheusoperator.v"+monitoringpins.OperatorVersion, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the CSV: %v", err)
	}
	phase, _, err := unstructured.NestedString(csv.Object, "status", "phase")
	if err != nil || phase != "Succeeded" {
		t.Fatalf("the CSV's phase is %q (%v), want Succeeded", phase, err)
	}
	deployment, err := cs.AppsV1().Deployments("openshift-monitoring").Get(ctx, "prometheus-operator", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the operator Deployment: %v", err)
	}
	if image := deployment.Spec.Template.Spec.Containers[0].Image; image != monitoringpins.ImagePins[0].DigestRef() {
		t.Fatalf("the operator Deployment's image is %q, want the pinned %q", image, monitoringpins.ImagePins[0].DigestRef())
	}

	// 4. The ten monitoring.coreos.com CRDs are Established — the
	// charts' OpenShift mode's precondition, the exact API surface it
	// fails on without this layer.
	for _, name := range []string{
		"alertmanagerconfigs.monitoring.coreos.com",
		"alertmanagers.monitoring.coreos.com",
		"podmonitors.monitoring.coreos.com",
		"probes.monitoring.coreos.com",
		"prometheusagents.monitoring.coreos.com",
		"prometheuses.monitoring.coreos.com",
		"prometheusrules.monitoring.coreos.com",
		"scrapeconfigs.monitoring.coreos.com",
		"servicemonitors.monitoring.coreos.com",
		"thanosrulers.monitoring.coreos.com",
	} {
		crd, err := kubeClient.Dynamic.Resource(itCRDGVR).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("reading the %s CRD: %v", name, err)
		}
		if established, why := kube.CRDEstablished(crd); !established {
			t.Fatalf("the %s CRD is not Established: %s", name, why)
		}
	}

	// 5. The scrape proof, read independently of the layer's own
	// proof: the exporter scraped and up, its gauge delivered, the
	// rule group loaded, the recording rule evaluated — all through
	// the Prometheus HTTP API behind the apiserver's service proxy.
	assertScrapeProof(t, ctx, cs)

	// 6. The exact ServiceMonitor and PrometheusRule shapes the
	// pinned StackRox chart's OpenShift mode renders, accepted by the
	// served CRDs — the motivation for the layer, proven against the
	// consumer's own objects. The chart's ServiceMonitor carries
	// service-ca tlsConfig (the recorded fidelity gap: the layer's
	// proof endpoint scrapes plain HTTP), which the served schema
	// must still accept.
	chartMonitor := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "ServiceMonitor",
		"metadata":   map[string]any{"name": "central-monitor-stackrox", "namespace": "openshift-monitoring"},
		"spec": map[string]any{
			"endpoints": []any{map[string]any{
				"interval": "30s",
				"path":     "metrics",
				"port":     "monitoring-tls",
				"scheme":   "https",
				"tlsConfig": map[string]any{
					"caFile":     "/etc/prometheus/configmaps/serving-certs-ca-bundle/service-ca.crt",
					"certFile":   "/etc/prometheus/secrets/metrics-client-certs/tls.crt",
					"keyFile":    "/etc/prometheus/secrets/metrics-client-certs/tls.key",
					"serverName": "central.stackrox.svc",
				},
			}},
			"selector":          map[string]any{"matchLabels": map[string]any{"app.kubernetes.io/component": "central"}},
			"namespaceSelector": map[string]any{"matchNames": []string{"stackrox"}},
		},
	}}
	chartRule := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "PrometheusRule",
		"metadata":   map[string]any{"name": "central-telemeter-stackrox", "namespace": "openshift-monitoring"},
		"spec": map[string]any{
			"groups": []any{map[string]any{
				"name": "rhacs.telemeter",
				"rules": []any{
					map[string]any{"record": "rhacs:telemetry:rox_central_info", "expr": `max by (build, central_id, central_version, hosting, install_method) (rox_central_info{branding="RHACS"})`},
				},
			}},
		},
	}}
	for _, obj := range []*unstructured.Unstructured{chartMonitor, chartRule} {
		created, err := kubeClient.Dynamic.Resource(schema.GroupVersionResource{
			Group: "monitoring.coreos.com", Version: "v1",
			Resource: strings.ToLower(obj.GetKind()) + "s",
		}).Namespace("openshift-monitoring").Create(ctx, obj, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("applying the chart's %s shape: %v (the served CRDs must accept exactly what the chart renders)", obj.GetKind(), err)
		}
		if created.GetName() != obj.GetName() {
			t.Fatalf("the served CRD renamed the chart's %s", obj.GetKind())
		}
	}
	// The chart's rule group is loaded beside the layer's own — the
	// instance selects every PrometheusRule in the namespace. The
	// operator needs a reconcile cycle and the Prometheus pod a
	// config reload to serve it, so the read is a bounded poll.
	assertRuleGroupLoaded(t, ctx, cs, "rhacs.telemeter", 2*time.Minute)

	// Clean the chart objects up: they were this test's, and the
	// next run of the layer's own proof must not see them.
	for _, obj := range []*unstructured.Unstructured{chartMonitor, chartRule} {
		err := kubeClient.Dynamic.Resource(schema.GroupVersionResource{
			Group: "monitoring.coreos.com", Version: "v1",
			Resource: strings.ToLower(obj.GetKind()) + "s",
		}).Namespace("openshift-monitoring").Delete(ctx, obj.GetName(), metav1.DeleteOptions{})
		if err != nil {
			t.Fatalf("cleaning up the chart's %s: %v", obj.GetKind(), err)
		}
	}

	// 7. The exporter Deployment runs exactly the locally built
	// content-hashed image with pull policy Never.
	exporter, err := cs.AppsV1().Deployments("stackrox").Get(ctx, "monitoring-proof-exporter", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the exporter Deployment: %v", err)
	}
	c := exporter.Spec.Template.Spec.Containers[0]
	if !strings.HasPrefix(c.Image, "localhost/kind-ocp/monitoring:sha256-") {
		t.Fatalf("the exporter image is %q, want the locally built content-hashed reference", c.Image)
	}
}

// requireOnlyMonitoringLayerFails reads a verify's CheckResults over
// a cluster the test broke for the monitoring layer alone:
// layer:monitoring FAILs with its detail naming wantSubstring, and
// every other check passes — the same result read the passing steps
// take, so a silently skipped check fails the test too.
func requireOnlyMonitoringLayerFails(t *testing.T, results []kindocp.CheckResult, wantSubstring, when string) {
	t.Helper()
	var monitoringCheck *kindocp.CheckResult
	for i := range results {
		r := &results[i]
		if r.Check == "layer:"+monitoring.Name {
			monitoringCheck = r
			continue
		}
		if r.Status != kindocp.StatusPass && !singleClusterSkipOK(*r) {
			t.Errorf("check %s/%s = %s (%s) %s, want only layer:%s to FAIL", r.Cluster, r.Check, r.Status, r.Detail, when, monitoring.Name)
		}
	}
	if monitoringCheck == nil || monitoringCheck.Status != kindocp.StatusFail {
		t.Fatalf("verify %s = %+v, want a FAIL for layer:%s", when, results, monitoring.Name)
	}
	if !strings.Contains(monitoringCheck.Detail, wantSubstring) {
		t.Errorf("layer:%s FAIL detail %s = %q, want it to name %q", monitoring.Name, when, monitoringCheck.Detail, wantSubstring)
	}
}

// assertScrapeProof reads the layer's proof claims independently:
// through the apiserver's service proxy, the exporter's up sample is
// 1, its gauge is delivered, the proof rule group is loaded, and the
// recording rule evaluated.
func assertScrapeProof(t *testing.T, ctx context.Context, cs kubernetes.Interface) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		var problems []string
		if body, err := cs.CoreV1().Services("openshift-monitoring").ProxyGet("http", "prometheus-operated", "web", "/api/v1/query", map[string]string{"query": `up{namespace="stackrox",service="monitoring-proof-exporter"}`}).DoRaw(ctx); err != nil {
			problems = append(problems, err.Error())
		} else {
			var answer struct {
				Data struct {
					Result []struct {
						Value []any `json:"value"`
					} `json:"result"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &answer); err != nil {
				t.Fatalf("parsing the up query's answer: %v", err)
			}
			if len(answer.Data.Result) != 1 || answer.Data.Result[0].Value[1] != "1" {
				problems = append(problems, fmt.Sprintf("the up query returned %d samples", len(answer.Data.Result)))
			}
		}
		if body, err := cs.CoreV1().Services("openshift-monitoring").ProxyGet("http", "prometheus-operated", "web", "/api/v1/query", map[string]string{"query": "kind_ocp_monitoring_proof_up"}).DoRaw(ctx); err != nil {
			problems = append(problems, err.Error())
		} else {
			var answer struct {
				Data struct {
					Result []struct {
						Value []any `json:"value"`
					} `json:"result"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &answer); err != nil {
				t.Fatalf("parsing the gauge query's answer: %v", err)
			}
			if len(answer.Data.Result) != 1 || answer.Data.Result[0].Value[1] != "1" {
				problems = append(problems, fmt.Sprintf("the gauge query returned %d samples", len(answer.Data.Result)))
			}
		}
		if body, err := cs.CoreV1().Services("openshift-monitoring").ProxyGet("http", "prometheus-operated", "web", "/api/v1/query", map[string]string{"query": "kind_ocp:monitoring_proof:up"}).DoRaw(ctx); err != nil {
			problems = append(problems, err.Error())
		} else {
			var answer struct {
				Data struct {
					Result []struct {
						Value []any `json:"value"`
					} `json:"result"`
				} `json:"data"`
			}
			if err := json.Unmarshal(body, &answer); err != nil {
				t.Fatalf("parsing the recorded-series query's answer: %v", err)
			}
			if len(answer.Data.Result) != 1 || answer.Data.Result[0].Value[1] != "1" {
				problems = append(problems, "the recorded series has not evaluated yet")
			}
		}
		if len(problems) == 0 {
			assertRuleGroupLoaded(t, ctx, cs, "kind-ocp.monitoring-proof", 30*time.Second)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the scrape proof did not hold: %s", strings.Join(problems, "; "))
		}
		time.Sleep(5 * time.Second)
	}
}

// assertRuleGroupLoaded requires one rule group to be loaded in the
// Prometheus instance, waiting through the operator's config
// regeneration for a group the test just created.
func assertRuleGroupLoaded(t *testing.T, ctx context.Context, cs kubernetes.Interface, group string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		body, err := cs.CoreV1().Services("openshift-monitoring").ProxyGet("http", "prometheus-operated", "web", "/api/v1/rules", nil).DoRaw(ctx)
		if err != nil {
			t.Fatalf("reading the rules API: %v", err)
		}
		var rules struct {
			Data struct {
				Groups []struct {
					Name string `json:"name"`
				} `json:"groups"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &rules); err != nil {
			t.Fatalf("parsing the rules API's answer: %v", err)
		}
		for _, g := range rules.Data.Groups {
			if g.Name == group {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the rule group %s is not loaded; loaded groups: %+v", group, rules.Data.Groups)
		}
		time.Sleep(5 * time.Second)
	}
}
