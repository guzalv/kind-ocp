package olm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestReleaseManifestURL(t *testing.T) {
	t.Run("pinned release builds the download URLs", func(t *testing.T) {
		got, err := releaseManifestURL("v0.46.0", crdsManifest)
		if err != nil {
			t.Fatal(err)
		}
		want := "https://github.com/operator-framework/operator-lifecycle-manager/releases/download/v0.46.0/crds.yaml"
		if got != want {
			t.Errorf("URL = %q, want %q", got, want)
		}
	})

	for _, version := range []string{"", "latest", "0.46.0", "v0.46", "../evil", "v0.46.0/olm"} {
		t.Run("rejects "+version, func(t *testing.T) {
			_, err := releaseManifestURL(version, olmManifest)
			if err == nil || !strings.Contains(err.Error(), "invalid OLM version") {
				t.Fatalf("releaseManifestURL(%q) = %v, want a version rejection", version, err)
			}
		})
	}

	t.Run("accepts a pre-release tag", func(t *testing.T) {
		if _, err := releaseManifestURL("v0.47.0-rc.1", olmManifest); err != nil {
			t.Fatalf("pre-release tag rejected: %v", err)
		}
	})
}

// envWithSettings builds a layer Env whose settings section comes from
// raw YAML, the same shape config resolution produces.
func envWithSettings(t *testing.T, settingsYAML string) layers.Env {
	t.Helper()
	var m map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(settingsYAML), &m); err != nil {
		t.Fatal(err)
	}
	return layers.Env{Settings: m}
}

