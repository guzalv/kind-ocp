package monitoring

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/stackrox/kind-ocp/layers"
	"gopkg.in/yaml.v3"
)

// The install against the converged world: every wait passes through
// the state the fake serves, every apply lands, and the proof reads
// the proxy answers — the full path Apply drives, minus the image
// build and load (the only parts that touch the host).
func TestInstallAgainstTheConvergedWorld(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)

	if err := installAgainstFake(t, api); err != nil {
		t.Fatalf("install: %v", err)
	}

	// Every object the layer renders was applied, and nothing else.
	applied := map[string]bool{}
	for _, call := range api.recordedCalls() {
		method, path, _ := strings.Cut(call, " ")
		if method == "PATCH" {
			applied[path] = true
		}
	}
	want := []string{
		"/api/v1/namespaces/olm", "/api/v1/namespaces/stackrox", "/api/v1/namespaces/" + proofNamespace,
		configMapPath(), corePath(catalogNamespace, "services", catalogServerName), podPath(),
		catalogSourcePath(),
		groupPath("operators.coreos.com/v1", proofNamespace, "operatorgroups", operatorGroupName),
		subscriptionPath(),
		corePath(proofNamespace, "serviceaccounts", prometheusServiceAccountName),
		groupPath("rbac.authorization.k8s.io/v1", exporterNamespace, "roles", proofRoleName),
		groupPath("rbac.authorization.k8s.io/v1", exporterNamespace, "rolebindings", proofRoleName),
		exporterDeploymentPath(),
		corePath(exporterNamespace, "services", exporterName),
		groupPath("monitoring.coreos.com/v1", proofNamespace, "servicemonitors", serviceMonitorName),
		groupPath("monitoring.coreos.com/v1", proofNamespace, "prometheusrules", prometheusRuleName),
		prometheusPath(),
		networkPolicyPath(),
	}
	for _, path := range want {
		if !applied[path] {
			t.Errorf("the install never applied %s", path)
		}
	}
	if got, wantCount := len(applied), len(want); got != wantCount {
		t.Errorf("the install applied %d distinct objects, want exactly the %d the layer renders", got, wantCount)
	}

	// The boundary's apply precedes the proof objects' — the
	// Prometheus CR last among them: the policy object must be on the
	// cluster before the operator can be handed the instance it
	// bounds.
	calls := api.recordedCalls()
	indexOf := func(path string) int {
		for i, call := range calls {
			if call == "PATCH "+path {
				return i
			}
		}
		return -1
	}
	policyAt, prometheusAt := indexOf(networkPolicyPath()), indexOf(prometheusPath())
	if policyAt < 0 || prometheusAt < 0 {
		t.Fatalf("the install's calls carry the boundary at %d and the Prometheus CR at %d, want both applied", policyAt, prometheusAt)
	}
	if policyAt > prometheusAt {
		t.Errorf("the boundary was applied at call %d, after the Prometheus CR at %d — the policy object must precede the instance it bounds", policyAt, prometheusAt)
	}
}

// A boundary apply that fails writes no Prometheus CR: the install
// must stop at the boundary, because the CR is what hands the
// operator the instance the boundary exists to bound — a run that
// continued past a failed boundary could schedule a pod the boundary
// never bounded.
func TestInstallStopsWhenTheBoundaryApplyFails(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	api.failPatch(networkPolicyPath(), http.StatusForbidden)

	err := installAgainstFake(t, api)
	if err == nil {
		t.Fatal("the install passed a failed boundary apply")
	}
	if !strings.Contains(err.Error(), "applying the Prometheus ingress boundary") {
		t.Fatalf("refusal = %q, want the boundary apply's failure named", err)
	}
	for _, path := range []string{prometheusPath(), exporterDeploymentPath()} {
		for _, call := range api.recordedCalls() {
			if call == "PATCH "+path {
				t.Errorf("the install wrote %s despite the failed boundary apply", path)
			}
		}
	}
}

// A cluster without the olm layer is refused in seconds at the
// preflight, not at a wait's timeout — and nothing is applied.
func TestInstallRefusesAClusterWithoutOLM(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveOLM = false
	api.convergedWorld(t)

	err := preflight(context.Background(), api.client(t))
	if err == nil {
		t.Fatal("the preflight passed without the olm layer")
	}
	if !strings.Contains(err.Error(), "was the olm layer applied?") {
		t.Fatalf("refusal = %q, want it to name the missing olm layer", err)
	}
	if api.appliedCount() != 0 {
		t.Errorf("the refusal applied %d objects, want none", api.appliedCount())
	}
}

// The three pre-apply gates on a reused cluster: each refusal names
// its finding, and none applies anything.
func TestGatesRefuseAndApplyNothing(t *testing.T) {
	cases := []struct {
		name  string
		stage func(api *fakeAPIServer, t *testing.T)
		want  string
	}{
		{
			name: "a retained CatalogSource image",
			stage: func(api *fakeAPIServer, t *testing.T) {
				source := map[string]any{
					"apiVersion": "operators.coreos.com/v1alpha1",
					"kind":       "CatalogSource",
					"metadata":   map[string]any{"name": catalogSourceName, "namespace": catalogNamespace},
					"spec":       map[string]any{"image": "quay.io/example/unreviewed:latest"},
				}
				api.respond(catalogSourcePath(), source)
			},
			want: "carries spec.image",
		},
		{
			name: "a catalog pod with no identity",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(configMapPath(), fakeCatalogConfigMap(assembledOnce.Stream, true))
				api.respond(podPath(), fakePod(""))
			},
			want: "carries no KIND_OCP_CATALOG_SHA256 identity",
		},
		{
			name: "a catalog pod with a foreign identity",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(configMapPath(), fakeCatalogConfigMap(assembledOnce.Stream, true))
				api.respond(podPath(), fakePod("sha256:0000000000000000000000000000000000000000000000000000000000000000"))
			},
			want: "but this run assembled",
		},
		{
			name: "a mutable catalog ConfigMap",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(configMapPath(), fakeCatalogConfigMap(assembledOnce.Stream, false))
				api.respond(podPath(), fakePod(committedDigest))
			},
			want: "is mutable",
		},
		{
			name: "a catalog ConfigMap with different bytes",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(configMapPath(), fakeCatalogConfigMap("not the committed stream", true))
				api.respond(podPath(), fakePod(committedDigest))
			},
			want: "different catalog bytes",
		},
		{
			name: "a pod whose ConfigMap is gone",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(podPath(), fakePod(committedDigest))
			},
			want: "its catalog ConfigMap is gone",
		},
		{
			name: "a surviving Subscription without the catalog",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(subscriptionPath(), fakeSubscription(committedCSVName))
			},
			want: "the monitoring install survives",
		},
		{
			name: "a surviving CSV without the catalog",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(csvPath(committedCSVName), fakeCSV(committedCSVName, "Succeeded"))
			},
			want: "the monitoring install survives",
		},
		{
			name: "a retained Subscription config",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.convergedWorld(t)
				sub := fakeSubscription(committedCSVName)
				sub["spec"] = map[string]any{"config": map[string]any{"env": []any{map[string]any{"name": "X", "value": "y"}}}}
				api.respond(subscriptionPath(), sub)
			},
			want: "carries spec.config",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			tc.stage(api, t)
			client := api.client(t)

			err := applyGates(context.Background(), client, assembledOnce)
			if err == nil {
				t.Fatal("the gates passed, want a refusal")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal = %q, want it to name %q", err, tc.want)
			}
			if api.appliedCount() != 0 {
				t.Errorf("the refusal applied %d objects, want none", api.appliedCount())
			}
		})
	}
}

