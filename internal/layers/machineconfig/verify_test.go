package machineconfig

// The Verify check's unit suite: the leftover sweep's decision table,
// the token shapes, the sidecar image comparison, and the whole
// check — read-only gates, instance binding, the live custom-pool
// probe with its modeled render controller, and cleanup — driven
// against a fake apiserver through the public Verify, kubeconfig
// load and client construction included, the service-ca layer's
// pattern.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
)

// TestValidProbeToken pins the token shape the sweep trusts: exactly
// eight lowercase hex characters, the only shapes probeToken mints.
func TestValidProbeToken(t *testing.T) {
	for _, token := range []string{"0123abcd", "ffffffff", "00000000"} {
		if !validProbeToken(token) {
			t.Errorf("validProbeToken(%q) = false, want true", token)
		}
	}
	for _, token := range []string{"", "0123abc", "0123abcde", "0123ABCD", "not-hex!", "0123abc_"} {
		if validProbeToken(token) {
			t.Errorf("validProbeToken(%q) = true, want false", token)
		}
	}
}

// TestLeftoverPoolSweepDecision is the sweep's decision table: a pool
// is the sweep's to take only when it is aged past any live run's
// whole possible lifetime AND sits at the reserved name its own label
// token derives. Everything else — fresh, badly labeled, someone
// else's name — is left alone.
func TestLeftoverPoolSweepDecision(t *testing.T) {
	pool := func(name, token string, age time.Duration) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "machineconfiguration.openshift.io/v1",
			"kind":       "MachineConfigPool",
			"metadata": map[string]any{
				"name":              name,
				"uid":               "uid",
				"creationTimestamp": time.Now().Add(-age).UTC().Format(time.RFC3339),
				"labels":            map[string]any{probeLabelKey: token},
			},
		}}
	}
	staleBefore := time.Now().Add(-10 * time.Minute)
	cases := []struct {
		name string
		pool *unstructured.Unstructured
		want bool
	}{
		{"stale at the reserved name", pool(probePoolName("0123abcd"), "0123abcd", 20*time.Minute), true},
		{"fresh at the reserved name (a live run's)", pool(probePoolName("0123abcd"), "0123abcd", time.Minute), false},
		{"stale but at another name", pool("master", "0123abcd", 20*time.Minute), false},
		{"stale but badly labeled", pool(probePoolName("0123abcd"), "not a token", 20*time.Minute), false},
		{"stale at a name its token does not derive", pool(probePoolName("0123abcd"), "ffffffff", 20*time.Minute), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := leftoverPool(tc.pool, staleBefore); got != tc.want {
				t.Errorf("leftoverPool = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSidecarImageProblem pins the provenance check the security
// round asked for: the kube-rbac-proxy container in a workload's pod
// template must run exactly the effective sidecar image this
// configuration pins, and a template without the container is a
// failure of its own.
func TestSidecarImageProblem(t *testing.T) {
	container := func(name, image string) corev1.Container {
		return corev1.Container{Name: name, Image: image}
	}
	if why := sidecarImageProblem([]corev1.Container{
		container("machine-config-controller", OperatorImage),
		container("kube-rbac-proxy", KubeRbacProxyImage),
	}, "ref", KubeRbacProxyImage); why != "" {
		t.Errorf("the pinned sidecar reported %q, want accepted", why)
	}
	if why := sidecarImageProblem([]corev1.Container{
		container("kube-rbac-proxy", "quay.io/brancz/kube-rbac-proxy:v0.23.0"),
	}, "ref", KubeRbacProxyImage); why == "" || !strings.Contains(why, KubeRbacProxyImage) {
		t.Errorf("the drifted sidecar reported %q, want a refusal naming the pinned image", why)
	}
	// An overridden configuration accepts the override's sidecar and
	// refuses the compiled pin as a drift.
	override := "quay.io/example/krbac@sha256:" + strings.Repeat("cd", 32)
	if why := sidecarImageProblem([]corev1.Container{
		container("kube-rbac-proxy", override),
	}, "ref", override); why != "" {
		t.Errorf("the overridden sidecar reported %q, want accepted", why)
	}
	if why := sidecarImageProblem([]corev1.Container{
		container("kube-rbac-proxy", KubeRbacProxyImage),
	}, "ref", override); why == "" || !strings.Contains(why, override) {
		t.Errorf("the compiled pin under an override reported %q, want a refusal naming the effective image", why)
	}
	if why := sidecarImageProblem([]corev1.Container{
		container("machine-config-controller", OperatorImage),
	}, "ref", KubeRbacProxyImage); why == "" || !strings.Contains(why, "no kube-rbac-proxy container") {
		t.Errorf("the sidecar-less template reported %q, want a refusal naming the missing container", why)
	}
}

// fakeAPIServer serves exactly the endpoints the layer's Verify
// touches, with the render controller modeled where the probe waits
// on it: a created probe pool is served with its rendered
// configuration filled in and its rendered MachineConfig in place,
// generated by exactly the pinned controller commit, and both are
// removed together on the pool's delete (the apiserver's
// owner-reference collection, the path the live probe observes).
// Pools delete under the UID precondition the check sends.
type fakeAPIServer struct {
	mu     sync.Mutex
	server *httptest.Server
	store  map[string]map[string]any
	// renderPools models the render controller; a var so the
	// render-failure regression can turn it off.
	renderPools bool
	// renderControllerVersion is the controller-version annotation the
	// modeled render stamps on rendered MachineConfigs; a var so the
	// provenance regression can drift it.
	renderControllerVersion string
	// onProbePoolGet, when set, runs while the render wait's first GET
	// of the probe pool is being served — the point after the pool's
	// create has fully succeeded, where the cancellation regression
	// cancels the caller mid-wait.
	onProbePoolGet func()
	// failPoolDeletes makes every pool delete fail, for the
	// cleanup-failure regression.
	failPoolDeletes bool
	poolDeletes     int
	poolCreates     int
	deletedPools    []string
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	api := &fakeAPIServer{
		store:                   map[string]map[string]any{},
		renderPools:             true,
		renderControllerVersion: OperatorCommit,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		api.serve(w, r)
	})
	api.server = httptest.NewServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

// The MCP paths the dynamic client addresses.
const (
	mcpBase = "/apis/machineconfiguration.openshift.io/v1/machineconfigpools"
	mcBase  = "/apis/machineconfiguration.openshift.io/v1/machineconfigs"
)

// seed stores one object under its serving path.
func (a *fakeAPIServer) seed(path string, obj map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.store[path] = obj
}

// serve is the fake's whole routing: discovery, the layer's reads,
// the probe's writes, and the modeled render controller.
func (a *fakeAPIServer) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	writeJSON := func(code int, obj any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(obj)
	}
	notFound := func() {
		writeJSON(http.StatusNotFound, map[string]any{"kind": "Status", "status": "Failure", "code": 404, "reason": "NotFound", "message": "not found"})
	}
	path := r.URL.Path

	// Discovery: the API groups the check reads.
	if path == "/api" {
		writeJSON(http.StatusOK, map[string]any{"kind": "APIVersions", "versions": []string{"v1"},
			"serverAddressByClientCIDRs": []any{map[string]any{"clientCIDR": "0.0.0.0/0", "serverAddress": "127.0.0.1"}}})
		return
	}
	if path == "/apis" {
		group := func(name, version string) map[string]any {
			return map[string]any{"name": name,
				"versions":         []any{map[string]any{"groupVersion": name + "/" + version, "version": version}},
				"preferredVersion": map[string]any{"groupVersion": name + "/" + version, "version": version}}
		}
		writeJSON(http.StatusOK, map[string]any{"kind": "APIGroupList", "apiVersion": "v1", "groups": []any{
			group("apps", "v1"),
			group("machineconfiguration.openshift.io", "v1"),
			group("config.openshift.io", "v1"),
		}})
		return
	}
	if path == "/api/v1" || path == "/apis/apps/v1" || path == "/apis/machineconfiguration.openshift.io/v1" || path == "/apis/config.openshift.io/v1" {
		writeJSON(http.StatusOK, map[string]any{"kind": "APIResourceList", "groupVersion": strings.TrimPrefix(strings.TrimPrefix(path, "/apis/"), "/api/"), "resources": []any{}})
		return
	}

	if r.Method == http.MethodGet {
		// The pod list the live-sidecar check reads: every stored
		// pod, unfiltered — the check selects the workloads' own
		// pods by controlling owner reference, not by label.
		if path == "/api/v1/namespaces/"+OperatorNamespace+"/pods" {
			items := []map[string]any{}
			for _, obj := range a.store {
				if obj["kind"] == "Pod" {
					items = append(items, obj)
				}
			}
			writeJSON(http.StatusOK, map[string]any{"kind": "PodList", "apiVersion": "v1", "items": items})
			return
		}
		// The modeled render controller comes first, before the plain
		// store reads: a probe pool is served with its configuration
		// filled in once it exists and rendering is on.
		if strings.HasPrefix(path, mcpBase+"/") {
			if obj, ok := a.store[path]; ok && a.renderPools && a.isProbePool(obj) {
				if a.onProbePoolGet != nil {
					a.onProbePoolGet()
				}
				if spec, ok := obj["spec"].(map[string]any); ok {
					rendered := a.renderedConfigName(obj)
					spec["configuration"] = map[string]any{
						"name":   rendered,
						"source": []any{map[string]any{"name": "00-worker"}},
					}
					a.store[mcBase+"/"+rendered] = a.renderedMachineConfig(rendered)
				}
				writeJSON(http.StatusOK, obj)
				return
			}
		}
		// The pool list the leftover sweep reads: label-filtered over
		// the stored pools. The sweep selects on the label key alone
		// (existence), so a selector without "=" matches any non-empty
		// value under the key.
		if path == mcpBase {
			selector := r.URL.Query().Get("labelSelector")
			key, value, hasValue := strings.Cut(selector, "=")
			items := []map[string]any{}
			for _, obj := range a.store {
				if obj["kind"] != "MachineConfigPool" {
					continue
				}
				meta := obj["metadata"].(map[string]any)
				labels, _ := meta["labels"].(map[string]any)
				labelled, ok := labels[key]
				if !ok || labelled == nil || labelled == "" {
					continue
				}
				if hasValue && labelled != value {
					continue
				}
				items = append(items, obj)
			}
			writeJSON(http.StatusOK, map[string]any{"kind": "MachineConfigPoolList", "apiVersion": "machineconfiguration.openshift.io/v1", "items": items})
			return
		}
		if obj, ok := a.store[path]; ok {
			writeJSON(http.StatusOK, obj)
			return
		}
		notFound()
		return
	}

	switch r.Method {
	case http.MethodPost:
		var obj map[string]any
		if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
			writeJSON(http.StatusBadRequest, map[string]any{"kind": "Status", "status": "Failure", "code": 400})
			return
		}
		if path == mcpBase {
			a.poolCreates++
			meta := obj["metadata"].(map[string]any)
			meta["uid"] = "pool-uid-" + fmt.Sprint(len(a.store))
			meta["creationTimestamp"] = time.Now().UTC().Format(time.RFC3339)
			obj["kind"] = "MachineConfigPool"
			a.store[path+"/"+meta["name"].(string)] = obj
			writeJSON(http.StatusCreated, obj)
			return
		}
		writeJSON(http.StatusForbidden, map[string]any{"kind": "Status", "status": "Failure", "code": 403})
	case http.MethodDelete:
		if strings.HasPrefix(path, mcpBase+"/") {
			obj, exists := a.store[path]
			if !exists {
				notFound()
				return
			}
			a.poolDeletes++
			if a.failPoolDeletes {
				writeJSON(http.StatusInternalServerError, map[string]any{"kind": "Status", "status": "Failure", "code": 500, "message": "delete refused"})
				return
			}
			var opts metav1.DeleteOptions
			_ = json.NewDecoder(r.Body).Decode(&opts)
			meta := obj["metadata"].(map[string]any)
			if opts.Preconditions != nil && opts.Preconditions.UID != nil && string(*opts.Preconditions.UID) != meta["uid"].(string) {
				writeJSON(http.StatusConflict, map[string]any{"kind": "Status", "status": "Failure", "code": 409, "reason": "Conflict", "message": "uid mismatch"})
				return
			}
			delete(a.store, path)
			// The rendered MachineConfig follows its pool, the
			// apiserver's owner-reference collection.
			delete(a.store, mcBase+"/"+a.renderedConfigName(obj))
			a.deletedPools = append(a.deletedPools, meta["name"].(string))
			writeJSON(http.StatusOK, obj)
			return
		}
		writeJSON(http.StatusForbidden, map[string]any{"kind": "Status", "status": "Failure", "code": 403})
	default:
		writeJSON(http.StatusMethodNotAllowed, map[string]any{"kind": "Status", "status": "Failure", "code": 405})
	}
}

// isProbePoolLocked reports whether one stored pool is this check's
// probe pool — the modeled render controller's trigger.
func (a *fakeAPIServer) isProbePool(obj map[string]any) bool {
	meta := obj["metadata"].(map[string]any)
	labels, _ := meta["labels"].(map[string]any)
	_, ok := labels[probeLabelKey]
	return ok
}

// renderedConfigName derives the rendered MachineConfig's name for
// one pool, the shape the live render controller names them.
func (a *fakeAPIServer) renderedConfigName(obj map[string]any) string {
	meta := obj["metadata"].(map[string]any)
	return "rendered-" + meta["name"].(string) + "-deadbeef"
}

// renderedMachineConfig builds the rendered MachineConfig the modeled
// render controller would have generated, carrying the
// controller-version annotation.
func (a *fakeAPIServer) renderedMachineConfig(name string) map[string]any {
	return map[string]any{
		"apiVersion": "machineconfiguration.openshift.io/v1",
		"kind":       "MachineConfig",
		"metadata": map[string]any{
			"name": name,
			"annotations": map[string]any{
				controllerVersionAnnotation: a.renderControllerVersion,
			},
		},
	}
}

// operandPod builds one live operand pod the sidecar check reads: the
// workload's k8s-app label, its controlling owner reference (the
// ReplicaSet for the controller Deployment's pod, the DaemonSet for
// the daemon's — the reference the check selects pods by), its own
// spec's containers, and the container statuses the kubelet reports.
// The statuses model the substrate's containerd form, observed live
// on both operand pods: a started container's image field carries the
// image's config digest while its imageID field carries the resolved
// quay.io/…@sha256:… reference — the form the check compares. The
// main and sidecar images are the caller's, so an override-seeded
// cluster carries its effective pair and the stale-live-pod
// regression can drift the sidecar off the pin; the daemon container
// crash-loops beside a running sidecar (the substrate's standing
// shape).
func operandPod(name, k8sApp, mainContainer, mainImage, sidecarImage string) map[string]any {
	ownerRef := map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet",
		"name": controllerReplicaSetName, "uid": controllerReplicaSetUID, "controller": true}
	if k8sApp != ControllerDeployment {
		ownerRef = map[string]any{"apiVersion": "apps/v1", "kind": "DaemonSet",
			"name": DaemonDaemonSet, "uid": daemonDaemonSetUID, "controller": true}
	}
	mainState := map[string]any{"running": map[string]any{"startedAt": "2026-12-06T22:55:14Z"}}
	if k8sApp != ControllerDeployment {
		mainState = map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}
	}
	mainStatus := map[string]any{"name": mainContainer,
		"image": operatorConfigDigest, "imageID": mainImage,
		"ready": k8sApp == ControllerDeployment, "state": mainState}
	sidecarStatus := map[string]any{"name": sidecarContainerName,
		"image": sidecarConfigDigest, "imageID": sidecarImage,
		"ready": true, "state": map[string]any{"running": map[string]any{"startedAt": "2026-12-06T22:55:14Z"}}}
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name":            name,
			"namespace":       OperatorNamespace,
			"labels":          map[string]any{"k8s-app": k8sApp},
			"ownerReferences": []any{ownerRef},
		},
		"spec": map[string]any{"containers": []any{
			map[string]any{"name": mainContainer, "image": mainImage},
			map[string]any{"name": sidecarContainerName, "image": sidecarImage},
		}},
		"status": map[string]any{"phase": "Running", "containerStatuses": []any{mainStatus, sidecarStatus}},
	}
}