func TestDecodeSettings(t *testing.T) {
	t.Run("defaults with no settings section", func(t *testing.T) {
		s, err := decodeSettings(layers.Env{})
		if err != nil {
			t.Fatal(err)
		}
		if s.Version != DefaultVersion {
			t.Errorf("version = %q, want the default %q", s.Version, DefaultVersion)
		}
		if s.ConfigmapRegistryImage != DefaultConfigmapRegistryImage {
			t.Errorf("configmapRegistryImage = %q, want the default pin", s.ConfigmapRegistryImage)
		}
	})

	t.Run("explicit version overrides the default, with its reviewed digests", func(t *testing.T) {
		s, err := decodeSettings(envWithSettings(t, "olm:\n  version: v0.47.0\n  crdManifestsDigest: "+strings.Repeat("a", 64)+"\n  olmManifestsDigest: "+strings.Repeat("b", 64)+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if s.Version != "v0.47.0" {
			t.Errorf("version = %q, want v0.47.0", s.Version)
		}
		if s.CrdManifestsDigest != strings.Repeat("a", 64) || s.OlmManifestsDigest != strings.Repeat("b", 64) {
			t.Errorf("digests = %q/%q, want the configured pair", s.CrdManifestsDigest, s.OlmManifestsDigest)
		}
		if s.ConfigmapRegistryImage != DefaultConfigmapRegistryImage {
			t.Errorf("configmapRegistryImage = %q, want the default pin kept", s.ConfigmapRegistryImage)
		}
	})

	// An overridden version has no compiled review: without digests
	// for both manifests the fetch would apply unverified bytes with
	// cluster-admin credentials, so the settings are refused.
	t.Run("version override without digests is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "olm:\n  version: v0.47.0\n"))
		if err == nil || !strings.Contains(err.Error(), "crdManifestsDigest") || !strings.Contains(err.Error(), "olmManifestsDigest") {
			t.Fatalf("decodeSettings(override, no digests) = %v, want an error naming both digest settings", err)
		}
	})

	t.Run("version override with one digest is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "olm:\n  version: v0.47.0\n  crdManifestsDigest: "+strings.Repeat("a", 64)+"\n"))
		if err == nil || !strings.Contains(err.Error(), "olmManifestsDigest") {
			t.Fatalf("decodeSettings(override, one digest) = %v, want an error naming the missing digest", err)
		}
	})

	t.Run("malformed digest is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "olm:\n  version: v0.47.0\n  crdManifestsDigest: not-a-digest\n  olmManifestsDigest: "+strings.Repeat("b", 64)+"\n"))
		if err == nil || !strings.Contains(err.Error(), "crdManifestsDigest") || !strings.Contains(err.Error(), "sha256") {
			t.Fatalf("decodeSettings(malformed digest) = %v, want an error naming the key and the shape", err)
		}
	})

	// The default release keeps the compiled, reviewed table; digest
	// settings beside it are a mistake, never silently ignored.
	t.Run("digests without a version override are an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "olm:\n  version: "+DefaultVersion+"\n  crdManifestsDigest: "+strings.Repeat("a", 64)+"\n  olmManifestsDigest: "+strings.Repeat("b", 64)+"\n"))
		if err == nil || !strings.Contains(err.Error(), "only valid with a non-default version") {
			t.Fatalf("decodeSettings(default version, digests) = %v, want the only-valid-with-override rejection", err)
		}
	})

	t.Run("unknown key is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "olm:\n  bogus: true\n"))
		if err == nil || !strings.Contains(err.Error(), "bogus") {
			t.Fatalf("decodeSettings(unknown key) = %v, want an error naming the key", err)
		}
	})

	t.Run("removed timeout settings are an unknown-key error", func(t *testing.T) {
		// The wait budgets are fixed constants; a config file still
		// carrying the old keys must fail loudly, not silently ignore
		// them.
		_, err := decodeSettings(envWithSettings(t, "olm:\n  timeouts:\n    rollout: 90s\n"))
		if err == nil || !strings.Contains(err.Error(), "timeouts") {
			t.Fatalf("decodeSettings(timeouts) = %v, want an unknown-key error", err)
		}
	})

	t.Run("invalid version is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "olm:\n  version: latest\n"))
		if err == nil || !strings.Contains(err.Error(), "invalid OLM version") {
			t.Fatalf("decodeSettings(latest) = %v, want a version rejection", err)
		}
	})

	t.Run("configmapRegistryImage is overridable", func(t *testing.T) {
		const mirror = "registry.example.com/mirror/configmap-operator-registry:v1.73.0@sha256:0000000000000000000000000000000000000000000000000000000000000000"
		s, err := decodeSettings(envWithSettings(t, "olm:\n  configmapRegistryImage: "+mirror+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if s.ConfigmapRegistryImage != mirror {
			t.Errorf("configmapRegistryImage = %q, want the override %q", s.ConfigmapRegistryImage, mirror)
		}
	})

	t.Run("empty configmapRegistryImage is an error", func(t *testing.T) {
		_, err := decodeSettings(envWithSettings(t, "olm:\n  configmapRegistryImage: ''\n"))
		if err == nil || !strings.Contains(err.Error(), "configmapRegistryImage") {
			t.Fatalf("decodeSettings(empty pin) = %v, want a non-empty rejection", err)
		}
	})
}

// Apply validates its settings before it touches a cluster or the
// network: a bad version fails the create step with the configuration
// mistake, not a fetch error.
func TestApplyRejectsBadSettingsBeforeAnyWork(t *testing.T) {
	l := Layer{}
	if l.Name() != Name {
		t.Errorf("Name() = %q, want %q", l.Name(), Name)
	}
	err := l.Apply(context.Background(), envWithSettings(t, "olm:\n  version: latest\n"))
	if err == nil || !strings.Contains(err.Error(), "invalid OLM version") {
		t.Fatalf("Apply(bad version) = %v, want the version rejection", err)
	}
	if err := l.Verify(context.Background(), envWithSettings(t, "olm:\n  version: latest\n")); err == nil ||
		!strings.Contains(err.Error(), "invalid OLM version") {
		t.Fatalf("Verify(bad version) = %v, want the version rejection", err)
	}
	// The digest refusal holds at the layer boundary too: plan-time
	// validation catches it first in the create path, but a direct
	// Apply or Verify caller gets the same refusal before any work.
	err = l.Apply(context.Background(), envWithSettings(t, "olm:\n  version: v0.47.0\n"))
	if err == nil || !strings.Contains(err.Error(), "crdManifestsDigest") {
		t.Fatalf("Apply(override, no digests) = %v, want the digest refusal", err)
	}
	if err := l.Verify(context.Background(), envWithSettings(t, "olm:\n  version: v0.47.0\n")); err == nil ||
		!strings.Contains(err.Error(), "crdManifestsDigest") {
		t.Fatalf("Verify(override, no digests) = %v, want the digest refusal", err)
	}
}

func TestPartitionCRDs(t *testing.T) {
	// Decode through the real parse path: document order must survive
	// partitioning, and comment-only documents must not become objects.
	objs, err := kube.DecodeManifests(strings.NewReader(`
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: clusterserviceversions.operators.coreos.com
---
# a comment-only document
apiVersion: v1
kind: Namespace
metadata:
  name: olm
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: catalogsources.operators.coreos.com
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: olm-operator
  namespace: olm
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 4 {
		t.Fatalf("decoded %d objects, want 4", len(objs))
	}

	crds, rest := partitionCRDs(objs)
	if len(crds) != 2 || crds[0].GetName() != "clusterserviceversions.operators.coreos.com" ||
		crds[1].GetName() != "catalogsources.operators.coreos.com" {
		t.Errorf("crds = %v, want the two CRDs in document order", objNames(crds))
	}
	if len(rest) != 2 || rest[0].GetName() != "olm" || rest[1].GetName() != "olm-operator" {
		t.Errorf("rest = %v, want namespace and deployment in document order", objNames(rest))
	}
	if got := crdNames(crds); len(got) != 2 || got[0] != "clusterserviceversions.operators.coreos.com" ||
		got[1] != "catalogsources.operators.coreos.com" {
		t.Errorf("crdNames = %v, want the CRD names in apply order", got)
	}
}

func objNames(objs []*unstructured.Unstructured) []string {
	names := make([]string, 0, len(objs))
	for _, obj := range objs {
		names = append(names, obj.GetName())
	}
	return names
}

// releaseExcerpt is the slice of the real v0.46.0 olm.yaml that
// pinReleaseImages touches: the catalog-operator Deployment with its
// verbatim argument list, the release's operatorhubio-catalog
// CatalogSource, and an unrelated CatalogSource that must survive.
const releaseExcerpt = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: catalog-operator
  namespace: olm
spec:
  replicas: 1
  template:
    spec:
      containers:
      - name: catalog-operator
        command:
        - /bin/catalog
        args:
        - '--namespace'
        - olm
        - --configmapServerImage=quay.io/operator-framework/configmap-operator-registry:latest
        - --opmImage=quay.io/operator-framework/opm@sha256:e5a6220603fb4504d58c6e3e488386b817e3695c906a62ee0370b5faedc3799a
        - --util-image
        - quay.io/operator-framework/olm@sha256:4404599eb7b7736bdbd0f36260a60599f32acb6edeaf7d0c54bb10b36619e5fe
        image: quay.io/operator-framework/olm@sha256:4404599eb7b7736bdbd0f36260a60599f32acb6edeaf7d0c54bb10b36619e5fe
---
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata:
  name: operatorhubio-catalog
  namespace: olm
spec:
  sourceType: grpc
  image: quay.io/operatorhubio/catalog:latest
  updateStrategy:
    registryPoll:
      interval: 60m
---
apiVersion: operators.coreos.com/v1alpha1
kind: CatalogSource
metadata:
  name: compliance-operator-catalog
  namespace: olm
spec:
  sourceType: grpc
  image: ghcr.io/complianceascode/compliance-operator-catalog@sha256:b5ad7b09f3fa12d99821b7768d6af54eba02e9328feb71c5aee7624401d5a3e8
`

// releaseExcerptNoFlag is releaseExcerpt with the floating
// --configmapServerImage argument removed: the shape a future release
// would have if it dropped or renamed the flag.
const releaseExcerptNoFlag = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: catalog-operator
  namespace: olm
spec:
  replicas: 1
  template:
    spec:
      containers:
      - name: catalog-operator
        command:
        - /bin/catalog
        args:
        - '--namespace'
        - olm
        - --opmImage=quay.io/operator-framework/opm@sha256:e5a6220603fb4504d58c6e3e488386b817e3695c906a62ee0370b5faedc3799a
        - --util-image
        - quay.io/operator-framework/olm@sha256:4404599eb7b7736bdbd0f36260a60599f32acb6edeaf7d0c54bb10b36619e5fe
        image: quay.io/operator-framework/olm@sha256:4404599eb7b7736bdbd0f36260a60599f32acb6edeaf7d0c54bb10b36619e5fe
`

// catalogOperatorArgs returns the catalog-operator container's args
// from the decoded excerpt, failing the test if the object is missing.
func catalogOperatorArgs(t *testing.T, objs []*unstructured.Unstructured) []string {
	t.Helper()
	for _, obj := range objs {
		if obj.GetKind() != "Deployment" || obj.GetName() != catalogDeployment {
			continue
		}
		containers, _, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
		if err != nil || len(containers) != 1 {
			t.Fatalf("reading the %s Deployment's containers: %v (%d containers)", catalogDeployment, err, len(containers))
		}
		args, _, err := unstructured.NestedSlice(containers[0].(map[string]any), "args")
		if err != nil {
			t.Fatalf("reading the catalog-operator args: %v", err)
		}
		got := make([]string, 0, len(args))
		for _, a := range args {
			s, ok := a.(string)
			if !ok {
				t.Fatalf("non-string arg %v", a)
			}
			got = append(got, s)
		}
		return got
	}
	t.Fatalf("no %s Deployment in %v", catalogDeployment, objNames(objs))
	return nil
}

func decodeExcerpt(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	objs, err := kube.DecodeManifests(strings.NewReader(releaseExcerpt))
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 3 {
		t.Fatalf("decoded %d objects, want 3", len(objs))
	}
	return objs
}

// The release objects ship two floating image references by default:
// the operatorhubio-catalog CatalogSource at :latest, and the
// catalog-operator's --configmapServerImage at :latest.
// pinReleaseImages must close both, and only those.
func TestPinReleaseImages(t *testing.T) {
	t.Run("pins the configmap registry image and drops the public catalog", func(t *testing.T) {
		objs, err := pinReleaseImages(decodeExcerpt(t), DefaultConfigmapRegistryImage)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range objNames(objs) {
			if name == defaultCatalogSource {
				t.Errorf("the %s CatalogSource survived; want it dropped", defaultCatalogSource)
			}
		}
		if len(objs) != 2 {
			t.Fatalf("objects = %v, want the deployment and the other catalog", objNames(objs))
		}
		args := catalogOperatorArgs(t, objs)
		want := configmapServerImageArg + DefaultConfigmapRegistryImage
		found := false
		for _, a := range args {
			if a == want {
				found = true
			}
			if strings.HasPrefix(a, configmapServerImageArg) && a != want {
				t.Errorf("arg %q is a configmapServerImage that is not the pin", a)
			}
		}
		if !found {
			t.Errorf("args = %v, want %q", args, want)
		}
	})

	t.Run("leaves the pinned neighbors and the argument order intact", func(t *testing.T) {
		before := catalogOperatorArgs(t, decodeExcerpt(t))
		objs, err := pinReleaseImages(decodeExcerpt(t), DefaultConfigmapRegistryImage)
		if err != nil {
			t.Fatal(err)
		}
		after := catalogOperatorArgs(t, objs)
		if len(before) != len(after) {
			t.Fatalf("arg count changed: %v -> %v", before, after)
		}
		for i := range before {
			if before[i] == after[i] {
				continue
			}
			if !strings.HasPrefix(after[i], configmapServerImageArg) {
				t.Errorf("arg %d changed from %q to %q; only the pin may change", i, before[i], after[i])
			}
		}
		// The resulting registry reference must carry a digest: the
		// equality check above compares the production constant
		// against itself, so it would pass even if the constant
		// drifted to another floating tag.
		for _, a := range after {
			if strings.HasPrefix(a, configmapServerImageArg) && !strings.Contains(a, "@sha256:") {
				t.Errorf("arg %q is not digest-pinned", a)
			}
		}
	})

	t.Run("drops only the release's catalog, not other CatalogSources", func(t *testing.T) {
		objs, err := pinReleaseImages(decodeExcerpt(t), DefaultConfigmapRegistryImage)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range objNames(objs) {
			if name == "compliance-operator-catalog" {
				return
			}
		}
		t.Errorf("objects = %v, want the unrelated CatalogSource kept", objNames(objs))
	})

	t.Run("honors a pin override", func(t *testing.T) {
		const mirror = "registry.example.com/mirror/configmap-operator-registry:v1.73.0@sha256:0000000000000000000000000000000000000000000000000000000000000000"
		objs, err := pinReleaseImages(decodeExcerpt(t), mirror)
		if err != nil {
			t.Fatal(err)
		}
		args := catalogOperatorArgs(t, objs)
		for _, a := range args {
			if strings.HasPrefix(a, configmapServerImageArg) && a != configmapServerImageArg+mirror {
				t.Errorf("arg = %q, want the override %q", a, mirror)
			}
		}
	})

	t.Run("missing --configmapServerImage argument fails closed", func(t *testing.T) {
		objs, err := kube.DecodeManifests(strings.NewReader(releaseExcerptNoFlag))
		if err != nil {
			t.Fatal(err)
		}
		_, err = pinReleaseImages(objs, DefaultConfigmapRegistryImage)
		if err == nil || !strings.Contains(err.Error(), "carries no "+configmapServerImageArg) {
			t.Fatalf("pinReleaseImages(no flag) = %v, want a fail-closed error", err)
		}
	})

	t.Run("missing catalog-operator Deployment fails closed", func(t *testing.T) {
		objs := decodeExcerpt(t)
		var kept []*unstructured.Unstructured
		for _, obj := range objs {
			if obj.GetKind() != "Deployment" {
				kept = append(kept, obj)
			}
		}
		_, err := pinReleaseImages(kept, DefaultConfigmapRegistryImage)
		if err == nil || !strings.Contains(err.Error(), "no olm/catalog-operator Deployment") {
			t.Fatalf("pinReleaseImages(no deployment) = %v, want a fail-closed error", err)
		}
	})
}

// availableDeployment is the body the fake apiserver below serves for
// the operator Deployment reads: Available at its current generation,
// so the Deployment half of Verify passes immediately.
const availableDeployment = `{"kind":"Deployment","apiVersion":"apps/v1",` +
	`"metadata":{"name":"olm-operator","namespace":"olm","generation":1},` +
	`"spec":{"replicas":1},` +
	`"status":{"observedGeneration":1,"availableReplicas":1,` +
	`"conditions":[{"type":"Available","status":"True"}]}}`

// Verify's discovery read must be bounded: under the caller's
// unbounded context, an apiserver that wedged /api and /apis would
// hang `kind-ocp verify` indefinitely (the CLI hands Verify
// context.Background). The fake apiserver answers the operator
// Deployment reads immediately and stalls both discovery endpoints
// far beyond the read budget; the reads must fail within the bound.
// The budget is exercised through the internal verify helper with a
// short budget.
func TestVerifyDiscoveryReadIsBounded(t *testing.T) {
	const readBudget = 200 * time.Millisecond
	const stall = 3 * time.Second
	var mu sync.Mutex
	served := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api", "/apis":
			// Hold the response far beyond the read budget, and stop
			// holding once the client cancels: a bounded read cancels
			// at its deadline, an unbounded one waits the stall out.
			select {
			case <-time.After(stall):
				if r.URL.Path == "/api" {
					_, _ = w.Write([]byte(`{"kind":"APIVersions","apiVersion":"v1","versions":["v1"]}`))
				} else {
					_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
				}
			case <-r.Context().Done():
			}
		default:
			mu.Lock()
			served[r.URL.Path]++
			mu.Unlock()
			_, _ = w.Write([]byte(availableDeployment))
		}
	}))
	t.Cleanup(srv.Close)

	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: verify-bounded
  cluster:
    server: %s
contexts:
- name: verify-bounded
  context:
    cluster: verify-bounded
    user: verify-bounded
current-context: verify-bounded
users:
- name: verify-bounded
  user: {}
`, srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}

	env := layers.Env{
		KubeconfigPath: kubeconfig,
		Log:            slog.New(slog.DiscardHandler),
	}

	start := time.Now()
	err := Layer{}.verify(context.Background(), env, readBudget)
	elapsed := time.Since(start)

	// The Deployment reads must have been served: they prove Verify
	// got past settings decoding and client building, so the failure
	// comes from the discovery read, not from test wiring.
	mu.Lock()
	for _, name := range []string{olmOperatorDeployment, catalogDeployment} {
		if served["/apis/apps/v1/namespaces/olm/deployments/"+name] == 0 {
			mu.Unlock()
			t.Fatalf("deployment %s was never read; Verify failed before it: %v", name, err)
		}
	}
	mu.Unlock()

	if err == nil {
		t.Fatal("Verify must fail: the apiserver serves no OLM API")
	}
	if !strings.Contains(err.Error(), "discovering the server's API groups") {
		t.Errorf("error = %v, want the bounded discovery read to fail it", err)
	}
	if elapsed > time.Second {
		t.Errorf("%s read budget took %s; the stalled discovery read was not cancelled at the deadline", readBudget, elapsed)
	}
}

// fileTransport serves canned manifest bodies keyed by the URL's last
// path element and records every request, so fetchRelease's two
// downloads are tested without network.
type fileTransport struct {
	bodies   map[string]string
	requests []string
}

func (t *fileTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.requests = append(t.requests, req.URL.String())
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"application/yaml"}},
		Body:       io.NopCloser(strings.NewReader(t.bodies[path.Base(req.URL.Path)])),
		Request:    req,
	}, nil
}

