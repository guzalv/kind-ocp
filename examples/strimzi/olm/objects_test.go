package olm

import (
	"encoding/json"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/examples/strimzi/catalog"
	"github.com/stackrox/kind-ocp/examples/strimzi/strimizipins"
)

// The rendering tests pin the install's object contract: the catalog
// server's serving gotchas (the CO proof's, carried whole), the OLM
// objects' placement and addressing, and the derivation of the rollout
// wait's Deployment names from the same validated CSV the catalog
// serves. No cluster is touched.

// decodeAs marshals one rendered object through its JSON wire form and
// decodes it back as T — the same bytes the API server would receive,
// and the shape every accessor below reads.
func decodeAs[T any](t *testing.T, obj *unstructured.Unstructured) *T {
	t.Helper()
	wire, err := obj.MarshalJSON()
	if err != nil {
		t.Fatalf("encoding the rendered %s: %v", obj.GetKind(), err)
	}
	var out T
	if err := json.Unmarshal(wire, &out); err != nil {
		t.Fatalf("decoding the rendered %s: %v", obj.GetKind(), err)
	}
	return &out
}

// wireForm re-reads one rendered object through its JSON wire form, so
// the unstructured accessors see the JSON shapes (every list a []any)
// the API server would store and give back.
func wireForm(t *testing.T, obj *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	wire, err := obj.MarshalJSON()
	if err != nil {
		t.Fatalf("encoding the rendered %s: %v", obj.GetKind(), err)
	}
	var out unstructured.Unstructured
	if err := json.Unmarshal(wire, &out.Object); err != nil {
		t.Fatalf("decoding the rendered %s: %v", obj.GetKind(), err)
	}
	return &out
}

