// Package catalog holds the Strimzi example's committed OLM catalog:
// the pinned OperatorHub community-operators bundle's /manifests
// content, embedded here as committed files, the one CSV validator
// the example's assembly and the regeneration tool
// (tools/pin-strimzi-catalog) share, and the assembly that renders
// the manifests into the file-based-catalog stream the example's
// catalog server exposes.
//
// The bundle entry the assembly emits embeds the manifests inline and
// carries no image reference at all, so OLM resolves the Subscription
// against exactly the bytes committed here. Every image reference the
// CSV carries must already be an immutable digest — the validator
// refuses a floating one before anything is applied to a cluster, and
// the regeneration tool refuses it before anything is written.
package catalog

import (
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/guzalv/kind-ocp/examples/strimzi/strimizipins"
)

//go:embed manifests/*.yaml
var catalogManifests embed.FS

// The names of the catalog's published package and channel — the
// pinned bundle's own annotations, so the Subscription cannot drift
// from the catalog. Exported because the example's OLM install names
// them in its CatalogSource and Subscription; the assembly and the
// install read the same constants.
const (
	Package        = "strimzi-kafka-operator"
	DefaultChannel = "strimzi-1.x"
)

// digestRefPattern matches an exact digest-pinned image reference, the
// only shape a validated CSV may carry. The repository portion refuses
// the image maps' delimiters — comma and equals — alongside whitespace:
// the Strimzi operator splits its image maps on those bytes, so a
// reference carrying one is not the reference the cluster runs, and
// both are illegal in a repository name anyway.
var digestRefPattern = regexp.MustCompile(`^[^,@=\s]+@sha256:[0-9a-f]{64}$`)

// envImagePattern matches the env names whose values carry image
// references: OLM's RELATED_IMAGE_* convention and the Strimzi
// operator's own STRIMZI_*IMAGE / STRIMZI_*IMAGES maps, plus the one
// image-carrying Strimzi env whose name ends in neither (the pinned
// CSV's STRIMZI_DEFAULT_MAVEN_BUILDER). The values of every other env
// are configuration, never image references.
var envImagePattern = regexp.MustCompile(`^(RELATED_IMAGE_.+|STRIMZI_[A-Z0-9_]*IMAGES?|STRIMZI_DEFAULT_MAVEN_BUILDER)$`)

// isImageMapEnv reports whether an env name is one of the Strimzi
// operator's image maps: the STRIMZI_*_IMAGES envs the operator's
// Util.parseMap reads as version=reference pairs. Every other
// recognized image env (STRIMZI_DEFAULT_*, OLM's RELATED_IMAGE_*) is
// read whole by whoever consumes it.
func isImageMapEnv(name string) bool {
	return strings.HasPrefix(name, "STRIMZI_") && strings.HasSuffix(name, "IMAGES")
}

// splitStrimziImageMap splits an image-map env value exactly the way
// the Strimzi operator's Util.parseMap does: on commas and whitespace
// (space, tab, newline, carriage return), consecutive delimiters
// collapsing into one. The records this returns are the operands
// Strimzi itself reads, so validating per record validates what runs.
func splitStrimziImageMap(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
}

// csv is the parsed shape of a Strimzi bundle's
// ClusterServiceVersion — the fields the validator and the assembly
// read.
type csv struct {
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Version                   string         `yaml:"version"`
		RelatedImages             []RelatedImage `yaml:"relatedImages"`
		CustomResourceDefinitions struct {
			Owned []CRD `yaml:"owned"`
		} `yaml:"customresourcedefinitions"`
		Install struct {
			Spec struct {
				Deployments []csvDeployment `yaml:"deployments"`
			} `yaml:"spec"`
		} `yaml:"install"`
	} `yaml:"spec"`
}

