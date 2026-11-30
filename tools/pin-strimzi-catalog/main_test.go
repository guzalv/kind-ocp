package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/guzalv/kind-ocp/examples/strimzi/strimizipins"
)

// The tool's tests are hermetic: the crane runner is a fake, the
// manifests are fixtures, and no network or Docker is touched. They
// pin the verification chain — the tool's own hash binding every
// trusted manifest to its pin, the media-type and CSV refusals, the
// Kafka image-map coherence, and the writer's byte-identity contract.

// fixtureManifests builds one bundle manifest set that satisfies
// every validation rule: a CSV at the pins package's version with
// digest-pinned images everywhere, and one CRD.
func fixtureManifests() map[string][]byte {
	csv := `apiVersion: operators.coreos.com/v1alpha1
kind: ClusterServiceVersion
metadata:
  name: strimzi-cluster-operator.v` + strimizipins.OperatorVersion + `
spec:
  version: ` + strimizipins.OperatorVersion + `
  relatedImages:
  - name: strimzi-cluster-operator
    image: quay.io/strimzi/operator@sha256:` + strings.Repeat("b", 64) + `
  - name: strimzi-kafka
    image: ` + strimizipins.KafkaImage + `
  customresourcedefinitions:
    owned:
    - name: kafkas.kafka.strimzi.io
      group: kafka.strimzi.io
      kind: Kafka
      version: v1beta2
  install:
    strategy: deployment
    spec:
      deployments:
      - name: strimzi-cluster-operator
        spec:
          template:
            spec:
              containers:
              - name: strimzi-cluster-operator
                image: quay.io/strimzi/operator@sha256:` + strings.Repeat("b", 64) + `
                env:
                - name: STRIMZI_KAFKA_IMAGES
                  value: |
                    ` + strimizipins.KafkaVersion + `=` + strimizipins.KafkaImage + `
                - name: STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES
                  value: |
                    ` + strimizipins.KafkaVersion + `=` + strimizipins.KafkaImage + `
                - name: STRIMZI_FULL_RECONCILIATION_INTERVAL_MS
                  value: "120000"
`
	return map[string][]byte{
		"strimzi-cluster-operator.clusterserviceversion.yaml": []byte(csv),
		"kafkas.kafka.strimzi.io.crd.yaml": []byte(`apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: kafkas.kafka.strimzi.io
`),
	}
}

// digestRefFor renders the digest-pinned reference whose manifest is
// exactly body.
func digestRefFor(body []byte) string {
	sum := sha256.Sum256(body)
	return "quay.io/org/repo@" + "sha256:" + hex.EncodeToString(sum[:])
}

// manifestListBody builds one manifest list naming both required
// platforms with concrete image-manifest children.
func manifestListBody(amdDigest, armDigest string) []byte {
	list := map[string]any{
		"mediaType": "application/vnd.oci.image.index.v1+json",
		"manifests": []any{
			map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": amdDigest, "platform": map[string]any{"os": "linux", "architecture": "amd64"}},
			map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": armDigest, "platform": map[string]any{"os": "linux", "architecture": "arm64"}},
		},
	}
	encoded, err := json.Marshal(list)
	if err != nil {
		panic(err)
	}
	return encoded
}

// singleManifestBody builds one concrete Docker v2 image manifest.
func singleManifestBody() []byte {
	manifest := map[string]any{
		"mediaType": "application/vnd.docker.distribution.manifest.v2+json",
		"config":    map[string]any{"mediaType": "application/vnd.docker.container.image.v1+json", "digest": "sha256:" + strings.Repeat("e", 64), "size": 7023},
		"layers":    []any{},
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		panic(err)
	}
	return encoded
}

// fakeCrane answers a fixed script of `manifest` and `pull`/`export`
// calls against prepared bodies. Tests compose it per scenario.
type fakeCrane struct {
	manifests map[string][]byte // digest-pinned reference -> manifest bytes
	pulls     map[string][]byte // digest-pinned reference -> export tarball
	pullCalls []string
}