// The version pin does not bind the bytes — GitHub release assets are
// mutable under a tag — and the manifest bytes are applied with
// cluster-admin credentials. fetchRelease must verify every release's
// files against the effective digest table (the compiled reviewed
// digests for the default, the settings' digests for an override)
// before decoding anything.
func TestFetchRelease(t *testing.T) {
	t.Run("default release bytes are verified before decoding", func(t *testing.T) {
		// Garbage bodies: even undecodable bytes must produce the
		// digest error, proving verification runs first, and the
		// fetch must stop at the first mismatching file.
		tr := &fileTransport{bodies: map[string]string{
			crdsManifest: "not the reviewed crds.yaml",
			olmManifest:  "not the reviewed olm.yaml",
		}}
		_, err := fetchRelease(context.Background(), tr, defaultSettings(), testRetryWindow, testRetryInterval)
		if err == nil || !strings.Contains(err.Error(), "digest") {
			t.Fatalf("fetchRelease(default, unreviewed bytes) = %v, want a digest mismatch", err)
		}
		if !strings.Contains(err.Error(), crdsManifest) {
			t.Errorf("error = %v, want it to name %s", err, crdsManifest)
		}
		if len(tr.requests) != 1 {
			t.Errorf("%d requests, want the fetch to stop at the first mismatching file", len(tr.requests))
		}
	})

	// An overridden version is verified against the digests its
	// settings carry: matching bytes decode, mismatching bytes fail
	// closed at the first file.
	t.Run("overridden version is verified against its digest settings", func(t *testing.T) {
		crdBody := "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: clusterserviceversions.operators.coreos.com\n"
		olmBody := "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: olm\n"
		tr := &fileTransport{bodies: map[string]string{
			crdsManifest: crdBody,
			olmManifest:  olmBody,
		}}
		s := overrideSettings(sha256Hex([]byte(crdBody)), sha256Hex([]byte(olmBody)))
		objs, err := fetchRelease(context.Background(), tr, s, testRetryWindow, testRetryInterval)
		if err != nil {
			t.Fatal(err)
		}
		if len(objs) != 2 || objs[0].GetKind() != "CustomResourceDefinition" || objs[1].GetName() != "olm" {
			t.Fatalf("objects = %v, want the CRD then the namespace in fetch order", objNames(objs))
		}
		want := []string{
			"https://github.com/operator-framework/operator-lifecycle-manager/releases/download/v0.47.0/crds.yaml",
			"https://github.com/operator-framework/operator-lifecycle-manager/releases/download/v0.47.0/olm.yaml",
		}
		if !slices.Equal(tr.requests, want) {
			t.Errorf("requests = %v, want %v", tr.requests, want)
		}
	})

	t.Run("overridden version with wrong digests fails closed", func(t *testing.T) {
		crdBody := "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: clusterserviceversions.operators.coreos.com\n"
		tr := &fileTransport{bodies: map[string]string{
			crdsManifest: crdBody,
			olmManifest:  "not fetched",
		}}
		s := overrideSettings(sha256Hex([]byte("different bytes entirely")), sha256Hex([]byte("unused")))
		_, err := fetchRelease(context.Background(), tr, s, testRetryWindow, testRetryInterval)
		if err == nil || !strings.Contains(err.Error(), "digest") {
			t.Fatalf("fetchRelease(override, wrong digest) = %v, want a digest mismatch", err)
		}
		if !strings.Contains(err.Error(), "v0.47.0") || !strings.Contains(err.Error(), crdsManifest) {
			t.Errorf("error = %v, want it to name the version and the file", err)
		}
		if len(tr.requests) != 1 {
			t.Errorf("%d requests, want the fetch to stop at the first mismatching file", len(tr.requests))
		}
	})

	t.Run("a transient delivery is retried within the window", func(t *testing.T) {
		// The observed create failure, replayed: a GitHub CDN
		// 618 jwt:expired — a delivered status, not a dial failure —
		// twice, then the manifest. The override's digests match the
		// canned bodies, so the successful delivery verifies.
		crdBody := "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: clusterserviceversions.operators.coreos.com\n"
		olmBody := "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: olm\n"
		tr := &flakyTransport{answers: map[string][]cannedAnswer{
			crdsManifest: {
				{status: 618, body: "jwt:expired"},
				{status: 618, body: "jwt:expired"},
				{status: http.StatusOK, body: crdBody},
			},
			olmManifest: {
				{status: http.StatusOK, body: olmBody},
			},
		}}
		s := overrideSettings(sha256Hex([]byte(crdBody)), sha256Hex([]byte(olmBody)))
		objs, err := fetchRelease(context.Background(), tr, s, testRetryWindow, testRetryInterval)
		if err != nil {
			t.Fatal(err)
		}
		if len(objs) != 2 || objs[0].GetKind() != "CustomResourceDefinition" || objs[1].GetName() != "olm" {
			t.Fatalf("objects = %v, want the CRD then the namespace in fetch order", objNames(objs))
		}
		if got := countRequestsFor(tr.requests, crdsManifest); got != 3 {
			t.Errorf("%s was requested %d times, want 3 (two transient deliveries, then the manifest)", crdsManifest, got)
		}
	})

	t.Run("a permanent status fails exactly once", func(t *testing.T) {
		tr := &flakyTransport{answers: map[string][]cannedAnswer{
			crdsManifest: {{status: http.StatusNotFound, body: "Not Found"}},
		}}
		s := overrideSettings(sha256Hex([]byte("bytes never fetched")), sha256Hex([]byte("bytes never fetched")))
		_, err := fetchRelease(context.Background(), tr, s, testRetryWindow, testRetryInterval)
		if err == nil || !strings.Contains(err.Error(), "404") {
			t.Fatalf("fetchRelease(404) = %v, want the status named", err)
		}
		if got := countRequestsFor(tr.requests, crdsManifest); got != 1 {
			t.Errorf("%s was requested %d times, want 1 (a permanent status is never retried)", crdsManifest, got)
		}
	})
}