// TestCatalogObjectsCarryTheServingGotchas pins the catalog server's
// shape: the single-key immutable ConfigMap holding exactly the
// assembled stream, the Service that selects the pod, and the pod
// itself — the pinned opm image overridden to serve this repo's
// content, the subPath-mounted single served file inside an
// otherwise-empty directory, the olm.catalogSource label against
// OLM's default-deny ingress policy, no ServiceAccount token,
// restricted PodSecurity, the gRPC health probe as readiness, and
// the stream's SHA-256 bound into the pod's immutable spec as its
// content identity.
func TestCatalogObjectsCarryTheServingGotchas(t *testing.T) {
	assembled, err := catalog.Assemble()
	if err != nil {
		t.Fatalf("catalog.Assemble: %v", err)
	}
	objs := catalogObjects(assembled)
	if len(objs) != 3 {
		t.Fatalf("catalogObjects rendered %d objects, want 3 (ConfigMap, Service, Pod)", len(objs))
	}

	configMap := decodeAs[corev1.ConfigMap](t, objs[0])
	if configMap.Namespace != catalogNamespace || configMap.Name != catalogServerName {
		t.Errorf("catalog ConfigMap = %s/%s, want %s/%s", configMap.Namespace, configMap.Name, catalogNamespace, catalogServerName)
	}
	if len(configMap.Data) != 1 {
		t.Fatalf("the catalog ConfigMap carries %d keys, want exactly one", len(configMap.Data))
	}
	if got := configMap.Data[catalogDataKey]; got != assembled.Stream {
		t.Errorf("the catalog ConfigMap does not carry the assembled stream byte-for-byte (%d vs %d bytes)", len(got), len(assembled.Stream))
	}
	if configMap.Immutable == nil || !*configMap.Immutable {
		t.Error("the catalog ConfigMap is not immutable — its content could change under the running server, and the bytes a subPath mount serves could never be verified against what a run assembled")
	}

	service := decodeAs[corev1.Service](t, objs[1])
	if service.Namespace != catalogNamespace || service.Name != catalogServerName {
		t.Errorf("catalog Service = %s/%s, want %s/%s", service.Namespace, service.Name, catalogNamespace, catalogServerName)
	}
	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != catalogPort || service.Spec.Ports[0].TargetPort.IntValue() != catalogPort {
		t.Errorf("catalog Service ports = %v, want one grpc port %d", service.Spec.Ports, catalogPort)
	}

	pod := decodeAs[corev1.Pod](t, objs[2])
	if pod.Namespace != catalogNamespace || pod.Name != catalogServerName {
		t.Errorf("catalog server pod = %s/%s, want %s/%s", pod.Namespace, pod.Name, catalogNamespace, catalogServerName)
	}
	if got := pod.Labels["olm.catalogSource"]; got != catalogSourceName {
		t.Errorf("catalog server pod label olm.catalogSource = %q, want %q (OLM's ingress policy for the olm namespace admits the catalog port only to labeled pods)", got, catalogSourceName)
	}
	for key, want := range service.Spec.Selector {
		if got := pod.Labels[key]; got != want {
			t.Errorf("catalog server pod label %s = %q, want %q (the Service selects on it)", key, got, want)
		}
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Error("the catalog server pod automounts a ServiceAccount token — the catalog is inert content and needs none")
	}
	if pod.Spec.SecurityContext == nil || pod.Spec.SecurityContext.RunAsNonRoot == nil || !*pod.Spec.SecurityContext.RunAsNonRoot ||
		pod.Spec.SecurityContext.SeccompProfile == nil || pod.Spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Error("the catalog server pod's security context is not the olm namespace's restricted PodSecurity (RunAsNonRoot, RuntimeDefault seccomp)")
	}
	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("the catalog server pod carries %d containers, want one", len(pod.Spec.Containers))
	}
	container := pod.Spec.Containers[0]
	if container.Image != strimizipins.CatalogServerImage {
		t.Errorf("catalog server image = %q, want the pins package's %q", container.Image, strimizipins.CatalogServerImage)
	}
	if strings.Join(container.Command, " ") != "/usr/bin/opm" || strings.Join(container.Args, " ") != "serve "+catalogMountDir {
		t.Errorf("catalog server command = %v %v, want /usr/bin/opm serve %s (the pinned binary serving this repo's content, not the image's baked-in catalog)", container.Command, container.Args, catalogMountDir)
	}
	if len(container.Ports) != 1 || container.Ports[0].ContainerPort != catalogPort {
		t.Errorf("catalog server container ports = %v, want one on %d", container.Ports, catalogPort)
	}
	var identity string
	for _, env := range container.Env {
		if env.Name == catalogIdentityEnv {
			identity = env.Value
		}
	}
	if identity != assembled.StreamSHA256 {
		t.Errorf("catalog server env %s = %q, want the assembled stream's SHA-256 %q — the pod's immutable spec must carry the content identity the binding gate compares", catalogIdentityEnv, identity, assembled.StreamSHA256)
	}
	probe := container.ReadinessProbe
	if probe == nil || probe.Exec == nil || len(probe.Exec.Command) == 0 || probe.Exec.Command[0] != "/usr/bin/grpc_health_probe" {
		t.Errorf("catalog server readiness probe = %v, want the gRPC health probe from the pinned image", probe)
	}

	// The delivery gotcha: one subPath-mounted file inside an
	// otherwise-empty served directory. A whole ConfigMap volume's
	// kubelet-managed layout reads as duplicate catalog content to
	// opm's walker.
	var serving, catalogMount *corev1.VolumeMount
	for i := range pod.Spec.Volumes {
		vol := &pod.Spec.Volumes[i]
		if vol.Name == "serving" {
			if vol.EmptyDir == nil {
				t.Error("the serving volume is not an emptyDir — the served directory must be otherwise empty")
			}
		}
		if vol.Name == "catalog" && vol.ConfigMap == nil {
			t.Error("the catalog volume is not a ConfigMap volume")
		}
	}
	for i := range container.VolumeMounts {
		mount := &container.VolumeMounts[i]
		switch mount.Name {
		case "serving":
			serving = mount
		case "catalog":
			catalogMount = mount
		}
	}
	if serving == nil || serving.MountPath != catalogMountDir {
		t.Errorf("the serving volume mount = %v, want the emptyDir at %s", serving, catalogMountDir)
	}
	if catalogMount == nil || catalogMount.MountPath != catalogMountDir+"/"+catalogDataKey || catalogMount.SubPath != catalogDataKey || !catalogMount.ReadOnly {
		t.Errorf("the catalog volume mount = %v, want the ConfigMap's single key subPath-mounted read-only at %s/%s", catalogMount, catalogMountDir, catalogDataKey)
	}
}