// The gates pass the fresh-install shape: no catalog objects, no
// install objects — nothing to refuse.
func TestGatesPassTheFreshInstall(t *testing.T) {
	api := newFakeAPIServer(t)
	if err := applyGates(context.Background(), api.client(t), assembledOnce); err != nil {
		t.Fatalf("the gates refused a fresh cluster: %v", err)
	}
}

// The gates pass the converged shape: the catalog pair bound to the
// committed bytes and a resolved install.
func TestGatesPassTheConvergedCluster(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	if err := applyGates(context.Background(), api.client(t), assembledOnce); err != nil {
		t.Fatalf("the gates refused a converged cluster: %v", err)
	}
}

// The retained-config refusal never quotes the config's contents: a
// value on a live object is another manager's, possibly
// credential-bearing.
func TestSubscriptionConfigRefusalQuotesNoContents(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	sub := fakeSubscription(committedCSVName)
	secretValue := "qa-sentinel-credential-value"
	sub["spec"] = map[string]any{"config": map[string]any{"env": []any{map[string]any{"name": "PROXY", "value": secretValue}}}}
	api.respond(subscriptionPath(), sub)

	err := applyGates(context.Background(), api.client(t), assembledOnce)
	if err == nil {
		t.Fatal("the gates passed a retained config")
	}
	if strings.Contains(err.Error(), secretValue) {
		t.Fatal("the refusal quotes the config's contents")
	}
	if strings.Contains(err.Error(), "PROXY") {
		t.Fatal("the refusal quotes the config's env names")
	}
}

// The rollout proof refuses every injected runtime input on an
// otherwise-converged operator Deployment, naming the field and the
// entry's name, never the contents.
func TestRolloutProofRefusesInjectedInputs(t *testing.T) {
	mutations := []struct {
		name  string
		stage func(d *appsv1.Deployment)
	}{
		{
			name: "an injected env value",
			stage: func(d *appsv1.Deployment) {
				d.Spec.Template.Spec.Containers[0].Env = append(d.Spec.Template.Spec.Containers[0].Env,
					corev1.EnvVar{Name: "INJECTED", Value: "x"})
			},
		},
		{
			name: "a foreign image",
			stage: func(d *appsv1.Deployment) {
				d.Spec.Template.Spec.Containers[0].Image = "quay.io/example/other@sha256:1111111111111111111111111111111111111111111111111111111111111111"
			},
		},
		{
			// A command changes the process invocation without
			// changing the arguments — the field the argument
			// comparison never reads.
			name: "an injected command",
			stage: func(d *appsv1.Deployment) {
				d.Spec.Template.Spec.Containers[0].Command = []string{"/an-injected-entrypoint"}
			},
		},
		{
			name: "a drifted argument",
			stage: func(d *appsv1.Deployment) {
				d.Spec.Template.Spec.Containers[0].Args[1] = "--prometheus-config-reloader=quay.io/example/other@sha256:1111111111111111111111111111111111111111111111111111111111111111"
			},
		},
		{
			name: "an injected volume",
			stage: func(d *appsv1.Deployment) {
				d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes,
					corev1.Volume{Name: "injected", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
			},
		},
		{
			name: "an injected volume mount",
			stage: func(d *appsv1.Deployment) {
				d.Spec.Template.Spec.Containers[0].VolumeMounts = append(d.Spec.Template.Spec.Containers[0].VolumeMounts,
					corev1.VolumeMount{Name: "injected", MountPath: "/injected"})
			},
		},
		{
			name: "an injected envFrom source",
			stage: func(d *appsv1.Deployment) {
				d.Spec.Template.Spec.Containers[0].EnvFrom = append(d.Spec.Template.Spec.Containers[0].EnvFrom,
					corev1.EnvFromSource{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "injected"}}})
			},
		},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			d := fakeDeployment(committedDeployments[0], true)
			tc.stage(d)
			api.respond(operatorDeploymentPath(), deploymentBody(t, d))

			err := installAgainstFake(t, api)
			if err == nil {
				t.Fatal("the install passed an injected runtime input")
			}
			if !strings.Contains(err.Error(), "the committed CSV's runtime inputs") {
				t.Fatalf("refusal = %q, want the runtime-inputs proof's finding", err)
			}
			if !strings.Contains(err.Error(), "injected") && !strings.Contains(err.Error(), "different") && !strings.Contains(err.Error(), "does not declare") {
				t.Fatalf("refusal = %q, want it to name the injected field", err)
			}
		})
	}
}

// The rollout proof passes only the exact declaration plus OLM's one
// env addition — the model pinned against an independently written
// expectation, so a regression inside servedRuntimeInputs cannot move
// the world and the expectation together.
func TestServedRuntimeInputsCarryExactlyTheLiveDeltas(t *testing.T) {
	declared := committedDeployments[0].Spec.Template.Spec
	want := *declared.DeepCopy()
	for i := range want.Containers {
		want.Containers[i].Env = append(want.Containers[i].Env,
			corev1.EnvVar{Name: operatorConditionEnv, Value: committedCSVName})
	}
	got := servedRuntimeInputs(&declared, committedCSVName)
	if !apiequality.Semantic.DeepEqual(&want, &got) {
		t.Fatalf("servedRuntimeInputs = %+v, want the declaration plus OLM's env append alone:\n%+v", got, want)
	}
}

// The resolution wait refuses a Subscription that resolved a CSV the
// committed catalog does not name — a leftover install, never an
// adoption.
func TestResolutionRefusesAForeignCSV(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)
	api.respond(subscriptionPath(), fakeSubscription("prometheusoperator.v0.99.0"))

	err := installAgainstFake(t, api)
	if err == nil {
		t.Fatal("the install adopted a foreign CSV")
	}
	if !strings.Contains(err.Error(), "resolved currentCSV") || !strings.Contains(err.Error(), committedCSVName) {
		t.Fatalf("refusal = %q, want it to name both CSVs", err)
	}
}