// overrideSettings builds decoded settings for an overridden version
// with its two reviewed digests — the shape validateDigests accepts —
// for the fetch-level tests that must not re-run the decode. The
// version is the test suite's stand-in override, v0.47.0.
func overrideSettings(crdDigest, olmDigest string) settings {
	return settings{
		Version:                "v0.47.0",
		ConfigmapRegistryImage: DefaultConfigmapRegistryImage,
		CrdManifestsDigest:     crdDigest,
		OlmManifestsDigest:     olmDigest,
	}
}

// testRetryWindow and testRetryInterval shorten the fetch retry's
// budgets for the unit suite: what the tests pin is the loop's shape
// — which failures retry, which fail once, what bounds the whole
// sequence — not the production minutes.
const (
	testRetryWindow   = 2 * time.Second
	testRetryInterval = 20 * time.Millisecond
)

// cannedAnswer is one scripted transport answer: a status with a
// body, a transport error, or a hang — an attempt that connects but
// never answers, held until the caller cancels the request.
type cannedAnswer struct {
	status int
	body   string
	err    error
	hang   bool
}

// hangFailSafe bounds a hanging answer whose request is never
// canceled: longer than every test window, short of the suite's
// patience, so a regression that lets an attempt outlive its bound
// fails the test on the elapsed assertion instead of hanging it.
const hangFailSafe = 5 * time.Second

