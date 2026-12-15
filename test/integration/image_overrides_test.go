//go:build integration

package integration

import (
	"context"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/builtin"
	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/machineconfig"
	"github.com/guzalv/kind-ocp/internal/layers/serviceca"
	"github.com/guzalv/kind-ocp/kindocp"
	"github.com/guzalv/kind-ocp/layers"
	"gopkg.in/yaml.v3"
)

// The image-overrides roadmap item's increment 2: the integration
// proof that a real override reaches real workloads. Layer settings
// are global to a create run (ClusterOverride carries only profile
// and workers), so each proof is its own create with its own config:
// one green create under a kubeRbacProxy override (a functionally
// identical sidecar build, digest-pinned, anonymously pullable), one
// red create under the machine-config operator override (the layer's
// pinned-provenance bar refuses any other commit's build forever, so
// no green fixture can exist for that key), and one green create
// under the service-ca operator override — the parent brief expected
// a red rollout there on version-coherence grounds, but the 5.2
// fixture observed live (2026-12-15) rolls out green on this
// substrate, so its proof is the green half's shape (the parent
// brief's AC-6(b) reconciliation re-opened the PLAN wording for
// exactly this observation). The default path is untouched: the
// default-path suite keeps its own tests, and make check-pins keeps
// its fixtures.

// The three fixture digests, each anonymously pullable and probed
// HTTP 200 on 2026-12-15. They are test fixtures only, deliberately
// not part of make check-pins: the pin discipline covers what a
// default create runs, and these exist to prove the override wiring.
const (
	// greenSidecarOverride is quay.io/brancz/kube-rbac-proxy, the
	// v0.23.0 tag's linux/amd64 PLATFORM manifest — functionally the
	// same component as the pinned v0.23.1 sidecar (a different
	// release, same role). It must stay in the tag-carrying form: the
	// runtime strips the tag from the image ID it reports, so this
	// value live-proves the digest-only runtime-identity comparison.
	// The tag's manifest-LIST digest is
	// sha256:a6075902738eaf1780390561ea998a53a056ef1d2b312bcbf0e2e81fec084b3c
	// — a list digest as the value would fail the live image ID check
	// even with the digest comparison, because the runtime reports the
	// platform manifest it resolved. Stability class: a release-tag
	// platform digest on the brancz registry — stable.
	greenSidecarOverride = "quay.io/brancz/kube-rbac-proxy:v0.23.0@sha256:5e224d8ce66641fb9c53cdbd56b70a31985d6a58f883ca55163194973831b4e9"

	// redMachineConfigOperatorOverride is the 5.2-stream
	// openshift/origin-machine-config-operator linux/amd64 platform
	// manifest (the tag's list digest is sha256:629e3d0b…). Stability
	// class: an origin-CI digest — GC-prone, probed 200 on 2026-12-15.
	redMachineConfigOperatorOverride = "quay.io/openshift/origin-machine-config-operator@sha256:fadba34d5f993280e1a3b357dd91fadcc758ae74db5aecd8ed37b730e149a3b2"

	// serviceCAOperatorOverride is the 5.2-stream
	// openshift/origin-service-ca-operator linux/amd64 platform
	// manifest (the tag's list digest is sha256:f51d584a…). Stability
	// class: an origin-CI digest — GC-prone, probed 200 on 2026-12-15.
	// The parent brief classified this digest as a red fixture on
	// version-coherence grounds; observed live (2026-12-15) it rolls
	// out GREEN on this substrate — the 5.2 service-ca operator is
	// compatible with the synthetic payload — so it is the green-side
	// proof's fixture, and the re-pick rule below covers it.
	serviceCAOperatorOverride = "quay.io/openshift/origin-service-ca-operator@sha256:af43e397147b6800011cb765d52d6713926a25f7bb31178ce383eec19d843e76"
)

// Fixture lifetime and the re-pick rule. A dead digest fails loudly:
// the kubelet's pull fails and the rollout wait's observation names
// the dead reference, and on a worker-bearing create the pre-pull
// refuses first, naming it. When one dies, pick a new fixture under
// the same constraints — anonymously pullable, digest-pinned,
// functionally the same component — and record the new observed mode
// beside the assertion that reads it. For the machine-config
// operator key the red requirement holds: any build of another
// commit red-rollouts by the provenance bar, so any 5.2-stream build
// works. For the service-ca operator key the proof is green-side, so
// the re-pick needs any service-ca-operator build that rolls out
// green (the 5.2 origin build did). The operator-key creates keep the
// other layer at defaults on purpose: machine-config preflights on
// service-ca's published CA, so one combined red create would fail
// machine-config at preflight and mask the mco override's own
// rollout.