// The scrape proof refuses every broken link in its chain: the target
// not scraped (up 0 or absent), the gauge not delivered, the rule
// group not loaded, the recorded series not evaluated.
func TestScrapeProofRefusesBrokenChains(t *testing.T) {
	cases := []struct {
		name  string
		stage func(api *fakeAPIServer)
	}{
		{
			name: "the target is down",
			stage: func(api *fakeAPIServer) {
				api.proofAnswer([2]string{"up", "0"}, [2]string{exporterGaugeName, "1"}, [2]string{recordedMetricName, "1"})
			},
		},
		{
			name: "the gauge was not delivered",
			stage: func(api *fakeAPIServer) {
				api.proofAnswer([2]string{"up", "1"}, [2]string{recordedMetricName, "1"})
			},
		},
		{
			name: "the rule group is not loaded",
			stage: func(api *fakeAPIServer) {
				api.proofAnswer([2]string{"up", "1"}, [2]string{exporterGaugeName, "1"}, [2]string{recordedMetricName, "1"})
				api.respond(proxyPath("/api/v1/rules"), rulesBody("some.other.group"))
			},
		},
		{
			name: "the recorded series was not evaluated",
			stage: func(api *fakeAPIServer) {
				api.proofAnswer([2]string{"up", "1"}, [2]string{exporterGaugeName, "1"})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			tc.stage(api)

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			err := waitForScrapeProof(ctx, api.client(t).Clientset, 2*time.Second)
			if err == nil {
				t.Fatal("the scrape proof passed a broken chain")
			}
		})
	}
}

// roundTripJSON marshals one rendered object and reads it back as
// plain JSON maps — the wire form, where every list is []any.
func roundTripJSON(t *testing.T, obj map[string]any) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshaling a rendered object: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshaling a rendered object: %v", err)
	}
	return decoded
}

// The layer has no settings: any key under layers.monitoring is a
// validation error naming the mistake, not a silently ignored knob.
func TestSettingsRefuseAnyKey(t *testing.T) {
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(`{"someKnob": "x"}`), &node); err != nil {
		t.Fatal(err)
	}
	env := layers.Env{Settings: map[string]yaml.Node{Name: node}}
	if err := decodeSettings(env); err == nil {
		t.Fatal("decodeSettings accepted an unknown key")
	}
	// A missing or null section is fine.
	if err := decodeSettings(layers.Env{}); err != nil {
		t.Fatalf("decodeSettings refused no settings: %v", err)
	}
}

// The rendered object set: the identity, the namespaces, and the
// security-relevant shapes.
func TestProofObjectsShape(t *testing.T) {
	objs := proofObjects("localhost/kind-ocp/monitoring:sha256-test")
	byKey := map[string]*unstructured.Unstructured{}
	for _, obj := range objs {
		key := obj.GetKind() + "/" + obj.GetNamespace() + "/" + obj.GetName()
		if _, ok := byKey[key]; ok {
			t.Errorf("the apply carries the object %s twice", key)
		}
		byKey[key] = obj
	}
	wantKeys := []string{
		"ServiceAccount/" + proofNamespace + "/" + prometheusServiceAccountName,
		"Role/" + exporterNamespace + "/" + proofRoleName,
		"RoleBinding/" + exporterNamespace + "/" + proofRoleName,
		"Deployment/" + exporterNamespace + "/" + exporterName,
		"Service/" + exporterNamespace + "/" + exporterName,
		"ServiceMonitor/" + proofNamespace + "/" + serviceMonitorName,
		"PrometheusRule/" + proofNamespace + "/" + prometheusRuleName,
		"Prometheus/" + proofNamespace + "/" + prometheusName,
	}
	for _, key := range wantKeys {
		if _, ok := byKey[key]; !ok {
			t.Errorf("the proof objects do not carry %s", key)
		}
	}

	// The ServiceMonitor is the charts' OpenShift-mode shape: it
	// lives in openshift-monitoring, selects the component label,
	// reaches into the workload namespace, and scrapes every 30s.
	// The hand-rendered objects carry Go-typed slices, so the shape
	// assertions read them through one JSON round trip — the wire
	// form the apiserver serves.
	smSpec := roundTripJSON(t, byKey["ServiceMonitor/"+proofNamespace+"/"+serviceMonitorName].Object)
	spec := smSpec["spec"].(map[string]any)
	endpoints := spec["endpoints"].([]any)
	if len(endpoints) != 1 {
		t.Fatalf("the ServiceMonitor carries %d endpoints, want 1", len(endpoints))
	}
	endpoint := endpoints[0].(map[string]any)
	if endpoint["interval"] != "30s" || endpoint["path"] != "metrics" || endpoint["port"] != exporterPortName {
		t.Errorf("the ServiceMonitor's endpoint is %+v, want the charts' 30s metrics shape", endpoint)
	}
	selector := spec["selector"].(map[string]any)["matchLabels"].(map[string]any)
	if selector[componentLabelKey] != componentLabelValue {
		t.Errorf("the ServiceMonitor selects %v, want the component label", selector)
	}
	nsSelector := spec["namespaceSelector"].(map[string]any)["matchNames"].([]any)
	if len(nsSelector) != 1 || nsSelector[0] != exporterNamespace {
		t.Errorf("the ServiceMonitor's namespaceSelector is %v, want [%s]", nsSelector, exporterNamespace)
	}

	// The PrometheusRule is the charts' shape: a recording-rule
	// group in openshift-monitoring.
	ruleSpec := roundTripJSON(t, byKey["PrometheusRule/"+proofNamespace+"/"+prometheusRuleName].Object)["spec"].(map[string]any)
	groups := ruleSpec["groups"].([]any)
	if len(groups) != 1 {
		t.Fatalf("the PrometheusRule carries %d groups, want 1", len(groups))
	}
	group := groups[0].(map[string]any)
	if group["name"] != ruleGroupName || group["interval"] != scrapeInterval {
		t.Errorf("the rule group is %+v, want %s at %s", group, ruleGroupName, scrapeInterval)
	}
	recording := group["rules"].([]any)[0].(map[string]any)
	if recording["record"] != recordedMetricName {
		t.Errorf("the recording rule is %+v, want the %s record", recording, recordedMetricName)
	}

	// The Prometheus instance: the pinned image, the input scope —
	// empty label selectors, namespace selectors naming
	// openshift-monitoring alone, and the fs-access denial — and one
	// replica. The scope expectations are hand-written, independent of
	// the render's selector construction: the model the fixture and
	// Verify share is pinned here.
	promSpec := roundTripJSON(t, byKey["Prometheus/"+proofNamespace+"/"+prometheusName].Object)["spec"].(map[string]any)
	if promSpec["image"] != monitoringpins.PrometheusImage {
		t.Errorf("the Prometheus image is %v, want the pinned %s", promSpec["image"], monitoringpins.PrometheusImage)
	}
	for _, field := range []string{"serviceMonitorSelector", "ruleSelector"} {
		value, ok := promSpec[field].(map[string]any)
		if !ok || len(value) != 0 {
			t.Errorf("the Prometheus %s is %v, want an empty non-nil selector (nil selects nothing)", field, promSpec[field])
		}
	}
	for _, field := range []string{"serviceMonitorNamespaceSelector", "ruleNamespaceSelector"} {
		value, _ := promSpec[field].(map[string]any)
		labels, _ := value["matchLabels"].(map[string]any)
		if len(value) != 1 || len(labels) != 1 || labels["kubernetes.io/metadata.name"] != proofNamespace {
			t.Errorf("the Prometheus %s is %v, want the name-label selector scoping the input surface to %s", field, promSpec[field], proofNamespace)
		}
	}
	deny, _ := promSpec["arbitraryFSAccessThroughSMs"].(map[string]any)
	if deny["deny"] != true {
		t.Errorf("the Prometheus arbitraryFSAccessThroughSMs is %v, want deny true (file-backed scrape credentials refused)", promSpec["arbitraryFSAccessThroughSMs"])
	}
	if promSpec["replicas"] != float64(1) {
		t.Errorf("the Prometheus replicas is %v, want 1", promSpec["replicas"])
	}
	// The control-plane pin, asserted independently of the render's
	// constant: the boundary's survivors are the node's own root
	// processes, so the read path lives on the apiserver's node. The
	// key's presence is explicit — a map read collapses a missing key
	// into the empty value.
	pin, ok := promSpec["nodeSelector"].(map[string]any)
	pinValue, pinFound := pin["node-role.kubernetes.io/control-plane"]
	if !ok || len(pin) != 1 || !pinFound || pinValue != "" {
		t.Errorf("the Prometheus nodeSelector is %v, want exactly the control-plane pin (the apiserver's node — the boundary's read path is node-local)", promSpec["nodeSelector"])
	}
	if promSpec["serviceAccountName"] != prometheusServiceAccountName {
		t.Errorf("the Prometheus serviceAccountName is %v, want %s", promSpec["serviceAccountName"], prometheusServiceAccountName)
	}

	// The exporter Deployment: the local image, pull policy Never, no
	// ServiceAccount token, unprivileged and read-only.
	exporter := &appsv1.Deployment{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(byKey["Deployment/"+exporterNamespace+"/"+exporterName].Object, exporter); err != nil {
		t.Fatal(err)
	}
	pod := exporter.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("the exporter pod mounts its ServiceAccount token")
	}
	c := pod.Containers[0]
	if c.Image != "localhost/kind-ocp/monitoring:sha256-test" || c.ImagePullPolicy != corev1.PullNever {
		t.Errorf("the exporter container is %s/%s, want the local reference with pull policy Never", c.Image, c.ImagePullPolicy)
	}
	if c.SecurityContext == nil || c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Error("the exporter container allows privilege escalation")
	}
	if pod.SecurityContext == nil || pod.SecurityContext.RunAsNonRoot == nil || !*pod.SecurityContext.RunAsNonRoot {
		t.Error("the exporter pod does not run as non-root")
	}

	// The scrape Role is the chart's own rule shape.
	role := proofRole()
	if len(role.Rules) != 1 {
		t.Fatalf("the scrape Role carries %d rules, want 1", len(role.Rules))
	}
	rule0 := role.Rules[0]
	if strings.Join(rule0.Resources, ",") != "services,endpoints,pods" || strings.Join(rule0.Verbs, ",") != "get,list,watch" {
		t.Errorf("the scrape Role's rule is %+v, want get/list/watch on services, endpoints, pods", rule0)
	}
}

