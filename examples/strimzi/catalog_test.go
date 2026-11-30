package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/examples/strimzi/strimizipins"
)

// The catalog tests pin the committed catalog's contract: the pin
// table's shapes, the assembly (deterministic, valid,
// digest-pinned), the digest refusal, and the piece split that keeps
// every delivery piece inside a ConfigMap's 1MiB object limit.

// TestPinsAreWellFormed pins the pin table's shapes: every image pin
// is a full digest reference, the versions are plain X.Y.Z, and the
// Kafka image's repository matches the version map the CSV's
// STRIMZI_KAFKA_IMAGES env carries (the regeneration tool enforces
// the exact pair; this is the shape check).
func TestPinsAreWellFormed(t *testing.T) {
	for name, ref := range map[string]string{
		"BundleImage":        strimizipins.BundleImage,
		"CatalogServerImage": strimizipins.CatalogServerImage,
		"KafkaImage":         strimizipins.KafkaImage,
	} {
		if !catalogDigestPattern.MatchString(ref) {
			t.Errorf("%s = %q is not a full digest-pinned reference", name, ref)
		}
	}
	if strimizipins.CatalogServerImage == strimizipins.BundleImage {
		t.Error("the catalog server and bundle pins are the same reference")
	}
	for name, version := range map[string]string{
		"OperatorVersion": strimizipins.OperatorVersion,
		"KafkaVersion":    strimizipins.KafkaVersion,
	} {
		if len(strings.Split(version, ".")) != 3 || strings.HasPrefix(version, "v") {
			t.Errorf("%s = %q is not a plain X.Y.Z version", name, version)
		}
	}
	if !strings.HasPrefix(strimizipins.CraneVersion, "v") || !strings.Contains(strimizipins.CraneModule, "/cmd/crane") {
		t.Errorf("the crane pin %q %q is not a module version for the crane command", strimizipins.CraneModule, strimizipins.CraneVersion)
	}
}

// TestCatalogManifestsCarryThePinnedVersion proves the committed
// content and the pin table are in sync: the CSV the assembly found
// carries the pins package's OperatorVersion (the assembly refuses
// the mismatch, and the test names the pair).
func TestCatalogManifestsCarryThePinnedVersion(t *testing.T) {
	names, err := catalogManifestFiles()
	if err != nil {
		t.Fatalf("catalogManifestFiles: %v", err)
	}
	if len(names) < 10 {
		t.Fatalf("committed manifests = %d files, want the full bundle", len(names))
	}
	csv, _, err := decodeCatalogManifests(names)
	if err != nil {
		t.Fatalf("decodeCatalogManifests: %v", err)
	}
	if csv.Spec.Version != strimizipins.OperatorVersion {
		t.Fatalf("the committed CSV is version %s, the pin records %s", csv.Spec.Version, strimizipins.OperatorVersion)
	}
}

// TestCatalogAssembly pins the assembled catalog's shape: three
// documents, the package and channel consistent with the CSV, the
// bundle entry free of any image reference, one inline object per
// committed manifest, and every related image digest-pinned.
func TestCatalogAssembly(t *testing.T) {
	catalog, err := renderCatalog()
	if err != nil {
		t.Fatalf("renderCatalog: %v", err)
	}
	docs := decodeJSONDocuments(t, catalog)
	if len(docs) != 3 {
		t.Fatalf("the catalog renders %d documents, want 3 (package, channel, bundle)", len(docs))
	}
	pkg, channel, bundle := docs[0], docs[1], docs[2]

	if pkg["schema"] != "olm.package" || pkg["name"] != catalogPackageName || pkg["defaultChannel"] != catalogChannel {
		t.Errorf("package document = %v, want %s on channel %s", pkg, catalogPackageName, catalogChannel)
	}
	if channel["schema"] != "olm.channel" || channel["package"] != catalogPackageName || channel["name"] != catalogChannel {
		t.Errorf("channel document = %v, want the %s channel of %s", channel, catalogChannel, catalogPackageName)
	}
	entries, _ := channel["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("channel entries = %v, want exactly one (the bundle)", entries)
	}
	entry, _ := entries[0].(map[string]any)

	if bundle["schema"] != "olm.bundle" || bundle["package"] != catalogPackageName {
		t.Errorf("bundle document = %v, want the %s bundle", bundle, catalogPackageName)
	}
	if _, carries := bundle["image"]; carries {
		t.Error("the bundle entry carries an image reference — the committed catalog's manifests are inline and nothing should be pulled for the resolution")
	}
	if entry["name"] != bundle["name"] {
		t.Errorf("the channel entry names %v but the bundle is %v — a Subscription resolving the channel head would find nothing", entry["name"], bundle["name"])
	}

	names, err := catalogManifestFiles()
	if err != nil {
		t.Fatalf("catalogManifestFiles: %v", err)
	}
	var gvk, objects int
	properties, _ := bundle["properties"].([]any)
	for _, p := range properties {
		property, _ := p.(map[string]any)
		switch property["type"] {
		case "olm.gvk":
			gvk++
		case "olm.bundle.object":
			objects++
			value, _ := property["value"].(map[string]any)
			data, _ := value["data"].(string)
			decoded, err := base64.StdEncoding.DecodeString(data)
			if err != nil {
				t.Errorf("an olm.bundle.object does not decode from base64: %v", err)
				continue
			}
			if !json.Valid(decoded) {
				t.Error("an olm.bundle.object does not decode as JSON — opm's loader would refuse the catalog")
			}
		}
	}
	if objects != len(names) {
		t.Errorf("inline objects = %d, committed manifests = %d, want one object per manifest", objects, len(names))
	}
	if gvk == 0 {
		t.Error("the bundle carries no olm.gvk properties — OLM's resolver needs the provided APIs")
	}

	related, _ := bundle["relatedImages"].([]any)
	if len(related) == 0 {
		t.Fatal("the bundle carries no relatedImages")
	}
	for _, r := range related {
		image, _ := r.(map[string]any)["image"].(string)
		if !catalogDigestPattern.MatchString(image) {
			t.Errorf("relatedImage %v is not digest-pinned", r)
		}
	}
}