// machineConfigsGVR is the machineconfigs resource path, fixed by the
// layer's CRD source; the test reads the pools' rendered
// configurations through it.
var machineConfigsGVR = schema.GroupVersionResource{Group: "machineconfiguration.openshift.io", Version: "v1", Resource: "machineconfigs"}

// layerSettings parses one config-file layers: section into the same
// map[string]yaml.Node surface config.LoadFile produces, so an
// override reaches the create through the same raw YAML node a
// consumer's config file would, decoded by the layer's own
// DecodeSettings.
func layerSettings(t *testing.T, section string) map[string]yaml.Node {
	t.Helper()
	var m map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(section), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// overrideClient is one full-profile create client whose config
// carries the given layers section, with the cleanup delete
// registered before the create (a create that fails mid-run must not
// leave its cluster standing as the next suite's orphan).
func overrideClient(t *testing.T, stateRoot, section string) (*diagnosticsClient, *layers.Registry, string, time.Time) {
	t.Helper()
	requireDocker(t)
	requireCleanDaemon(t)
	prefix := randomPrefix(t)
	reg := builtin.NewRegistry()
	client, _ := testClientAt(t, prefix, stateRoot, func(cfg *config.Config) {
		cfg.Count = 1
		cfg.Profile = config.DefaultProfile
		cfg.Layers = layerSettings(t, section)
	}, reg)
	ctx := context.Background()
	t.Cleanup(func() {
		if _, err := client.Delete(ctx); err != nil {
			t.Logf("cleanup delete: %v", err)
		}
	})
	return client, reg, prefix, time.Now()
}

// TestImageOverridesGreenSidecarCreate is the green half: a
// full-profile create under a machine-config kubeRbacProxy override
// rolls out green, every layer check passes against the override
// configuration, the sidecar assertions prove the override bytes live
// on the pod templates and the running pods (the image ID through the
// digest-only comparison — the runtime strips the tag), the rendered
// pools still name the pinned controller commit (a sidecar override
// must not move the operator), and Verify under the DEFAULT
// configuration fails naming the drift and both images — the
// same-configuration consequence, live.
func TestImageOverridesGreenSidecarCreate(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	client, reg, prefix, start := overrideClient(t, stateRoot,
		"machine-config:\n  images:\n    kubeRbacProxy: "+greenSidecarOverride+"\n")
	ctx := context.Background()

	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create under the kubeRbacProxy override: %v", err)
	}
	t.Logf("green create wall time: %s", time.Since(start))
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}

	// Verify under the overriding configuration: every check passed
	// and every registered layer's check ran — the machine-config
	// check's sidecar gates ran against the override digest, image ID
	// included.
	results, err := client.Verify(ctx, []string{records[0].Name})
	if err != nil {
		t.Fatalf("verify under the override: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, reg.Names(), "under the kubeRbacProxy override")

	kubeconfig, err := client.Kubeconfig(ctx, records[0].Name)
	if err != nil {
		t.Fatalf("kubeconfig for %s: %v", records[0].Name, err)
	}
	apiClient, err := kube.NewClient(kubeconfig)
	if err != nil {
		t.Fatalf("building Kubernetes clients: %v", err)
	}

	// The sidecar surfaces prove the override bytes live: both
	// workload pod templates carry the effective reference, and every
	// live pod's kube-rbac-proxy container runs the override digest
	// (the image ID the runtime reports, tag stripped).
	sidecarSurfaces := []struct {
		workload string
		template func() (string, error)
		podLabel string
	}{
		{workload: "the machine-config-controller Deployment", podLabel: "k8s-app=" + machineconfig.ControllerDeployment,
			template: func() (string, error) {
				d, err := apiClient.Clientset.AppsV1().Deployments(machineconfig.OperatorNamespace).Get(ctx, machineconfig.ControllerDeployment, metav1.GetOptions{})
				if err != nil {
					return "", err
				}
				return sidecarTemplateImage(d.Spec.Template.Spec.Containers), nil
			}},
		{workload: "the machine-config-daemon DaemonSet", podLabel: "k8s-app=" + machineconfig.DaemonDaemonSet,
			template: func() (string, error) {
				ds, err := apiClient.Clientset.AppsV1().DaemonSets(machineconfig.OperatorNamespace).Get(ctx, machineconfig.DaemonDaemonSet, metav1.GetOptions{})
				if err != nil {
					return "", err
				}
				return sidecarTemplateImage(ds.Spec.Template.Spec.Containers), nil
			}},
	}
	greenDigest := greenSidecarOverride[strings.Index(greenSidecarOverride, "@sha256:"):]
	for _, surface := range sidecarSurfaces {
		image, err := surface.template()
		if err != nil {
			t.Fatalf("reading %s: %v", surface.workload, err)
		}
		if image != greenSidecarOverride {
			t.Errorf("%s's kube-rbac-proxy template image = %q, want the override %q", surface.workload, image, greenSidecarOverride)
		}
		pods, err := apiClient.Clientset.CoreV1().Pods(machineconfig.OperatorNamespace).List(ctx, metav1.ListOptions{LabelSelector: surface.podLabel})
		if err != nil {
			t.Fatalf("listing the %s pods: %v", surface.workload, err)
		}
		seen := 0
		for i := range pods.Items {
			pod := &pods.Items[i]
			spec, status := "", ""
			for j := range pod.Spec.Containers {
				if pod.Spec.Containers[j].Name == "kube-rbac-proxy" {
					spec = pod.Spec.Containers[j].Image
				}
			}
			for j := range pod.Status.ContainerStatuses {
				if pod.Status.ContainerStatuses[j].Name == "kube-rbac-proxy" {
					status = pod.Status.ContainerStatuses[j].ImageID
				}
			}
			if status == "" {
				continue // mid-creation or mid-replacement: not proof either way
			}
			seen++
			if spec != greenSidecarOverride {
				t.Errorf("the %s pod %s's kube-rbac-proxy spec image = %q, want the override %q", surface.workload, pod.Name, spec, greenSidecarOverride)
			}
			if !strings.HasSuffix(status, greenDigest) {
				t.Errorf("the %s pod %s's kube-rbac-proxy image ID = %q, want the override digest %q", surface.workload, pod.Name, status, greenDigest)
			}
			t.Logf("%s: pod %s runs image ID %q (the tag-carrying reference's bytes, tag stripped by the runtime)", surface.workload, pod.Name, status)
		}
		if seen == 0 {
			t.Errorf("no %s pod reports a kube-rbac-proxy container status — the override bytes are not proven running", surface.workload)
		}
	}

	// A sidecar override must not move the operator, and the rendered
	// configurations must reference the override: both pools are
	// still managed by exactly the pinned controller commit, and both
	// rendered MachineConfigs embed the effective sidecar. The render
	// lands it in every role's base MachineConfig as the on-node
	// kube-rbac-proxy-crio static pod — an ignition storage file at
	// /etc/kubernetes/manifests/criometricsproxy.yaml, so
	// spec.config.storage.files carries it, not spec.config.files
	// (which the rendered config leaves empty) — and the pools'
	// rendered names are an MD5 over the rendered spec (the pinned
	// MCO's render hash), so they move with the pin.
	for _, pool := range []string{machineconfig.MasterPool, machineconfig.WorkerPool} {
		provenance, err := machineconfig.ReadPoolProvenance(ctx, kubeconfig, pool)
		if err != nil {
			t.Fatalf("reading the %s pool's provenance: %v", pool, err)
		}
		if provenance.ControllerVersion != machineconfig.OperatorCommit {
			t.Errorf("the %s pool's rendered config was generated by controller version %q, want the pinned %q — a sidecar override must not move the operator",
				pool, provenance.ControllerVersion, machineconfig.OperatorCommit)
		}
		rendered, err := apiClient.Dynamic.Resource(machineConfigsGVR).Get(ctx, provenance.RenderedConfig, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("reading the %s pool's rendered MachineConfig %s: %v", pool, provenance.RenderedConfig, err)
		}
		// The manifest rides inside an ignition data URL, percent
		// encoded, so the check reads the decoded file content — the
		// bytes a node would run — not the raw source string.
		var manifest string
		files, _, _ := unstructured.NestedSlice(rendered.Object, "spec", "config", "storage", "files")
		for _, f := range files {
			m, ok := f.(map[string]any)
			if !ok {
				continue
			}
			if p, _, _ := unstructured.NestedString(m, "path"); p != "/etc/kubernetes/manifests/criometricsproxy.yaml" {
				continue
			}
			src, _, _ := unstructured.NestedString(m, "contents", "source")
			if body, ok := strings.CutPrefix(src, "data:,"); ok {
				if decoded, err := url.PathUnescape(body); err == nil {
					manifest = decoded
				}
			}
		}
		if !strings.Contains(manifest, greenSidecarOverride) {
			t.Errorf("the %s pool's rendered MachineConfig %s does not embed the override %q in its on-node kube-rbac-proxy-crio manifest",
				pool, provenance.RenderedConfig, greenSidecarOverride)
		}
	}

	// Verify under the DEFAULT configuration fails naming the drift
	// and both images — the same-configuration consequence, live,
	// through the same code the verify command runs.
	defaultClient, _ := testClientAt(t, prefix, stateRoot, func(cfg *config.Config) {
		cfg.Count = 1
		cfg.Profile = config.DefaultProfile
	}, reg)
	defaultResults, err := defaultClient.Verify(ctx, []string{records[0].Name})
	if err != nil {
		t.Fatalf("verify under the default config: %v", err)
	}
	drifted := 0
	for _, r := range defaultResults {
		if r.Check == "layer:"+machineconfig.Name {
			drifted++
			if r.Status != kindocp.StatusFail {
				t.Errorf("the default-config machine-config check = %s, want FAIL", r.Status)
				continue
			}
			for _, want := range []string{greenSidecarOverride, machineconfig.KubeRbacProxyImage} {
				if !strings.Contains(r.Detail, want) {
					t.Errorf("the default-config machine-config failure does not name %q: %s", want, r.Detail)
				}
			}
			t.Logf("the default-config verify fails as required, naming the drift: %s", r.Detail)
			continue
		}
		if r.Status != kindocp.StatusPass && !singleClusterSkipOK(r) {
			t.Errorf("check %s/%s = %s (%s), want PASS — the default-config failure must be the drift alone", r.Cluster, r.Check, r.Status, r.Detail)
		}
	}
	if drifted != 1 {
		t.Errorf("default-config verify ran %d layer:%s checks, want exactly 1", drifted, machineconfig.Name)
	}
}

// sidecarTemplateImage returns the kube-rbac-proxy container's image
// from one workload's pod template, or "" when the template declares
// no such container.
func sidecarTemplateImage(containers []corev1.Container) string {
	for i := range containers {
		if containers[i].Name == "kube-rbac-proxy" {
			return containers[i].Image
		}
	}
	return ""
}

// TestImageOverridesRedMachineConfigOperatorCreate is the
// failure-path wiring proof for machine-config: a full-profile create
// under a 5.2-stream operator override (service-ca at defaults) fails,
// the joined error names the override — the layer, the key, and the
// effective image reference — and the live operator Deployment
// carries the override digest, read directly before the cleanup. No
// green fixture can exist for this key: the layer's pinned-provenance
// bar refuses every other commit's rendered pool forever. The
// observed mode (live, 2026-12-15): the operator Deployment rolls out
// and renders a valid pool, and the pool wait's provenance check
// refuses it by controller version — the 15m pool bound expires
// naming the rendered config, both commits, and the override.
func TestImageOverridesRedMachineConfigOperatorCreate(t *testing.T) {
	client, _, prefix, start := overrideClient(t, filepath.Join(t.TempDir(), "state"),
		"machine-config:\n  images:\n    operator: "+redMachineConfigOperatorOverride+"\n")
	ctx := context.Background()

	_, err := client.Create(ctx)
	if err == nil {
		t.Fatal("the create under the machine-config operator override rolled out green — the 5.2-stream fixture did not red-rollout; reopen the PLAN wording, do not absorb the observation")
	}
	t.Logf("red machine-config create failed as required after %s (observed failure mode, which wait and its last observation): %v", time.Since(start), err)
	for _, want := range []string{"machine-config", "images.operator", redMachineConfigOperatorOverride} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the create error does not name %q: %v", want, err)
		}
	}

	// The wiring reached the workload: the live operator Deployment
	// carries the override digest.
	assertDeploymentCarries(t, client, prefix+"-1", machineconfig.OperatorNamespace, machineconfig.OperatorDeployment, "machine-config-operator", redMachineConfigOperatorOverride)
}