// The catalog server pod: the pinned opm image, the identity env, no
// ServiceAccount token, and the olm.catalogSource label OLM's ingress
// policy admits.
func TestCatalogServerPodShape(t *testing.T) {
	pod := &corev1.Pod{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(catalogServerPod("digest-value").Object, pod); err != nil {
		t.Fatal(err)
	}
	c := pod.Spec.Containers[0]
	if c.Image != monitoringpins.CatalogServerImage {
		t.Errorf("the catalog server image is %s, want the pinned opm", c.Image)
	}
	if len(c.Env) != 1 || c.Env[0].Name != catalogIdentityEnv || c.Env[0].Value != "digest-value" {
		t.Errorf("the catalog server env is %+v, want only the identity binding", c.Env)
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Error("the catalog server pod mounts its ServiceAccount token")
	}
	if pod.Labels["olm.catalogSource"] != catalogSourceName {
		t.Errorf("the catalog server pod labels are %v, want the olm.catalogSource admission label", pod.Labels)
	}
}

// The catalog ConfigMap is immutable and carries the stream under one
// key.
func TestCatalogConfigMapShape(t *testing.T) {
	cm := &corev1.ConfigMap{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(catalogConfigMap("stream-bytes").Object, cm); err != nil {
		t.Fatal(err)
	}
	if cm.Immutable == nil || !*cm.Immutable {
		t.Error("the catalog ConfigMap is mutable")
	}
	if len(cm.Data) != 1 || cm.Data[catalogDataKey] != "stream-bytes" {
		t.Errorf("the catalog ConfigMap data is %+v, want the stream under %s", cm.Data, catalogDataKey)
	}
}

// The image reference: the local content-hashed shape, stable for the
// same inputs, and rolling when any build input changes.
func TestImageRef(t *testing.T) {
	ref := imageRef()
	if !strings.HasPrefix(ref, "localhost/kind-ocp/monitoring:sha256-") {
		t.Fatalf("imageRef = %q, want the local content-hashed shape", ref)
	}
	if imageRef() != ref {
		t.Error("the same inputs must derive the same reference")
	}
	// The builder pin is a build input: a bumped BuilderImage changes
	// the rendered Dockerfile and must change the reference.
	bumpedDockerfile := strings.Replace(dockerfile(), monitoringpins.BuilderImage, monitoringpins.BuilderImage+"x", 1)
	if bumpedDockerfile == dockerfile() {
		t.Fatal("setup: the Dockerfile does not name the pinned builder")
	}
	h := sha256.New()
	for _, name := range buildContextFiles {
		_, _ = h.Write([]byte(name))
		if name == "Dockerfile" {
			_, _ = h.Write([]byte(bumpedDockerfile))
			continue
		}
		_, _ = h.Write(buildContext()[name])
	}
	bumped := fmt.Sprintf("localhost/kind-ocp/%s:sha256-%s", Name, hex.EncodeToString(h.Sum(nil))[:16])
	if bumped == ref {
		t.Error("a builder bump must change the reference")
	}
}

// The build context carries every source file the Dockerfile COPYs
// and nothing else, and the same is true of the hashed file list.
func TestBuildContext(t *testing.T) {
	ctx := buildContext()
	if len(ctx) != len(buildContextFiles) {
		t.Fatalf("build context carries %d files, the hash walks %d", len(ctx), len(buildContextFiles))
	}
	for _, name := range buildContextFiles {
		if _, ok := ctx[name]; !ok {
			t.Errorf("the hashed file list names %q, which the context does not carry", name)
		}
	}
	dockerfileText := string(ctx["Dockerfile"])
	if !strings.Contains(dockerfileText, "COPY "+strings.Join(buildContextFiles[1:], " ")+" ./") {
		t.Errorf("the Dockerfile does not COPY exactly the source files: %s", dockerfileText)
	}
	if !strings.Contains(dockerfileText, "FROM "+monitoringpins.BuilderImage) {
		t.Errorf("the Dockerfile does not build from the pinned builder: %s", dockerfileText)
	}
}

// The stored RBAC drift check: an extra verb, a re-bound Role, and a
// foreign RoleRef are all drift; the exact shape is not.
func TestRBACDriftProblems(t *testing.T) {
	api := newFakeAPIServer(t)
	role := proofRole()
	binding := proofRoleBinding()
	roleBody, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(role)
	bindingBody, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(binding)
	api.respond(groupPath("rbac.authorization.k8s.io/v1", exporterNamespace, "roles", proofRoleName), roleBody)
	api.respond(groupPath("rbac.authorization.k8s.io/v1", exporterNamespace, "rolebindings", proofRoleName), bindingBody)

	if problems := rbacDriftProblems(context.Background(), api.client(t).Clientset); len(problems) != 0 {
		t.Fatalf("the exact shape reported drift: %v", problems)
	}

	drifted := role.DeepCopy()
	drifted.Rules[0].Verbs = append(drifted.Rules[0].Verbs, "delete")
	driftedBody, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(drifted)
	api.respond(groupPath("rbac.authorization.k8s.io/v1", exporterNamespace, "roles", proofRoleName), driftedBody)
	problems := rbacDriftProblems(context.Background(), api.client(t).Clientset)
	if len(problems) != 1 || !strings.Contains(problems[0], "broader") {
		t.Fatalf("a broadened Role reported %v, want the broader-reach finding", problems)
	}
}

// The whole Verify path against the converged world — the public
// Verify through a real kubeconfig load: the delivery (pod Ready and
// live, Service, CatalogSource), the retained-config refusal, the
// CSV, the runtime inputs, the stored RBAC, the pinned images, and
// the live scrape proof.
func TestVerifyPassesTheConvergedWorld(t *testing.T) {
	api := newFakeAPIServer(t)
	api.convergedWorld(t)

	if err := verifyAgainstFake(t, api); err != nil {
		t.Fatalf("Verify refused the converged world: %v", err)
	}
}

// The instance's input scope, refused through the Verify path: the
// fs-access denial missing or false reopens the file-backed scrape
// credentials, and a namespace selector drifted from the render
// changes the input surface — the empty selector selects every
// namespace, past the one the operator's watch was scoped to, while
// the nil selector selects only the instance's own namespace (the
// pinned selection code: "If 'ServiceMonitorNamespaceSelector' is
// nil only check own namespace"), a set that equals the render's
// only because the instance lives in the namespace the render names
// — so it is refused as drift from the rendered shape, not forgiven
// for landing on the same set by accident.
func TestVerifyRefusesAnUnscopedInstance(t *testing.T) {
	specScope := func(field string, value any) func(map[string]any) {
		return func(prom map[string]any) {
			prom["spec"].(map[string]any)[field] = value
		}
	}
	cases := []struct {
		name  string
		stage func(prom map[string]any)
		want  string
	}{
		{
			name: "the fs-access denial missing",
			stage: func(prom map[string]any) {
				delete(prom["spec"].(map[string]any), "arbitraryFSAccessThroughSMs")
			},
			want: "arbitraryFSAccessThroughSMs.deny is absent",
		},
		{
			name:  "the fs-access denial false",
			stage: specScope("arbitraryFSAccessThroughSMs", map[string]any{"deny": false}),
			want:  "arbitraryFSAccessThroughSMs.deny is false",
		},
		{
			name: "the ServiceMonitor input surface at the nil selector",
			stage: func(prom map[string]any) {
				delete(prom["spec"].(map[string]any), "serviceMonitorNamespaceSelector")
			},
			want: "serviceMonitorNamespaceSelector is <nil>",
		},
		{
			name:  "the ServiceMonitor input surface at the empty selector",
			stage: specScope("serviceMonitorNamespaceSelector", map[string]any{}),
			want:  "an empty selector selects every namespace",
		},
		{
			name: "the rule input surface at the nil selector",
			stage: func(prom map[string]any) {
				delete(prom["spec"].(map[string]any), "ruleNamespaceSelector")
			},
			want: "ruleNamespaceSelector is <nil>",
		},
		{
			name:  "the rule input surface naming another namespace",
			stage: specScope("ruleNamespaceSelector", namespaceNameSelector("default")),
			want:  "ruleNamespaceSelector is",
		},
		{
			name: "the control-plane pin missing",
			stage: func(prom map[string]any) {
				delete(prom["spec"].(map[string]any), "nodeSelector")
			},
			want: "nodeSelector is map[]",
		},
		{
			name:  "the control-plane pin emptied (any node)",
			stage: specScope("nodeSelector", map[string]any{}),
			want:  "want exactly the control-plane pin",
		},
		{
			name:  "the control-plane pin carrying the wrong key at the empty value",
			stage: specScope("nodeSelector", map[string]any{"node-role.kubernetes.io/worker": ""}),
			want:  "want exactly the control-plane pin",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			prom := fakePrometheus(true)
			tc.stage(prom)
			api.respond(prometheusPath(), prom)

			err := verifyAgainstFake(t, api)
			if err == nil {
				t.Fatal("Verify passed an instance whose input scope drifted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal = %q, want it to name %q", err, tc.want)
			}
		})
	}
}

// The committed CSV's operator watches the namespace the layer's proof
// objects land in — the seam between the catalog's watch-scope
// argument and the layer's proof namespace, read from the committed
// content so the two cannot drift apart silently (the catalog's own
// validator pins the argument to catalog.WatchNamespace; this pins
// that namespace to the layer's).
func TestTheOperatorWatchesTheProofNamespace(t *testing.T) {
	for _, d := range assembledOnce.CSV.Deployments {
		for _, c := range d.Spec.Template.Spec.Containers {
			scoped := 0
			for _, arg := range c.Args {
				if strings.HasPrefix(arg, "--namespaces=") {
					scoped++
					if arg != "--namespaces="+proofNamespace {
						t.Errorf("the %s container's watch-scope argument is %q, want the proof namespace %s — the operator would ignore the layer's own proof objects", c.Name, arg, proofNamespace)
					}
				}
				if strings.HasPrefix(arg, "--deny-namespaces=") {
					t.Errorf("the %s container carries the deny-list argument %q", c.Name, arg)
				}
			}
			if scoped != 1 {
				t.Errorf("the %s container carries %d watch-scope arguments, want exactly one", c.Name, scoped)
			}
		}
	}
}

// Verify's catalog-side refusals, each through the Verify path
// itself. The pre-apply gate accepts a missing catalog pod beside a
// matching ConfigMap because it is about to stage one; Verify stages
// nothing, so the pod itself — live (not terminating, Ready), its
// named pinned container, and the ConfigMap binding — the Service the
// CatalogSource's address resolves to (present, routing the catalog
// port to the numeric targetPort the render pins, selecting the
// server pod), and the CatalogSource (present,
// addressing the layer's server, no retained image) are its
// requirements, and the retained Subscription config the pre-apply
// gate refuses is a Verify finding too: a PASS must not report a
// cluster whose catalog delivery is dead or half-gone, whose
// CatalogSource would make OLM run an unpinned registry pod, or whose
// operator would run injected inputs.
func TestVerifyRefusesBrokenDeliveries(t *testing.T) {
	foreignImage := "quay.io/example/other@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	podContainer := func(pod map[string]any) map[string]any {
		return pod["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	}
	cases := []struct {
		name  string
		stage func(api *fakeAPIServer, t *testing.T)
		want  string
	}{
		{
			name: "the catalog server is gone, its ConfigMap still matching",
			stage: func(api *fakeAPIServer, t *testing.T) {
				// The finding's exact shape: the shape the pre-apply
				// gate legitimately accepts, and Verify must not.
				api.unrespond(podPath())
			},
			want: "the catalog server pod olm/prometheus-catalog is gone",
		},
		{
			name: "a terminating catalog pod",
			stage: func(api *fakeAPIServer, t *testing.T) {
				pod := fakePod(committedDigest)
				pod["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-02T00:00:00Z"
				api.respond(podPath(), pod)
			},
			want: "is terminating",
		},
		{
			name: "a catalog pod that is not Ready",
			stage: func(api *fakeAPIServer, t *testing.T) {
				pod := fakePod(committedDigest)
				pod["status"] = map[string]any{"phase": "Pending", "conditions": []any{map[string]any{"type": "Ready", "status": "False"}}}
				api.respond(podPath(), pod)
			},
			want: "is not Ready",
		},
		{
			name: "a catalog pod with no identity",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(podPath(), fakePod(""))
			},
			want: "carries no KIND_OCP_CATALOG_SHA256 identity",
		},
		{
			name: "a catalog pod with a foreign identity",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(podPath(), fakePod("sha256:0000000000000000000000000000000000000000000000000000000000000000"))
			},
			want: "but this run assembled",
		},
		{
			name: "no container named catalog",
			stage: func(api *fakeAPIServer, t *testing.T) {
				pod := fakePod(committedDigest)
				podContainer(pod)["name"] = "sidecar"
				api.respond(podPath(), pod)
			},
			want: "carries no container named catalog",
		},
		{
			name: "a foreign catalog container image",
			stage: func(api *fakeAPIServer, t *testing.T) {
				pod := fakePod(committedDigest)
				podContainer(pod)["image"] = foreignImage
				api.respond(podPath(), pod)
			},
			want: "want the pinned",
		},
		{
			name: "a mutable catalog ConfigMap",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(configMapPath(), fakeCatalogConfigMap(assembledOnce.Stream, false))
			},
			want: "is mutable",
		},
		{
			name: "a catalog ConfigMap with different bytes",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.respond(configMapPath(), fakeCatalogConfigMap("not the committed stream", true))
			},
			want: "different catalog bytes",
		},
		{
			name: "a pod whose ConfigMap is gone",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.unrespond(configMapPath())
			},
			want: "its catalog ConfigMap is gone",
		},
		{
			name: "the catalog Service is gone",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.unrespond(corePath(catalogNamespace, "services", catalogServerName))
			},
			want: "the catalog Service olm/prometheus-catalog is gone",
		},
		{
			name: "a catalog Service without the catalog port",
			stage: func(api *fakeAPIServer, t *testing.T) {
				service := fakeCatalogService()
				service["spec"].(map[string]any)["ports"] = []any{map[string]any{"name": "grpc", "protocol": "TCP", "port": catalogPort + 1, "targetPort": catalogPort + 1}}
				api.respond(corePath(catalogNamespace, "services", catalogServerName), service)
			},
			want: "routing TCP port",
		},
		{
			// The review round's live repro: the front port still
			// matches and the EndpointSlice converges to the wrong
			// port, but the address's connections reach a port
			// nothing listens on.
			name: "a catalog Service forwarding the catalog port elsewhere",
			stage: func(api *fakeAPIServer, t *testing.T) {
				service := fakeCatalogService()
				service["spec"].(map[string]any)["ports"] = []any{map[string]any{"name": "grpc", "protocol": "TCP", "port": catalogPort, "targetPort": catalogPort + 1000}}
				api.respond(corePath(catalogNamespace, "services", catalogServerName), service)
			},
			want: "numeric targetPort",
		},
		{
			// A named targetPort resolves against a container port of
			// that name; the render pins the numeric form, and a name
			// the pod does not carry routes nowhere.
			name: "a catalog Service whose targetPort names a port the pod does not carry",
			stage: func(api *fakeAPIServer, t *testing.T) {
				service := fakeCatalogService()
				service["spec"].(map[string]any)["ports"] = []any{map[string]any{"name": "grpc", "protocol": "TCP", "port": catalogPort, "targetPort": "a-port-the-pod-does-not-carry"}}
				api.respond(corePath(catalogNamespace, "services", catalogServerName), service)
			},
			want: "numeric targetPort",
		},
		{
			// An ExternalName Service keeps the port and selector in
			// its spec while the name it answers diverts the
			// address's DNS elsewhere.
			name: "a catalog Service retyped ExternalName",
			stage: func(api *fakeAPIServer, t *testing.T) {
				service := fakeCatalogService()
				service["spec"].(map[string]any)["type"] = "ExternalName"
				service["spec"].(map[string]any)["externalName"] = "elsewhere.example.com"
				api.respond(corePath(catalogNamespace, "services", catalogServerName), service)
			},
			want: `is type "ExternalName"`,
		},
		{
			// The catalog speaks gRPC over TCP; a port retyped UDP
			// carries none of it.
			name: "a catalog Service speaking UDP on the catalog port",
			stage: func(api *fakeAPIServer, t *testing.T) {
				service := fakeCatalogService()
				service["spec"].(map[string]any)["ports"] = []any{map[string]any{"name": "grpc", "protocol": "UDP", "port": catalogPort, "targetPort": catalogPort}}
				api.respond(corePath(catalogNamespace, "services", catalogServerName), service)
			},
			want: "routing TCP port",
		},
		{
			name: "a catalog Service that does not select the server pod",
			stage: func(api *fakeAPIServer, t *testing.T) {
				service := fakeCatalogService()
				service["spec"].(map[string]any)["selector"] = map[string]any{"app": "not-the-catalog"}
				api.respond(corePath(catalogNamespace, "services", catalogServerName), service)
			},
			want: "does not match the catalog server pod's labels",
		},
		{
			// The review round's live repro: a selector key the pod's
			// labels do not carry, at the empty value. A single-result
			// map read sees the absent key as "" and matches, but an
			// equality-based selector requires the key to exist — the
			// EndpointSlices carry no endpoint while the selector
			// reads as a subset match.
			name: "a catalog Service selecting a label the pod does not carry",
			stage: func(api *fakeAPIServer, t *testing.T) {
				service := fakeCatalogService()
				service["spec"].(map[string]any)["selector"] = map[string]any{"app": catalogServerName, "review-absent": ""}
				api.respond(corePath(catalogNamespace, "services", catalogServerName), service)
			},
			want: "does not match the catalog server pod's labels",
		},
		{
			name: "the CatalogSource is gone",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.unrespond(catalogSourcePath())
			},
			want: "the CatalogSource olm/prometheus is gone",
		},
		{
			name: "a CatalogSource addressing another port",
			stage: func(api *fakeAPIServer, t *testing.T) {
				source := fakeCatalogSource()
				source["spec"].(map[string]any)["address"] = fmt.Sprintf("%s.%s.svc:%d", catalogServerName, catalogNamespace, catalogPort+1)
				api.respond(catalogSourcePath(), source)
			},
			want: "want the layer's",
		},
		{
			name: "a retained CatalogSource image",
			stage: func(api *fakeAPIServer, t *testing.T) {
				source := fakeCatalogSource()
				source["spec"].(map[string]any)["image"] = "quay.io/example/unreviewed:latest"
				api.respond(catalogSourcePath(), source)
			},
			want: "carries spec.image",
		},
		{
			name: "a retained Subscription config",
			stage: func(api *fakeAPIServer, t *testing.T) {
				sub := fakeSubscription(committedCSVName)
				sub["spec"] = map[string]any{"config": map[string]any{"env": []any{map[string]any{"name": "X", "value": "y"}}}}
				api.respond(subscriptionPath(), sub)
			},
			want: "carries spec.config",
		},
		{
			name: "the ingress boundary is gone",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.unrespond(networkPolicyPath())
			},
			want: "the ingress boundary NetworkPolicy openshift-monitoring/prometheus-web-ingress is gone",
		},
		{
			name: "an ingress boundary selecting another pod set",
			stage: func(api *fakeAPIServer, t *testing.T) {
				policy := fakeNetworkPolicy()
				policy["spec"].(map[string]any)["podSelector"] = map[string]any{
					"matchLabels": map[string]any{prometheusPodSelectorKey: "some-other-workload"},
				}
				api.respond(networkPolicyPath(), policy)
			},
			want: "want exactly map[app.kubernetes.io/name:prometheus]",
		},
		{
			// The selector's expression half: the labels can match
			// while an expression broadens the selected pod set past
			// the governing Service's own pods.
			name: "an ingress boundary selecting through expressions",
			stage: func(api *fakeAPIServer, t *testing.T) {
				policy := fakeNetworkPolicy()
				policy["spec"].(map[string]any)["podSelector"] = map[string]any{
					"matchLabels":      map[string]any{prometheusPodSelectorKey: prometheusPodSelectorVal},
					"matchExpressions": []any{map[string]any{"key": "other", "operator": "Exists"}},
				}
				api.respond(networkPolicyPath(), policy)
			},
			want: "and no expressions",
		},
		{
			name: "an ingress boundary not policing ingress",
			stage: func(api *fakeAPIServer, t *testing.T) {
				policy := fakeNetworkPolicy()
				policy["spec"].(map[string]any)["policyTypes"] = []any{"Egress"}
				api.respond(networkPolicyPath(), policy)
			},
			want: "want Ingress among its policy types",
		},
		{
			// Any ingress rule is an allowance, whatever its source.
			name: "an ingress boundary carrying an allow rule",
			stage: func(api *fakeAPIServer, t *testing.T) {
				policy := fakeNetworkPolicy()
				policy["spec"].(map[string]any)["ingress"] = []any{map[string]any{
					"from": []any{map[string]any{"ipBlock": map[string]any{"cidr": "0.0.0.0/0"}}},
				}}
				api.respond(networkPolicyPath(), policy)
			},
			want: "want none",
		},
		{
			// The review's false-PASS probe: a rule with no from
			// matches every source, so the shape check must refuse
			// rules rather than read their sources.
			name: "an ingress boundary carrying a rule with no source",
			stage: func(api *fakeAPIServer, t *testing.T) {
				policy := fakeNetworkPolicy()
				policy["spec"].(map[string]any)["ingress"] = []any{map[string]any{
					"ports": []any{map[string]any{"port": int32(9090), "protocol": "TCP"}},
				}}
				api.respond(networkPolicyPath(), policy)
			},
			want: "want none",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			tc.stage(api, t)

			err := verifyAgainstFake(t, api)
			if err == nil {
				t.Fatal("Verify passed a broken catalog delivery")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal = %q, want it to name %q", err, tc.want)
			}
		})
	}
}