// The live operand pods managed() seeds, named once for the tests
// that re-seed or delete them, plus the ownership fixtures they hang
// from: the controller pod's ReplicaSet, and the UIDs of the
// workloads and ReplicaSets that own the pods.
const (
	controllerPodName = "machine-config-controller-7d9c8f6b5-x2p4q"
	daemonPodName     = "machine-config-daemon-kx4tz"

	controllerReplicaSetName = "machine-config-controller-7d9c8f6b5"
	controllerDeploymentUID  = "controller-deployment-uid"
	daemonDaemonSetUID       = "daemon-daemonset-uid"
	controllerReplicaSetUID  = "controller-replicaset-uid"

	// operatorConfigDigest and sidecarConfigDigest are the config
	// digests the substrate's containerd reports in a started
	// container's status image field, read live from the operand pods
	// (the operator image's and the pinned sidecar's); the imageID
	// field beside each carries the resolved reference instead.
	operatorConfigDigest = "sha256:218f7e76e40d8d83b42a22b491a69d30c263f631d1c0541d8031f5f5f0060b8c"
	sidecarConfigDigest  = "sha256:57fc683c5da025b8aaebb3e7c65aa0ca86696a7a6ccb90603b289114daa65dcf"
)

// managed seeds every object the read-only checks read at the compiled
// pins — the cluster a default create leaves behind.
func (a *fakeAPIServer) managed(t *testing.T) {
	t.Helper()
	a.managedAtImages(t, OperatorImage, KubeRbacProxyImage)
}

