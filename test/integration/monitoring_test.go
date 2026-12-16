//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/guzalv/kind-ocp/kindocp"
)

// monitoringProfileLayers is everything the monitoring layer builds
// on, in registration order: OLM itself (the layer installs through
// it). The proof instance's control-plane pin keys on kind's own
// bootstrap label, so the slice deliberately carries no node-labels —
// an OLM+monitoring profile is valid without it, which this test
// proves live. The profile is not "full" — this test is only about
// the monitoring slice.
var monitoringProfileLayers = []string{"olm", monitoring.Name}

// The GVRs this test reads directly, independently of the layer's own
// table.
var (
	itPrometheusGVR     = schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "prometheuses"}
	itServiceMonitorGVR = schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "servicemonitors"}
	itCSVGVR            = schema.GroupVersionResource{Group: "operators.coreos.com", Version: "v1alpha1", Resource: "clusterserviceversions"}
	itCRDGVR            = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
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
	requireCleanDaemon(t)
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
	t.Cleanup(func() { _, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })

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

	// 2d. The instance's input scope, live on the same converged
	// cluster: the fs-access denial turned off, and the
	// ServiceMonitor input surface pointed at another namespace —
	// each must FAIL layer:monitoring through its CheckResult (the
	// drift is a finding even though the proof still passes), and
	// restoring the rendered shape must PASS the full verify again.
	// The patches are spec edits on the live Prometheus custom
	// resource, the same drift path a foreign manager would take.
	// One live discovery shapes the second patch: the field is
	// x-kubernetes-map-type atomic, so a merge patch carrying the
	// empty object is a no-op at the apiserver — the broadening
	// drift is staged by naming another namespace instead (a shape
	// the hermetic refusal table also covers directly, through the
	// body it serves).
	patchPrometheus := func(patch string) {
		t.Helper()
		if _, err := kubeClient.Dynamic.Resource(itPrometheusGVR).Namespace("openshift-monitoring").Patch(ctx, "prometheus-k8s", types.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
			t.Fatalf("patching the Prometheus instance (%s): %v", patch, err)
		}
	}
	patchPrometheus(`{"spec":{"arbitraryFSAccessThroughSMs":{"deny":false}}}`)
	denialOff, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify over the disabled denial: %v", err)
	}
	requireOnlyMonitoringLayerFails(t, denialOff, "arbitraryFSAccessThroughSMs.deny is false", "over the disabled denial")
	patchPrometheus(`{"spec":{"arbitraryFSAccessThroughSMs":{"deny":true}}}`)
	denialRestored, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify after restoring the denial: %v", err)
	}
	requireAllPassAndLayerChecks(t, denialRestored, monitoringProfileLayers, "after restoring the denial")
	patchPrometheus(`{"spec":{"serviceMonitorNamespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"default"}}}}`)
	retargeted, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify over the retargeted input surface: %v", err)
	}
	requireOnlyMonitoringLayerFails(t, retargeted, "want the render's scoping to openshift-monitoring", "over the retargeted input surface")
	patchPrometheus(`{"spec":{"serviceMonitorNamespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"openshift-monitoring"}}}}`)
	narrowed, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify after restoring the input surface: %v", err)
	}
	requireAllPassAndLayerChecks(t, narrowed, monitoringProfileLayers, "after restoring the input surface")

	// 3. The CSV Succeeded, and the operator Deployment runs exactly
	// the pinned operator digest — not a tag the apiserver could
	// re-resolve — with its watch scoped to openshift-monitoring, the
	// boundary the committed CSV's --namespaces argument carries (the
	// runtime-inputs wait enforces the declared args on the live
	// Deployment; this reads them independently).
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
	if image := deployment.Spec.Template.Spec.Containers[0].Image; image != monitoringpins.OperatorImagePin.DigestRef() {
		t.Fatalf("the operator Deployment's image is %q, want the pinned %q", image, monitoringpins.OperatorImagePin.DigestRef())
	}
	scoped := 0
	for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
		if arg == "--namespaces=openshift-monitoring" {
			scoped++
		}
		if strings.HasPrefix(arg, "--deny-namespaces=") {
			t.Fatalf("the operator Deployment carries the deny-list argument %q", arg)
		}
	}
	if scoped != 1 {
		t.Fatalf("the operator Deployment carries %d --namespaces arguments, want exactly the one scoping its watch to openshift-monitoring", scoped)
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

	// 5b. The instance's input scope, live: a benign
	// workload-generating operand outside openshift-monitoring must be
	// ignored by the operator (its watch is the CSV's --namespaces
	// argument, not the OperatorGroup's OwnNamespace scope — OLM binds
	// the CSV's clusterPermissions cluster-wide either way, so without
	// the argument a writer of a Prometheus custom resource in any
	// namespace could make the operator create workloads there). The
	// operand is a one-replica Prometheus in a throwaway namespace:
	// benign today, and the exact escalation shape were the watch
	// unscoped. Its verdict is read after the witness below — the
	// chart's rule group loading through the instance's serving config
	// proves the operator reconciled in-scope objects created after
	// this one — so an ignored operand is an observed ignore, not an
	// unpolled absence.
	outOfScopeNamespace := "monitoring-out-of-scope"
	if _, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: outOfScopeNamespace}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("creating the out-of-scope namespace: %v", err)
	}
	outOfScope := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "Prometheus",
		"metadata":   map[string]any{"name": "out-of-scope", "namespace": outOfScopeNamespace},
		"spec":       map[string]any{"replicas": int64(1)},
	}}
	if _, err := kubeClient.Dynamic.Resource(itPrometheusGVR).Namespace(outOfScopeNamespace).Create(ctx, outOfScope, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the out-of-scope Prometheus: %v", err)
	}

	// 5c. The instance refuses file-backed scrape credentials, live: a
	// ServiceMonitor of the layer's own shape except that its endpoint
	// carries a bearerTokenFile naming the path of the Prometheus
	// pod's mounted ServiceAccount token — the disclosure channel the
	// arbitraryFSAccessThroughSMs denial closes (the operator rejects
	// the whole ServiceMonitor at selection, so no scrape
	// configuration is generated from it). If it were selected, the
	// exporter would be scraped twice and the up query below would
	// return two samples.
	fsTokenMonitor := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "ServiceMonitor",
		"metadata": map[string]any{
			"name":      "monitoring-proof-exporter-fs-token",
			"namespace": "openshift-monitoring",
			"labels":    map[string]any{"app.kubernetes.io/part-of": "kind-ocp"},
		},
		"spec": map[string]any{
			"endpoints": []any{map[string]any{
				"interval":        "30s",
				"path":            "metrics",
				"port":            "metrics",
				"bearerTokenFile": "/var/run/secrets/kubernetes.io/serviceaccount/token",
			}},
			"selector":          map[string]any{"matchLabels": map[string]any{"app.kubernetes.io/component": "monitoring-proof"}},
			"namespaceSelector": map[string]any{"matchNames": []string{"stackrox"}},
		},
	}}
	if _, err := kubeClient.Dynamic.Resource(itServiceMonitorGVR).Namespace("openshift-monitoring").Create(ctx, fsTokenMonitor, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the file-credential ServiceMonitor: %v", err)
	}

	// 6. The exact ServiceMonitor and PrometheusRule shapes the
	// pinned StackRox chart's OpenShift mode renders, accepted by the
	// served CRDs — the motivation for the layer, proven against the
	// consumer's own objects. The chart's ServiceMonitor carries
	// service-ca tlsConfig (the recorded fidelity gap: the layer's
	// proof endpoint scrapes plain HTTP, and its instance denies
	// file-backed scrape credentials, so the chart's monitor is
	// accepted by the served schema and refused at selection — on a
	// real cluster the platform instance accepts it because its pod
	// mounts the very files it names), which the served schema must
	// still accept.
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
	// instance takes its rule inputs from openshift-monitoring. The
	// operator needs a reconcile cycle and the Prometheus pod a
	// config reload to serve it, so the read is a bounded poll. The
	// load is also the witness for the two negative cases above: a
	// group created after the out-of-scope operand and the
	// file-credential ServiceMonitor is served through the instance's
	// config, so the operator has demonstrably reconciled in-scope
	// inputs created after both.
	assertRuleGroupLoaded(t, ctx, cs, "rhacs.telemeter", 2*time.Minute)

	// 6b. The file-credential ServiceMonitor was refused at selection,
	// and the refusal is the operator's own, read from its log: the
	// pinned selection rejects the whole ServiceMonitor and logs
	// "skipping servicemonitor" with the rejection's error at warn
	// level on every pass (resource_selector.go at the pin), so a
	// line naming this monitor and the fs-access finding is the
	// explicit rejection — stronger than a sample count, which a
	// newly accepted target that has not emitted its first up sample
	// yet would also satisfy. The rule group loaded above is the
	// witness that a selection pass has run over objects created
	// after this monitor, so the skip is already logged.
	assertOperatorRejectedFileCredentials(t, ctx, cs, fsTokenMonitor.GetName())
	// The end state the rejection leaves behind: the exporter's up
	// query still returns exactly one sample — the layer's own
	// monitor's target. A selected ServiceMonitor pointing the
	// instance at the exporter would scrape it a second time.
	if samples := upSampleCount(t, ctx, cs); samples != 1 {
		t.Fatalf("the exporter's up query returned %d samples, want exactly 1 — the file-credential ServiceMonitor must not be scraped (arbitraryFSAccessThroughSMs.deny)", samples)
	}

	// 6c. The out-of-scope operand was ignored: no StatefulSet, no
	// pod, and no status condition on the custom resource — the
	// operator writes conditions on every Prometheus it reconciles,
	// so an empty status is its never having been enqueued.
	ignored, err := kubeClient.Dynamic.Resource(itPrometheusGVR).Namespace(outOfScopeNamespace).Get(ctx, "out-of-scope", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the out-of-scope Prometheus back: %v", err)
	}
	if conditions, found, err := unstructured.NestedSlice(ignored.Object, "status", "conditions"); err != nil {
		t.Fatalf("reading the out-of-scope Prometheus's status: %v", err)
	} else if found && len(conditions) > 0 {
		t.Fatalf("the out-of-scope Prometheus carries status conditions %+v, want none — the operator reconciled a custom resource outside its watch scope", conditions)
	}
	if statefulsets, err := cs.AppsV1().StatefulSets(outOfScopeNamespace).List(ctx, metav1.ListOptions{}); err != nil {
		t.Fatalf("listing the out-of-scope namespace's StatefulSets: %v", err)
	} else if len(statefulsets.Items) != 0 {
		t.Fatalf("the out-of-scope namespace carries StatefulSets %+v, want none — the operator created workloads outside its watch scope", statefulsets.Items)
	}
	if pods, err := cs.CoreV1().Pods(outOfScopeNamespace).List(ctx, metav1.ListOptions{}); err != nil {
		t.Fatalf("listing the out-of-scope namespace's pods: %v", err)
	} else if len(pods.Items) != 0 {
		t.Fatalf("the out-of-scope namespace carries pods %+v, want none", pods.Items)
	}

	// Clean the foreign objects up: they were this test's, and the
	// next run of the layer's own proof must not see them.
	for _, obj := range []*unstructured.Unstructured{chartMonitor, chartRule, fsTokenMonitor} {
		err := kubeClient.Dynamic.Resource(schema.GroupVersionResource{
			Group: "monitoring.coreos.com", Version: "v1",
			Resource: strings.ToLower(obj.GetKind()) + "s",
		}).Namespace("openshift-monitoring").Delete(ctx, obj.GetName(), metav1.DeleteOptions{})
		if err != nil {
			t.Fatalf("cleaning up the %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
	if err := kubeClient.Dynamic.Resource(itPrometheusGVR).Namespace(outOfScopeNamespace).Delete(ctx, "out-of-scope", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("cleaning up the out-of-scope Prometheus: %v", err)
	}
	if err := cs.CoreV1().Namespaces().Delete(ctx, outOfScopeNamespace, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("cleaning up the out-of-scope namespace: %v", err)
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

	// 7b. The ingress boundary, live and independently of the layer's
	// own probe: the policy is a default-deny — the governing
	// Service's pod set selected with the Ingress policy type and no
	// ingress rules at all — and one benign dialer pod from the
	// workload namespace (the layer's own exporter image in its dial
	// mode, two dials in one process) cannot reach the web listener
	// through the governing Service while the control dial to the
	// exporter's own Service connects. Then the drift negative the
	// shape check pins: the policy deleted fails layer:monitoring
	// through its CheckResult, and restoring it passes the full
	// verify again.
	boundaryNamespace := "openshift-monitoring"
	boundaryName := "prometheus-web-ingress"
	policy, err := cs.NetworkingV1().NetworkPolicies(boundaryNamespace).Get(ctx, boundaryName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the ingress boundary: %v", err)
	}
	if got := policy.Spec.PodSelector.MatchLabels["app.kubernetes.io/name"]; got != "prometheus" {
		t.Fatalf("the boundary selects app.kubernetes.io/name=%q, want the governing Service's prometheus", got)
	}
	if len(policy.Spec.PodSelector.MatchExpressions) > 0 {
		t.Fatalf("the boundary selects through expressions %v, want the labels alone", policy.Spec.PodSelector.MatchExpressions)
	}
	if !slices.Contains(policy.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) {
		t.Fatalf("the boundary polices %v, want Ingress", policy.Spec.PolicyTypes)
	}
	if len(policy.Spec.Ingress) > 0 {
		t.Fatalf("the boundary carries %d ingress rule(s) (%+v), want none — a default-deny", len(policy.Spec.Ingress), policy.Spec.Ingress)
	}

	// The test's own dialers, independent of the layer's probe: one
	// dialer pod per exposure path — the governing Service, and the
	// Prometheus pod's own IP read from the cluster (a policy enforced
	// at the pod's ingress must refuse both). Each pod runs both dials
	// the boundary contract names: the control dial to the exporter's
	// own Service, which must connect, and the verdict dial to the
	// path, which the boundary must refuse.
	promPods, err := cs.CoreV1().Pods(boundaryNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=prometheus"})
	if err != nil {
		t.Fatalf("listing the Prometheus pods: %v", err)
	}
	if len(promPods.Items) == 0 {
		t.Fatal("no pods carry the governing Service's selector")
	}
	podIP := promPods.Items[0].Status.PodIP
	if podIP == "" {
		t.Fatal("the Prometheus pod carries no IP")
	}
	paths := map[string]string{
		"the governing Service": "prometheus-operated.openshift-monitoring.svc:9090",
		"the pod IP":            net.JoinHostPort(podIP, "9090"),
	}
	for path, verdictAddr := range paths {
		dialerClasses := func() map[string]string {
			dialerPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "it-boundary-", Namespace: "stackrox"},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{{
						Name:            "dial",
						Image:           c.Image,
						ImagePullPolicy: corev1.PullNever,
						Args:            []string{"dial", "monitoring-proof-exporter.stackrox.svc:8080", verdictAddr},
					}},
				},
			}
			createdDialer, err := cs.CoreV1().Pods("stackrox").Create(ctx, dialerPod, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("creating the dialer pod for %s: %v", path, err)
			}
			if err := kube.WaitForCondition(ctx, 2*time.Minute, "the dialer pod to finish", "the dialer pod did not finish", func(ctx context.Context) (bool, string) {
				pod, err := cs.CoreV1().Pods("stackrox").Get(ctx, createdDialer.Name, metav1.GetOptions{})
				if err != nil {
					return false, err.Error()
				}
				switch pod.Status.Phase {
				case corev1.PodSucceeded, corev1.PodFailed:
					return true, ""
				default:
					return false, string(pod.Status.Phase)
				}
			}); err != nil {
				t.Fatalf("waiting for the dialer pod over %s: %v", path, err)
			}
			dialerUID := createdDialer.UID
			t.Cleanup(func() {
				_ = cs.CoreV1().Pods("stackrox").Delete(context.Background(), createdDialer.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &dialerUID}})
			})
			stream, err := cs.CoreV1().Pods("stackrox").GetLogs(createdDialer.Name, &corev1.PodLogOptions{Container: "dial"}).Stream(ctx)
			if err != nil {
				t.Fatalf("reading the dialer log over %s: %v", path, err)
			}
			body, readErr := io.ReadAll(stream)
			_ = stream.Close()
			if readErr != nil {
				t.Fatalf("reading the dialer log over %s: %v", path, readErr)
			}
			if err := cs.CoreV1().Pods("stackrox").Delete(ctx, createdDialer.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &dialerUID}}); err != nil && !apierrors.IsNotFound(err) {
				t.Fatalf("deleting the dialer pod over %s: %v", path, err)
			}
			classes := map[string]string{}
			for _, line := range strings.Split(string(body), "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 2 && (fields[0] == "control" || fields[0] == "verdict") {
					classes[fields[0]] = fields[1]
				}
			}
			return classes
		}()
		if dialerClasses["control"] != "connected" {
			t.Fatalf("the control dial to the exporter Service is %q over %s — the test's own instrument is broken", dialerClasses["control"], path)
		}
		switch dialerClasses["verdict"] {
		case "timeout", "refused":
			// The policy's verdict: the packet was dropped or rejected.
		case "connected":
			t.Fatalf("an unrelated workload reached the Prometheus web listener over %s — the boundary the security round demands is not enforced", path)
		default:
			t.Fatalf("the verdict dial over %s is %q — a broken dialer, not a boundary verdict", path, dialerClasses["verdict"])
		}
	}

	if err := cs.NetworkingV1().NetworkPolicies(boundaryNamespace).Delete(ctx, boundaryName, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the ingress boundary: %v", err)
	}
	boundaryGone, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify over the deleted boundary: %v", err)
	}
	requireOnlyMonitoringLayerFails(t, boundaryGone, "the ingress boundary NetworkPolicy openshift-monitoring/prometheus-web-ingress is gone", "over the deleted boundary")
	restoredPolicy := policy.DeepCopy()
	restoredPolicy.ResourceVersion = ""
	if _, err := cs.NetworkingV1().NetworkPolicies(boundaryNamespace).Create(ctx, restoredPolicy, metav1.CreateOptions{}); err != nil {
		t.Fatalf("restoring the ingress boundary: %v", err)
	}
	boundaryRestored, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify after restoring the boundary: %v", err)
	}
	requireAllPassAndLayerChecks(t, boundaryRestored, monitoringProfileLayers, "after restoring the boundary")

	// 8. The full verify passes again after the cleanup: the foreign
	// objects are gone, the layer's own proof is back to its single
	// sample, and nothing the test staged survives as drift.
	finalResults, err := client.Verify(ctx, []string{cluster})
	if err != nil {
		t.Fatalf("verify after the cleanup: %v", err)
	}
	requireAllPassAndLayerChecks(t, finalResults, monitoringProfileLayers, "after the cleanup")
}