// TestImageOverridesGreenServiceCAOperatorCreate is the green-half
// proof for service-ca's operator key. The parent brief's AC-6(b)
// classified the 5.2-stream origin build as a red fixture on
// version-coherence grounds; the live observation (2026-12-15)
// re-opened that: the build rolls out green on this substrate, so
// the proof carries the green half's assertions — the override drives
// a full successful create, the live operator and operand Deployments
// carry it (the operator binary chose the override as its operand's
// image), every registered layer's check passes against the override
// configuration, and Verify under the DEFAULT configuration fails the
// service-ca drift alone, naming the override and the compiled pin —
// the same-configuration consequence, live. The failure-path error
// naming for this layer stays proven the hermetic way: every Apply
// wait appends the override note (unit-tested), and the machine-config
// red create live-proves the note mechanism reaches the joined create
// error.
func TestImageOverridesGreenServiceCAOperatorCreate(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	client, reg, prefix, start := overrideClient(t, stateRoot,
		"service-ca:\n  images:\n    operator: "+serviceCAOperatorOverride+"\n")
	ctx := context.Background()

	records, err := client.Create(ctx)
	if err != nil {
		t.Fatalf("create under the service-ca operator override: %v", err)
	}
	t.Logf("service-ca operator-override create rolled out green in %s — the 5.2-stream fixture did not red-rollout (the observed mode, recorded per the re-opened PLAN wording)", time.Since(start))
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}

	// Verify under the overriding configuration: every check passed
	// and every registered layer's check ran — the service-ca checks
	// derive the effective image, so the operator and operand
	// Deployment checks ran against the override digest.
	results, err := client.Verify(ctx, []string{records[0].Name})
	if err != nil {
		t.Fatalf("verify under the override: %v", err)
	}
	requireAllPassAndLayerChecks(t, results, reg.Names(), "under the service-ca operator override")

	// The wiring reached both workloads: the operator Deployment the
	// layer applied carries the override, and so does the operand
	// Deployment the operator applied from it (the same image rides
	// the CONTROLLER_IMAGE env).
	assertDeploymentCarries(t, client, records[0].Name, serviceca.OperatorNamespace, serviceca.OperatorDeployment, "service-ca-operator", serviceCAOperatorOverride)
	assertDeploymentCarries(t, client, records[0].Name, serviceca.OperandNamespace, serviceca.OperandDeployment, "service-ca-controller", serviceCAOperatorOverride)

	// Verify under the DEFAULT configuration fails the service-ca
	// drift alone, naming both images — the same-configuration
	// consequence, live, through the same code the verify command
	// runs.
	defaultClient, _ := testClientAt(t, prefix, stateRoot, func(cfg *config.Config) {
		cfg.Count = 1
		cfg.Profile = config.DefaultProfile
	}, reg)
	defaultResults, err := defaultClient.Verify(ctx, []string{records[0].Name})
	if err != nil {
		t.Fatalf("verify under the default config: %v", err)
	}
	drifted := 0
	for _, r := range defaultResults {
		if r.Check == "layer:"+serviceca.Name {
			drifted++
			if r.Status != kindocp.StatusFail {
				t.Errorf("the default-config service-ca check = %s, want FAIL", r.Status)
				continue
			}
			for _, want := range []string{serviceCAOperatorOverride, serviceca.OperatorImage} {
				if !strings.Contains(r.Detail, want) {
					t.Errorf("the default-config service-ca failure does not name %q: %s", want, r.Detail)
				}
			}
			t.Logf("the default-config verify fails as required, naming the drift: %s", r.Detail)
			continue
		}
		if r.Status != kindocp.StatusPass && !singleClusterSkipOK(r) {
			t.Errorf("check %s/%s = %s (%s), want PASS — the default-config failure must be the drift alone", r.Cluster, r.Check, r.Status, r.Detail)
		}
	}
	if drifted != 1 {
		t.Errorf("default-config verify ran %d layer:%s checks, want exactly 1", drifted, serviceca.Name)
	}
}