// TestInstallObjectsPinTheOLMContract pins the OLM install's placement
// and addressing: the CatalogSource in the olm namespace (OLM's global
// catalog namespace), addressing the serving Service's cluster-DNS
// name with no image of its own (the catalog is served from committed
// content, not pulled), and the OperatorGroup and Subscription in the
// operator namespace with the catalog's own package and channel, so
// the Subscription cannot drift from the catalog.
func TestInstallObjectsPinTheOLMContract(t *testing.T) {
	objs := installObjects()
	if len(objs) != 3 {
		t.Fatalf("installObjects rendered %d objects, want 3 (CatalogSource, OperatorGroup, Subscription)", len(objs))
	}

	catalogSource := wireForm(t, objs[0])
	if catalogSource.GetKind() != "CatalogSource" {
		t.Fatalf("installObjects[0] is a %s, want a CatalogSource", catalogSource.GetKind())
	}
	if catalogSource.GetNamespace() != catalogNamespace {
		t.Errorf("CatalogSource namespace = %q, want %q (OLM resolves Subscriptions only against the olm namespace and the Subscription's own)", catalogSource.GetNamespace(), catalogNamespace)
	}
	if sourceType, _, _ := unstructured.NestedString(catalogSource.Object, "spec", "sourceType"); sourceType != "grpc" {
		t.Errorf("CatalogSource sourceType = %q, want grpc", sourceType)
	}
	if address, _, _ := unstructured.NestedString(catalogSource.Object, "spec", "address"); address != catalogAddress() {
		t.Errorf("CatalogSource address = %q, want %q", address, catalogAddress())
	}
	if image, found, _ := unstructured.NestedString(catalogSource.Object, "spec", "image"); found || image != "" {
		t.Errorf("CatalogSource carries spec.image = %q — the catalog is served from committed manifests, not pulled", image)
	}

	group := wireForm(t, objs[1])
	if group.GetKind() != "OperatorGroup" {
		t.Fatalf("installObjects[1] is a %s, want an OperatorGroup", group.GetKind())
	}
	if group.GetNamespace() != OperatorNamespace {
		t.Errorf("OperatorGroup namespace = %q, want %q", group.GetNamespace(), OperatorNamespace)
	}
	if targets, _, _ := unstructured.NestedStringSlice(group.Object, "spec", "targetNamespaces"); len(targets) != 1 || targets[0] != OperatorNamespace {
		t.Errorf("OperatorGroup targetNamespaces = %v, want [%s] (OwnNamespace mode)", targets, OperatorNamespace)
	}

	sub := wireForm(t, objs[2])
	if sub.GetKind() != "Subscription" {
		t.Fatalf("installObjects[2] is a %s, want a Subscription", sub.GetKind())
	}
	if sub.GetNamespace() != OperatorNamespace {
		t.Errorf("Subscription namespace = %q, want %q", sub.GetNamespace(), OperatorNamespace)
	}
	for key, want := range map[string]string{
		"channel":         catalog.DefaultChannel,
		"name":            catalog.Package,
		"source":          catalogSourceName,
		"sourceNamespace": catalogNamespace,
	} {
		if got, _, _ := unstructured.NestedString(sub.Object, "spec", key); got != want {
			t.Errorf("Subscription spec.%s = %q, want %q", key, got, want)
		}
	}
	if approval, _, _ := unstructured.NestedString(sub.Object, "spec", "installPlanApproval"); approval != "Automatic" {
		t.Errorf("Subscription installPlanApproval = %q, want Automatic", approval)
	}
	if _, found := sub.Object["spec"].(map[string]any)["config"]; found {
		t.Error("Subscription carries spec.config — the committed CSV installs exactly as committed")
	}
}

// TestNamespaceObjectsCoverBothHomes pins the two namespaces the
// install's objects live in: the operator namespace the install
// creates and the olm namespace it converges onto.
func TestNamespaceObjectsCoverBothHomes(t *testing.T) {
	objs := namespaceObjects()
	if len(objs) != 2 {
		t.Fatalf("namespaceObjects rendered %d objects, want 2", len(objs))
	}
	var names []string
	for _, obj := range objs {
		if obj.GetKind() != "Namespace" {
			t.Fatalf("namespaceObjects rendered a %s, want Namespaces", obj.GetKind())
		}
		names = append(names, obj.GetName())
	}
	if strings.Join(names, ",") != OperatorNamespace+","+catalogNamespace {
		t.Errorf("namespaceObjects = %v, want [%s %s]", names, OperatorNamespace, catalogNamespace)
	}
}

// TestCheckDeploymentsRefusesAnUnrollableCSV pins the rollout wait's
// precondition: the Deployment names the wait polls and the container
// names its env proof compares are the committed CSV's own
// install-strategy declarations (one assembly carries the delivery,
// the wait, and the proof), and a CSV that declares nothing to roll
// out, a nameless deployment, a deployment with no containers, or a
// nameless container is refused before the cluster is touched.
func TestCheckDeploymentsRefusesAnUnrollableCSV(t *testing.T) {
	assembled, err := catalog.Assemble()
	if err != nil {
		t.Fatalf("catalog.Assemble: %v", err)
	}
	if err := checkDeployments(assembled.CSV); err != nil {
		t.Fatalf("the committed CSV's deployments were refused: %v", err)
	}
	for _, tc := range []struct {
		name string
		csv  catalog.Validated
		want string
	}{
		{
			name: "a CSV that declares no deployments",
			csv:  catalog.Validated{Name: "csv.v1.0.0"},
			want: "declares no deployments",
		},
		{
			name: "a CSV that declares a nameless deployment",
			csv: catalog.Validated{Name: "csv.v1.0.0", Deployments: []catalog.DeploymentSpec{
				{},
				{Name: "strimzi-cluster-operator", Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "operator"}},
					}},
				}},
			}},
			want: "no name",
		},
		{
			name: "a CSV that declares a deployment with no containers",
			csv:  catalog.Validated{Name: "csv.v1.0.0", Deployments: []catalog.DeploymentSpec{{Name: "strimzi-cluster-operator"}}},
			want: "no containers",
		},
		{
			name: "a CSV that declares a nameless container",
			csv: catalog.Validated{Name: "csv.v1.0.0", Deployments: []catalog.DeploymentSpec{{
				Name: "strimzi-cluster-operator",
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: ""}},
					}},
				},
			}}},
			want: "nameless",
		},
	} {
		err := checkDeployments(tc.csv)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: checkDeployments = %v, want the refusal naming %q", tc.name, err, tc.want)
		}
	}
}