// upSampleCount reads how many samples the exporter's up query
// returns — one per scrape target selecting the exporter's Service.
func upSampleCount(t *testing.T, ctx context.Context, cs kubernetes.Interface) int {
	t.Helper()
	body, err := cs.CoreV1().Services("openshift-monitoring").ProxyGet("http", "prometheus-operated", "web", "/api/v1/query", map[string]string{"query": `up{namespace="stackrox",service="monitoring-proof-exporter"}`}).DoRaw(ctx)
	if err != nil {
		t.Fatalf("reading the up query through the service proxy: %v", err)
	}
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
	return len(answer.Data.Result)
}

// assertOperatorRejectedFileCredentials requires the operator's own
// log to record the selection's rejection of the file-credential
// ServiceMonitor: one line naming the skip, the monitor's
// namespace/name key, and the fs-access finding — the shape the
// pinned operator's ResourceSelector logs on every selection pass
// (v0.70.0 resource_selector.go). The read is a bounded poll, so an
// operator pod that restarted mid-test (whose fresh log re-records
// the skip on its next pass) cannot fail the test vacuously.
func assertOperatorRejectedFileCredentials(t *testing.T, ctx context.Context, cs kubernetes.Interface, monitor string) {
	t.Helper()
	pods, err := cs.CoreV1().Pods("openshift-monitoring").List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=prometheus-operator"})
	if err != nil || len(pods.Items) == 0 {
		t.Fatalf("listing the operator pod: %v (items %d)", err, len(pods.Items))
	}
	operatorPod := pods.Items[0].Name
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the operator to reject the file-credential ServiceMonitor", "the operator did not log the rejection", func(ctx context.Context) (bool, string) {
		logs, err := podLogs(ctx, cs, "openshift-monitoring", operatorPod)
		if err != nil {
			return false, err.Error()
		}
		for _, line := range strings.Split(logs, "\n") {
			if strings.Contains(line, "skipping servicemonitor") &&
				strings.Contains(line, "openshift-monitoring/"+monitor) &&
				strings.Contains(line, "bearer token file") {
				return true, ""
			}
		}
		return false, "no selection skip logged for " + monitor + " yet"
	}); err != nil {
		t.Fatalf("the file-credential ServiceMonitor was not rejected at selection: %v", err)
	}
}