func (f *fakeCrane) run(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	switch {
	case len(args) >= 2 && args[0] == "manifest":
		body, ok := f.manifests[args[1]]
		if !ok {
			return nil, f.missing("manifest", args[1])
		}
		return body, nil
	case len(args) == 3 && args[0] == "pull":
		body, ok := f.pulls[args[1]]
		if !ok {
			return nil, f.missing("pull", args[1])
		}
		if err := os.WriteFile(args[2], body, 0o600); err != nil {
			return nil, err
		}
		f.pullCalls = append(f.pullCalls, args[1])
		return nil, nil
	case len(args) == 3 && args[0] == "export" && args[1] == "-" && args[2] == "-":
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		return data, nil
	default:
		return nil, f.missing(strings.Join(args, " "), "")
	}
}

func (f *fakeCrane) missing(what, ref string) error {
	return &fakeCraneError{what: what, ref: ref}
}

type fakeCraneError struct {
	what string
	ref  string
}

func (e *fakeCraneError) Error() string {
	return "fake crane has no " + e.what + " for " + e.ref
}

// craneFor returns the fake as a craneRunner bound to ctx.
func (f *fakeCrane) craneFor() craneRunner {
	return f.run
}

// exportTarball builds one crane-export tarball carrying files (Go's
// tar.Writer writes the two-block end marker on Close — the marker
// readBundleFiles requires).
func exportTarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range names {
		writeTarFile(t, tw, name, files[name])
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeTarFile(t *testing.T, tw *tar.Writer, name, content string) {
	t.Helper()
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
}

func writeTarDir(t *testing.T, tw *tar.Writer, name string) {
	t.Helper()
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
}

// TestValidateCSVAcceptsPinnedManifests runs the validation against
// the fixture: the version matches, every reference is a digest, and
// the Kafka image map carries the pinned pair. The summary carries
// every reference the fixture names — the same reference may arrive
// from the relatedImages, the deployment image, and the env maps;
// deduplication is the verification step's job, not the summary's.
func TestValidateCSVAcceptsPinnedManifests(t *testing.T) {
	csv, err := validateCSV(fixtureManifests())
	if err != nil {
		t.Fatalf("validateCSV: %v", err)
	}
	if csv.Version != strimizipins.OperatorVersion {
		t.Errorf("version = %q, want the pinned %q", csv.Version, strimizipins.OperatorVersion)
	}
	unique := map[string]bool{}
	for _, image := range csv.Images {
		unique[image] = true
	}
	for _, want := range []string{
		"quay.io/strimzi/operator@sha256:" + strings.Repeat("b", 64),
		strimizipins.KafkaImage,
	} {
		if !unique[want] {
			t.Errorf("the summary does not carry %s: %v", want, csv.Images)
		}
	}
}

// TestValidateCSVRefusesAFloatingReference pins the digest refusal on
// the tool side: a floating reference in a relatedImage, a deployment
// image, or an image-map env value fails the regeneration.
func TestValidateCSVRefusesAFloatingReference(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mutCB func(map[string][]byte)
	}{
		{
			name:  "relatedImage",
			mutCB: mutateCSV("quay.io/strimzi/operator@sha256:"+strings.Repeat("b", 64), "quay.io/strimzi/operator:"+strimizipins.OperatorVersion),
		},
		{
			name: "image-map env value",
			mutCB: mutateCSV(strimizipins.KafkaImage,
				"quay.io/strimzi/kafka:latest-kafka-"+strimizipins.KafkaVersion),
		},
	} {
		manifests := fixtureManifests()
		tc.mutCB(manifests)
		if _, err := validateCSV(manifests); err == nil {
			t.Errorf("%s: validateCSV accepted a floating reference, want the refusal", tc.name)
		}
	}
}

// TestValidateCSVRefusesDriftedPins pins the coherence refusals: a
// version the pins package does not record, a Kafka image the pin
// table does not record, and a missing Kafka version in the map.
func TestValidateCSVRefusesDriftedPins(t *testing.T) {
	versionDrift := fixtureManifests()
	mutateCSLSVS := mutateCSV("version: "+strimizipins.OperatorVersion, "version: 0.0.0")
	mutateCSLSVS(versionDrift)
	if _, err := validateCSV(versionDrift); err == nil {
		t.Error("validateCSV accepted a CSV version the pins package does not record")
	}

	imageDrift := fixtureManifests()
	mutateCSV(strimizipins.KafkaImage, "quay.io/strimzi/kafka@sha256:"+strings.Repeat("f", 64))(imageDrift)
	if _, err := validateCSV(imageDrift); err == nil {
		t.Error("validateCSV accepted a Kafka image the pins package does not record")
	}

	versionMissing := fixtureManifests()
	mutateCSV(strimizipins.KafkaVersion+"="+strimizipins.KafkaImage, "0.0.0="+strimizipins.KafkaImage)(versionMissing)
	if _, err := validateCSV(versionMissing); err == nil {
		t.Error("validateCSV accepted a map with no entry for the pinned Kafka version")
	}
}