// flakyTransport serves a scripted sequence of answers per file
// (keyed by the URL's last path element; the sequence's last answer
// repeats when exhausted, and a file with no sequence answers 404),
// recording every request — the transient deliveries the bounded
// retry must recover from and the permanent ones it must not retry.
type flakyTransport struct {
	answers  map[string][]cannedAnswer
	requests []string
}

func (t *flakyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	name := path.Base(req.URL.Path)
	t.requests = append(t.requests, name)
	answer := cannedAnswer{status: http.StatusNotFound, body: "Not Found"}
	if seq := t.answers[name]; len(seq) > 0 {
		answer = seq[0]
		if len(seq) > 1 {
			t.answers[name] = seq[1:]
		}
	}
	if answer.hang {
		// The attempt blocks until the caller cancels the request —
		// the retry window's deadline must be what cuts it, and the
		// error the cancellation produces is what the caller sees.
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(hangFailSafe):
			return nil, errors.New("the hanging answer was never canceled: the request outlived every bound the caller set")
		}
	}
	if answer.err != nil {
		return nil, answer.err
	}
	return &http.Response{
		StatusCode: answer.status,
		Status:     fmt.Sprintf("%d %s", answer.status, http.StatusText(answer.status)),
		Header:     http.Header{"Content-Type": []string{"application/yaml"}},
		Body:       io.NopCloser(strings.NewReader(answer.body)),
		Request:    req,
	}, nil
}

