//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"

	"gopkg.in/yaml.v3"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/routeshim"
	"github.com/guzalv/kind-ocp/kindocp"
)

// routeShimProfileLayers is everything the route-shim layer builds on,
// in registration order: the Route CRD (openshift-api-crds) and the
// IngressController default the hostless-Route domain comes from
// (platform-objects). The profile is not "full" — this test is only
// about the route-shim slice.
var routeShimProfileLayers = []string{"openshift-api-crds", "platform-objects", routeshim.Name}

// stackroxScopeSettings is the layer-settings node scoping the
// controller to stackrox, where both route-shim tests create their
// Routes. The layer's default watched namespace is consumer-neutral,
// so the tests set the scope the way a consumer does.
func stackroxScopeSettings(t *testing.T) yaml.Node {
	t.Helper()
	var s struct {
		RouteShim yaml.Node `yaml:"route-shim"`
	}
	if err := yaml.Unmarshal([]byte("route-shim:\n  watchedNamespaces: [stackrox]\n"), &s); err != nil {
		t.Fatal(err)
	}
	return s.RouteShim
}

// The GVRs this test reads directly, independently of the layer's own
// table.
var (
	itRouteGVR = schema.GroupVersionResource{Group: "route.openshift.io", Version: "v1", Resource: "routes"}
	itICGVR    = schema.GroupVersionResource{Group: "operator.openshift.io", Version: "v1", Resource: "ingresscontrollers"}
)

// routeStatusIngress reads one live Route's status.ingress[0] and its
// Admitted condition through checked reads, so a malformed status
// fails the wait with a diagnostic instead of panicking. A nil
// condition means none is written yet (or the shape is unreadable);
// why says which. The entry is returned for the fields beside the
// conditions.
func routeStatusIngress(live *unstructured.Unstructured) (entry, cond map[string]any, why string) {
	ingress, _, err := unstructured.NestedSlice(live.Object, "status", "ingress")
	if err != nil {
		return nil, nil, fmt.Sprintf("reading status.ingress: %v", err)
	}
	if len(ingress) == 0 {
		return nil, nil, "no status.ingress yet"
	}
	entry, ok := ingress[0].(map[string]any)
	if !ok {
		return nil, nil, fmt.Sprintf("status.ingress[0] is %T, want an object", ingress[0])
	}
	rawConditions, ok := entry["conditions"].([]any)
	if !ok {
		return nil, nil, fmt.Sprintf("status.ingress[0].conditions is %T, want a list", entry["conditions"])
	}
	for _, c := range rawConditions {
		cond, ok := c.(map[string]any)
		if !ok {
			return nil, nil, fmt.Sprintf("a condition is %T, want an object", c)
		}
		if cond["type"] == "Admitted" {
			return entry, cond, ""
		}
	}
	return entry, nil, "no Admitted condition yet"
}

