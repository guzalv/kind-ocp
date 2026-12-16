package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/stackrox/kind-ocp/examples/strimzi/strimizipins"
)

// The catalog tests pin the committed catalog's contract: the pin
// table's shapes, the shared CSV validation (deterministic,
// digest-pinned, coherent with the pin table), the assembly, and the
// size budget that keeps the single delivered file inside a
// ConfigMap's 1 MiB object limit.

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
		if !digestRefPattern.MatchString(ref) {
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

// fixtureCSV is one bundle CSV that satisfies every validation rule:
// the pins package's version, one owned CRD, digest-pinned images in
// the relatedImages, the deployment, the init container, the
// image-carrying env maps, and one single-image env — plus one
// configuration env that resolves through valueFrom (the committed
// CSV's STRIMZI_NAMESPACE shape) and one with a plain value, both
// outside the image-env recognition. The declared pod template also
// carries the runtime inputs beside env — one envFrom source, one
// volume, one volume mount — so the typed deployment declaration
// carries those fields whole too (the committed CSV's own shapes).
func fixtureCSV() string {
	return `apiVersion: operators.coreos.com/v1alpha1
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
  - name: strimzi-bridge
    image: quay.io/strimzi/bridge@sha256:` + strings.Repeat("d", 64) + `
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
              volumes:
              - name: co-config-volume
                configMap:
                  name: strimzi-cluster-operator
              initContainers:
              - name: tls-sidecar
                image: quay.io/strimzi/operator@sha256:` + strings.Repeat("a", 64) + `
              containers:
              - name: strimzi-cluster-operator
                image: quay.io/strimzi/operator@sha256:` + strings.Repeat("b", 64) + `
                envFrom:
                - configMapRef:
                    name: strimzi-operator-config
                volumeMounts:
                - name: co-config-volume
                  mountPath: /opt/strimzi/custom-config/
                env:
                - name: STRIMZI_NAMESPACE
                  valueFrom:
                    fieldRef:
                      fieldPath: metadata.annotations['olm.targetNamespaces']
                - name: STRIMZI_KAFKA_IMAGES
                  value: |
                    ` + strimizipins.KafkaVersion + `=` + strimizipins.KafkaImage + `
                - name: STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES
                  value: |
                    4.2.0=quay.io/strimzi/kafka@sha256:` + strings.Repeat("c", 64) + `
                - name: STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE
                  value: quay.io/strimzi/operator@sha256:` + strings.Repeat("e", 64) + `
                - name: STRIMZI_FULL_RECONCILIATION_INTERVAL_MS
                  value: "120000"
`
}

// fixtureManifests is one bundle manifest set built from fixtureCSV:
// the CSV plus one CRD.
func fixtureManifests() map[string][]byte {
	return map[string][]byte{
		"strimzi-cluster-operator.clusterserviceversion.yaml": []byte(fixtureCSV()),
		"kafkas.kafka.strimzi.io.crd.yaml": []byte(`apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: kafkas.kafka.strimzi.io
`),
	}
}

// mutateCSV replaces old with new inside the fixture's CSV.
func mutateCSV(manifests map[string][]byte, old, new string) {
	const csvName = "strimzi-cluster-operator.clusterserviceversion.yaml"
	manifests[csvName] = bytes.ReplaceAll(manifests[csvName], []byte(old), []byte(new))
}

// TestValidateManifestsAcceptsPinnedManifests runs the shared
// validator against the fixture: the version matches the pins
// package, every reference is a digest, the Kafka image map carries
// the pinned pair, and the summary carries every reference the
// fixture names — the same reference may arrive from the
// relatedImages, the deployment, the init container, and the env
// maps; deduplication is the caller's job, not the summary's.
func TestValidateManifestsAcceptsPinnedManifests(t *testing.T) {
	validated, err := ValidateManifests(fixtureManifests())
	if err != nil {
		t.Fatalf("ValidateManifests: %v", err)
	}
	if validated.Version != strimizipins.OperatorVersion {
		t.Errorf("version = %q, want the pinned %q", validated.Version, strimizipins.OperatorVersion)
	}
	if validated.Name != "strimzi-cluster-operator.v"+strimizipins.OperatorVersion {
		t.Errorf("name = %q, want the fixture's CSV name", validated.Name)
	}
	unique := map[string]bool{}
	for _, image := range validated.Images {
		if !digestRefPattern.MatchString(image) {
			t.Errorf("the summary carries the non-digest reference %q", image)
		}
		unique[image] = true
	}
	for _, want := range []string{
		"quay.io/strimzi/operator@sha256:" + strings.Repeat("b", 64),
		"quay.io/strimzi/operator@sha256:" + strings.Repeat("a", 64), // the init container's image
		"quay.io/strimzi/bridge@sha256:" + strings.Repeat("d", 64),
		"quay.io/strimzi/operator@sha256:" + strings.Repeat("e", 64), // the single-image env's value
		strimizipins.KafkaImage,
		"quay.io/strimzi/kafka@sha256:" + strings.Repeat("c", 64), // the MM2 map's entry
	} {
		if !unique[want] {
			t.Errorf("the summary does not carry %s: %v", want, validated.Images)
		}
	}
}

// TestValidateManifestsCarriesTheDeclaredDeployments pins the
// deployment declarations the rollout proof compares with: one
// deployment under its CSV-declared name, its containers and init
// containers in the API's own types, every declared env entry carried
// whole — name, literal value, and the valueFrom the indirect entries
// declare (the fixture's STRIMZI_NAMESPACE shape) — and the runtime
// inputs beside env (one envFrom source, one volume, one volume mount)
// carried whole too, because the proof compares those fields against
// the live operator Deployment exactly as it compares env.
func TestValidateManifestsCarriesTheDeclaredDeployments(t *testing.T) {
	validated, err := ValidateManifests(fixtureManifests())
	if err != nil {
		t.Fatalf("ValidateManifests: %v", err)
	}
	if len(validated.Deployments) != 1 {
		t.Fatalf("the fixture declares %d deployments, want 1", len(validated.Deployments))
	}
	deployment := validated.Deployments[0]
	if deployment.Name != "strimzi-cluster-operator" {
		t.Errorf("the declared deployment is named %q, want the fixture's own name", deployment.Name)
	}
	pod := deployment.Spec.Template.Spec
	if len(pod.Containers) != 1 || pod.Containers[0].Name != "strimzi-cluster-operator" {
		t.Fatalf("the declared containers = %v, want the fixture's single strimzi-cluster-operator", pod.Containers)
	}
	if len(pod.InitContainers) != 1 || pod.InitContainers[0].Name != "tls-sidecar" {
		t.Fatalf("the declared init containers = %v, want the fixture's single tls-sidecar", pod.InitContainers)
	}
	container := pod.Containers[0]
	env := map[string]corev1.EnvVar{}
	for _, e := range container.Env {
		env[e.Name] = e
	}
	for _, want := range []string{"STRIMZI_NAMESPACE", "STRIMZI_KAFKA_IMAGES", "STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES", "STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE", "STRIMZI_FULL_RECONCILIATION_INTERVAL_MS"} {
		if _, found := env[want]; !found {
			t.Errorf("the declared container env does not carry %s: %v", want, env)
		}
	}
	namespace := env["STRIMZI_NAMESPACE"]
	if namespace.Value != "" || namespace.ValueFrom == nil || namespace.ValueFrom.FieldRef == nil {
		t.Errorf("the declared STRIMZI_NAMESPACE = %+v, want an indirect entry carrying its valueFrom", namespace)
	}
	if fieldPath := namespace.ValueFrom.FieldRef.FieldPath; fieldPath != "metadata.annotations['olm.targetNamespaces']" {
		t.Errorf("the declared STRIMZI_NAMESPACE's fieldRef.fieldPath = %q, want the fixture's own", fieldPath)
	}
	if images := env["STRIMZI_KAFKA_IMAGES"]; images.Value == "" || images.ValueFrom != nil {
		t.Errorf("the declared STRIMZI_KAFKA_IMAGES = %+v, want a literal entry", images)
	}
	if len(container.EnvFrom) != 1 || container.EnvFrom[0].ConfigMapRef == nil || container.EnvFrom[0].ConfigMapRef.Name != "strimzi-operator-config" {
		t.Errorf("the declared container envFrom = %+v, want the fixture's single configMap source", container.EnvFrom)
	}
	if len(pod.Volumes) != 1 || pod.Volumes[0].Name != "co-config-volume" || pod.Volumes[0].ConfigMap == nil || pod.Volumes[0].ConfigMap.Name != "strimzi-cluster-operator" {
		t.Errorf("the declared volumes = %+v, want the fixture's single configMap volume", pod.Volumes)
	}
	if len(container.VolumeMounts) != 1 || container.VolumeMounts[0].Name != "co-config-volume" || container.VolumeMounts[0].MountPath != "/opt/strimzi/custom-config/" {
		t.Errorf("the declared volume mounts = %+v, want the fixture's single co-config-volume mount", container.VolumeMounts)
	}
}

// TestValidateManifestsRefusesAFloatingReference pins the digest
// refusal across every field the validator reads: a floating
// reference in a relatedImage, the deployment image, an init
// container image, or an image-map env value fails the validation —
// including the reference whose digest was stripped entirely, the
// shape the punctuation-guessing extraction used to drop silently.
func TestValidateManifestsRefusesAFloatingReference(t *testing.T) {
	kafka := strimizipins.KafkaVersion + "=" + strimizipins.KafkaImage
	for _, tc := range []struct {
		name string
		old  string
		new  string
	}{
		{
			name: "relatedImage floats by tag",
			old:  "quay.io/strimzi/bridge@sha256:" + strings.Repeat("d", 64),
			new:  "quay.io/strimzi/bridge:latest",
		},
		{
			name: "relatedImage loses its digest",
			old:  "quay.io/strimzi/bridge@sha256:" + strings.Repeat("d", 64),
			new:  "quay.io/strimzi/bridge",
		},
		{
			name: "deployment image floats by tag",
			old:  "quay.io/strimzi/operator@sha256:" + strings.Repeat("b", 64),
			new:  "quay.io/strimzi/operator:" + strimizipins.OperatorVersion,
		},
		{
			name: "init container image floats by tag",
			old:  "quay.io/strimzi/operator@sha256:" + strings.Repeat("a", 64),
			new:  "quay.io/strimzi/operator:" + strimizipins.OperatorVersion,
		},
		{
			name: "image-map env value floats by tag",
			old:  kafka,
			new:  strimizipins.KafkaVersion + "=quay.io/strimzi/kafka:latest-kafka-" + strimizipins.KafkaVersion,
		},
		{
			name: "MM2 entry loses its digest while the Kafka pin stays valid",
			old:  "4.2.0=quay.io/strimzi/kafka@sha256:" + strings.Repeat("c", 64),
			new:  "4.2.0=quay.io/strimzi/kafka",
		},
		{
			name: "MM2 entry floats by tag while the Kafka pin stays valid",
			old:  "4.2.0=quay.io/strimzi/kafka@sha256:" + strings.Repeat("c", 64),
			new:  "4.2.0=quay.io/strimzi/kafka:4.2.0",
		},
		{
			name: "a configuration token inside an image env is refused, not skipped",
			old:  "4.2.0=quay.io/strimzi/kafka@sha256:" + strings.Repeat("c", 64),
			new:  "4.2.0=quay.io/strimzi/kafka@sha256:" + strings.Repeat("c", 64) + " later",
		},
	} {
		manifests := fixtureManifests()
		mutateCSV(manifests, tc.old, tc.new)
		if _, err := ValidateManifests(manifests); err == nil {
			t.Errorf("%s: ValidateManifests accepted a floating reference, want the refusal", tc.name)
		}
	}
}

// TestValidateManifestsRefusesAnIndirectImageEnv pins the literal
// rule for image envs: an MM2 map whose literal is replaced by a
// ConfigMap key reference — the Kafka pin and the relatedImages left
// valid, so only this rule can refuse the CSV — must fail naming the
// env, and so must an image env whose value went empty or
// whitespace-only (shapes the tokenizer reads no tokens from and
// would otherwise skip silently). The non-image valueFrom envs the
// fixture carries keep validating, which is the STRIMZI_NAMESPACE
// path the committed CSV relies on.
func TestValidateManifestsRefusesAnIndirectImageEnv(t *testing.T) {
	indirect := fixtureManifests()
	mutateCSV(indirect,
		`- name: STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES
                  value: |
                    4.2.0=quay.io/strimzi/kafka@sha256:`+strings.Repeat("c", 64),
		`- name: STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES
                  valueFrom:
                    configMapKeyRef:
                      name: strimzi-images
                      key: mirror-maker-2`)
	_, err := ValidateManifests(indirect)
	if err == nil || !strings.Contains(err.Error(), "STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES") {
		t.Errorf("ValidateManifests on an MM2 value resolved through valueFrom = %v, want the refusal naming the env", err)
	}

	empty := fixtureManifests()
	mutateCSV(empty, "4.2.0=quay.io/strimzi/kafka@sha256:"+strings.Repeat("c", 64), "")
	if _, err := ValidateManifests(empty); err == nil || !strings.Contains(err.Error(), "STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES") {
		t.Errorf("ValidateManifests on an empty image-env value = %v, want the refusal naming the env", err)
	}

	whitespace := fixtureManifests()
	mutateCSV(whitespace, "4.2.0=quay.io/strimzi/kafka@sha256:"+strings.Repeat("c", 64), "   ")
	if _, err := ValidateManifests(whitespace); err == nil || !strings.Contains(err.Error(), "STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES") {
		t.Errorf("ValidateManifests on a whitespace-only image-env value = %v, want the refusal naming the env", err)
	}
}

// mm2Block is the fixture's MM2 map as committed: a newline-separated
// block scalar carrying one pinned entry.
const mm2Block = `- name: STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES
                  value: |
                    4.2.0=quay.io/strimzi/kafka@sha256:`

// TestValidateManifestsAcceptsCommaSeparatedImageMaps pins the map
// parsing against the Strimzi operator's own: Util.parseMap tokenizes
// the STRIMZI_*_IMAGES envs on commas and whitespace alike, so the
// same entries the committed CSV separates with newlines validate
// comma-separated too — the shape a whitespace-only tokenizer read as
// one combined literal.
func TestValidateManifestsAcceptsCommaSeparatedImageMaps(t *testing.T) {
	comma := fixtureManifests()
	mutateCSV(comma, mm2Block+strings.Repeat("c", 64),
		`- name: STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES
                  value: 4.2.0=quay.io/strimzi/kafka@sha256:`+strings.Repeat("c", 64)+
			",4.2.1=quay.io/strimzi/kafka@sha256:"+strings.Repeat("f", 64))
	validated, err := ValidateManifests(comma)
	if err != nil {
		t.Fatalf("ValidateManifests on a comma-separated map: %v", err)
	}
	unique := map[string]bool{}
	for _, image := range validated.Images {
		unique[image] = true
	}
	for _, want := range []string{
		"quay.io/strimzi/kafka@sha256:" + strings.Repeat("c", 64),
		"quay.io/strimzi/kafka@sha256:" + strings.Repeat("f", 64),
	} {
		if !unique[want] {
			t.Errorf("the summary does not carry the comma-separated map's %s: %v", want, validated.Images)
		}
	}
}

// TestValidateManifestsRefusesAMapTheOperatorReadsDifferently pins the
// map envs' record-by-record validation on
// Strimzi's own delimiters, so the comma-joined value whose first
// record floats while its last carries the digest — one combined
// literal the whitespace-only tokenizer accepted — is refused, and so
// is every floating member, every reference that carries a map
// delimiter, a map of delimiters alone, and a record that is not a
// version=reference pair at all.
func TestValidateManifestsRefusesAMapTheOperatorReadsDifferently(t *testing.T) {
	pinned := "quay.io/strimzi/kafka@sha256:" + strings.Repeat("c", 64)
	for _, tc := range []struct {
		name  string
		value string
	}{
		{
			// The P1's own shape: Strimzi's map holds the example's
			// Kafka version → the floating repository, while the
			// combined literal ends in a digest.
			name:  "a floating first record hides behind a pinned last one",
			value: strimizipins.KafkaVersion + "=quay.io/strimzi/kafka,4.2.0=" + pinned,
		},
		{
			name:  "any member floats by tag",
			value: "4.2.0=" + pinned + ",4.2.1=quay.io/strimzi/kafka:latest",
		},
		{
			name:  "a member loses its digest",
			value: "4.2.0=" + pinned + ",4.2.1=quay.io/strimzi/kafka",
		},
		{
			name:  "a reference carries the map's comma delimiter",
			value: "4.2.0=quay.io/strimzi/kafka,evil@sha256:" + strings.Repeat("f", 64),
		},
		{
			name:  "a reference carries the map's equals delimiter",
			value: "4.2.0=quay.io/strimzi/kafka=evil@sha256:" + strings.Repeat("f", 64),
		},
		{
			name:  "a bare reference is not a version=reference pair",
			value: "4.2.0=" + pinned + ",quay.io/strimzi/kafka@sha256:" + strings.Repeat("f", 64),
		},
		{
			name:  "delimiters alone carry no pair",
			value: `',, ,'`,
		},
	} {
		manifests := fixtureManifests()
		mutateCSV(manifests, mm2Block+strings.Repeat("c", 64),
			`- name: STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES
                  value: `+tc.value)
		_, err := ValidateManifests(manifests)
		if err == nil || !strings.Contains(err.Error(), "STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES") {
			t.Errorf("%s: ValidateManifests = %v, want the refusal naming the env", tc.name, err)
		}
	}
}

// TestValidateManifestsRefusesAVersionPairInASingleImageEnv pins the
// single-image half of the parsing rule: the STRIMZI_DEFAULT_* envs
// and OLM's RELATED_IMAGE_* convention are read whole by the operands,
// so their values must be exactly one digest-pinned reference — map
// syntax in one of them changes the value the cluster runs verbatim
// into a string the digest rule never saw whole.
func TestValidateManifestsRefusesAVersionPairInASingleImageEnv(t *testing.T) {
	topicOperator := "quay.io/strimzi/operator@sha256:" + strings.Repeat("e", 64)
	for _, tc := range []struct {
		name  string
		value string
	}{
		{
			name:  "a version=reference pair",
			value: "4.2.0=" + topicOperator,
		},
		{
			name:  "two whitespace-joined references",
			value: topicOperator + " quay.io/strimzi/operator@sha256:" + strings.Repeat("b", 64),
		},
		{
			name:  "two comma-joined references",
			value: topicOperator + ",quay.io/strimzi/operator@sha256:" + strings.Repeat("b", 64),
		},
	} {
		manifests := fixtureManifests()
		mutateCSV(manifests, topicOperator, tc.value)
		_, err := ValidateManifests(manifests)
		if err == nil || !strings.Contains(err.Error(), "STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE") {
			t.Errorf("%s: ValidateManifests = %v, want the refusal naming the env", tc.name, err)
		}
	}
}

// TestValidateManifestsRefusesDriftedPins pins the coherence
// refusals: a CSV with no identity, one whose version disagrees with
// the pins package, one that owns no CRDs, one that carries no images
// at all, one whose Kafka image the pin table does not record, and
// one whose map has no entry for the pinned Kafka version.
func TestValidateManifestsRefusesDriftedPins(t *testing.T) {
	if _, err := ValidateManifests(fixtureManifests()); err != nil {
		t.Fatalf("ValidateManifests refused the fixture: %v", err)
	}

	noName := fixtureManifests()
	mutateCSV(noName, "  name: strimzi-cluster-operator.v"+strimizipins.OperatorVersion, `  name: ""`)
	if _, err := ValidateManifests(noName); err == nil {
		t.Error("ValidateManifests accepted a CSV with no metadata.name")
	}

	drifted := fixtureManifests()
	mutateCSV(drifted, "version: "+strimizipins.OperatorVersion, "version: 0.0.0")
	if _, err := ValidateManifests(drifted); err == nil {
		t.Error("ValidateManifests accepted a version the pins package does not record")
	}

	noCRDs := fixtureManifests()
	mutateCSV(noCRDs, `  customresourcedefinitions:
    owned:
    - name: kafkas.kafka.strimzi.io
      group: kafka.strimzi.io
      kind: Kafka
      version: v1beta2
`, "")
	if _, err := ValidateManifests(noCRDs); err == nil {
		t.Error("ValidateManifests accepted a CSV that owns no CustomResourceDefinitions")
	}

	imageDrift := fixtureManifests()
	mutateCSV(imageDrift, strimizipins.KafkaImage, "quay.io/strimzi/kafka@sha256:"+strings.Repeat("f", 64))
	if _, err := ValidateManifests(imageDrift); err == nil {
		t.Error("ValidateManifests accepted a Kafka image the pins package does not record")
	}

	versionMissing := fixtureManifests()
	mutateCSV(versionMissing, strimizipins.KafkaVersion+"="+strimizipins.KafkaImage, "0.0.0="+strimizipins.KafkaImage)
	if _, err := ValidateManifests(versionMissing); err == nil {
		t.Error("ValidateManifests accepted a map with no entry for the pinned Kafka version")
	}

	noImages := fixtureManifests()
	mutateCSV(noImages, fixtureCSV(), `apiVersion: operators.coreos.com/v1alpha1
kind: ClusterServiceVersion
metadata:
  name: strimzi-cluster-operator.v`+strimizipins.OperatorVersion+`
spec:
  version: `+strimizipins.OperatorVersion+`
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
`)
	if _, err := ValidateManifests(noImages); err == nil {
		t.Error("ValidateManifests accepted a CSV with no image references at all")
	}
}

// TestValidateManifestsRefusesAShapelessSet pins the manifest-set
// rules: no CSV at all, and two CSVs, are both refusals.
func TestValidateManifestsRefusesAShapelessSet(t *testing.T) {
	crdsOnly := fixtureManifests()
	delete(crdsOnly, "strimzi-cluster-operator.clusterserviceversion.yaml")
	if _, err := ValidateManifests(crdsOnly); err == nil {
		t.Error("ValidateManifests accepted a manifest set with no ClusterServiceVersion")
	}

	two := fixtureManifests()
	two["second.clusterserviceversion.yaml"] = []byte(fixtureCSV())
	if _, err := ValidateManifests(two); err == nil {
		t.Error("ValidateManifests accepted a manifest set with two ClusterServiceVersions")
	}

	if _, err := ValidateManifests(map[string][]byte{"broken.yaml": []byte("\t{not yaml")}); err == nil {
		t.Error("ValidateManifests accepted a manifest set whose YAML does not parse")
	}
}

// TestValidateManifestsAcceptsTheCommittedCatalog proves the
// committed content and the pin table are in sync through the whole
// shared validator — the same call the regeneration tool makes on the
// bundle it fetched.
func TestValidateManifestsAcceptsTheCommittedCatalog(t *testing.T) {
	names, _, err := committedManifests()
	if err != nil {
		t.Fatalf("committedManifests: %v", err)
	}
	if len(names) < 10 {
		t.Fatalf("committed manifests = %d files, want the full bundle", len(names))
	}
	raw := make(map[string][]byte, len(names))
	for _, name := range names {
		content, err := catalogManifests.ReadFile(name)
		if err != nil {
			t.Fatalf("reading the committed manifest %s: %v", name, err)
		}
		raw[name] = content
	}
	validated, err := ValidateManifests(raw)
	if err != nil {
		t.Fatalf("ValidateManifests on the committed catalog: %v", err)
	}
	if validated.Version != strimizipins.OperatorVersion {
		t.Fatalf("the committed CSV is version %s, the pin records %s", validated.Version, strimizipins.OperatorVersion)
	}
	if len(validated.Images) < 10 {
		t.Errorf("the committed CSV carries %d image references, want at least the 10 the multi-arch verification covers", len(validated.Images))
	}
}

// TestCatalogAssembly pins the assembled catalog's shape: three
// documents, the package and channel consistent with the CSV, the
// bundle entry free of any image reference, one inline object per
// committed manifest, and every related image digest-pinned.
func TestCatalogAssembly(t *testing.T) {
	assembled, err := Assemble()
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	docs := decodeJSONDocuments(t, assembled.Stream)
	if len(docs) != 3 {
		t.Fatalf("the catalog renders %d documents, want 3 (package, channel, bundle)", len(docs))
	}
	pkg, channel, bundle := docs[0], docs[1], docs[2]

	if pkg["schema"] != "olm.package" || pkg["name"] != Package || pkg["defaultChannel"] != DefaultChannel {
		t.Errorf("package document = %v, want %s on channel %s", pkg, Package, DefaultChannel)
	}
	if channel["schema"] != "olm.channel" || channel["package"] != Package || channel["name"] != DefaultChannel {
		t.Errorf("channel document = %v, want the %s channel of %s", channel, DefaultChannel, Package)
	}
	entries, _ := channel["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("channel entries = %v, want exactly one (the bundle)", entries)
	}
	entry, _ := entries[0].(map[string]any)

	if bundle["schema"] != "olm.bundle" || bundle["package"] != Package {
		t.Errorf("bundle document = %v, want the %s bundle", bundle, Package)
	}
	if _, carries := bundle["image"]; carries {
		t.Error("the bundle entry carries an image reference — the committed catalog's manifests are inline and nothing should be pulled for the resolution")
	}
	if entry["name"] != bundle["name"] {
		t.Errorf("the channel entry names %v but the bundle is %v — a Subscription resolving the channel head would find nothing", entry["name"], bundle["name"])
	}

	names, _, err := committedManifests()
	if err != nil {
		t.Fatalf("committedManifests: %v", err)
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
		if !digestRefPattern.MatchString(image) {
			t.Errorf("relatedImage %v is not digest-pinned", r)
		}
	}
}

// TestCatalogIsDeterministic pins the assembly's determinism: the same
// committed manifests render to the same bytes, and the same bytes
// derive the same content identity — the binding gate compares that
// identity across runs, so a digest that moved while the bytes stood
// still would strand every converged cluster.
func TestCatalogIsDeterministic(t *testing.T) {
	first, err := Assemble()
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	second, err := Assemble()
	if err != nil {
		t.Fatalf("Assemble (again): %v", err)
	}
	if first.Stream != second.Stream {
		t.Error("Assemble is not deterministic: the same manifests rendered to different bytes")
	}
	if first.StreamSHA256 != second.StreamSHA256 {
		t.Error("Assemble derived different identities from the same bytes")
	}
	digest := sha256.Sum256([]byte(first.Stream))
	if first.StreamSHA256 != hex.EncodeToString(digest[:]) {
		t.Errorf("the assembled identity %q is not the SHA-256 of the assembled stream", first.StreamSHA256)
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
	assembled, err := Assemble()
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if err := catalogFitsItsConfigMap(assembled.Stream); err != nil {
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