// mutateCSV returns a mutator replacing old with new inside the
// fixture's CSV.
func mutateCSV(old, new string) func(map[string][]byte) {
	const csvName = "strimzi-cluster-operator.clusterserviceversion.yaml"
	return func(manifests map[string][]byte) {
		manifests[csvName] = bytes.ReplaceAll(manifests[csvName], []byte(old), []byte(new))
	}
}

// TestVerifyManifestListHashesTheFetchedManifest pins the tool's own
// hash: bytes that do not hash to the reference's digest are refused
// even though the fake served them.
func TestVerifyManifestListHashesTheFetchedManifest(t *testing.T) {
	list := manifestListBody("sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64))
	ref := digestRefFor(list)
	fake := &fakeCrane{manifests: map[string][]byte{ref: list}}
	if err := verifyManifestList(context.Background(), fake.craneFor(), ref); err != nil {
		t.Fatalf("verifyManifestList: %v", err)
	}

	// One byte different under the same reference: the hash no longer
	// binds, and the verification must refuse.
	tampered := append([]byte{}, list...)
	tampered[0] = ' '
	lying := &fakeCrane{manifests: map[string][]byte{ref: tampered}}
	if err := verifyManifestList(context.Background(), lying.craneFor(), ref); err == nil {
		t.Error("verifyManifestList accepted a manifest the pin does not vouch for")
	}
}

// TestVerifyManifestListRefusesIncompleteLists pins the platform
// coverage rule: a list missing either required platform is refused.
func TestVerifyManifestListRefusesIncompleteLists(t *testing.T) {
	body := []byte(`{"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
		`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("1", 64) + `","platform":{"os":"linux","architecture":"amd64"}}]}`)
	ref := digestRefFor(body)
	fake := &fakeCrane{manifests: map[string][]byte{ref: body}}
	if err := verifyManifestList(context.Background(), fake.craneFor(), ref); err == nil {
		t.Error("verifyManifestList accepted a list with no linux/arm64 entry")
	}
}

// TestVerifyManifestListRefusesNonDigestReferences pins the no-tag
// rule: a floating reference is refused before anything is fetched.
func TestVerifyManifestListRefusesNonDigestReferences(t *testing.T) {
	for _, ref := range []string{
		"quay.io/org/repo:latest",
		"quay.io/org/repo@sha256:short",
		"",
	} {
		fake := &fakeCrane{}
		if err := verifyManifestList(context.Background(), fake.craneFor(), ref); err == nil {
			t.Errorf("verifyManifestList accepted %q, want the digest-only refusal", ref)
		}
	}
}

// TestExportBundleManifestsPullsThePinnedDigest pins the bundle path:
// the manifest is hash-verified, must be a concrete image manifest,
// and the image is pulled by the exact pinned reference.
func TestExportBundleManifestsPullsThePinnedDigest(t *testing.T) {
	manifest := singleManifestBody()
	ref := digestRefFor(manifest)
	files := fixtureManifests()
	content := map[string]string{}
	for name, body := range files {
		content["manifests/"+name] = string(body)
	}
	fake := &fakeCrane{
		manifests: map[string][]byte{ref: manifest},
		pulls:     map[string][]byte{ref: exportTarball(t, content)},
	}
	got, err := exportBundleManifests(context.Background(), fake.craneFor(), ref)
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
	if len(fake.pullCalls) != 1 || fake.pullCalls[0] != ref {
		t.Errorf("pulls = %v, want exactly the pinned reference", fake.pullCalls)
	}
}

// TestExportBundleManifestsRefusesUnverifiedBytes pins the hash rule
// on the bundle path: a registry answer that does not hash to the pin
// is refused before any pull.
func TestExportBundleManifestsRefusesUnverifiedBytes(t *testing.T) {
	manifest := singleManifestBody()
	ref := digestRefFor(manifest)
	tampered := append([]byte{}, manifest...)
	tampered[len(tampered)-1] = ' '
	fake := &fakeCrane{
		manifests: map[string][]byte{ref: tampered},
		pulls:     map[string][]byte{ref: exportTarball(t, nil)},
	}
	if _, err := exportBundleManifests(context.Background(), fake.craneFor(), ref); err == nil {
		t.Error("exportBundleManifests accepted bytes the pin does not vouch for")
	}
	if len(fake.pullCalls) != 0 {
		t.Errorf("pulls = %v, want none before the verification", fake.pullCalls)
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
		body, err := json.Marshal(map[string]any{"mediaType": mediaType, "manifests": []any{}})
		if err != nil {
			t.Fatal(err)
		}
		ref := digestRefFor(body)
		fake := &fakeCrane{manifests: map[string][]byte{ref: body}}
		if _, err := exportBundleManifests(context.Background(), fake.craneFor(), ref); err == nil {
			t.Errorf("exportBundleManifests accepted media type %q", mediaType)
		}
	}
}

// TestReadBundleFiles pins the export read: regular files under
// manifests/ are kept, directories and files outside it are ignored.
func TestReadBundleFiles(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	writeTarDir(t, tw, "manifests")
	writeTarFile(t, tw, "manifests/a.yaml", "a: 1\n")
	writeTarFile(t, tw, "metadata/annotations.yaml", "annotations: {}\n")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := readBundleFiles(buf.Bytes())
	if err != nil {
		t.Fatalf("readBundleFiles: %v", err)
	}
	if len(files) != 1 || string(files["a.yaml"]) != "a: 1\n" {
		t.Errorf("files = %v, want only manifests/a.yaml", files)
	}
}

// TestReadBundleFilesRefusesMalformedArchives pins the strict read:
// garbage, a truncated entry, a duplicate entry name, and a missing
// end marker are all refused.
func TestReadBundleFilesRefusesMalformedArchives(t *testing.T) {
	if _, err := readBundleFiles([]byte("this is not a tarball at all")); err == nil {
		t.Error("readBundleFiles accepted garbage, want the refusal")
	}

	// A valid archive cut mid-entry: the header survives, the entry's
	// data does not.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	writeTarFile(t, tw, "manifests/a.yaml", strings.Repeat("a", 2048))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := readBundleFiles(buf.Bytes()[:700]); err == nil {
		t.Error("readBundleFiles accepted a truncated entry, want the refusal")
	}

	// Two entries claiming one name are an ambiguity.
	var dup bytes.Buffer
	tw = tar.NewWriter(&dup)
	writeTarFile(t, tw, "manifests/a.yaml", "first")
	writeTarFile(t, tw, "manifests/a.yaml", "second")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := readBundleFiles(dup.Bytes()); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("readBundleFiles on a duplicate entry = %v, want the twice refusal", err)
	}

	// Go's tar reader accepts an archive cut at a header boundary or
	// after a single zero block as EOF; both must fail here.
	full := exportTarball(t, map[string]string{"manifests/a.yaml": "a: 1"})
	for name, archive := range map[string][]byte{
		"cut at a header boundary": full[:len(full)-1024],
		"one zero block":           full[:len(full)-512],
		"garbage after the marker": append(append([]byte{}, full...), "garbage"...),
	} {
		if _, err := readBundleFiles(archive); err == nil || !strings.Contains(err.Error(), "end marker") {
			t.Errorf("readBundleFiles on %s = %v, want the end-marker refusal", name, err)
		}
	}
}