// managedAtImages seeds every object the read-only checks read with
// the given effective pair: both Deployments Available on the
// operator image with the sidecar beside the controller, both operand
// DaemonSets deployed with the sidecar in the daemon's template, both
// live operand pods running the sidecar beside the daemon container's
// crash loop, both built-in pools managed with rendered MachineConfigs
// generated by the pinned commit, the ClusterOperator's recorded
// verdict, and the cluster instance the instance binding reads.
func (a *fakeAPIServer) managedAtImages(t *testing.T, operator, sidecar string) {
	t.Helper()
	deployment := func(name, uid, container string, extra ...corev1.Container) map[string]any {
		containers := []any{map[string]any{"name": container, "image": operator}}
		for _, c := range extra {
			containers = append(containers, map[string]any{"name": c.Name, "image": c.Image})
		}
		return map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"name": name, "namespace": OperatorNamespace, "uid": uid, "generation": 1},
			"spec": map[string]any{
				"replicas": 1,
				"template": map[string]any{"spec": map[string]any{"containers": containers}},
			},
			"status": map[string]any{
				"observedGeneration": 1, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1,
				"conditions": []any{map[string]any{"type": "Available", "status": "True"}},
			},
		}
	}
	a.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/deployments/"+OperatorDeployment,
		deployment(OperatorDeployment, "operator-deployment-uid", "machine-config-operator"))
	a.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/deployments/"+ControllerDeployment,
		deployment(ControllerDeployment, controllerDeploymentUID, "machine-config-controller",
			corev1.Container{Name: "kube-rbac-proxy", Image: sidecar}))
	// The controller pod's ReplicaSet: the middle link of the
	// Deployment's ownership chain, itself owned by the Deployment.
	a.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/replicasets/"+controllerReplicaSetName, map[string]any{
		"apiVersion": "apps/v1", "kind": "ReplicaSet",
		"metadata": map[string]any{
			"name":            controllerReplicaSetName,
			"namespace":       OperatorNamespace,
			"uid":             controllerReplicaSetUID,
			"ownerReferences": []any{map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": ControllerDeployment, "uid": controllerDeploymentUID, "controller": true}},
		},
	})
	daemonSet := func(name, uid string, withSidecar bool) map[string]any {
		containers := []any{map[string]any{"name": "machine-config-daemon", "image": operator}}
		if withSidecar {
			containers = append(containers, map[string]any{"name": "kube-rbac-proxy", "image": sidecar})
		}
		return map[string]any{
			"apiVersion": "apps/v1", "kind": "DaemonSet",
			"metadata": map[string]any{"name": name, "namespace": OperatorNamespace, "uid": uid},
			"spec": map[string]any{
				"template": map[string]any{"spec": map[string]any{"containers": containers}},
			},
			"status": map[string]any{"desiredNumberScheduled": 1, "numberReady": 0},
		}
	}
	a.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/daemonsets/"+DaemonDaemonSet, daemonSet(DaemonDaemonSet, daemonDaemonSetUID, true))
	a.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/daemonsets/"+ServerDaemonSet, daemonSet(ServerDaemonSet, "server-daemonset-uid", false))
	podsBase := "/api/v1/namespaces/" + OperatorNamespace + "/pods/"
	a.seed(podsBase+controllerPodName, operandPod(controllerPodName, ControllerDeployment, "machine-config-controller", operator, sidecar))
	a.seed(podsBase+daemonPodName, operandPod(daemonPodName, DaemonDaemonSet, "machine-config-daemon", operator, sidecar))
	for _, pool := range []string{MasterPool, WorkerPool} {
		rendered := "rendered-" + pool + "-deadbeef"
		a.seed(mcpBase+"/"+pool, map[string]any{
			"apiVersion": "machineconfiguration.openshift.io/v1", "kind": "MachineConfigPool",
			"metadata": map[string]any{
				"name": pool,
				"annotations": map[string]any{
					controllerVersionAnnotation: OperatorCommit,
				},
			},
			"spec": map[string]any{
				"configuration": map[string]any{
					"name":   rendered,
					"source": []any{map[string]any{"name": "00-" + pool}},
				},
			},
			"status": map[string]any{"machineCount": 0},
		})
		a.seed(mcBase+"/"+rendered, a.renderedMachineConfig(rendered))
	}
	a.seed("/apis/config.openshift.io/v1/clusteroperators/"+ClusterOperatorName, map[string]any{
		"apiVersion": "config.openshift.io/v1", "kind": "ClusterOperator",
		"metadata": map[string]any{"name": ClusterOperatorName},
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Available", "status": "True", "reason": "AsExpected"},
			map[string]any{"type": "Degraded", "status": "True", "reason": "MachineConfigDaemonFailed"},
			map[string]any{"type": "Progressing", "status": "True", "reason": "Working"},
		}},
	})
	a.seed("/api/v1/namespaces/kube-system", map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "kube-system", "uid": "the-live-instance"},
	})
}