// TestCreateWithRouteShimLayer exercises the route-shim layer end to
// end on a real Docker daemon: create with the three-layer profile
// (the controller image built and loaded at create), verify passes,
// and the exposure path holds independently of the layer's own
// probe — a Route over a serving pod is admitted with a
// domain-derived host, its owned NodePort Service carries the copied
// selector and the resolved port, and a client pod fetches the
// workload's response through the NodePort. The refusals are live too:
// an edge-terminated Route, a selectorless backend, and a UDP backend
// are not admitted, and none leaves an owned Service behind. Deleting
// the Route removes the owned Service through the apiserver's garbage
// collector.
func TestCreateWithRouteShimLayer(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	cluster := prefix + "-1"
	stateRoot := filepath.Join(t.TempDir(), "state")

	tweak := func(cfg *config.Config) {
		cfg.Profiles = map[string]config.Profile{"route-shim-slice": {Layers: routeShimProfileLayers}}
		cfg.Profile = "route-shim-slice"
		cfg.Layers = map[string]yaml.Node{routeshim.Name: stackroxScopeSettings(t)}
	}
	client, _ := testClientAt(t, prefix, stateRoot, tweak, nil)
	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })

	// 1. Create with the layer applied: this run pays the docker build
	// of the controller image and the image load into the node.
	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(records) != 1 || records[0].Name != cluster {
		t.Fatalf("records = %+v, want one record for %s", records, cluster)
	}
	if records[0].Status != kindocp.RecordStatusComplete {
		t.Fatalf("record status = %s, want complete", records[0].Status)
	}
	if !slices.Equal(records[0].Layers, routeShimProfileLayers) {
		t.Fatalf("record layers = %v, want %v in registration order", records[0].Layers, routeShimProfileLayers)
	}

	results, err := client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, routeShimProfileLayers, "after create")

	kcPath, err := client.Kubeconfig(ctx, cluster)
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	kubeClient, err := kube.NewClient(kcPath)
	if err != nil {
		t.Fatalf("building kube client: %v", err)
	}
	cs := kubeClient.Clientset

	// The controller Deployment is Available, running the locally
	// built image with pull policy Never.
	deployment, err := cs.AppsV1().Deployments("route-shim").Get(ctx, "route-shim-controller", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the controller deployment: %v", err)
	}
	if available, why := kube.DeploymentAvailable(deployment); !available {
		t.Fatalf("the controller deployment is not Available: %s", why)
	}
	controllerImage := deployment.Spec.Template.Spec.Containers[0].Image
	if !strings.Contains(controllerImage, "localhost/kind-ocp/route-shim:sha256-") {
		t.Errorf("controller image = %q, want the locally built, content-hashed reference", controllerImage)
	}
	if deployment.Spec.Template.Spec.Containers[0].ImagePullPolicy != corev1.PullNever {
		t.Errorf("imagePullPolicy = %q, want Never (the image exists only on the node)", deployment.Spec.Template.Spec.Containers[0].ImagePullPolicy)
	}
	if env := deployment.Spec.Template.Spec.Containers[0].Env; len(env) != 1 || env[0].Name != "ROUTE_SHIM_WATCHED_NAMESPACES" || env[0].Value != "stackrox" {
		t.Errorf("controller env = %+v, want the watched-namespace wiring for the configured scope", deployment.Spec.Template.Spec.Containers[0].Env)
	}

	// The domain source the hostless-Route host is derived from.
	ic, err := kubeClient.Dynamic.Resource(itICGVR).Namespace("openshift-ingress-operator").Get(ctx, "default", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the IngressController default: %v", err)
	}
	domain, _, _ := unstructured.NestedString(ic.Object, "spec", "domain")
	if domain == "" {
		t.Fatal("the IngressController default carries no spec.domain")
	}

	// The exposure path, independently of the layer's probe: a serving
	// pod, its Service, and a hostless Route of the chart's passthrough
	// shape. The host must be derived from the domain.
	serving := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "it-route-shim-serve", Labels: map[string]string{"app": "it-route-shim"}},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:            "serve",
				Image:           controllerImage,
				ImagePullPolicy: corev1.PullNever,
				Args:            []string{"serve"},
				Ports:           []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
			}},
		},
	}
	if err := cs.CoreV1().Pods("stackrox").Delete(ctx, serving.Name, metav1.DeleteOptions{}); err == nil {
		// A leftover from an interrupted run; wait for it to go.
		_ = kube.WaitForCondition(ctx, 30*time.Second, "the leftover serving pod to go", "leftover serving pod", func(ctx context.Context) (bool, string) {
			_, err := cs.CoreV1().Pods("stackrox").Get(ctx, serving.Name, metav1.GetOptions{})
			return err != nil, ""
		})
	}
	if _, err := cs.CoreV1().Pods("stackrox").Create(ctx, serving, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the serving pod: %v", err)
	}
	t.Cleanup(func() {
		_ = cs.CoreV1().Pods("stackrox").Delete(context.Background(), serving.Name, metav1.DeleteOptions{})
	})
	if err := kube.WaitForPodRunning(ctx, cs, "stackrox", serving.Name, 2*time.Minute); err != nil {
		t.Fatalf("the serving pod did not run: %v", err)
	}

	backendService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "it-route-shim"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "it-route-shim"},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080)}},
		},
	}
	if _, err := cs.CoreV1().Services("stackrox").Create(ctx, backendService, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the backend Service: %v", err)
	}
	t.Cleanup(func() {
		_ = cs.CoreV1().Services("stackrox").Delete(context.Background(), backendService.Name, metav1.DeleteOptions{})
	})

	// The Route the charts' OpenShift mode shapes: hostless, named
	// targetPort, passthrough termination.
	route := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "route.openshift.io/v1",
		"kind":       "Route",
		"metadata":   map[string]any{"name": "it-route-shim", "namespace": "stackrox"},
		"spec": map[string]any{
			"to":   map[string]any{"kind": "Service", "name": "it-route-shim"},
			"port": map[string]any{"targetPort": "http"},
			"tls":  map[string]any{"termination": "passthrough", "insecureEdgeTerminationPolicy": "Redirect"},
		},
	}}
	createdRoute, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Create(ctx, route, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating the Route: %v", err)
	}
	routeUID := createdRoute.GetUID()

	// The controller admits the Route with the domain-derived host and
	// programs the owned NodePort Service.
	var owned *corev1.Service
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the Route to be served", "the Route was not served", func(ctx context.Context) (bool, string) {
		live, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Get(ctx, "it-route-shim", metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		_, cond, why := routeStatusIngress(live)
		if cond == nil {
			return false, why
		}
		if cond["status"] == "True" {
			svc, err := cs.CoreV1().Services("stackrox").Get(ctx, "it-route-shim-route-shim", metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("reading the owned Service: %v", err)
			}
			owned = svc
			return true, ""
		}
		if cond["status"] == "False" {
			return false, fmt.Sprintf("not admitted: %v %v", cond["reason"], cond["message"])
		}
		return false, fmt.Sprintf("Admitted=%v", cond["status"])
	}); err != nil {
		t.Fatalf("the route-shim controller did not serve the Route: %v", err)
	}

	// The host is the domain-derived one, the shape a real router
	// publishes.
	live, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Get(ctx, "it-route-shim", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	entry, _, why := routeStatusIngress(live)
	if entry == nil {
		t.Fatalf("reading the served Route's status: %s", why)
	}
	wantHost := "it-route-shim-stackrox." + domain
	if host, _ := entry["host"].(string); host != wantHost {
		t.Errorf("status.ingress[0].host = %q, want the domain-derived %q", host, wantHost)
	}
	if routerName, _ := entry["routerName"].(string); routerName != "default" {
		t.Errorf("status.ingress[0].routerName = %q, want \"default\"", routerName)
	}

	// The owned Service carries the copied selector, the resolved
	// port, the Route's ownerReference, and a NodePort.
	if owned == nil {
		t.Fatal("the owned Service was never read")
	}
	if owned.Spec.Type != corev1.ServiceTypeNodePort {
		t.Errorf("the owned Service is type %s, want NodePort", owned.Spec.Type)
	}
	if !slices.Equal(sortedPairs(owned.Spec.Selector), sortedPairs(map[string]string{"app": "it-route-shim"})) {
		t.Errorf("the owned Service's selector = %v, want the backend's copied", owned.Spec.Selector)
	}
	if len(owned.Spec.Ports) != 1 || owned.Spec.Ports[0].Port != 80 || owned.Spec.Ports[0].TargetPort.IntValue() != 8080 {
		t.Errorf("the owned Service's ports = %+v, want the resolved backend port 80 -> 8080", owned.Spec.Ports)
	}
	nodePort := int32(0)
	if len(owned.Spec.Ports) == 1 {
		nodePort = owned.Spec.Ports[0].NodePort
	}
	if nodePort == 0 {
		t.Fatal("the owned Service carries no allocated nodePort")
	}
	owners := owned.GetOwnerReferences()
	if len(owners) != 1 || owners[0].Kind != "Route" || owners[0].UID != routeUID {
		t.Errorf("the owned Service's ownerReferences = %+v, want the Route %q", owners, routeUID)
	}

	// The exposure: a client pod fetches the workload's response
	// through the NodePort.
	nodeIP, err := oneNodeIP(ctx, cs)
	if err != nil {
		t.Fatal(err)
	}
	fetchURL := fmt.Sprintf("http://%s:%d/", nodeIP, nodePort)
	fetcher := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "it-route-shim-fetch"},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:            "fetch",
				Image:           controllerImage,
				ImagePullPolicy: corev1.PullNever,
				Args:            []string{"fetch", fetchURL},
			}},
		},
	}
	if _, err := cs.CoreV1().Pods("stackrox").Create(ctx, fetcher, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the fetch pod: %v", err)
	}
	t.Cleanup(func() {
		_ = cs.CoreV1().Pods("stackrox").Delete(context.Background(), fetcher.Name, metav1.DeleteOptions{})
	})
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the fetch pod to finish", "the fetch pod did not finish", func(ctx context.Context) (bool, string) {
		pod, err := cs.CoreV1().Pods("stackrox").Get(ctx, fetcher.Name, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		switch pod.Status.Phase {
		case corev1.PodSucceeded:
			return true, ""
		case corev1.PodFailed:
			return false, "the fetch exited nonzero"
		default:
			return false, string(pod.Status.Phase)
		}
	}); err != nil {
		t.Fatalf("fetching %s through the NodePort: %v", fetchURL, err)
	}
	logs, err := podLogs(ctx, cs, "stackrox", fetcher.Name)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(logs) != "route-shim self-test ok" {
		t.Errorf("the response fetched through the NodePort was %q, want the served response", logs)
	}

	// The refusals are live: an edge-terminated Route, a selectorless
	// backend, a UDP backend, an explicitly disabled backend (weight
	// 0), a traversal-shaped backend name, and a split Route
	// (alternateBackends) are not admitted, and none leaves an owned
	// Service behind.
	refused := []struct {
		name       string
		spec       map[string]any
		backend    *corev1.Service
		wantReason string
	}{
		{
			name: "it-route-shim-edge",
			spec: map[string]any{
				"host": "edge.it-route-shim.example.com",
				"to":   map[string]any{"kind": "Service", "name": "it-route-shim"},
				"port": map[string]any{"targetPort": "http"},
				"tls":  map[string]any{"termination": "edge"},
			},
			backend:    backendService,
			wantReason: "UnsupportedTermination",
		},
		{
			name: "it-route-shim-noselector",
			spec: map[string]any{
				"host": "noselector.it-route-shim.example.com",
				"to":   map[string]any{"kind": "Service", "name": "it-route-shim-noselector"},
				"port": map[string]any{"targetPort": "http"},
			},
			backend: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "it-route-shim-noselector"},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080)}},
				},
			},
			wantReason: "UnsupportedBackend",
		},
		{
			// The reviewer's live finding: a UDP-only backend was
			// admitted behind a TCP NodePort. The transport is part
			// of the contract now.
			name: "it-route-shim-udp",
			spec: map[string]any{
				"host": "udp.it-route-shim.example.com",
				"to":   map[string]any{"kind": "Service", "name": "it-route-shim-udp"},
				"port": map[string]any{"targetPort": "dns"},
			},
			backend: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "it-route-shim-udp"},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{"app": "it-route-shim"},
					Ports:    []corev1.ServicePort{{Name: "dns", Port: 53, TargetPort: intstr.FromInt32(5353), Protocol: corev1.ProtocolUDP}},
				},
			},
			wantReason: "UnsupportedProtocol",
		},
		{
			// The served CRD must store an explicit weight 0 verbatim
			// (its default 100 applies only when the field is absent):
			// only a live run proves the apiserver does not normalize
			// the disabled backend back on.
			name: "it-route-shim-zeroweight",
			spec: map[string]any{
				"host": "zeroweight.it-route-shim.example.com",
				"to":   map[string]any{"kind": "Service", "name": "it-route-shim", "weight": 0},
				"port": map[string]any{"targetPort": "http"},
			},
			backend:    backendService,
			wantReason: "UnsupportedBackend",
		},
		{
			// The served CRD must accept a traversal-shaped spec.to.name
			// (the pinned schema requires only nonempty), and the shim
			// must refuse it — no request ever carries the name.
			name: "it-route-shim-badname",
			spec: map[string]any{
				"host": "badname.it-route-shim.example.com",
				"to":   map[string]any{"kind": "Service", "name": "../../secrets/kube-system"},
				"port": map[string]any{"targetPort": "http"},
			},
			backend:    nil, // never read: the name is refused before any lookup
			wantReason: "UnsupportedBackend",
		},
		{
			// The review's 50/50 shape, live: the CRD must store
			// alternateBackends verbatim, and the shim must refuse the
			// split rather than admit the Route primary-only — the
			// alternate backend never exists, proving the refusal
			// needs no read.
			name: "it-route-shim-split",
			spec: map[string]any{
				"host":              "split.it-route-shim.example.com",
				"to":                map[string]any{"kind": "Service", "name": "it-route-shim", "weight": 50},
				"alternateBackends": []any{map[string]any{"kind": "Service", "name": "it-route-shim-alt", "weight": 50}},
				"port":              map[string]any{"targetPort": "http"},
			},
			backend:    backendService,
			wantReason: "UnsupportedAlternateBackends",
		},
	}
	for _, r := range refused {
		if r.backend != nil && r.backend.Name != backendService.Name {
			if _, err := cs.CoreV1().Services("stackrox").Create(ctx, r.backend, metav1.CreateOptions{}); err != nil {
				t.Fatalf("creating the %s backend: %v", r.name, err)
			}
			t.Cleanup(func() {
				_ = cs.CoreV1().Services("stackrox").Delete(context.Background(), r.backend.Name, metav1.DeleteOptions{})
			})
		}
		refusedRoute := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "route.openshift.io/v1",
			"kind":       "Route",
			"metadata":   map[string]any{"name": r.name, "namespace": "stackrox"},
			"spec":       r.spec,
		}}
		if _, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Create(ctx, refusedRoute, metav1.CreateOptions{}); err != nil {
			t.Fatalf("creating the %s Route: %v", r.name, err)
		}
		t.Cleanup(func() {
			_ = kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Delete(context.Background(), r.name, metav1.DeleteOptions{})
		})
		if err := kube.WaitForCondition(ctx, 2*time.Minute, "the "+r.name+" Route to be refused", "the "+r.name+" Route was not refused", func(ctx context.Context) (bool, string) {
			live, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Get(ctx, r.name, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			_, cond, why := routeStatusIngress(live)
			if cond == nil {
				return false, why
			}
			if cond["status"] == "False" && cond["reason"] == r.wantReason {
				return true, ""
			}
			return false, fmt.Sprintf("Admitted=%v reason=%v", cond["status"], cond["reason"])
		}); err != nil {
			t.Fatalf("the %s Route was not refused with %s: %v", r.name, r.wantReason, err)
		}
		// The refusal left no owned NodePort — and only a NotFound
		// proves absence: any other read failure is reported, never
		// mistaken for the Service being gone.
		if _, err := cs.CoreV1().Services("stackrox").Get(ctx, r.name+"-route-shim", metav1.GetOptions{}); err == nil {
			t.Errorf("the refused %s Route left an owned Service behind", r.name)
		} else if !apierrors.IsNotFound(err) {
			t.Errorf("reading the refused %s Route's owned Service: %v (only a NotFound proves the refusal left none)", r.name, err)
		}
	}

	// Deleting the Route removes the owned Service through the
	// apiserver's garbage collector — the ownership design's live
	// proof, independent of the layer's probe.
	if err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Delete(ctx, "it-route-shim", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the Route: %v", err)
	}
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the owned Service to be collected", "the owned Service was not collected", func(ctx context.Context) (bool, string) {
		_, err := cs.CoreV1().Services("stackrox").Get(ctx, "it-route-shim-route-shim", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, ""
		}
		if err != nil {
			return false, fmt.Sprintf("reading the owned Service: %v", err)
		}
		return false, "still present"
	}); err != nil {
		t.Errorf("the owned Service did not go with its deleted Route: %v", err)
	}

	// The revocation-ordering proof, live and in the security round's
	// own shape: an admitted hostless Route whose backend Service is
	// deleted while the domain read fails — the domain-read
	// RoleBinding the layer applies ("route-shim-controller-domain" in
	// openshift-ingress-operator) removed, a 403 with the Route and
	// Service permissions still working — loses its owned NodePort and
	// is marked refused, not left exposed until the read recovers. The
	// owned NodePort carries a copy of the backend's old selector and
	// is owned by the Route, not the backend, so nothing but the
	// shim's refusal path would remove it.
	lost := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "route.openshift.io/v1",
		"kind":       "Route",
		"metadata":   map[string]any{"name": "it-route-shim-lostbackend", "namespace": "stackrox"},
		"spec": map[string]any{
			"to":   map[string]any{"kind": "Service", "name": "it-route-shim"},
			"port": map[string]any{"targetPort": "http"},
		},
	}}
	createdLost, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Create(ctx, lost, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating the lost-backend Route: %v", err)
	}
	lostUID := createdLost.GetUID()
	t.Cleanup(func() {
		_ = kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Delete(context.Background(), lost.GetName(), metav1.DeleteOptions{})
	})
	// The premise: the Route is admitted AND owns an allocated NodePort
	// — the ownerReference naming this Route's UID proves the
	// ownership — so the later NotFound assertion is only meaningful
	// against an exposure this Route actually held.
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the lost-backend Route to be admitted", "the lost-backend Route was not admitted", func(ctx context.Context) (bool, string) {
		live, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Get(ctx, lost.GetName(), metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		_, cond, why := routeStatusIngress(live)
		if cond == nil {
			return false, why
		}
		if cond["status"] != "True" {
			return false, fmt.Sprintf("not admitted: %v %v", cond["reason"], cond["message"])
		}
		svc, err := cs.CoreV1().Services("stackrox").Get(ctx, lost.GetName()+"-route-shim", metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("reading the owned Service: %v", err)
		}
		if svc.Spec.Type != corev1.ServiceTypeNodePort || len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].NodePort == 0 {
			return false, fmt.Sprintf("the owned Service is not a NodePort carrying an allocated port: %+v", svc.Spec)
		}
		owners := svc.GetOwnerReferences()
		if len(owners) != 1 || owners[0].Kind != "Route" || owners[0].UID != lostUID {
			return false, fmt.Sprintf("the owned Service's ownerReferences = %+v, want the Route %q", owners, lostUID)
		}
		return true, ""
	}); err != nil {
		t.Fatalf("the lost-backend Route was not admitted first: %v", err)
	}
	// The domain read goes forbidden, and the controller's own log
	// line proves the failure is live before the backend goes: the
	// line must name this Route's reconcile dying on the 403 read —
	// only then does the deletion test the ordering rather than the
	// outcome.
	if err := cs.RbacV1().RoleBindings("openshift-ingress-operator").Delete(ctx, "route-shim-controller-domain", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the domain-read RoleBinding: %v", err)
	}
	pods, err := cs.CoreV1().Pods("route-shim").List(ctx, metav1.ListOptions{LabelSelector: "app=route-shim-controller"})
	if err != nil || len(pods.Items) == 0 {
		t.Fatalf("listing the controller pod: %v (items %d)", err, len(pods.Items))
	}
	controllerPod := pods.Items[0].Name
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the domain read to fail", "the domain read did not fail", func(ctx context.Context) (bool, string) {
		logs, err := podLogs(ctx, cs, "route-shim", controllerPod)
		if err != nil {
			return false, err.Error()
		}
		for _, line := range strings.Split(logs, "\n") {
			if strings.Contains(line, "reconciling Route stackrox/"+lost.GetName()+":") &&
				strings.Contains(line, "reading the domain source") &&
				strings.Contains(line, "403") {
				return true, ""
			}
		}
		return false, "no 403 domain-read failure logged for this Route yet"
	}); err != nil {
		t.Fatalf("the domain read kept succeeding after the RoleBinding deletion: %v", err)
	}
	// The backend Service goes while the domain read answers 403: the
	// Route must be refused naming the backend and its owned NodePort
	// gone.
	if err := cs.CoreV1().Services("stackrox").Delete(ctx, backendService.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the backend Service: %v", err)
	}
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the lost-backend Route to be refused", "the lost-backend Route was not refused", func(ctx context.Context) (bool, string) {
		live, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Get(ctx, lost.GetName(), metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		_, cond, why := routeStatusIngress(live)
		if cond == nil {
			return false, why
		}
		if cond["status"] == "False" && cond["reason"] == "BackendNotFound" {
			return true, ""
		}
		return false, fmt.Sprintf("Admitted=%v reason=%v", cond["status"], cond["reason"])
	}); err != nil {
		t.Fatalf("the backend-lost Route was not refused while the domain read failed: %v", err)
	}
	if _, err := cs.CoreV1().Services("stackrox").Get(ctx, lost.GetName()+"-route-shim", metav1.GetOptions{}); err == nil {
		t.Error("the backend-lost Route left an owned Service behind while the domain read failed")
	} else if !apierrors.IsNotFound(err) {
		t.Errorf("reading the revoked Route's owned Service: %v (only a NotFound proves the revocation)", err)
	}
}