// TestWriteManifestsWritesAndCleans pins the writer's happy path: a
// re-run with unchanged content is a no-op, and a file the new set no
// longer carries is removed.
func TestWriteManifestsWritesAndCleans(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "manifests")
	summary, err := writeManifests(dir, map[string][]byte{"a.yaml": []byte("a: 1\n")})
	if err != nil {
		t.Fatalf("writeManifests: %v", err)
	}
	if summary.files != 1 || summary.bytes != 5 {
		t.Errorf("summary = %d files %d bytes, want 1 and 5", summary.files, summary.bytes)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "a.yaml")); err != nil || string(got) != "a: 1\n" {
		t.Errorf("a.yaml = %q %v, want the written content", got, err)
	}

	// Unchanged content: a no-op that still counts.
	if summary, err = writeManifests(dir, map[string][]byte{"a.yaml": []byte("a: 1\n")}); err != nil || summary.files != 1 {
		t.Errorf("rewriting unchanged content = %d files, %v; want the no-op", summary.files, err)
	}

	// A stale file is removed; a non-YAML file is not.
	if err := os.WriteFile(filepath.Join(dir, "b.yaml"), []byte("b: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := writeManifests(dir, map[string][]byte{"a.yaml": []byte("a: 1\n")}); err != nil {
		t.Fatalf("writeManifests (clean): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.yaml")); !os.IsNotExist(err) {
		t.Errorf("the stale b.yaml survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "README.md")); err != nil {
		t.Errorf("the non-YAML README.md did not survive: %v", err)
	}
}

// TestWriteManifestsRefusesUnsafeNames pins the write gate: the
// refusal must come before anything is written — not even the
// directory may appear.
func TestWriteManifestsRefusesUnsafeNames(t *testing.T) {
	for _, name := range []string{
		"sub/dir.yaml",   // a subdirectory the embed would drop
		"../escape.yaml", // a path escape
		"sub/../escape.yaml",
		"plain.txt",      // not YAML
		"/absolute.yaml", // an absolute path
		".hidden.yaml",   // the embed pattern does not match dotfiles
	} {
		dir := filepath.Join(t.TempDir(), "out")
		if _, err := writeManifests(dir, map[string][]byte{name: []byte("a: 1\n")}); err == nil {
			t.Errorf("writeManifests accepted %q, want the flat-name refusal", name)
		} else if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
			t.Errorf("writeManifests(%q) created %s before refusing: %v", name, dir, statErr)
		}
	}
}

