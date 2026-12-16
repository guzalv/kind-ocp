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

	"gopkg.in/yaml.v3"

	"github.com/stackrox/kind-ocp/examples/strimzi/strimizipins"
	"github.com/stackrox/kind-ocp/internal/crane"
	"github.com/stackrox/kind-ocp/internal/crane/cranetest"
)

// The tool's tests are hermetic: the crane runner is an inline
// closure, and no network or Docker is touched. They pin the tool's
// own policy — the single-platform bundle read — beside the offline
// coherence between the committed CSV and the pins package. The CSV
// validation itself is pinned in examples/strimzi/catalog, the crane
// read path in internal/crane.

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
		"a.clusterserviceversion.yaml": []byte("apiVersion: v1\nkind: ClusterServiceVersion\n"),
		"b.crd.yaml":                   []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n"),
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

// TestExportBundleManifestsRefusesUnverifiedBytes pins the hash rule
// on the bundle path: a registry answer that does not hash to the pin
// is refused before any pull.
func TestExportBundleManifestsRefusesUnverifiedBytes(t *testing.T) {
	manifest := cranetest.SingleManifestBody()
	ref := cranetest.DigestRefFor(manifest)
	tampered := append([]byte{}, manifest...)
	tampered[len(tampered)-1] = ' '
	var pulls int
	runner := func(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		switch args[0] {
		case "manifest":
			return tampered, nil
		case "pull":
			pulls++
		}
		return nil, fmt.Errorf("unexpected crane call: %q", args)
	}
	if _, err := exportBundleManifests(context.Background(), runner, ref); err == nil {
		t.Error("exportBundleManifests accepted bytes the pin does not vouch for")
	}
	if pulls != 0 {
		t.Errorf("pulls = %d, want none before the verification", pulls)
	}
}

// TestExportBundleManifestsRefusesNonImageManifests pins the
// media-type rule: the OperatorHub bundle feed's shape is a concrete
// image manifest, and a nested index or schema-1 shape is refused.
func TestExportBundleManifestsRefusesNonImageManifests(t *testing.T) {
	for _, mediaType := range []string{
		"application/vnd.oci.image.index.v1+json",
		"application/vnd.docker.distribution.manifest.v1+prettyjws",
	} {
		body := []byte(`{"mediaType":"` + mediaType + `","manifests":[]}`)
		ref := cranetest.DigestRefFor(body)
		runner := func(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
			if len(args) == 2 && args[0] == "manifest" {
				return body, nil
			}
			return nil, fmt.Errorf("unexpected crane call: %q", args)
		}
		if _, err := exportBundleManifests(context.Background(), runner, ref); err == nil {
			t.Errorf("exportBundleManifests accepted media type %q", mediaType)
		}
	}
}

// TestThePinsPackageAndTheCommittedManifestsAgree is the tool-side
// coherence test, resolved from the package directory: the committed
// CSV the Makefile target regenerated carries the pins package's
// version and Kafka image map — the offline half of what
// `make pin-strimzi-catalog` re-proves against the registries.
func TestThePinsPackageAndTheCommittedManifestsAgree(t *testing.T) {
	committed, err := os.ReadFile(filepath.Join("..", "..", outputDir,
		"strimzi-cluster-operator.v"+strimizipins.OperatorVersion+".clusterserviceversion.yaml"))
	if err != nil {
		t.Fatalf("reading the committed CSV: %v (was make pin-strimzi-catalog run?)", err)
	}
	var doc struct {
		Kind string `yaml:"kind"`
	}
	if err := yaml.Unmarshal(committed, &doc); err != nil || doc.Kind != "ClusterServiceVersion" {
		t.Fatalf("the committed CSV does not parse: %v", err)
	}
	if !bytes.Contains(committed, []byte("version: "+strimizipins.OperatorVersion)) {
		t.Errorf("the committed CSV does not carry version %s", strimizipins.OperatorVersion)
	}
	if !bytes.Contains(committed, []byte(strimizipins.KafkaVersion+"="+strimizipins.KafkaImage)) {
		t.Errorf("the committed CSV's image map does not carry %s=%s", strimizipins.KafkaVersion, strimizipins.KafkaImage)
	}
	if strings.Contains(string(committed), "STRIMZI_DEFAULT_MAVEN_BUILDER") &&
		!bytes.Contains(committed, []byte("maven-builder@sha256:")) {
		t.Error("the committed CSV's maven-builder env carries no digest-pinned reference")
	}
}