// assertDeploymentCarries reads one live Deployment from a cluster
// whose create failed and requires its named container to carry the
// override reference — the direct read that proves the substitution
// reached the workload even though the create did not converge.
func assertDeploymentCarries(t *testing.T, client *diagnosticsClient, name, namespace, deployment, container, override string) {
	t.Helper()
	ctx := context.Background()
	kubeconfig, err := client.Kubeconfig(ctx, name)
	if err != nil {
		t.Fatalf("kubeconfig for %s after the failed create: %v", name, err)
	}
	apiClient, err := kube.NewClient(kubeconfig)
	if err != nil {
		t.Fatalf("building Kubernetes clients: %v", err)
	}
	d, err := apiClient.Clientset.AppsV1().Deployments(namespace).Get(ctx, deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the %s/%s Deployment after the failed create: %v — the override did not reach the workload", namespace, deployment, err)
	}
	for i := range d.Spec.Template.Spec.Containers {
		if d.Spec.Template.Spec.Containers[i].Name != container {
			continue
		}
		if image := d.Spec.Template.Spec.Containers[i].Image; image != override {
			t.Errorf("the %s/%s Deployment's %s container image = %q, want the override %q", namespace, deployment, container, image, override)
		}
		return
	}
	t.Errorf("the %s/%s Deployment declares no container named %q", namespace, deployment, container)
}
