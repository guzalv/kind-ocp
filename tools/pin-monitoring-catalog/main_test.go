package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/internal/crane"
	"github.com/guzalv/kind-ocp/internal/crane/cranetest"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/catalog"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
)

// The tool's tests are hermetic: the crane runner is an inline
// closure, and no network or Docker is touched. They pin the tool's
// own policies — the single-platform bundle read, the rewrite, and
// the same-tag rule — beside the offline coherence between the
// committed manifests and the pins package. The CSV validation itself
// is pinned in internal/layers/monitoring/catalog, the crane read path
// in internal/crane.

// bundleFixture builds one manifest set and the crane runner that
// serves it: `manifest` answers the concrete image manifest whose
// bytes hash to ref, `pull` writes the export tarball carrying the
// manifests, and `export` passes the pulled archive through.
func bundleFixture(t *testing.T, files map[string][]byte) (ref string, runner crane.Runner) {
	t.Helper()
	manifest := cranetest.SingleManifestBody()
	ref = cranetest.DigestRefFor(manifest)
	content := map[string]string{}
	for name, body := range files {
		content["manifests/"+name] = string(body)
	}
	tarball := cranetest.ExportTarball(t, content)
	return ref, func(_ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
		switch {
		case len(args) == 2 && args[0] == "manifest":
			return manifest, nil
		case len(args) == 3 && args[0] == "pull":
			return nil, os.WriteFile(args[2], tarball, 0o600)
		case len(args) == 3 && args[0] == "export" && args[1] == "-" && args[2] == "-":
			return io.ReadAll(stdin)
		}
		return nil, fmt.Errorf("unexpected crane call: %q", args)
	}
}

// TestExportBundleManifestsPullsThePinnedDigest pins the bundle path:
// the manifest is hash-verified, must be a concrete image manifest,
// and the image is pulled by the exact pinned reference.
func TestExportBundleManifestsPullsThePinnedDigest(t *testing.T) {
	files := map[string][]byte{
		"prometheusoperator.clusterserviceversion.yaml": []byte("apiVersion: v1\nkind: ClusterServiceVersion\n"),
		"monitoring.coreos.com_servicemonitors.yaml":    []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n"),
	}
	ref, runner := bundleFixture(t, files)
	got, err := exportBundleManifests(context.Background(), runner, ref)
	if err != nil {
		t.Fatalf("exportBundleManifests: %v", err)
	}
	if len(got) != len(files) {
		t.Fatalf("extracted %d files, want %d", len(got), len(files))
	}
	for name, body := range files {
		if !bytes.Equal(got[name], body) {
			t.Errorf("file %s did not survive the extraction byte-for-byte", name)
		}
	}
}

// TestRewriteManifests closes every floating reference the table
// records, wherever it appears, and refuses a pin whose floating
// reference the bundle no longer carries.
func TestRewriteManifests(t *testing.T) {
	pin := monitoringpins.ImagePins[0]
	files := map[string][]byte{
		"a.yaml": []byte("image: " + pin.Floating + "\n"),
		"b.yaml": []byte("image: someoneelse:v1\n"),
	}
	rewritten, err := rewriteManifests(files, monitoringpins.ImagePins[:1])
	if err != nil {
		t.Fatalf("rewriteManifests: %v", err)
	}
	if string(rewritten["a.yaml"]) != "image: "+pin.DigestRef()+"\n" {
		t.Errorf("the floating reference was not rewritten: %q", rewritten["a.yaml"])
	}
	if string(rewritten["b.yaml"]) != "image: someoneelse:v1\n" {
		t.Errorf("a foreign reference was rewritten: %q", rewritten["b.yaml"])
	}

	// A pin that matches nothing is a refusal.
	if _, err := rewriteManifests(map[string][]byte{"c.yaml": []byte("image: unrelated\n")}, monitoringpins.ImagePins[:1]); err == nil {
		t.Error("rewriteManifests accepted a pin the bundle cannot reach")
	}
}

// TestVerifyTagDigestRefusesAMovedTag pins the same-tag rule: a tag
// that resolves to a different digest than the recorded one is a
// respin, and the tool refuses to rewrite against it.
func TestVerifyTagDigestRefusesAMovedTag(t *testing.T) {
	pin := monitoringpins.ImagePins[0]
	matching := func(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		if len(args) == 2 && args[0] == "digest" && args[1] == pin.Floating {
			return []byte(pin.Digest + "\n"), nil
		}
		return nil, fmt.Errorf("unexpected crane call: %q", args)
	}
	if err := verifyTagDigest(context.Background(), matching, pin); err != nil {
		t.Fatalf("verifyTagDigest refused the matching tag: %v", err)
	}

	moved := func(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		if len(args) == 2 && args[0] == "digest" && args[1] == pin.Floating {
			return []byte("sha256:1111111111111111111111111111111111111111111111111111111111111111\n"), nil
		}
		return nil, fmt.Errorf("unexpected crane call: %q", args)
	}
	err := verifyTagDigest(context.Background(), moved, pin)
	if err == nil {
		t.Fatal("verifyTagDigest accepted a moved tag")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("the tag moved under the pin")) {
		t.Fatalf("refusal = %q, want the moved-tag finding", err)
	}
}