// TestCatalogIsDeterministic pins the assembly's determinism: the same
// committed manifests render to the same bytes.
func TestCatalogIsDeterministic(t *testing.T) {
	first, err := renderCatalog()
	if err != nil {
		t.Fatalf("renderCatalog: %v", err)
	}
	second, err := renderCatalog()
	if err != nil {
		t.Fatalf("renderCatalog (again): %v", err)
	}
	if first != second {
		t.Error("renderCatalog is not deterministic: the same manifests rendered to different bytes")
	}
}

// TestCatalogFitsItsConfigMap pins the size budget: the catalog rides
// one ConfigMap (subPath-mounted as the single served file, the CO
// proof's shape), a ConfigMap object may not exceed 1MiB, and a bump
// that lands within the headroom margin must redesign the delivery —
// the failure belongs to the bump, not to a run on a cluster. The
// assembly itself refuses an oversize stream, so this test proves the
// committed content stays inside the bound.
func TestCatalogFitsItsConfigMap(t *testing.T) {
	catalog, err := renderCatalog()
	if err != nil {
		t.Fatalf("renderCatalog: %v", err)
	}
	if err := catalogFitsItsConfigMap(catalog); err != nil {
		t.Fatal(err)
	}
	// The refusal itself: a stream at and past the limit, and one
	// inside the headroom margin, all fail.
	for _, size := range []int{
		catalogConfigMapLimit,
		catalogConfigMapLimit + 1,
		catalogConfigMapLimit - catalogSizeHeadroom,
		catalogConfigMapLimit - catalogSizeHeadroom + 1,
	} {
		if err := catalogFitsItsConfigMap(strings.Repeat("x", size)); err == nil {
			t.Errorf("catalogFitsItsConfigMap accepted a %d-byte stream, want the refusal", size)
		}
	}
	if err := catalogFitsItsConfigMap(strings.Repeat("x", catalogConfigMapLimit-catalogSizeHeadroom-1)); err != nil {
		t.Errorf("catalogFitsItsConfigMap refused a stream inside the bound and headroom: %v", err)
	}
}

// TestValidateDecodedCSVRefusesAFloatingReference pins the digest
// refusal: a CSV whose deployment image, relatedImage, or
// STRIMZI_*IMAGES env value carries a floating reference fails the
// assembly before anything is applied.
func TestValidateDecodedCSVRefusesAFloatingReference(t *testing.T) {
	for _, tc := range []struct {
		name string
		csv  catalogCSV
	}{
		{
			name: "deployment image",
			csv:  csvWithImages([]string{"quay.io/strimzi/operator:1.3.2"}, nil),
		},
		{
			name: "relatedImage",
			csv:  csvWithImages(nil, []string{"quay.io/strimzi/kafka:latest-kafka-4.3.2"}),
		},
		{
			name: "image-map env value",
			csv: csvWithEnvImages([]catalogCSVEnvVar{{
				Name:  "STRIMZI_KAFKA_IMAGES",
				Value: "4.3.2=quay.io/strimzi/kafka:latest-kafka-4.3.2\n",
			}}),
		},
	} {
		if err := validateDecodedCSV(tc.csv); err == nil {
			t.Errorf("%s: validateDecodedCSV accepted a floating reference, want the refusal", tc.name)
		}
	}
}

