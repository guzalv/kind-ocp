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

	"github.com/stackrox/kind-ocp/internal/crane/cranetest"
	"github.com/stackrox/kind-ocp/internal/verify/compliance"
)

// The tool's network-free halves: the rewrite, the CSV validation,
// the platform comparison, and the run's workspace lifecycle. The
// crane read path — hash binding, index structure, child selection,
// strict export reading, the write gate, and the subprocess's
// isolated credential environment — is pinned in internal/crane; the
// crane reads against the real registries are exercised by running
// the tool itself.

// fixtureManifests is a miniature bundle: a CSV whose image references
// carry the floating tags the pins rewrite, plus one CRD.
func fixtureManifests() map[string][]byte {
	return map[string][]byte{
		"compliance-operator.clusterserviceversion.yaml": []byte(`apiVersion: operators.coreos.com/v1alpha1
kind: ClusterServiceVersion
metadata:
  name: compliance-operator.v1.0.0-test
  annotations:
    must-gather-image: quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-must-gather-dev:master
spec:
  version: 1.0.0-test
  relatedImages:
  - name: operator
    image: quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-dev:master
  install:
    strategy: deployment
    spec:
      deployments:
      - name: compliance-operator
        spec:
          template:
            spec:
              containers:
              - name: operator
                image: quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-dev:master
                env:
                - name: RELATED_IMAGE_OPENSCAP
                  value: quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-openscap-dev:master
  customresourcedefinitions:
    owned:
    - name: profilebundles.compliance.openshift.io
      group: compliance.openshift.io
      kind: ProfileBundle
      version: v1alpha1
`),
		"compliance.openshift.io_profilebundles.yaml": []byte(`apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: profilebundles.compliance.openshift.io
`),
	}
}

// fixturePins mirrors the real table's shape against the fixtures.
func fixturePins() []compliance.ImagePin {
	return []compliance.ImagePin{
		{
			Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-dev:master",
			Digest:   "sha256:" + strings.Repeat("a", 64),
		},
		{
			Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-openscap-dev:master",
			Digest:   "sha256:" + strings.Repeat("b", 64),
		},
		{
			Floating: "quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-must-gather-dev:master",
			Digest:   "sha256:" + strings.Repeat("c", 64),
		},
	}
}

// TestRewriteManifestsPinsEveryReference pins the rewrite: every
// pinned floating reference becomes its digest, and untouched content
// survives.
func TestRewriteManifestsPinsEveryReference(t *testing.T) {
	rewritten, err := rewriteManifests(fixtureManifests(), fixturePins())
	if err != nil {
		t.Fatalf("rewriteManifests: %v", err)
	}
	csv := rewritten["compliance-operator.clusterserviceversion.yaml"]
	for _, pin := range fixturePins() {
		if bytes.Contains(csv, []byte(pin.Floating)) {
			t.Errorf("the floating reference %s survived the rewrite", pin.Floating)
		}
		if !bytes.Contains(csv, []byte(pin.Digest)) {
			t.Errorf("the digest %s does not appear in the rewritten CSV", pin.Digest)
		}
	}
	// Untouched content survives byte-for-byte.
	if !bytes.Equal(rewritten["compliance.openshift.io_profilebundles.yaml"], fixtureManifests()["compliance.openshift.io_profilebundles.yaml"]) {
		t.Error("a manifest with no image references was modified")
	}
}

// TestRewriteManifestsRefusesUnknownFloatingReference pins the
// refusal: a floating reference no pin covers fails the bump.
func TestRewriteManifestsRefusesUnknownFloatingReference(t *testing.T) {
	manifests := fixtureManifests()
	manifests["compliance-operator.clusterserviceversion.yaml"] = append(
		manifests["compliance-operator.clusterserviceversion.yaml"],
		[]byte("    image: quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-unknown-dev:master\n")...,
	)
	if _, err := rewriteManifests(manifests, fixturePins()); err == nil {
		t.Fatal("rewriteManifests accepted an unknown floating reference, want the refusal")
	}
}

// TestValidateCSVAcceptsPinnedManifests runs the validation against
// a fully rewritten fixture. The must-gather annotation is not counted:
// validation reads the spec, and the file-scan rewrite check is what
// covers annotations.
func TestValidateCSVAcceptsPinnedManifests(t *testing.T) {
	rewritten, err := rewriteManifests(fixtureManifests(), fixturePins())
	if err != nil {
		t.Fatalf("rewriteManifests: %v", err)
	}
	summary, err := validateCSV(rewritten)
	if err != nil {
		t.Fatalf("validateCSV: %v", err)
	}
	if summary.Name != "compliance-operator.v1.0.0-test" || summary.Version != "1.0.0-test" {
		t.Errorf("summary = %s %s, want the fixture's CSV name and version", summary.Name, summary.Version)
	}
	if len(summary.Images) != 3 {
		t.Errorf("summary images = %v, want the 3 spec references the fixture carries (relatedImage, deployment image, RELATED_IMAGE env)", summary.Images)
	}
}