// TestDedupeAndImageRefs pin the small helpers the CSV validation
// depends on.
func TestDedupeAndImageRefs(t *testing.T) {
	deduped := dedupe([]string{"a", "b", "a", "c", "b"})
	if strings.Join(deduped, ",") != "a,b,c" {
		t.Errorf("dedupe = %v, want first-occurrence order without duplicates", deduped)
	}
	refs := imageRefsFromEnvValue("120000\n4.3.2=quay.io/strimzi/kafka@sha256:" + strings.Repeat("a", 64) + "\nname-only")
	if len(refs) != 1 || !strings.HasPrefix(refs[0], "quay.io/") {
		t.Errorf("imageRefsFromEnvValue = %v, want only the mapped reference", refs)
	}
}

// TestCraneChildEnvBlocksInheritedCredentials pins the crane
// subprocess's credential isolation: every variable the pinned
// crane's keychain reads is replaced by a private counterpart, and
// nothing else crosses.
func TestCraneChildEnvBlocksInheritedCredentials(t *testing.T) {
	ws := &craneWorkspace{
		bin:          "/tmp/bin/crane",
		dockerConfig: "/tmp/docker-config",
		home:         "/tmp/home",
		xdgRuntime:   "/tmp/xdg",
	}
	parent := []string{
		"PATH=/usr/bin",
		"TMPDIR=/tmp",
		"HOME=/Users/maintainer",
		"DOCKER_CONFIG=/Users/maintainer/.docker",
		"REGISTRY_AUTH_FILE=/Users/maintainer/.dockercfg",
		"XDG_RUNTIME_DIR=/Users/maintainer/xdg",
		"SECRET_TOKEN=leak",
	}
	child := craneChildEnv(parent, ws)
	for _, entry := range child {
		name, value, _ := strings.Cut(entry, "=")
		switch name {
		case "HOME", "DOCKER_CONFIG", "XDG_RUNTIME_DIR":
			if strings.HasPrefix(value, "/Users/maintainer") {
				t.Errorf("%s crossed into the crane environment: %q", name, value)
			}
		case "REGISTRY_AUTH_FILE", "SECRET_TOKEN":
			t.Errorf("%s crossed into the crane environment", name)
		}
	}
	for _, want := range []string{
		"HOME=" + ws.home,
		"DOCKER_CONFIG=" + ws.dockerConfig,
		"XDG_RUNTIME_DIR=" + ws.xdgRuntime,
		"PATH=/usr/bin",
	} {
		found := false
		for _, entry := range child {
			if entry == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("the crane environment is missing %q", want)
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
}