// oneNodeIP returns one node's internal address: a NodePort is served
// on every node, so any one reaches the exposure.
func oneNodeIP(ctx context.Context, cs kubernetes.Interface) (string, error) {
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	for i := range nodes.Items {
		for _, addr := range nodes.Items[i].Status.Addresses {
			if addr.Type == corev1.NodeInternalIP {
				return addr.Address, nil
			}
		}
	}
	return "", errors.New("no node carries an InternalIP")
}

// TestRouteShimWithoutPlatformObjects proves the custom-profile
// no-domain contract live: route-shim over openshift-api-crds alone,
// with no platform-objects and therefore no IngressController domain
// source. The layer's own probe passes (its Route carries an explicit
// host), a hostless Route gets the defined refusal — Admitted=False
// with the reason naming the missing domain source, and no owned
// NodePort left behind — while an explicit-host Route is admitted and
// served. The fetch through the freshly programmed NodePort is the
// programming-window regression: the first connections through a fresh
// NodePort can be refused for seconds while the cluster programs it,
// and the fetch mode retries that window instead of failing the probe
// (the flake the acceptance round caught on Verify, right after
// Apply's probe had released its nodePort).
func TestRouteShimWithoutPlatformObjects(t *testing.T) {
	requireDocker(t)
	requireCleanDaemon(t)
	ctx := context.Background()
	prefix := randomPrefix(t)
	cluster := prefix + "-1"
	stateRoot := filepath.Join(t.TempDir(), "state")

	profileLayers := []string{"openshift-api-crds", routeshim.Name}
	tweak := func(cfg *config.Config) {
		cfg.Profiles = map[string]config.Profile{"route-shim-no-domain": {Layers: profileLayers}}
		cfg.Profile = "route-shim-no-domain"
		cfg.Layers = map[string]yaml.Node{routeshim.Name: stackroxScopeSettings(t)}
	}
	client, _ := testClientAt(t, prefix, stateRoot, tweak, nil)
	if _, err := client.Delete(ctx); err != nil {
		t.Fatalf("pre-clean delete: %v", err)
	}
	t.Cleanup(func() { _, _ = client.Delete(ctx, kindocp.DeleteOptions{Recover: true}) })

	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(records) != 1 || records[0].Name != cluster {
		t.Fatalf("records = %+v, want one record for %s", records, cluster)
	}
	if records[0].Status != kindocp.RecordStatusComplete {
		t.Fatalf("record status = %s, want complete", records[0].Status)
	}
	if !slices.Equal(records[0].Layers, profileLayers) {
		t.Fatalf("record layers = %v, want %v", records[0].Layers, profileLayers)
	}

	// Verify passes in the no-domain profile: the probe Route carries
	// its own host, so nothing needs the IngressController — and this
	// is the flake's timing, Verify's probe running right after
	// Apply's probe released its nodePort.
	results, err := client.Verify(ctx, nil)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, profileLayers, "after create")

	kcPath, err := client.Kubeconfig(ctx, cluster)
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	kubeClient, err := kube.NewClient(kcPath)
	if err != nil {
		t.Fatalf("building kube client: %v", err)
	}
	cs := kubeClient.Clientset

	// The premise: no IngressController default exists in this
	// profile, so a hostless Route has no domain source to read.
	if _, err := kubeClient.Dynamic.Resource(itICGVR).Namespace("openshift-ingress-operator").Get(ctx, "default", metav1.GetOptions{}); err == nil {
		t.Fatal("the IngressController default exists in a profile without platform-objects — the test's premise is broken")
	}

	// The controller image this test's serving and fetch pods run —
	// the same locally built image the Deployment runs.
	deployment, err := cs.AppsV1().Deployments("route-shim").Get(ctx, "route-shim-controller", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the controller deployment: %v", err)
	}
	if available, why := kube.DeploymentAvailable(deployment); !available {
		t.Fatalf("the controller deployment is not Available: %s", why)
	}
	controllerImage := deployment.Spec.Template.Spec.Containers[0].Image

	// The exposure path's workload: a serving pod and its Service.
	serving := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "it-nodomain-serve", Labels: map[string]string{"app": "it-nodomain"}},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:            "serve",
				Image:           controllerImage,
				ImagePullPolicy: corev1.PullNever,
				Args:            []string{"serve"},
				Ports:           []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
			}},
		},
	}
	if _, err := cs.CoreV1().Pods("stackrox").Create(ctx, serving, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the serving pod: %v", err)
	}
	t.Cleanup(func() {
		_ = cs.CoreV1().Pods("stackrox").Delete(context.Background(), serving.Name, metav1.DeleteOptions{})
	})
	if err := kube.WaitForPodRunning(ctx, cs, "stackrox", serving.Name, 2*time.Minute); err != nil {
		t.Fatalf("the serving pod did not run: %v", err)
	}
	backendService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "it-nodomain"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "it-nodomain"},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8080)}},
		},
	}
	if _, err := cs.CoreV1().Services("stackrox").Create(ctx, backendService, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the backend Service: %v", err)
	}
	t.Cleanup(func() {
		_ = cs.CoreV1().Services("stackrox").Delete(context.Background(), backendService.Name, metav1.DeleteOptions{})
	})

	// 1. The hostless Route: the defined refusal, not an invented
	// domain. The status is asserted through the marshaled JSON:
	// unstructured.NestedString cannot index a slice with string keys
	// in this apimachinery, so a per-field read of status.ingress
	// conditions reports missing what is present.
	hostless := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "route.openshift.io/v1",
		"kind":       "Route",
		"metadata":   map[string]any{"name": "it-nodomain-hostless", "namespace": "stackrox"},
		"spec": map[string]any{
			"to":   map[string]any{"kind": "Service", "name": "it-nodomain"},
			"port": map[string]any{"targetPort": "http"},
		},
	}}
	if _, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Create(ctx, hostless, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the hostless Route: %v", err)
	}
	t.Cleanup(func() {
		_ = kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Delete(context.Background(), hostless.GetName(), metav1.DeleteOptions{})
	})
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the hostless Route to be refused", "the hostless Route was not refused", func(ctx context.Context) (bool, string) {
		live, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Get(ctx, hostless.GetName(), metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		entry, cond, why := routeStatusIngress(live)
		if cond == nil {
			return false, why
		}
		if cond["status"] != "False" || cond["reason"] != "NoDomainSource" {
			return false, fmt.Sprintf("Admitted=%v reason=%v", cond["status"], cond["reason"])
		}
		if host, _ := entry["host"].(string); host != "" {
			return false, fmt.Sprintf("a hostless Route was given host %q with no domain source", host)
		}
		return true, ""
	}); err != nil {
		t.Fatalf("the no-domain refusal did not hold live: %v", err)
	}
	live, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Get(ctx, hostless.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	statusJSON, _ := json.Marshal(live.Object["status"])
	if status := string(statusJSON); !strings.Contains(status, "NoDomainSource") || !strings.Contains(status, "openshift-ingress-operator") {
		t.Errorf("the refusal status %s does not carry the reason and a message naming the missing domain source", status)
	}
	// The refusal left no owned Service — only a NotFound proves
	// absence; any other read failure is reported, never mistaken for
	// the Service being gone.
	if _, err := cs.CoreV1().Services("stackrox").Get(ctx, hostless.GetName()+"-route-shim", metav1.GetOptions{}); err == nil {
		t.Error("the no-domain refusal left an owned Service behind")
	} else if !apierrors.IsNotFound(err) {
		t.Errorf("reading the no-domain refused Route's owned Service: %v (only a NotFound proves the refusal left none)", err)
	}

	// 2. An explicit-host Route is admitted in the same profile, and
	// its owned NodePort Service is allocated.
	hosted := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "route.openshift.io/v1",
		"kind":       "Route",
		"metadata":   map[string]any{"name": "it-nodomain-hosted", "namespace": "stackrox"},
		"spec": map[string]any{
			"host": "hosted.it-nodomain.example.com",
			"to":   map[string]any{"kind": "Service", "name": "it-nodomain"},
			"port": map[string]any{"targetPort": "http"},
		},
	}}
	if _, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Create(ctx, hosted, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the hosted Route: %v", err)
	}
	t.Cleanup(func() {
		_ = kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Delete(context.Background(), hosted.GetName(), metav1.DeleteOptions{})
	})
	var nodePort int32
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the hosted Route to be admitted", "the hosted Route was not admitted", func(ctx context.Context) (bool, string) {
		live, err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Get(ctx, hosted.GetName(), metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		_, cond, why := routeStatusIngress(live)
		if cond == nil {
			return false, why
		}
		if cond["status"] != "True" {
			return false, fmt.Sprintf("not admitted: %v %v", cond["reason"], cond["message"])
		}
		svc, err := cs.CoreV1().Services("stackrox").Get(ctx, hosted.GetName()+"-route-shim", metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("reading the owned Service: %v", err)
		}
		if svc.Spec.Type != corev1.ServiceTypeNodePort || len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].NodePort == 0 {
			return false, fmt.Sprintf("the owned Service is not a NodePort carrying an allocated port: %+v", svc.Spec)
		}
		nodePort = svc.Spec.Ports[0].NodePort
		return true, ""
	}); err != nil {
		t.Fatalf("the explicit-host Route was not admitted in the no-domain profile: %v", err)
	}

	// 3. The fetch through the fresh NodePort, at the probe's own
	// timing — immediately after the port's allocation: the client pod
	// must fetch the workload's response through nodeIP:nodePort,
	// tolerating the programming window's refused first connections.
	nodeIP, err := oneNodeIP(ctx, cs)
	if err != nil {
		t.Fatal(err)
	}
	fetchURL := fmt.Sprintf("http://%s:%d/", nodeIP, nodePort)
	fetcher := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "it-nodomain-fetch"},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:            "fetch",
				Image:           controllerImage,
				ImagePullPolicy: corev1.PullNever,
				Args:            []string{"fetch", fetchURL},
			}},
		},
	}
	if _, err := cs.CoreV1().Pods("stackrox").Create(ctx, fetcher, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the fetch pod: %v", err)
	}
	t.Cleanup(func() {
		_ = cs.CoreV1().Pods("stackrox").Delete(context.Background(), fetcher.Name, metav1.DeleteOptions{})
	})
	var fetchPhase corev1.PodPhase
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the fetch pod to finish", "the fetch pod did not finish", func(ctx context.Context) (bool, string) {
		pod, err := cs.CoreV1().Pods("stackrox").Get(ctx, fetcher.Name, metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		switch pod.Status.Phase {
		case corev1.PodSucceeded, corev1.PodFailed:
			fetchPhase = pod.Status.Phase
			return true, ""
		default:
			return false, string(pod.Status.Phase)
		}
	}); err != nil {
		t.Fatalf("fetching %s through the NodePort: %v", fetchURL, err)
	}
	if fetchPhase == corev1.PodFailed {
		logs, logErr := podLogs(ctx, cs, "stackrox", fetcher.Name)
		if logErr != nil {
			t.Fatalf("the fetch through the fresh NodePort failed; reading its logs: %v", logErr)
		}
		t.Fatalf("the fetch through the fresh NodePort failed: %s", strings.TrimSpace(logs))
	}
	logs, err := podLogs(ctx, cs, "stackrox", fetcher.Name)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(logs) != "route-shim self-test ok" {
		t.Errorf("the response fetched through the NodePort was %q, want the served response", logs)
	}

	// 4. Deleting the Route collects the owned Service through the
	// apiserver's garbage collector, with no platform-objects around.
	if err := kubeClient.Dynamic.Resource(itRouteGVR).Namespace("stackrox").Delete(ctx, hosted.GetName(), metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the hosted Route: %v", err)
	}
	if err := kube.WaitForCondition(ctx, 2*time.Minute, "the owned Service to be collected", "the owned Service was not collected", func(ctx context.Context) (bool, string) {
		_, err := cs.CoreV1().Services("stackrox").Get(ctx, hosted.GetName()+"-route-shim", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, ""
		}
		if err != nil {
			return false, fmt.Sprintf("reading the owned Service: %v", err)
		}
		return false, "still present"
	}); err != nil {
		t.Errorf("the owned Service did not go with its deleted Route (no-domain profile): %v", err)
	}
}

func podLogs(ctx context.Context, cs kubernetes.Interface, namespace, name string) (string, error) {
	stream, err := cs.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = stream.Close() }()
	body, err := io.ReadAll(stream)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// sortedPairs renders a label map deterministically for comparison.
func sortedPairs(m map[string]string) []string {
	pairs := make([]string, 0, len(m))
	for k, v := range m {
		pairs = append(pairs, k+"="+v)
	}
	slices.Sort(pairs)
	return pairs
}