// requireOnlyMonitoringLayerFails reads a verify's CheckResults over
// a cluster the test broke for the monitoring layer alone:
// layer:monitoring FAILs with its detail naming wantSubstring, and
// every other check passes — the same result read the passing steps
// take, so a missing layer:monitoring result fails the test too.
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
// regeneration for a group the test just created. The proxy read and
// the unmarshal inside it can both fail transiently while that
// regeneration runs; each is a retry on the poll's cadence, never a
// failure — the deadline decides, and it names the last read's
// state: the loaded groups when a read parsed, the read error when
// one did not.
func assertRuleGroupLoaded(t *testing.T, ctx context.Context, cs kubernetes.Interface, group string, timeout time.Duration) {
	t.Helper()
	if err := waitRuleGroupLoaded(ctx, cs, group, timeout); err != nil {
		t.Fatal(err)
	}
}

// waitRuleGroupLoaded is assertRuleGroupLoaded's deadline machinery,
// split out so the unit tests can drive it against a fake API server
// with a short bound. It runs in internal/kube's poll shape
// (wait.PollUntilContextTimeout): the bound is a deadline context the
// read itself runs under, so a stalled proxy read is cancelled at the
// bound — not merely inspected after the read returns — and it
// interrupts the cadence sleep. The PastDeadline guards follow the
// shared poll's model: cancellation text never overwrites the last
// real read's state, and an answer that raced past the deadline is
// rejected, never accepted as success.
func waitRuleGroupLoaded(ctx context.Context, cs kubernetes.Interface, group string, timeout time.Duration) error {
	var last string
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true,
		func(ctx context.Context) (bool, error) {
			if kube.PastDeadline(ctx) {
				return false, context.DeadlineExceeded
			}
			found, observation := readRuleGroup(ctx, cs, group)
			if observation != "" && !kube.PastDeadline(ctx) {
				last = observation
			}
			if found && kube.PastDeadline(ctx) {
				last = "the group answered, but after the wait was over; not accepted"
				return false, nil
			}
			return found, nil
		})
	if err == nil {
		return nil
	}
	if last != "" {
		return fmt.Errorf("the rule group %s is not loaded; %s", group, last)
	}
	return fmt.Errorf("the rule group %s is not loaded; no rules read completed within %s: %w", group, timeout, err)
}