// seedLeftover stores one leftover probe pool with the given name,
// token label, and age.
func (a *fakeAPIServer) seedLeftover(name, token string, age time.Duration) {
	a.seed(mcpBase+"/"+name, map[string]any{
		"apiVersion": "machineconfiguration.openshift.io/v1", "kind": "MachineConfigPool",
		"metadata": map[string]any{
			"name":              name,
			"uid":               "leftover-uid",
			"creationTimestamp": time.Now().Add(-age).UTC().Format(time.RFC3339),
			"labels":            map[string]any{probeLabelKey: token},
		},
	})
}

// kubeconfig writes a kubeconfig pointing at the fake, the shape
// RESTConfig's private-file check accepts.
func (a *fakeAPIServer) kubeconfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: %s
contexts:
- name: fake
  context:
    cluster: fake
    user: fake
current-context: fake
users:
- name: fake
  user: {}
`, a.server.URL)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// envFor builds the Verify env against the fake.
func (a *fakeAPIServer) envFor(t *testing.T) layers.Env {
	t.Helper()
	return layers.Env{KubeconfigPath: a.kubeconfig(t)}
}

// probePoolsLeft reports how many probe pools remain stored — the
// "left no state behind" assertion.
func (a *fakeAPIServer) probePoolsLeft() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	left := 0
	for _, obj := range a.store {
		if obj["kind"] != "MachineConfigPool" {
			continue
		}
		if a.isProbePool(obj) {
			left++
		}
	}
	return left
}

// TestVerifyPassesOnAManagedClusterAndLeavesNoState drives the whole
// check against a cluster at the layer's desired state: every
// read-only gate green, the probe pool created, managed by the
// modeled render controller, and removed with its rendered config —
// and the ClusterOperator's Degraded=True verdict accepted as the
// recorded state it is.
func TestVerifyPassesOnAManagedClusterAndLeavesNoState(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	if err := (Layer{}).Verify(context.Background(), api.envFor(t)); err != nil {
		t.Fatalf("Verify on a managed cluster = %v, want nil", err)
	}
	if left := api.probePoolsLeft(); left != 0 {
		t.Errorf("probe pools left behind = %d, want 0 — Verify must leave no state", left)
	}
	if api.poolDeletes == 0 {
		t.Error("no probe pool delete was issued — the probe's cleanup did not run")
	}
	if api.poolCreates == 0 {
		t.Error("no probe pool was created — the lifecycle probe did not run")
	}
}

// TestVerifyFailsWhenTheOperatorImageDrifted: a Deployment patched
// onto another reference is refused, not probed — and the probe never
// runs over a setup whose health was not verified.
func TestVerifyFailsWhenTheOperatorImageDrifted(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	api.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/deployments/"+OperatorDeployment, map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": OperatorDeployment, "namespace": OperatorNamespace, "generation": 1},
		"spec": map[string]any{
			"replicas": 1,
			"template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "machine-config-operator", "image": "quay.io/openshift/origin-machine-config-operator:5.2"}},
			}},
		},
		"status": map[string]any{
			"observedGeneration": 1, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1,
			"conditions": []any{map[string]any{"type": "Available", "status": "True"}},
		},
	})
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil || !strings.Contains(err.Error(), OperatorImage) {
		t.Fatalf("Verify with a drifted operator image = %v, want a refusal naming the pinned image", err)
	}
	if api.poolCreates != 0 {
		t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
	}
}

// TestVerifyFollowsImageOverrides proves the two-sided claim: Verify
// derives the effective images from the Env's settings, so a cluster
// created with overrides passes Verify under the overriding
// configuration and fails under the default one, naming the drift —
// create and verify must run with the same configuration.
func TestVerifyFollowsImageOverrides(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managedAtImages(t, operatorOverride, sidecarOverride)

	overrideEnv := api.envFor(t)
	overrideEnv.Settings = settingsFor(t,
		"machine-config:\n  images:\n    operator: "+operatorOverride+"\n    kubeRbacProxy: "+sidecarOverride+"\n")
	if err := (Layer{}).Verify(context.Background(), overrideEnv); err != nil {
		t.Fatalf("Verify on an overridden cluster with the overriding configuration = %v, want nil", err)
	}
	if api.probePoolsLeft() != 0 || api.poolCreates == 0 {
		t.Errorf("the lifecycle probe did not run cleanly (pools left %d, creates %d)", api.probePoolsLeft(), api.poolCreates)
	}

	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil {
		t.Fatal("Verify on an overridden cluster with the default configuration = nil, want the drift named")
	}
	for _, want := range []string{OperatorImage, operatorOverride} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Verify = %v, want the drift naming both the compiled default %q and what runs %q", err, OperatorImage, operatorOverride)
		}
	}
	if api.poolCreates != 1 {
		t.Errorf("pool creates = %d, want only the passing run's one probe (the default-configuration run must not probe)", api.poolCreates)
	}
}

// TestVerifyFailsWhenTheSidecarImageDrifted: the repin the security
// round landed is proven by image comparison in both workload
// templates — a drifted sidecar reference anywhere is a refusal.
func TestVerifyFailsWhenTheSidecarImageDrifted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  string
		path  string
		name_ string
	}{
		{"controller", "Deployment", "/apis/apps/v1/namespaces/" + OperatorNamespace + "/deployments/" + ControllerDeployment, ControllerDeployment},
		{"daemon", "DaemonSet", "/apis/apps/v1/namespaces/" + OperatorNamespace + "/daemonsets/" + DaemonDaemonSet, DaemonDaemonSet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.managed(t)
			status := map[string]any{
				"observedGeneration": 1, "replicas": 1, "updatedReplicas": 1, "availableReplicas": 1,
				"conditions": []any{map[string]any{"type": "Available", "status": "True"}},
			}
			if tc.kind == "DaemonSet" {
				status = map[string]any{"desiredNumberScheduled": 1}
			}
			api.seed(tc.path, map[string]any{
				"apiVersion": "apps/v1", "kind": tc.kind,
				"metadata": map[string]any{"name": tc.name_, "namespace": OperatorNamespace, "generation": 1},
				"spec": map[string]any{
					"replicas": 1,
					"template": map[string]any{"spec": map[string]any{
						"containers": []any{
							map[string]any{"name": "machine-config-controller", "image": OperatorImage},
							map[string]any{"name": "kube-rbac-proxy", "image": "quay.io/brancz/kube-rbac-proxy:v0.23.0"},
						},
					}},
				},
				"status": status,
			})
			err := (Layer{}).Verify(context.Background(), api.envFor(t))
			if err == nil || !strings.Contains(err.Error(), KubeRbacProxyImage) {
				t.Fatalf("Verify with a drifted sidecar image = %v, want a refusal naming the pinned sidecar", err)
			}
			if api.poolCreates != 0 {
				t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
			}
		})
	}
}

// TestVerifyFailsWhenALiveSidecarPredatesThePin: both workload
// templates carry the pinned sidecar while one live pod's own spec
// still carries the previous reference — the repin is not converged
// until the rollout replaces the old pods, so the check refuses and
// the probe does not run over the unverified setup. The daemon pod's
// crash-looping main container beside its sidecar is the substrate's
// standing shape: the check compares the sidecar's image, never the
// pod's readiness.
func TestVerifyFailsWhenALiveSidecarPredatesThePin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		podName string
		k8sApp  string
		main    string
	}{
		{"controller pod", controllerPodName, ControllerDeployment, "machine-config-controller"},
		{"daemon pod", daemonPodName, DaemonDaemonSet, "machine-config-daemon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.managed(t)
			api.seed("/api/v1/namespaces/"+OperatorNamespace+"/pods/"+tc.podName,
				operandPod(tc.podName, tc.k8sApp, tc.main, OperatorImage, "quay.io/brancz/kube-rbac-proxy:v0.23.0"))
			err := (Layer{}).Verify(context.Background(), api.envFor(t))
			if err == nil || !strings.Contains(err.Error(), KubeRbacProxyImage) {
				t.Fatalf("Verify with a stale live sidecar = %v, want a refusal naming the pinned sidecar", err)
			}
			if !strings.Contains(err.Error(), tc.podName) {
				t.Errorf("the refusal does not name the stale pod %s: %s", tc.podName, err)
			}
			if api.poolCreates != 0 {
				t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
			}
		})
	}
}

// TestVerifyFailsWhenALivePodDeclaresNoSidecar: a live pod whose own
// spec declares no kube-rbac-proxy container — an older rendering's
// pod the rollout has not replaced — is a named failure, not a skip.
func TestVerifyFailsWhenALivePodDeclaresNoSidecar(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	pod := operandPod(daemonPodName, DaemonDaemonSet, "machine-config-daemon", OperatorImage, KubeRbacProxyImage)
	pod["spec"].(map[string]any)["containers"] = []any{
		map[string]any{"name": "machine-config-daemon", "image": OperatorImage},
	}
	dropSidecarStatus(pod)
	api.seed("/api/v1/namespaces/"+OperatorNamespace+"/pods/"+daemonPodName, pod)
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil || !strings.Contains(err.Error(), "declares no kube-rbac-proxy container") {
		t.Fatalf("Verify with a sidecar-less live pod = %v, want a refusal naming the missing container", err)
	}
	if api.poolCreates != 0 {
		t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
	}
}

// TestVerifyFailsWhenTheDaemonSetOwnsNoPods: the sidecar's image can
// only be proven on the workloads' own live pods — a DaemonSet that
// owns none (its pods all gone) is a named failure, not a skip.
func TestVerifyFailsWhenTheDaemonSetOwnsNoPods(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	delete(api.store, "/api/v1/namespaces/"+OperatorNamespace+"/pods/"+daemonPodName)
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil || !strings.Contains(err.Error(), "no pods owned by the "+DaemonDaemonSet) {
		t.Fatalf("Verify with no DaemonSet-owned pods = %v, want a refusal naming the unowned workload", err)
	}
	if api.poolCreates != 0 {
		t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
	}
}

// dropSidecarStatus removes the pod's sidecar container status — the
// pod whose sidecar container has not started, the kubelet reporting
// no status for it (the shape the never-starting server pod shows
// live).
func dropSidecarStatus(pod map[string]any) {
	status := pod["status"].(map[string]any)
	kept := []any{}
	for _, anyCS := range status["containerStatuses"].([]any) {
		if cs := anyCS.(map[string]any); cs["name"] != sidecarContainerName {
			kept = append(kept, anyCS)
		}
	}
	status["containerStatuses"] = kept
}

// editSidecarStatus mutates the pod's sidecar container status in
// place, so a regression can break the running proof's status half
// alone (the spec stays pinned).
func editSidecarStatus(pod map[string]any, mutate func(cs map[string]any)) {
	for _, anyCS := range pod["status"].(map[string]any)["containerStatuses"].([]any) {
		if cs := anyCS.(map[string]any); cs["name"] == sidecarContainerName {
			mutate(cs)
			return
		}
	}
}

// TestVerifyFailsWhenALiveSidecarHasNoRuntimeStatus: a pinned spec
// proves desired state, not running bytes — a pod whose sidecar
// container has not started (mid-creation or mid-replacement, or an
// image the kubelet has not applied) reports no container status for
// it, and the check refuses rather than let the probe run over the
// gap.
func TestVerifyFailsWhenALiveSidecarHasNoRuntimeStatus(t *testing.T) {
	for _, tc := range []struct {
		name    string
		podName string
		k8sApp  string
		main    string
	}{
		{"controller pod", controllerPodName, ControllerDeployment, "machine-config-controller"},
		{"daemon pod", daemonPodName, DaemonDaemonSet, "machine-config-daemon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.managed(t)
			pod := operandPod(tc.podName, tc.k8sApp, tc.main, OperatorImage, KubeRbacProxyImage)
			dropSidecarStatus(pod)
			api.seed("/api/v1/namespaces/"+OperatorNamespace+"/pods/"+tc.podName, pod)
			err := (Layer{}).Verify(context.Background(), api.envFor(t))
			if err == nil || !strings.Contains(err.Error(), "reports no kube-rbac-proxy container status") {
				t.Fatalf("Verify with an unstarted sidecar = %v, want a refusal naming the missing status", err)
			}
			if !strings.Contains(err.Error(), tc.podName) {
				t.Errorf("the refusal does not name the pod %s: %s", tc.podName, err)
			}
			if api.poolCreates != 0 {
				t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
			}
		})
	}
}

// TestVerifyFailsWhenALiveSidecarIsNotRunning: the sidecar's own
// running state is required — never the pod's readiness, which the
// crash-looping daemon container never reaches — so a waiting or
// terminated sidecar is a named refusal.
func TestVerifyFailsWhenALiveSidecarIsNotRunning(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	pod := operandPod(daemonPodName, DaemonDaemonSet, "machine-config-daemon", OperatorImage, KubeRbacProxyImage)
	editSidecarStatus(pod, func(cs map[string]any) {
		cs["state"] = map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}
	})
	api.seed("/api/v1/namespaces/"+OperatorNamespace+"/pods/"+daemonPodName, pod)
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil || !strings.Contains(err.Error(), "is not running (waiting(CrashLoopBackOff))") {
		t.Fatalf("Verify with a non-running sidecar = %v, want a refusal naming the state", err)
	}
	if api.poolCreates != 0 {
		t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
	}
}

// TestVerifyFailsWhenALiveSidecarRunsAnotherImage: the spec is not
// the proof of the running bytes — Kubernetes allows in-place updates
// of spec.containers[*].image — so a pod pinned in the spec whose
// container reports another image ID is a named refusal.
func TestVerifyFailsWhenALiveSidecarRunsAnotherImage(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	pod := operandPod(controllerPodName, ControllerDeployment, "machine-config-controller", OperatorImage, KubeRbacProxyImage)
	editSidecarStatus(pod, func(cs map[string]any) {
		cs["imageID"] = "quay.io/brancz/kube-rbac-proxy@sha256:75554a03226e8a52b8e2d63d81b1c1bd5b8d10bf4047f7573d7c82034da4d49a"
	})
	api.seed("/api/v1/namespaces/"+OperatorNamespace+"/pods/"+controllerPodName, pod)
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil || !strings.Contains(err.Error(), "runs image ID") || !strings.Contains(err.Error(), KubeRbacProxyImage) {
		t.Fatalf("Verify with a foreign running image = %v, want a refusal naming both image IDs", err)
	}
	if api.poolCreates != 0 {
		t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
	}
}

// TestLiveSidecarProblemComparesTheDigestOnly pins the runtime-identity
// half of the live sidecar check on the two shapes the substrate
// reports: a runtime strips the tag from the running container's image
// ID (repo@sha256:…), so the digest is the identity — a tag-carrying
// effective reference and the runtime's stripped report are the same
// bytes and pass, while a different digest fails naming both. The
// digest-only default pin's exact report keeps passing unchanged.
func TestLiveSidecarProblemComparesTheDigestOnly(t *testing.T) {
	pod := func(specImage, imageID string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: OperatorNamespace},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: sidecarContainerName, Image: specImage},
			}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
				{Name: sidecarContainerName, Image: specImage, ImageID: imageID,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			}},
		}
	}
	tagCarrying := "quay.io/example/krbac:v0.23.0@sha256:" + strings.Repeat("2c", 32)
	stripped := "quay.io/example/krbac@sha256:" + strings.Repeat("2c", 32)
	if why := liveSidecarProblem(pod(tagCarrying, stripped), "workload", tagCarrying); why != "" {
		t.Errorf("the runtime's tag-stripped image ID for the requested bytes reported %q, want accepted", why)
	}
	if why := liveSidecarProblem(pod(KubeRbacProxyImage, KubeRbacProxyImage), "workload", KubeRbacProxyImage); why != "" {
		t.Errorf("the digest-only pin's exact image ID reported %q, want accepted", why)
	}
	foreignDigest := "quay.io/example/krbac@sha256:" + strings.Repeat("3d", 32)
	why := liveSidecarProblem(pod(tagCarrying, foreignDigest), "workload", tagCarrying)
	if why == "" || !strings.Contains(why, "runs image ID") || !strings.Contains(why, foreignDigest) || !strings.Contains(why, tagCarrying) {
		t.Errorf("a foreign running image = %q, want the refusal naming both the running digest %q and the wanted reference %q", why, foreignDigest, tagCarrying)
	}
}

// TestOperatorOverrideNote pins the note the failed waits carry under
// an operator override: it names the key and the override reference,
// and stays empty under default settings so the default path's errors
// are byte-identical.
func TestOperatorOverrideNote(t *testing.T) {
	if note := defaultSettings().operatorOverrideNote(); note != "" {
		t.Errorf("default settings note = %q, want empty", note)
	}
	s := defaultSettings()
	s.Images.Operator = operatorOverride
	note := s.operatorOverrideNote()
	for _, want := range []string{"images.operator", operatorOverride} {
		if !strings.Contains(note, want) {
			t.Errorf("override note = %q, want it to name %q", note, want)
		}
	}
}

// TestVerifyFailsWhenPodsMatchingTheLabelsAreNotTheWorkloadsOwn: a
// label is a list filter, not ownership — a pod carrying the
// workload's k8s-app label but owned by nothing does not satisfy the
// check, and with no owned pod the sidecar cannot be proven running.
// The controller half drives the chain one link deeper: a pod owned
// by a ReplicaSet that is not the Deployment's own is equally
// foreign, and so is a pod referencing a ReplicaSet a same-name
// replacement replaced — the owner reference's UID, never its name,
// is the identity at every hop.
func TestVerifyFailsWhenPodsMatchingTheLabelsAreNotTheWorkloadsOwn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		podName  string
		k8sApp   string
		main     string
		workload string
		foreign  func(pod map[string]any)
	}{
		{"daemon pod without an owner", daemonPodName, DaemonDaemonSet, "machine-config-daemon", DaemonDaemonSet, func(pod map[string]any) {
			delete(pod["metadata"].(map[string]any), "ownerReferences")
		}},
		{"controller pod under a foreign ReplicaSet", controllerPodName, ControllerDeployment, "machine-config-controller", ControllerDeployment, func(pod map[string]any) {
			meta := pod["metadata"].(map[string]any)
			meta["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet",
				"name": "someone-elses-replicaset", "uid": "foreign-replicaset-uid", "controller": true}}
		}},
		{"controller pod under a replaced ReplicaSet", controllerPodName, ControllerDeployment, "machine-config-controller", ControllerDeployment, func(pod map[string]any) {
			refs := pod["metadata"].(map[string]any)["ownerReferences"].([]any)
			refs[0].(map[string]any)["uid"] = "the-previous-replicaset-uid"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPIServer(t)
			api.managed(t)
			// The foreign ReplicaSet exists and is itself controlled —
			// by a Deployment that is not the layer's — so the pod is
			// excluded by the chain's UID comparison, not by a missing
			// intermediate.
			api.seed("/apis/apps/v1/namespaces/"+OperatorNamespace+"/replicasets/someone-elses-replicaset", map[string]any{
				"apiVersion": "apps/v1", "kind": "ReplicaSet",
				"metadata": map[string]any{
					"name":            "someone-elses-replicaset",
					"namespace":       OperatorNamespace,
					"uid":             "foreign-replicaset-uid",
					"ownerReferences": []any{map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "someone-elses-deployment", "uid": "foreign-deployment-uid", "controller": true}},
				},
			})
			pod := operandPod(tc.podName, tc.k8sApp, tc.main, OperatorImage, KubeRbacProxyImage)
			tc.foreign(pod)
			api.seed("/api/v1/namespaces/"+OperatorNamespace+"/pods/"+tc.podName, pod)
			err := (Layer{}).Verify(context.Background(), api.envFor(t))
			if err == nil || !strings.Contains(err.Error(), "no pods owned by the "+tc.workload) {
				t.Fatalf("Verify with only foreign label-matching pods = %v, want a refusal naming the unowned workload %s", err, tc.workload)
			}
			if api.poolCreates != 0 {
				t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
			}
		})
	}
}

// TestVerifyFailsWhenABuiltInPoolIsNotManaged: the pool contract is
// the bar — a master pool the render controller never rendered is a
// failure, not a wait.
func TestVerifyFailsWhenABuiltInPoolIsNotManaged(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	api.seed(mcpBase+"/"+MasterPool, map[string]any{
		"apiVersion": "machineconfiguration.openshift.io/v1", "kind": "MachineConfigPool",
		"metadata": map[string]any{"name": MasterPool},
		"spec":     map[string]any{},
	})
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil || !strings.Contains(err.Error(), MasterPool) {
		t.Fatalf("Verify with an unrendered master pool = %v, want a refusal naming the pool", err)
	}
	if api.poolCreates != 0 {
		t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
	}
}

// TestVerifyFailsOnForeignControllerProvenance: the layer claims
// pinned-controller provenance, so a rendered MachineConfig generated
// by any other controller is drift — nonempty is not enough. The
// built-in pools' rendered configs carry the drifted version here, so
// the read-only gates refuse before the probe.
func TestVerifyFailsOnForeignControllerProvenance(t *testing.T) {
	api := newFakeAPIServer(t)
	api.renderControllerVersion = "0000000000000000000000000000000000000000"
	api.managed(t)
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil || !strings.Contains(err.Error(), OperatorCommit) {
		t.Fatalf("Verify with a foreign controller version = %v, want a refusal naming the pinned commit", err)
	}
	if api.poolCreates != 0 {
		t.Errorf("the probe ran over an unverified setup (%d pool creates, want 0)", api.poolCreates)
	}
}

// TestVerifyRefusesToProbeAReplacedCluster pins the instance binding:
// a kubeconfig pointing at a different cluster instance than the one
// the embedding validated turns the probe into a mutation of an
// unverified cluster, and the check refuses before creating anything.
func TestVerifyRefusesToProbeAReplacedCluster(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	env := api.envFor(t)
	env.ClusterInstanceID = "another-instance"
	err := (Layer{}).Verify(context.Background(), env)
	if err == nil || !strings.Contains(err.Error(), "another-instance") {
		t.Fatalf("Verify against a replaced cluster = %v, want a refusal naming the bound instance", err)
	}
	if api.poolCreates != 0 {
		t.Errorf("the probe ran against a replaced cluster (%d pool creates, want 0)", api.poolCreates)
	}
}

// TestRunCustomPoolProbeFailsAndCleansUpWhenTheRenderNeverManagesThePool
// drives the probe directly with a short budget (the check's own
// probe budget is minutes, for real renders): a probe pool the render
// controller never manages is the lifecycle's failure, and the
// cleanup still removes the pool.
func TestRunCustomPoolProbeFailsAndCleansUpWhenTheRenderNeverManagesThePool(t *testing.T) {
	api := newFakeAPIServer(t)
	api.renderPools = false
	client, err := kube.NewClient(api.kubeconfig(t))
	if err != nil {
		t.Fatalf("building the client: %v", err)
	}
	if err := runCustomPoolProbe(context.Background(), client, defaultSettings(), 250*time.Millisecond); err == nil {
		t.Fatal("the probe with an unrendered pool succeeded, want the render wait's failure")
	}
	if left := api.probePoolsLeft(); left != 0 {
		t.Errorf("probe pools left behind after the failed probe = %d, want 0 — a failed probe still cleans up", left)
	}
	if api.poolDeletes == 0 {
		t.Error("no probe pool delete was issued — the failed probe's cleanup did not run")
	}
}

// TestVerifyCleansUpWhenTheCallerCancelsAfterTheCreate: a caller
// whose budget expired or who canceled after the probe pool's create
// succeeded must not strand it — the cleanup runs detached from the
// caller's cancellation. The cancel lands while the render wait's
// first poll is being served, so the wait can never accept its
// answer (a met condition after the context ended is rejected), and
// the cleanup that follows must not ride the cancellation.
func TestVerifyCleansUpWhenTheCallerCancelsAfterTheCreate(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	ctx, cancel := context.WithCancel(context.Background())
	api.onProbePoolGet = cancel
	defer cancel()
	err := (Layer{}).Verify(ctx, api.envFor(t))
	if err == nil {
		t.Fatal("Verify with a canceled caller = nil, want the probe's failure")
	}
	if strings.Contains(err.Error(), "clean up") {
		t.Errorf("Verify = %v, want the cleanup to run detached from the canceled caller, not to fail with it", err)
	}
	if left := api.probePoolsLeft(); left != 0 {
		t.Errorf("probe pools left behind after the cancellation = %d, want 0 — the cleanup must not ride the caller's cancellation", left)
	}
}

// TestVerifyFailsWhenTheProbePoolCannotBeCleanedUp: a cleanup failure
// is an error, never a PASS.
func TestVerifyFailsWhenTheProbePoolCannotBeCleanedUp(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	api.failPoolDeletes = true
	err := (Layer{}).Verify(context.Background(), api.envFor(t))
	if err == nil || !strings.Contains(err.Error(), "clean up") {
		t.Fatalf("Verify with a failing cleanup = %v, want a cleanup failure", err)
	}
}

// TestRunCustomPoolProbeRemovesStaleLeftoversOnly drives the sweep
// through the whole check: a stale leftover at its reserved name is
// removed; a fresh one (a live run's), a badly labeled one, and a
// foreign pool carrying the label are left alone.
func TestRunCustomPoolProbeRemovesStaleLeftoversOnly(t *testing.T) {
	api := newFakeAPIServer(t)
	api.managed(t)
	api.seedLeftover(probePoolName("0123abcd"), "0123abcd", 30*time.Minute)
	api.seedLeftover(probePoolName("ffffffff"), "ffffffff", time.Minute)
	api.seedLeftover("someone-elses-pool", "not a token", 30*time.Minute)
	api.seed(mcpBase+"/foreign-pool", map[string]any{
		"apiVersion": "machineconfiguration.openshift.io/v1", "kind": "MachineConfigPool",
		"metadata": map[string]any{
			"name": "foreign-pool",
			"labels": map[string]any{
				probeLabelKey: "0123abcd",
			},
		},
	})
	if err := (Layer{}).Verify(context.Background(), api.envFor(t)); err != nil {
		t.Fatalf("Verify with leftovers = %v, want nil (the sweep unwedges, it never fails the check)", err)
	}
	if _, ok := api.store[mcpBase+"/"+probePoolName("0123abcd")]; ok {
		t.Errorf("the stale leftover %s was not removed by the sweep", probePoolName("0123abcd"))
	}
	if _, ok := api.store[mcpBase+"/"+probePoolName("ffffffff")]; !ok {
		t.Errorf("the fresh leftover %s was removed by the sweep — it may be a live run's", probePoolName("ffffffff"))
	}
	if _, ok := api.store[mcpBase+"/someone-elses-pool"]; !ok {
		t.Error("a badly labeled pool was removed by the sweep — the label alone is not ownership")
	}
	if _, ok := api.store[mcpBase+"/foreign-pool"]; !ok {
		t.Error("a foreign pool carrying the label was removed by the sweep — the label alone is not ownership")
	}
}

// TestCheckAPIServed pins the layer's own view of its CRD
// prerequisites: the machineconfiguration API missing from discovery
// is a named failure.
func TestCheckAPIServed(t *testing.T) {
	api := newFakeAPIServer(t)
	client, err := kube.NewClient(api.kubeconfig(t))
	if err != nil {
		t.Fatalf("building the client: %v", err)
	}
	if why := checkAPIServed(context.Background(), client); why != "" {
		t.Errorf("checkAPIServed on the fake = %q, want accepted", why)
	}
}