// The boundary probe's verdicts through the public Verify: each
// staged probe answer is a live refusal shape, and each must fail
// Verify with the finding that names it. The verdict is the dial
// container's exit code, and the termination message — the kubelet's
// FallbackToLogsOnError tail of the probe's log — is the diagnostic
// the refusal surfaces: an open boundary's message names the verdict
// dial connected, a resolution failure (a DNS timeout included) names
// resolve-failed, a broken instrument names the control dial, and a
// crash names nothing but its exit.
func TestVerifyRefusesABrokenBoundaryProbe(t *testing.T) {
	cases := []struct {
		name  string
		stage func(api *fakeAPIServer, t *testing.T)
		want  string
	}{
		{
			name: "the verdict dial connects",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.answerProbePod(1, "control connected "+boundaryControlAddr()+"\nverdict connected "+boundaryDenyAddr()+"\nthe verdict dial to "+boundaryDenyAddr()+" connected")
			},
			want: "the verdict dial to " + boundaryDenyAddr() + " connected",
		},
		{
			// The false-PASS probe the boundary rounds pinned, staged
			// where the verdict now lives: a DNS timeout's raw error
			// text reads "i/o timeout", but the probe classifies it
			// resolve-failed — resolution happens before the dial —
			// so the exporter exits non-zero naming a broken probe,
			// never a pass.
			name: "the verdict dial's target never resolved",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.answerProbePod(1, "control connected "+boundaryControlAddr()+"\nverdict resolve-failed "+boundaryDenyAddr()+": lookup prometheus-operated.openshift-monitoring.svc: i/o timeout\nthe verdict dial to "+boundaryDenyAddr()+" resolve-failed: resolving prometheus-operated.openshift-monitoring.svc: i/o timeout")
			},
			want: "the verdict dial to " + boundaryDenyAddr() + " resolve-failed",
		},
		{
			name: "the control dial does not connect",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.answerProbePod(1, "control timeout "+boundaryControlAddr()+": dial tcp: i/o timeout\nthe control dial to "+boundaryControlAddr()+" timeout")
			},
			want: "the control dial to " + boundaryControlAddr() + " timeout",
		},
		{
			// A pod that finished with no termination result for the
			// dial container has no verdict to read.
			name: "the probe pod finished without its dial's result",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.finishProbePodWithoutResult()
			},
			want: "no termination result",
		},
		{
			// A crash before any dial: the exit code is the verdict,
			// and the message carries whatever the pod left.
			name: "the probe pod crashed before reporting",
			stage: func(api *fakeAPIServer, t *testing.T) {
				api.answerProbePod(2, "panic: runtime error")
			},
			want: "exited 2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.convergedWorld(t)
			tc.stage(api, t)

			err := verifyAgainstFake(t, api)
			if err == nil {
				t.Fatal("Verify passed a broken boundary probe")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal = %q, want it to name %q", err, tc.want)
			}
		})
	}
}