// readRuleGroup reads the rules API once through the service proxy,
// reporting whether the wanted group is loaded. The observation is
// the read's diagnostic for the deadline message: the proxy read
// error, the unmarshal error, or the groups a parsed read saw.
func readRuleGroup(ctx context.Context, cs kubernetes.Interface, group string) (found bool, observation string) {
	body, err := cs.CoreV1().Services("openshift-monitoring").ProxyGet("http", "prometheus-operated", "web", "/api/v1/rules", nil).DoRaw(ctx)
	if err != nil {
		return false, fmt.Sprintf("the rules read failed: %v", err)
	}
	var rules struct {
		Data struct {
			Groups []struct {
				Name string `json:"name"`
			} `json:"groups"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &rules); err != nil {
		return false, fmt.Sprintf("parsing the rules API's answer: %v", err)
	}
	loaded := make([]string, 0, len(rules.Data.Groups))
	for _, g := range rules.Data.Groups {
		loaded = append(loaded, g.Name)
	}
	return slices.Contains(loaded, group), fmt.Sprintf("loaded groups: %v", loaded)
}

// fakeRulesServer serves handler at the service-proxy rules path a
// real cluster answers, so a client built against it exercises
// assertRuleGroupLoaded's exact read — with no cluster at all.
func fakeRulesServer(t *testing.T, handler http.HandlerFunc) kubernetes.Interface {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// TestAssertRuleGroupLoadedRetriesTransientFailure proves the fix's
// own case: the first read fails transiently and the poll carries
// that error into the next cadence tick instead of failing the test —
// success arrives on the second read, after one full 5 s tick.
func TestAssertRuleGroupLoadedRetriesTransientFailure(t *testing.T) {
	var calls atomic.Int32
	cs := fakeRulesServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "transient regeneration noise", http.StatusInternalServerError)
			return
		}
		// Best effort: a failed write surfaces as the poll's next read error.
		_, _ = fmt.Fprintf(w, `{"data":{"groups":[{"name":"kind-ocp.monitoring-proof"}]}}`)
	})
	start := time.Now()
	// The real caller's 30 s bound; success must arrive long before it.
	assertRuleGroupLoaded(t, context.Background(), cs, "kind-ocp.monitoring-proof", 30*time.Second)
	if n := calls.Load(); n != 2 {
		t.Errorf("the poll made %d reads, want 2 (one transient failure, one success)", n)
	}
	if elapsed := time.Since(start); elapsed < 4*time.Second {
		t.Errorf("the successful read came after %s; the retry must follow the 5 s cadence, not hammer", elapsed)
	}
}

// TestAssertRuleGroupLoadedBoundsStalledRead proves the deadline
// bounds the read itself: a proxy that never answers is cancelled at
// the bound, so no wedged read can hold the poll open past it. The
// handler's backup release keeps that a failed assertion under
// regressions: if the read ever stops carrying the poll's deadline,
// the backup ends the request after 2× the bound and the test calls
// it out instead of holding the suite open.
func TestAssertRuleGroupLoadedBoundsStalledRead(t *testing.T) {
	const bound = 2 * time.Second
	var backupReleased atomic.Bool
	cs := fakeRulesServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * bound):
			backupReleased.Store(true)
		}
	})
	start := time.Now()
	err := waitRuleGroupLoaded(context.Background(), cs, "kind-ocp.monitoring-proof", bound)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("a stalled rules read passed the %s bound", bound)
	}
	if elapsed > 2*bound {
		t.Errorf("the stalled read held the poll for %s; the deadline must end the read at the %s bound", elapsed, bound)
	}
	if backupReleased.Load() {
		t.Errorf("the stalled read was never cancelled at the %s bound; the backup release ended it — the poll's deadline no longer bounds the read", bound)
	}
	if !strings.Contains(err.Error(), "kind-ocp.monitoring-proof") {
		t.Errorf("the deadline failure %q does not name the rule group", err)
	}
}

// TestAssertRuleGroupLoadedDeadlineNamesLoadedGroups pins the
// deadline's diagnostic when reads parse but never hold the group.
func TestAssertRuleGroupLoadedDeadlineNamesLoadedGroups(t *testing.T) {
	cs := fakeRulesServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"data":{"groups":[{"name":"someone-elses-group"}]}}`)
	})
	err := waitRuleGroupLoaded(context.Background(), cs, "kind-ocp.monitoring-proof", 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "loaded groups: [someone-elses-group]") {
		t.Errorf("err = %v, want the deadline to name the loaded groups a parsed read saw", err)
	}
}

// TestAssertRuleGroupLoadedDeadlineNamesReadError pins the deadline's
// diagnostic when no read ever succeeds.
func TestAssertRuleGroupLoadedDeadlineNamesReadError(t *testing.T) {
	cs := fakeRulesServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "still regenerating", http.StatusInternalServerError)
	})
	err := waitRuleGroupLoaded(context.Background(), cs, "kind-ocp.monitoring-proof", 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "the rules read failed") {
		t.Errorf("err = %v, want the deadline to name the last read's error", err)
	}
}