// TestValidateCSVRefusesFloatingReference pins the other direction: a
// rewrite that leaves anything floating must not pass.
func TestValidateCSVRefusesFloatingReference(t *testing.T) {
	if _, err := validateCSV(fixtureManifests()); err == nil {
		t.Fatal("validateCSV accepted floating image references, want the refusal")
	}
}

// TestCompareManifestSets pins the platform comparison: identical
// content passes; a differing or one-platform-only file is refused
// with the file named.
func TestCompareManifestSets(t *testing.T) {
	amd64 := [2]string{"linux", "amd64"}
	arm64 := [2]string{"linux", "arm64"}
	same := fixtureManifests()
	if err := compareManifestSets(same, fixtureManifests(), amd64, arm64); err != nil {
		t.Errorf("compareManifestSets refused identical manifests: %v", err)
	}
	differing := fixtureManifests()
	differing["compliance.openshift.io_profilebundles.yaml"] = append(differing["compliance.openshift.io_profilebundles.yaml"], ' ')
	err := compareManifestSets(same, differing, amd64, arm64)
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("compliance.openshift.io_profilebundles.yaml")) {
		t.Errorf("compareManifestSets on differing content = %v, want the file named", err)
	}
	extra := fixtureManifests()
	extra["extra.yaml"] = []byte("apiVersion: v1\nkind: ConfigMap\n")
	err = compareManifestSets(same, extra, amd64, arm64)
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("extra.yaml")) {
		t.Errorf("compareManifestSets on a one-platform file = %v, want the file named", err)
	}
}

// fixtureList is a manifest list carrying both required platforms as
// concrete image manifests, plus the platform-less attestation entry
// like the ones real indexes carry.
func fixtureList(amdDigest, armDigest string) []byte {
	return []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[
		{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"` + amdDigest + `","size":741,"platform":{"os":"linux","architecture":"amd64"}},
		{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"` + armDigest + `","size":742,"platform":{"os":"linux","architecture":"arm64"}},
		{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("d", 64) + `","size":743}]}`)
}

// TestExportBundleManifestsPullsTheVerifiedIndexChildren pins the
// read path's addressing: only after the index's bytes hash to the
// pin are both platforms pulled by the concrete child digests that
// verified index names — never a --platform resolution, which would
// let the registry pick the child.
func TestExportBundleManifestsPullsTheVerifiedIndexChildren(t *testing.T) {
	amdChild := "sha256:" + strings.Repeat("b", 64)
	armChild := "sha256:" + strings.Repeat("c", 64)
	list := fixtureList(amdChild, armChild)
	digestRef := cranetest.DigestRefFor(list)
	manifestTar := cranetest.ExportTarball(t, map[string]string{"manifests/a.yaml": "a: 1"})

	var calls []string
	runner := func(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		switch args[0] {
		case "manifest":
			return list, nil
		case "pull":
			return nil, os.WriteFile(args[len(args)-1], []byte("pulled archive"), 0o644)
		case "export":
			return manifestTar, nil
		}
		return nil, fmt.Errorf("unexpected crane call: %q", args)
	}

	files, err := exportBundleManifests(context.Background(), runner, digestRef)
	if err != nil {
		t.Fatalf("exportBundleManifests: %v", err)
	}
	if len(files) != 1 || string(files["a.yaml"]) != "a: 1" {
		t.Errorf("files = %v, want the fake export's manifest set", files)
	}
	want := []string{
		"manifest " + digestRef,
		"pull quay.io/org/repo@" + amdChild + " ",
		"export - -",
		"pull quay.io/org/repo@" + armChild + " ",
		"export - -",
	}
	if len(calls) != len(want) {
		t.Fatalf("crane calls = %q, want %q", calls, want)
	}
	for i, call := range calls {
		if !strings.HasPrefix(call, want[i]) {
			t.Errorf("crane call %d = %q, want it to start with %q (the verified index's child, pulled directly)", i, call, want[i])
		}
	}
}

// TestExportBundleManifestsRefusesAnUnverifiedIndex pins the P1
// regression: a lying registry can hand `crane manifest` a parseable
// two-platform index whose bytes do not hash to the pinned digest.
// Those bytes must be refused before any pull runs.
func TestExportBundleManifestsRefusesAnUnverifiedIndex(t *testing.T) {
	list := fixtureList("sha256:"+strings.Repeat("b", 64), "sha256:"+strings.Repeat("c", 64))
	// The pin names a digest these bytes do not hash to.
	digestRef := "quay.io/org/repo@sha256:" + strings.Repeat("e", 64)

	var calls []string
	runner := func(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "manifest" {
			return list, nil
		}
		return nil, fmt.Errorf("unexpected crane call: %q", args)
	}

	_, err := exportBundleManifests(context.Background(), runner, digestRef)
	if err == nil || !strings.Contains(err.Error(), "hashes to") {
		t.Errorf("exportBundleManifests on an index that does not hash to the pin = %v, want the hash refusal", err)
	}
	if len(calls) != 1 || calls[0] != "manifest "+digestRef {
		t.Errorf("crane calls = %q, want the manifest read and nothing after it", calls)
	}
}

// TestExportBundleManifestsRefusesNonImageChildren pins the child
// selection: a platform whose only entry is a nested index or a
// schema-1 manifest is refused by the index's structure check — a
// platform-labeled nested index names no image itself — with nothing
// pulled for any platform in either case.
func TestExportBundleManifestsRefusesNonImageChildren(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mediaType string
		refusal   string
	}{
		{
			name:      "a nested index",
			mediaType: "application/vnd.oci.image.index.v1+json",
			refusal:   "no concrete image entry",
		},
		{
			name:      "a schema-1 manifest",
			mediaType: "application/vnd.docker.distribution.manifest.v1+prettyjws",
			refusal:   "not a concrete image manifest or a nested index",
		},
	} {
		list := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
			`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":741,"platform":{"os":"linux","architecture":"amd64"}},` +
			`{"mediaType":"` + tc.mediaType + `","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`)
		var calls []string
		runner := func(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
			calls = append(calls, strings.Join(args, " "))
			if args[0] == "manifest" {
				return list, nil
			}
			return nil, fmt.Errorf("unexpected crane call: %q", args)
		}
		if _, err := exportBundleManifests(context.Background(), runner, cranetest.DigestRefFor(list)); err == nil || !strings.Contains(err.Error(), tc.refusal) {
			t.Errorf("exportBundleManifests with %s for linux/arm64 = %v, want the %q refusal", tc.name, err, tc.refusal)
		}
		if len(calls) != 1 {
			t.Errorf("crane calls after refusing %s = %q, want the manifest read only", tc.name, calls)
		}
	}
}