// csvDeployment is one install-strategy deployment.
type csvDeployment struct {
	Name string `yaml:"name"`
	Spec struct {
		Template struct {
			Spec struct {
				Containers     []csvContainer `yaml:"containers"`
				InitContainers []csvContainer `yaml:"initContainers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

// csvContainer is one container (or init container) of a deployment's
// pod template.
type csvContainer struct {
	Name  string   `yaml:"name"`
	Image string   `yaml:"image"`
	Env   []EnvVar `yaml:"env"`
}

// EnvVar is one env entry of a CSV install deployment's container: a
// name, a literal value, and — for an indirect value — the raw
// valueFrom object exactly as the CSV declares it. Two readers share
// it: the validator (a recognized image env must hold its references
// as a literal, so any valueFrom there is a refusal no matter which
// source it names — the committed CSV's STRIMZI_NAMESPACE reads
// olm.targetNamespaces through a fieldRef) and the install's rollout
// proof, which compares the live operator Deployment's env against the
// declaration so an injected Subscription config cannot pass as the
// CSV's deployment (the olm package's wait).
type EnvVar struct {
	Name      string         `yaml:"name"`
	Value     string         `yaml:"value"`
	ValueFrom map[string]any `yaml:"valueFrom"`
}

// CRD is one CustomResourceDefinition the CSV owns.
type CRD struct {
	Group   string `yaml:"group"`
	Kind    string `yaml:"kind"`
	Version string `yaml:"version"`
}

// RelatedImage is one named image reference the CSV carries.
type RelatedImage struct {
	Name  string `json:"name" yaml:"name"`
	Image string `json:"image" yaml:"image"`
}

// Validated is a manifest set's single ClusterServiceVersion after
// validation: the identity and image references the regeneration tool
// verifies multi-arch, the owned APIs and related images the
// catalog assembly renders, and the install-strategy deployments OLM
// creates — the names the example's rollout wait polls and the
// declared container env its env proof compares against the live
// operator Deployment. Every image reference it carries is an exact
// digest reference.
type Validated struct {
	Name          string
	Version       string
	Images        []string
	Deployments   []DeploymentSpec
	OwnedCRDs     []CRD
	RelatedImages []RelatedImage
}

// DeploymentSpec is one install-strategy deployment the CSV declares:
// the name OLM creates it under, and the pod-template containers whose
// env the install's rollout proof compares against the live operator
// Deployment. OLM renders the deployment from this declaration, so an
// env difference on the live object is an injected override — the olm
// package's wait names OLM's one fixed env addition.
type DeploymentSpec struct {
	Name string
	// Containers and InitContainers are the deployment's pod-template
	// containers in declaration order, keyed by name for the env
	// comparison.
	Containers     []ContainerEnv
	InitContainers []ContainerEnv
}

// ContainerEnv is the env one container (or init container) of a CSV
// install deployment declares.
type ContainerEnv struct {
	Name string
	Env  []EnvVar
}

// ValidateManifests finds a manifest set's single
// ClusterServiceVersion, parses it, and validates it against the pins
// package: one without identity or version, one whose version
// disagrees with the pins package (the committed content and the pin
// table must move together), one that owns no CustomResourceDefinitions
// (OLM's resolver needs the provided APIs), one whose Kafka image map
// does not carry the pins package's Kafka pair, one whose image
// references are not all exact digest references — a floating
// reference anywhere the validator reads (relatedImages, deployment
// and init-container images, the image-carrying env values) fails
// here — or one whose image-carrying envs do not hold their values
// as nonempty literals the way their consumers read them: the
// STRIMZI_*_IMAGES maps as Strimzi's own parseMap would split them
// (commas and whitespace delimiting version=reference pairs), and
// every single-image env as one whole reference. The example's
// assembly and the regeneration tool call the same function, so the
// committed catalog, the tool's output, and the pin table cannot
// drift apart.
func ValidateManifests(manifests map[string][]byte) (*Validated, error) {
	var csvName string
	for name, content := range manifests {
		var doc struct {
			Kind string `yaml:"kind"`
		}
		if err := yaml.Unmarshal(content, &doc); err != nil {
			return nil, fmt.Errorf("parsing %s as YAML: %w", name, err)
		}
		if doc.Kind == "ClusterServiceVersion" {
			if csvName != "" {
				return nil, fmt.Errorf("the manifest set carries two ClusterServiceVersions: %s and %s", csvName, name)
			}
			csvName = name
		}
	}
	if csvName == "" {
		return nil, errors.New("the manifest set carries no ClusterServiceVersion")
	}
	var parsed csv
	if err := yaml.Unmarshal(manifests[csvName], &parsed); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", csvName, err)
	}
	if parsed.Metadata.Name == "" || parsed.Spec.Version == "" {
		return nil, fmt.Errorf("%s carries no metadata.name or no spec.version", csvName)
	}
	if parsed.Spec.Version != strimizipins.OperatorVersion {
		return nil, fmt.Errorf("%s is version %s, but the pins package records %s — the pin table and the bundle must move together (make pin-strimzi-catalog regenerates the committed manifests)", csvName, parsed.Spec.Version, strimizipins.OperatorVersion)
	}
	if len(parsed.Spec.CustomResourceDefinitions.Owned) == 0 {
		return nil, fmt.Errorf("%s owns no CustomResourceDefinitions — OLM's resolver needs the provided APIs", csvName)
	}

	images, kafkaImages, err := deploymentImages(parsed)
	if err != nil {
		return nil, err
	}
	images = append(images, relatedImageRefs(parsed)...)
	if len(images) == 0 {
		return nil, fmt.Errorf("%s carries no image references at all — the shape the validator reads has changed", csvName)
	}
	for _, image := range images {
		if !digestRefPattern.MatchString(image) {
			return nil, fmt.Errorf("%s carries the non-digest image reference %q — every image the CSV names must be an immutable digest (make pin-strimzi-catalog regenerates the committed manifests from a complete pin table)", csvName, image)
		}
	}
	pinnedKafka, ok := kafkaImages[strimizipins.KafkaVersion]
	if !ok {
		return nil, fmt.Errorf("%s carries no STRIMZI_KAFKA_IMAGES entry for Kafka %s — move the Kafka version pin with the bundle", csvName, strimizipins.KafkaVersion)
	}
	if pinnedKafka != strimizipins.KafkaImage {
		return nil, fmt.Errorf("%s maps Kafka %s to %s, but the pins package records %s — move the Kafka image pin with the bundle", csvName, strimizipins.KafkaVersion, pinnedKafka, strimizipins.KafkaImage)
	}

	deployments := make([]DeploymentSpec, 0, len(parsed.Spec.Install.Spec.Deployments))
	for _, d := range parsed.Spec.Install.Spec.Deployments {
		deployments = append(deployments, DeploymentSpec{
			Name:           d.Name,
			Containers:     containerEnvs(d.Spec.Template.Spec.Containers),
			InitContainers: containerEnvs(d.Spec.Template.Spec.InitContainers),
		})
	}

	return &Validated{
		Name:          parsed.Metadata.Name,
		Version:       parsed.Spec.Version,
		Images:        images,
		Deployments:   deployments,
		OwnedCRDs:     parsed.Spec.CustomResourceDefinitions.Owned,
		RelatedImages: parsed.Spec.RelatedImages,
	}, nil
}

// containerEnvs carries one deployment's declared container group into
// the validated deployment spec.
func containerEnvs(containers []csvContainer) []ContainerEnv {
	out := make([]ContainerEnv, 0, len(containers))
	for _, c := range containers {
		out = append(out, ContainerEnv{Name: c.Name, Env: c.Env})
	}
	return out
}

// deploymentImages collects every image reference the CSV's install
// deployments carry — the images of the containers and the init
// containers, and the references inside the image-carrying env values
// — the STRIMZI_KAFKA_IMAGES version map among them. A recognized
// image env must hold its references as a nonempty literal: a value
// resolved indirectly through valueFrom, or an empty value, changes
// what the cluster runs without any pin vouching for it. Map envs are
// then split on the Strimzi operator's own delimiters and every record
// validated independently; single-image envs are validated as whole
// references, never cut at `=` — the operands read those values whole,
// so map syntax in one of them runs a reference the digest rule never
// saw.
func deploymentImages(parsed csv) (images []string, kafkaImages map[string]string, err error) {
	kafkaImages = map[string]string{}
	for _, d := range parsed.Spec.Install.Spec.Deployments {
		pod := d.Spec.Template.Spec
		for _, group := range [][]csvContainer{pod.Containers, pod.InitContainers} {
			for _, container := range group {
				images = append(images, container.Image)
				for _, env := range container.Env {
					if !envImagePattern.MatchString(env.Name) {
						continue
					}
					if env.ValueFrom != nil {
						return nil, nil, fmt.Errorf("the %s env of the CSV's deployment resolves its value through valueFrom — an image-carrying env must hold its references as a literal, where the digest rule can read them", env.Name)
					}
					if strings.TrimSpace(env.Value) == "" {
						return nil, nil, fmt.Errorf("the %s env of the CSV's deployment carries an empty value — an image-carrying env must hold at least one image reference", env.Name)
					}
					if isImageMapEnv(env.Name) {
						records := splitStrimziImageMap(env.Value)
						if len(records) == 0 {
							return nil, nil, fmt.Errorf("the %s env of the CSV's deployment carries no version=reference pair", env.Name)
						}
						for _, record := range records {
							version, ref, found := strings.Cut(record, "=")
							if !found || version == "" || ref == "" {
								return nil, nil, fmt.Errorf("the %s env of the CSV's deployment carries %q, not a version=reference pair", env.Name, record)
							}
							if !digestRefPattern.MatchString(ref) {
								return nil, nil, fmt.Errorf("the %s env of the CSV's deployment maps %s to %q, not an exact digest-pinned image reference", env.Name, version, ref)
							}
							if env.Name == "STRIMZI_KAFKA_IMAGES" {
								kafkaImages[version] = ref
							}
							images = append(images, ref)
						}
						continue
					}
					if strings.Contains(env.Value, "=") {
						return nil, nil, fmt.Errorf("the %s env of the CSV's deployment carries %q, a version=reference pair — a single-image env must hold one whole image reference", env.Name, env.Value)
					}
					if !digestRefPattern.MatchString(env.Value) {
						return nil, nil, fmt.Errorf("the %s env of the CSV's deployment carries %q, not an exact digest-pinned image reference", env.Name, env.Value)
					}
					images = append(images, env.Value)
				}
			}
		}
	}
	return images, kafkaImages, nil
}

func relatedImageRefs(parsed csv) []string {
	var refs []string
	for _, ri := range parsed.Spec.RelatedImages {
		refs = append(refs, ri.Image)
	}
	return refs
}

// Assembled is the committed catalog after one assembly: the
// file-based-catalog stream the example's catalog server delivers,
// the stream's SHA-256 — the content identity the delivery binds
// into the catalog server pod's immutable spec and the install's
// binding gate compares against a reused server — and the validated
// CSV the same assembly validated: the identity the install's
// resolution wait requires and the Deployment names its rollout wait
// polls. One assembly carries all of them, so the delivery and the
// waits cannot drift apart.
type Assembled struct {
	Stream       string
	StreamSHA256 string
	CSV          Validated
}

// Assemble assembles the committed catalog once. The bundle entry
// embeds every manifest inline and carries no image: inline objects
// are what OLM installs, so nothing is pulled for the resolution. The
// output is deterministic, and the shared validator has already bound
// the CSV's version and image references to the pins package — a
// regenerated manifest set that ships a floating reference fails
// here, before anything is applied to a cluster. The returned
// identity (the stream's SHA-256) is derived from the same bytes, so
// a cluster's delivery can be bound to exactly what this run
// assembled.
func Assemble() (*Assembled, error) {
	names, raw, err := committedManifests()
	if err != nil {
		return nil, err
	}
	validated, err := ValidateManifests(raw)
	if err != nil {
		return nil, err
	}

	// The properties OLM's resolver reads: package identity, one GVK
	// per owned API, one inline object per manifest file — each
	// manifest encoded as canonical JSON, the encoding the catalog
	// embeds.
	properties := []catalogProperty{
		{Type: "olm.package", Value: map[string]any{
			"packageName": Package,
			"version":     validated.Version,
		}},
	}
	for _, owned := range validated.OwnedCRDs {
		properties = append(properties, catalogProperty{
			Type: "olm.gvk",
			Value: map[string]any{
				"group":   owned.Group,
				"kind":    owned.Kind,
				"version": owned.Version,
			},
		})
	}
	for _, name := range names {
		var value any
		if err := yaml.Unmarshal(raw[name], &value); err != nil {
			return nil, fmt.Errorf("parsing the committed manifest %s: %w", name, err)
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("encoding the committed manifest %s as JSON: %w", name, err)
		}
		properties = append(properties, catalogProperty{
			Type:  "olm.bundle.object",
			Value: map[string]any{"data": base64.StdEncoding.EncodeToString(encoded)},
		})
	}

	catalog := []catalogDocument{
		{
			Schema:         "olm.package",
			Name:           Package,
			DefaultChannel: DefaultChannel,
		},
		{
			Schema:  "olm.channel",
			Name:    DefaultChannel,
			Package: Package,
			// One entry, no replaces: the entry is the channel's head
			// by construction, and a fresh resolution installs it.
			Entries: []catalogChannelEntry{{Name: validated.Name}},
		},
		{
			Schema:        "olm.bundle",
			Name:          validated.Name,
			Package:       Package,
			Properties:    properties,
			RelatedImages: validated.RelatedImages,
		},
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	for _, doc := range catalog {
		if err := enc.Encode(doc); err != nil {
			return nil, fmt.Errorf("encoding the catalog's %s document: %w", doc.Schema, err)
		}
	}
	stream := b.String()
	// The delivery bound is part of the assembly, not only the tests:
	// a stream that cannot ride its ConfigMap fails here, before
	// anything is applied to a cluster.
	if err := catalogFitsItsConfigMap(stream); err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(stream))
	return &Assembled{Stream: stream, StreamSHA256: hex.EncodeToString(digest[:]), CSV: *validated}, nil
}

// committedManifests reads every committed manifest file and its
// bytes, keyed by file name in a stable order.
func committedManifests() (names []string, raw map[string][]byte, err error) {
	entries, err := catalogManifests.ReadDir("manifests")
	if err != nil {
		return nil, nil, fmt.Errorf("listing the committed catalog manifests: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		names = append(names, "manifests/"+entry.Name())
	}
	if len(names) == 0 {
		return nil, nil, errors.New("the committed catalog carries no manifests")
	}
	sort.Strings(names)
	raw = make(map[string][]byte, len(names))
	for _, name := range names {
		content, err := catalogManifests.ReadFile(name)
		if err != nil {
			return nil, nil, fmt.Errorf("reading the committed manifest %s: %w", name, err)
		}
		raw[name] = content
	}
	return names, raw, nil
}

// catalogConfigMapLimit is the delivery bound for the assembled
// catalog: the stream rides one ConfigMap (subPath-mounted as the
// single served file, the CO proof's shape), and a ConfigMap object
// may not exceed 1 MiB. The catalog measures ~605 KB against the
// pinned bundle (2026-11-30), so the bound carries real headroom; the
// size test fails a bump that approaches the cap, so the delivery
// design is revisited at the moment it matters, not mid-run (see
// PLAN §10).
const catalogConfigMapLimit = 1024 * 1024

// catalogSizeHeadroom is how far from the ConfigMap limit the size
// test demands the assembled catalog stay: a bump that lands within
// this margin of the cap must redesign the delivery, not discover
// the API server's refusal on a cluster.
const catalogSizeHeadroom = 64 * 1024

// catalogFitsItsConfigMap reports whether the assembled stream stays
// inside one ConfigMap with the demanded headroom.
func catalogFitsItsConfigMap(catalog string) error {
	if len(catalog) >= catalogConfigMapLimit {
		return fmt.Errorf("the assembled catalog is %d bytes, at or beyond a ConfigMap's %d-byte limit — redesign the delivery (see PLAN §10)", len(catalog), catalogConfigMapLimit)
	}
	if len(catalog) >= catalogConfigMapLimit-catalogSizeHeadroom {
		return fmt.Errorf("the assembled catalog is %d bytes, within %d bytes of a ConfigMap's %d-byte limit — leave headroom or redesign the delivery", len(catalog), catalogSizeHeadroom, catalogConfigMapLimit)
	}
	return nil
}

// catalogProperty is one FBC property: a type and its JSON value.
type catalogProperty struct {
	Type  string         `json:"type"`
	Value map[string]any `json:"value"`
}

// catalogChannelEntry is one channel entry.
type catalogChannelEntry struct {
	Name string `json:"name"`
}

// catalogDocument is one FBC document; the assembled catalog is the
// three of them concatenated, the format operator tooling reads.
type catalogDocument struct {
	Schema string `json:"schema"`

	// olm.package
	Name           string `json:"name,omitempty"`
	DefaultChannel string `json:"defaultChannel,omitempty"`

	// olm.channel
	Package string                `json:"package,omitempty"`
	Entries []catalogChannelEntry `json:"entries,omitempty"`

	// olm.bundle
	Properties    []catalogProperty `json:"properties,omitempty"`
	RelatedImages []RelatedImage    `json:"relatedImages,omitempty"`
}