// The probe's wait is bound to the created pod by UID: a name whose
// holder was replaced mid-wait is a loud refusal, never a verdict
// read from a foreign pod.
func TestTheProbeWaitRefusesAForeignPodHolder(t *testing.T) {
	api := newFakeAPIServer(t)
	name := "monitoring-boundary-foreign"
	api.respond(boundaryProbePath(name), fakeUnrelatedPod(name, "Succeeded"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := waitForProbeResult(ctx, api.client(t).Clientset, name, types.UID("this-run-uid"), time.Second)
	if err == nil {
		t.Fatal("the probe's wait read a pod it did not create")
	}
	if !strings.Contains(err.Error(), "another pod holds the name") {
		t.Fatalf("refusal = %q, want the foreign holder named", err)
	}
}

// The install path runs the same probe: an open boundary fails the
// install the same way it fails Verify, a probe pod that never
// finishes fails the install at its own wait — and a pod the run did
// not create is never deleted, the data-loss shape the review's
// round refused: the probe's own name is generated, its cleanup is
// UID-preconditioned, and an unrelated workload holding a name the
// old fixed-name probe would have taken survives the probe untouched.
func TestInstallRunsTheBoundaryProbe(t *testing.T) {
	t.Run("an open boundary fails the install", func(t *testing.T) {
		api := newFakeAPIServer(t)
		api.convergedWorld(t)
		api.answerProbePod(1, "control connected "+boundaryControlAddr()+"\nverdict connected "+boundaryDenyAddr()+"\nthe verdict dial to "+boundaryDenyAddr()+" connected")

		err := installAgainstFake(t, api)
		if err == nil {
			t.Fatal("the install passed an open boundary")
		}
		if !strings.Contains(err.Error(), "the verdict dial to "+boundaryDenyAddr()+" connected") {
			t.Fatalf("refusal = %q, want it to name the connected verdict dial", err)
		}
	})

	t.Run("the probe pod's dial container reports through the termination message", func(t *testing.T) {
		// FallbackToLogsOnError is what puts the probe's log tail
		// into the termination message — the diagnostic beside the
		// exit-code verdict. Without it a live refusal names only the
		// exit code, and which dial failed stays in a log nobody
		// reads.
		api := newFakeAPIServer(t)
		api.convergedWorld(t)
		if err := installAgainstFake(t, api); err != nil {
			t.Fatalf("install beside the probe pod's shape: %v", err)
		}
		var created corev1.Pod
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(api.createdProbePod(t), &created); err != nil {
			t.Fatalf("decoding the created probe pod: %v", err)
		}
		for _, container := range created.Spec.Containers {
			if container.Name != boundaryProbeContainer {
				continue
			}
			if container.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError {
				t.Errorf("the %s container's terminationMessagePolicy is %q, want FallbackToLogsOnError", boundaryProbeContainer, container.TerminationMessagePolicy)
			}
			return
		}
		t.Errorf("the created probe pod carries no %s container", boundaryProbeContainer)
	})

	t.Run("an unrelated workload pod is never deleted", func(t *testing.T) {
		api := newFakeAPIServer(t)
		api.convergedWorld(t)
		// The old probe's fixed names and one arbitrary workload
		// name: none of these is this run's pod, so none may be
		// touched — the probe creates its own generated name and
		// deletes only what it created.
		unrelated := []string{"monitoring-boundary-control", "monitoring-boundary-deny", "an-unrelated-workload"}
		for _, name := range unrelated {
			api.respond(boundaryProbePath(name), fakeUnrelatedPod(name, "Succeeded"))
		}

		if err := installAgainstFake(t, api); err != nil {
			t.Fatalf("install beside an unrelated pod: %v", err)
		}
		calls := api.recordedCalls()
		for _, name := range unrelated {
			for _, call := range calls {
				if call == "DELETE "+boundaryProbePath(name) {
					t.Errorf("the probe deleted the unrelated pod %s — a pod the run did not create", name)
				}
			}
			if _, err := api.client(t).Clientset.CoreV1().Pods(exporterNamespace).Get(context.Background(), name, metav1.GetOptions{}); err != nil {
				t.Errorf("the unrelated pod %s is gone after the probe: %v", name, err)
			}
		}
	})

	t.Run("a probe pod that never finishes fails the install at the wait", func(t *testing.T) {
		api := newFakeAPIServer(t)
		api.convergedWorld(t)
		// A created pod with no registered answer never lands in a
		// terminal phase: the probe's wait is the only thing that
		// ends it, naming its own budget.
		api.clearProbePodAnswer()

		err := installAgainstFake(t, api)
		if err == nil {
			t.Fatal("the install passed a probe pod that never finished")
		}
		if !strings.Contains(err.Error(), "did not finish") {
			t.Fatalf("refusal = %q, want the unfinished probe pod named", err)
		}
	})
}

// The boundary policy's rendered shape: the governing Service's own
// selector, the Ingress policy type, and no ingress rules at all —
// the default-deny object the install applies before the Prometheus
// CR and Verify's shape check reads.
func TestIngressBoundaryPolicyShape(t *testing.T) {
	policy := ingressBoundaryPolicy()
	if policy.GetAPIVersion() != "networking.k8s.io/v1" || policy.GetKind() != "NetworkPolicy" {
		t.Fatalf("the boundary is %s %s, want a networking.k8s.io/v1 NetworkPolicy", policy.GetAPIVersion(), policy.GetKind())
	}
	if policy.GetName() != ingressBoundaryName || policy.GetNamespace() != proofNamespace {
		t.Fatalf("the boundary is %s/%s, want %s/%s", policy.GetNamespace(), policy.GetName(), proofNamespace, ingressBoundaryName)
	}
	selector, found, err := unstructured.NestedString(policy.Object, "spec", "podSelector", "matchLabels", prometheusPodSelectorKey)
	if err != nil || !found || selector != prometheusPodSelectorVal {
		t.Fatalf("the boundary's pod selector = (%q, %v, %v), want the governing Service's %q", selector, found, err, prometheusPodSelectorVal)
	}
	if expressions, found, _ := unstructured.NestedSlice(policy.Object, "spec", "podSelector", "matchExpressions"); found || expressions != nil {
		t.Fatalf("the boundary's pod selector carries expressions %v, want none — either half of a selector can broaden the selected pod set", expressions)
	}
	types, _, _ := unstructured.NestedStringSlice(policy.Object, "spec", "policyTypes")
	if !slices.Equal(types, []string{"Ingress"}) {
		t.Fatalf("the boundary's policyTypes = %v, want [Ingress]", types)
	}
	ingress, found, _ := unstructured.NestedSlice(policy.Object, "spec", "ingress")
	if found || ingress != nil {
		t.Fatalf("the boundary carries %d ingress rule(s) (%v), want none — a default-deny, where any rule is an allowance", len(ingress), ingress)
	}
}