// TestExportBundleManifestsRefusesASingleManifestBundle keeps the
// other half of the index check: a plain single-platform manifest is
// refused as not a manifest list, with no pull.
func TestExportBundleManifestsRefusesASingleManifestBundle(t *testing.T) {
	plainManifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","layers":[]}`)
	digestRef := cranetest.DigestRefFor(plainManifest)

	var calls []string
	runner := func(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "manifest" {
			return plainManifest, nil
		}
		return nil, fmt.Errorf("unexpected crane call: %q", args)
	}

	if _, err := exportBundleManifests(context.Background(), runner, digestRef); err == nil || !strings.Contains(err.Error(), "not an OCI image index or a Docker manifest list") {
		t.Errorf("exportBundleManifests on a single-manifest bundle = %v, want the not-a-list refusal", err)
	}
	if len(calls) != 1 || calls[0] != "manifest "+digestRef {
		t.Errorf("crane calls = %q, want the manifest read and nothing else", calls)
	}
}

// TestImagePinDigestRef pins the pin table's own reference shape.
func TestImagePinDigestRef(t *testing.T) {
	pin := compliance.ImagePin{
		Floating: "quay.io/org/repo/name:master",
		Digest:   "sha256:" + strings.Repeat("d", 64),
	}
	if got := pin.DigestRef(); got != "quay.io/org/repo/name@"+pin.Digest {
		t.Errorf("DigestRef = %q, want the repository with the digest", got)
	}
}

// TestRunRemovesTheCraneWorkspaceOnAFailedBuild pins the workspace's
// lifecycle: run owns it — created at the start, removed by a
// deferred cleanup — so a failed crane build leaves nothing behind.
// The test owns TMPDIR so it can name where the workspace would have
// to be left.
func TestRunRemovesTheCraneWorkspaceOnAFailedBuild(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	// A `go` that always fails, found first on PATH. It prints a unique
	// stderr marker first: asserting the marker proves the fake go
	// itself ran, not merely failed to start.
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "go"), []byte("#!/bin/sh\necho fake-go-build-failure-marker >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := run(); err == nil || !strings.Contains(err.Error(), "building the pinned crane") {
		t.Fatalf("run with a failing go = %v, want the build failure", err)
	} else if !strings.Contains(err.Error(), "fake-go-build-failure-marker") {
		t.Fatalf("run with a failing go = %v, want the fake go's stderr marker in the error (it proves the fake ran)", err)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatalf("reading the test's TMPDIR: %v", err)
	}
	for _, entry := range entries {
		t.Errorf("the failed build left %s behind in the test's TMPDIR", entry.Name())
	}
}

// TestRunFailsCleanlyWhenTheWorkspaceCannotBeCreated pins the first
// failure path of run: the run fails immediately with the creation
// error, before any child runs. Skipped under root, which ignores
// directory permissions.
func TestRunFailsCleanlyWhenTheWorkspaceCannotBeCreated(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root ignores directory permissions")
	}
	tmp := t.TempDir()
	blocked := filepath.Join(tmp, "blocked")
	if err := os.Mkdir(blocked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", blocked)

	err := run()
	if err == nil || !strings.Contains(err.Error(), "creating the pinned crane's private directory") {
		t.Fatalf("run with an unwritable TMPDIR = %v, want the workspace-creation failure", err)
	}
}