// countRequestsFor counts one file's recorded requests.
func countRequestsFor(requests []string, name string) int {
	n := 0
	for _, r := range requests {
		if r == name {
			n++
		}
	}
	return n
}

// A transient delivery that never clears still fails, naming the
// status — and the window bounds the whole sequence: the attempts
// and the waits between them cannot outlive it.
func TestFetchManifestWithRetryGivesUpAtItsBoundedWindow(t *testing.T) {
	tr := &flakyTransport{answers: map[string][]cannedAnswer{
		crdsManifest: {{status: 618, body: "jwt:expired"}},
	}}
	const url = "https://example.test/release/crds.yaml"
	started := time.Now()
	_, err := fetchManifestWithRetry(context.Background(), tr, url, 300*time.Millisecond, 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "618") {
		t.Fatalf("err = %v, want the transient status named after the window", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("the retry gave up after %s, want the bounded window", elapsed)
	}
	if got := len(tr.requests); got < 2 {
		t.Errorf("%d requests, want the transient status retried within the window", got)
	}
}

// The window bounds every attempt, not just the waits: an attempt
// that starts just before the deadline — a delivery that connects
// but never answers — is cut at the deadline instead of spending a
// whole request timeout beyond it. The hanging attempt blocks on its
// request context, so the window's deadline must be the thing that
// cancels it: the error the fetch returns is the deadline itself, and
// an attempt handed an unbounded context instead rides the transport's
// fail-safe and fails this test on both the error and the elapsed
// time.
func TestFetchManifestWithRetryDoesNotOutliveItsWindow(t *testing.T) {
	tr := &flakyTransport{answers: map[string][]cannedAnswer{
		crdsManifest: {
			{status: 618, body: "jwt:expired"},
			{hang: true},
		},
	}}
	const url = "https://example.test/release/crds.yaml"
	started := time.Now()
	_, err := fetchManifestWithRetry(context.Background(), tr, url, 300*time.Millisecond, 20*time.Millisecond)
	if err == nil {
		t.Fatal("the hanging fetch must fail")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the window's deadline to have cut the in-flight attempt", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("the fetch returned after %s, want the window's deadline to cut the attempt", elapsed)
	}
}

// The retry set itself: dial failures and the transient statuses
// retry; every other delivered answer, and every non-status failure,
// fails exactly once.
func TestRetryableFetchError(t *testing.T) {
	statusErr := func(code int) error {
		return fmt.Errorf("fetching manifest: %w", &kube.StatusError{URL: "https://example.test/x", Code: code, Status: fmt.Sprintf("%d", code)})
	}
	dialErr := func(op string) error {
		return fmt.Errorf("fetching manifest: %w", &url.Error{Op: "Get", URL: "https://example.test/x", Err: &net.OpError{Op: op, Net: "tcp", Err: errors.New("refused")}})
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"dial failure", dialErr("dial"), true},
		{"a read failure is not a dial", dialErr("read"), false},
		{"408 request timeout", statusErr(http.StatusRequestTimeout), true},
		{"429 too many requests", statusErr(http.StatusTooManyRequests), true},
		{"500 internal server error", statusErr(http.StatusInternalServerError), true},
		{"503 service unavailable", statusErr(http.StatusServiceUnavailable), true},
		{"599 upper edge of the 5xx class", statusErr(599), true},
		{"618 jwt:expired, the observed CDN status", statusErr(618), true},
		{"403 forbidden", statusErr(http.StatusForbidden), false},
		{"404 not found", statusErr(http.StatusNotFound), false},
		{"302 is never a StatusError answer", fmt.Errorf("fetching manifest: some other failure"), false},
		{"context cancelled", context.Canceled, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := retryableFetchError(tc.err); got != tc.want {
				t.Errorf("retryableFetchError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestVerifyReviewedDigest(t *testing.T) {
	body := []byte(namespaceBody)

	// The production pins bind the real release bytes, which the unit
	// suite does not embed; the comparison is tested against
	// caller-built tables, and the production table stays fixed
	// package data that no test touches.
	otherBody := []byte("some other manifest bytes\n")

	t.Run("matching digest passes", func(t *testing.T) {
		pins := map[string]string{crdsManifest: sha256Hex(body)}
		if err := verifyReviewedDigest(pins, DefaultVersion, crdsManifest, body); err != nil {
			t.Fatalf("verifyReviewedDigest(match) = %v, want nil", err)
		}
	})

	t.Run("mismatching digest names both digests", func(t *testing.T) {
		pins := map[string]string{olmManifest: sha256Hex(otherBody)}
		err := verifyReviewedDigest(pins, DefaultVersion, olmManifest, body)
		if err == nil || !strings.Contains(err.Error(), "sha256:") {
			t.Fatalf("verifyReviewedDigest(mismatch) = %v, want an error naming both digests", err)
		}
		if !strings.Contains(err.Error(), sha256Hex(body)) || !strings.Contains(err.Error(), sha256Hex(otherBody)) {
			t.Errorf("error = %v, want it to name the got and want digests", err)
		}
	})

	t.Run("a non-default version verifies against the table it is given", func(t *testing.T) {
		// The old behavior skipped verification for an overridden
		// version; the settings' digests now make every fetched
		// manifest verifiable, whatever version it names.
		pins := map[string]string{crdsManifest: sha256Hex(otherBody)}
		if err := verifyReviewedDigest(pins, "v0.47.0", crdsManifest, otherBody); err != nil {
			t.Fatalf("verifyReviewedDigest(override, match) = %v, want nil", err)
		}
		err := verifyReviewedDigest(pins, "v0.47.0", crdsManifest, body)
		if err == nil || !strings.Contains(err.Error(), "sha256:") {
			t.Fatalf("verifyReviewedDigest(override, mismatch) = %v, want the digest mismatch", err)
		}
	})

	t.Run("unknown default-release file fails closed", func(t *testing.T) {
		pins := map[string]string{crdsManifest: sha256Hex(body)}
		err := verifyReviewedDigest(pins, DefaultVersion, "rbac.yaml", body)
		if err == nil || !strings.Contains(err.Error(), "no reviewed digest") {
			t.Fatalf("verifyReviewedDigest(unknown file) = %v, want a fail-closed error", err)
		}
	})

	t.Run("reviewed digests are sha256 hex", func(t *testing.T) {
		// A mistyped constant must fail here, not at the first real
		// fetch on some cluster.
		for file, digest := range ReviewedReleaseDigests() {
			raw, err := hex.DecodeString(digest)
			if err != nil || len(raw) != sha256.Size {
				t.Errorf("digest of %s is not 64 hex characters: %q", file, digest)
			}
		}
	})

	t.Run("the digest table is not writable through the accessor", func(t *testing.T) {
		// tools/check-pins reads the table; a mutation through that
		// read would change what the layer verifies against.
		digests := ReviewedReleaseDigests()
		digests[crdsManifest] = "mutated"
		if ReviewedReleaseDigests()[crdsManifest] == "mutated" {
			t.Fatal("ReviewedReleaseDigests handed out the table itself, want a copy")
		}
	})
}

// namespaceBody is a minimal decodable manifest body.
const namespaceBody = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: olm\n"

// preflightFailureTransport serves one canned response per test case:
// a non-200 body carrying a synthetic marker (the body excerpt the
// shared downloader's StatusError would quote), or a redirect whose
// Location carries one (the signed-query shape a GitHub asset URL
// has). The preflight's advisory log must classify the failure —
// fixed class, numeric status — and never relay either marker.
type preflightFailureTransport struct {
	status   int
	location string
	body     string
	requests []string
}

func (t *preflightFailureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.requests = append(t.requests, req.URL.String())
	header := http.Header{"Content-Type": []string{"application/yaml"}}
	if t.location != "" {
		header.Set("Location", t.location)
	}
	return &http.Response{
		StatusCode: t.status,
		Status:     fmt.Sprintf("%d %s", t.status, http.StatusText(t.status)),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(t.body)),
		Request:    req,
	}, nil
}

// The preflight logs a release-manifest fetch failure as a fixed
// failure class plus the numeric status, never the raw error: the
// shared downloader's failures quote upstream bytes (a non-200 body
// excerpt, a refused redirect's Location with its signed query), and
// the preflight logs even on runs that never reach Apply. The
// synthetic markers prove neither reaches the log.
func TestPreflightFetchFailureLogsFixedClassesOnly(t *testing.T) {
	const marker = "MARKER-signed-value-42"
	cases := []struct {
		name     string
		tr       *preflightFailureTransport
		wantWord string
	}{
		{
			name:     "a non-200 body excerpt stays out of the log",
			tr:       &preflightFailureTransport{status: http.StatusNotFound, body: "missing asset " + marker},
			wantWord: "http status 404",
		},
		{
			name:     "a refused redirect's Location stays out of the log",
			tr:       &preflightFailureTransport{status: http.StatusFound, location: "https://evil.example.test/olm.yaml?sig=" + marker},
			wantWord: "refused a redirect hop",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf strings.Builder
			log := slog.New(slog.NewTextHandler(&logBuf, nil))
			refs, err := overrideReleaseImages(context.Background(), log, tc.tr, overrideSettings("aaaa", "bbbb"))
			if err != nil {
				t.Fatalf("a fetch failure is advisory, not an error: %v", err)
			}
			if len(refs) != 0 {
				t.Errorf("refs = %v, want none from a failed fetch", refs)
			}
			logged := logBuf.String()
			if !strings.Contains(logged, tc.wantWord) {
				t.Errorf("the log does not carry %q:\n%s", tc.wantWord, logged)
			}
			if strings.Contains(logged, marker) {
				t.Errorf("the preflight log relayed the upstream marker:\n%s", logged)
			}
			if strings.Contains(logged, "evil.example.test") {
				t.Errorf("the preflight log named the refused redirect host:\n%s", logged)
			}
		})
	}
}