// TestValidateDecodedCSVRefusesDriftedPins pins the coherence
// refusals: a CSV with no identity, one whose version disagrees with
// the pins package, one that owns no CRDs, and one that carries no
// images at all.
func TestValidateDecodedCSVRefusesDriftedPins(t *testing.T) {
	valid := validFixtureCSV()
	if err := validateDecodedCSV(valid); err != nil {
		t.Fatalf("validateDecodedCSV refused the fixture: %v", err)
	}

	noName := validFixtureCSV()
	noName.Metadata.Name = ""
	if err := validateDecodedCSV(noName); err == nil {
		t.Error("validateDecodedCSV accepted a CSV with no metadata.name")
	}

	drifted := validFixtureCSV()
	drifted.Spec.Version = "0.0.0"
	if err := validateDecodedCSV(drifted); err == nil {
		t.Error("validateDecodedCSV accepted a version the pins package does not record")
	}

	noCRDs := validFixtureCSV()
	noCRDs.Spec.CustomResourceDefinitions.Owned = nil
	if err := validateDecodedCSV(noCRDs); err == nil {
		t.Error("validateDecodedCSV accepted a CSV that owns no CustomResourceDefinitions")
	}

	noImages := validFixtureCSV()
	noImages.Spec.RelatedImages = nil
	noImages.Spec.Install.Spec.Deployments = nil
	if err := validateDecodedCSV(noImages); err == nil {
		t.Error("validateDecodedCSV accepted a CSV with no image references at all")
	}
}

// validFixtureCSV builds one CSV that satisfies every validation rule:
// the pins package's version, one owned CRD, digest-pinned images in
// the deployment, the env map, and relatedImages.
func validFixtureCSV() catalogCSV {
	var csv catalogCSV
	csv.Metadata.Name = "strimzi-cluster-operator.v" + strimizipins.OperatorVersion
	csv.Spec.Version = strimizipins.OperatorVersion
	csv.Spec.CustomResourceDefinitions.Owned = []catalogCSVOwnedCRD{
		{Group: "kafka.strimzi.io", Kind: "Kafka", Version: "v1beta2"},
	}
	csv.Spec.RelatedImages = []catalogCSVRelatedImage{{
		Name:  "strimzi-kafka",
		Image: "quay.io/strimzi/kafka@sha256:" + strings.Repeat("a", 64),
	}}
	var deployment catalogCSVDeployment
	deployment.Spec.Template.Spec.Containers = []catalogCSVContainer{{
		Image: "quay.io/strimzi/operator@sha256:" + strings.Repeat("b", 64),
		Env: []catalogCSVEnvVar{{
			Name: "STRIMZI_KAFKA_IMAGES",
			Value: "4.3.2=quay.io/strimzi/kafka@sha256:" + strings.Repeat("a", 64) + "\n" +
				"4.2.0=quay.io/strimzi/kafka@sha256:" + strings.Repeat("c", 64) + "\n",
		}},
	}}
	csv.Spec.Install.Spec.Deployments = append(csv.Spec.Install.Spec.Deployments, deployment)
	return csv
}

// csvWithImages builds a CSV carrying exactly the given deployment
// images and relatedImages, floating or not.
func csvWithImages(deployment, related []string) catalogCSV {
	csv := validFixtureCSV()
	csv.Spec.RelatedImages = nil
	for _, image := range related {
		csv.Spec.RelatedImages = append(csv.Spec.RelatedImages, catalogCSVRelatedImage{Name: "image", Image: image})
	}
	var d catalogCSVDeployment
	for _, image := range deployment {
		d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, catalogCSVContainer{Image: image})
	}
	csv.Spec.Install.Spec.Deployments = []catalogCSVDeployment{d}
	return csv
}

// csvWithEnvImages builds a CSV whose deployment carries exactly the
// given env entries and no images anywhere else.
func csvWithEnvImages(envs []catalogCSVEnvVar) catalogCSV {
	csv := validFixtureCSV()
	csv.Spec.RelatedImages = nil
	var d catalogCSVDeployment
	d.Spec.Template.Spec.Containers = []catalogCSVContainer{{Env: envs}}
	csv.Spec.Install.Spec.Deployments = []catalogCSVDeployment{d}
	return csv
}

// TestImageRefsFromEnvValue pins the env-value extraction: version=
// pairs and bare references are collected, configuration values are
// not.
func TestImageRefsFromEnvValue(t *testing.T) {
	value := "120000\ntrue\nstrimzi-cluster-operator\n" +
		"4.3.2=quay.io/strimzi/kafka@sha256:" + strings.Repeat("a", 64) + "\n" +
		"4.2.0=quay.io/strimzi/kafka@sha256:" + strings.Repeat("c", 64) + "\n"
	refs := imageRefsFromEnvValue(value)
	if len(refs) != 2 {
		t.Fatalf("imageRefsFromEnvValue = %v, want the two mapped references", refs)
	}
	single := imageRefsFromEnvValue("quay.io/strimzi/operator@sha256:" + strings.Repeat("b", 64))
	if len(single) != 1 {
		t.Errorf("imageRefsFromEnvValue(single reference) = %v, want it collected", single)
	}
}

// decodeJSONDocuments splits one concatenated-JSON stream into its
// documents, failing the test on any parse error.
func decodeJSONDocuments(t *testing.T, stream string) []map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(stream))
	var docs []map[string]any
	for dec.More() {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			t.Fatalf("decoding the assembled catalog: %v", err)
		}
		docs = append(docs, doc)
	}
	return docs
}