// TestScopeOperatorWatch pins the watch-scope transform: the argument
// is inserted as one new line beside the container's last argument,
// everything else survives byte-for-byte, and the shapes the splice
// must not guess at are refusals.
func TestScopeOperatorWatch(t *testing.T) {
	base := `apiVersion: operators.coreos.com/v1alpha1
kind: ClusterServiceVersion
metadata:
  name: prometheusoperator.v0.70.0
spec:
  install:
    spec:
      deployments:
        - name: prometheus-operator
          spec:
            template:
              spec:
                containers:
                  - name: prometheus-operator
                    image: quay.io/prometheus-operator/prometheus-operator@sha256:5ce078d4cd5d0b39bbb2d323a7902eb05680276e25a041115db9128f61b451c8
                    args:
                      - --kubelet-service=kube-system/kubelet
                      - --prometheus-config-reloader=quay.io/prometheus-operator/prometheus-config-reloader@sha256:e20576b76ffd85d2a28d62809092f47b339737320e80646ec6d0e7ac0f4c8e43
`
	got, err := scopeOperatorWatch(map[string][]byte{
		"prometheusoperator.clusterserviceversion.yaml": []byte(base),
		"other.yaml": []byte("unchanged"),
	})
	if err != nil {
		t.Fatalf("scopeOperatorWatch: %v", err)
	}
	out := string(got["prometheusoperator.clusterserviceversion.yaml"])
	wantLine := "                      - --namespaces=" + catalog.WatchNamespace
	if !strings.Contains(out, wantLine+"\n") {
		t.Fatalf("the transformed CSV does not carry the scope line %q:\n%s", wantLine, out)
	}
	// The scope line sits right after the last argument, at its own
	// indentation, and everything else survives byte-for-byte.
	want := strings.Replace(base,
		"                      - --prometheus-config-reloader=quay.io/prometheus-operator/prometheus-config-reloader@sha256:e20576b76ffd85d2a28d62809092f47b339737320e80646ec6d0e7ac0f4c8e43\n",
		"                      - --prometheus-config-reloader=quay.io/prometheus-operator/prometheus-config-reloader@sha256:e20576b76ffd85d2a28d62809092f47b339737320e80646ec6d0e7ac0f4c8e43\n"+wantLine+"\n", 1)
	if out != want {
		t.Fatalf("the transformed CSV is not the bundle's bytes plus the one scope line:\n%s", out)
	}
	// The other manifests pass through untouched.
	if !bytes.Equal(got["other.yaml"], []byte("unchanged")) {
		t.Fatal("the transform touched a manifest that is not the CSV")
	}

	// A bundle whose CSV already carries a namespace argument is a
	// shape change to revisit, not a value to overwrite.
	for name, arg := range map[string]string{
		"an allow list":    "--namespaces=somewhere-else",
		"a deny list":      "--deny-namespaces=default",
		"a second element": "--namespaces=" + catalog.WatchNamespace,
	} {
		carrier := strings.Replace(base, "                    args:\n", "                    args:\n                      - "+arg+"\n", 1)
		if _, err := scopeOperatorWatch(map[string][]byte{"prometheusoperator.clusterserviceversion.yaml": []byte(carrier)}); err == nil {
			t.Errorf("scopeOperatorWatch accepted a CSV already carrying %s", name)
		}
	}

	// A container with no arguments leaves the transform no anchor.
	argless := strings.Replace(base, "                    args:\n                      - --kubelet-service=kube-system/kubelet\n                      - --prometheus-config-reloader=quay.io/prometheus-operator/prometheus-config-reloader@sha256:e20576b76ffd85d2a28d62809092f47b339737320e80646ec6d0e7ac0f4c8e43\n", "", 1)
	if _, err := scopeOperatorWatch(map[string][]byte{"prometheusoperator.clusterserviceversion.yaml": []byte(argless)}); err == nil {
		t.Error("scopeOperatorWatch accepted a container with no arguments")
	}

	// A deployment with more than the one operator container is a
	// shape the transform must not guess at.
	sidecar := strings.Replace(base, "                    args:\n                      - --kubelet-service=kube-system/kubelet\n", "                    args:\n                      - --kubelet-service=kube-system/kubelet\n                  - name: a-sidecar\n                    image: quay.io/example/sidecar@sha256:1111111111111111111111111111111111111111111111111111111111111111\n", 1)
	if _, err := scopeOperatorWatch(map[string][]byte{"prometheusoperator.clusterserviceversion.yaml": []byte(sidecar)}); err == nil {
		t.Error("scopeOperatorWatch accepted a deployment with two containers")
	}

	// No CSV in the set is a refusal, not a no-op.
	if _, err := scopeOperatorWatch(map[string][]byte{"a.yaml": []byte("kind: ConfigMap\n")}); err == nil {
		t.Error("scopeOperatorWatch accepted a manifest set with no CSV")
	}
}

// TestThePinsPackageAndTheCommittedManifestsAgree is the tool-side
// coherence test, resolved from the package directory: the committed
// manifests the Makefile target regenerated validate against the pins
// package — the offline half of what `make pin-monitoring-catalog`
// re-proves against the registries.
func TestThePinsPackageAndTheCommittedManifestsAgree(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join("..", "..", outputDir))
	if err != nil {
		t.Fatalf("reading the committed manifests: %v (was make pin-monitoring-catalog run?)", err)
	}
	manifests := map[string][]byte{}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".yaml" {
			continue
		}
		body, err := os.ReadFile(filepath.Join("..", "..", outputDir, entry.Name()))
		if err != nil {
			t.Fatalf("reading the committed manifest %s: %v", entry.Name(), err)
		}
		manifests[entry.Name()] = body
	}
	// The shared validator: version, digest rule, and pin-table
	// binding, exactly as the layer's assembly reads them at create
	// time.
	if _, err := catalog.ValidateManifests(manifests); err != nil {
		t.Fatalf("the committed manifests do not validate against the pins: %v", err)
	}
}
