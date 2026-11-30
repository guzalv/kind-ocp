package main

import (
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/guzalv/kind-ocp/examples/strimzi/strimizipins"
)

// The example's catalog is committed content, not a registry artifact:
// the pinned OperatorHub community-operators bundle's /manifests
// content, every image reference it carries already an immutable
// digest (tools/pin-strimzi-catalog regenerates and re-verifies it).
// The bundle entry the assembly emits embeds the manifests inline and
// carries no image reference at all, so OLM resolves the Subscription
// against exactly the bytes committed here.
//
//go:embed catalog/manifests/*.yaml
var catalogManifests embed.FS

// The names of the catalog's published package and channel — the
// pinned bundle's own annotations, so the Subscription cannot drift
// from the catalog.
const (
	catalogPackageName = "strimzi-kafka-operator"
	catalogChannel     = "strimzi-1.x"
)

// catalogDigestPattern matches an exact digest-pinned image reference,
// the only shape the assembled catalog's CSV may carry.
var catalogDigestPattern = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// catalogCSV is the parsed shape of the committed bundle's
// ClusterServiceVersion — the fields the assembly reads.
type catalogCSV struct {
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Version                   string                   `yaml:"version"`
		RelatedImages             []catalogCSVRelatedImage `yaml:"relatedImages"`
		CustomResourceDefinitions struct {
			Owned []catalogCSVOwnedCRD `yaml:"owned"`
		} `yaml:"customresourcedefinitions"`
		Install struct {
			Spec struct {
				Deployments []catalogCSVDeployment `yaml:"deployments"`
			} `yaml:"spec"`
		} `yaml:"install"`
	} `yaml:"spec"`
}

// catalogCSVDeployment is one install-strategy deployment.
type catalogCSVDeployment struct {
	Spec struct {
		Template struct {
			Spec struct {
				Containers []catalogCSVContainer `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

// catalogCSVContainer is one container of a deployment's pod template.
type catalogCSVContainer struct {
	Image string             `yaml:"image"`
	Env   []catalogCSVEnvVar `yaml:"env"`
}

// catalogCSVEnvVar is one env entry of the CSV's install deployment;
// the Strimzi image maps (STRIMZI_*_IMAGES) and the OLM
// RELATED_IMAGE_* entries carry image references in their values.
type catalogCSVEnvVar struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

// catalogCSVOwnedCRD is one CustomResourceDefinition the CSV owns.
type catalogCSVOwnedCRD struct {
	Group   string `yaml:"group"`
	Kind    string `yaml:"kind"`
	Version string `yaml:"version"`
}

// catalogCSVRelatedImage is one named image reference the CSV carries.
type catalogCSVRelatedImage struct {
	Name  string `json:"name" yaml:"name"`
	Image string `json:"image" yaml:"image"`
}

// catalogEnvImagePattern matches the env names whose values carry
// image references: OLM's RELATED_IMAGE_* convention and the Strimzi
// operator's own STRIMZI_*IMAGE / STRIMZI_*IMAGES maps. The values of
// every other env are configuration, never image references.
var catalogEnvImagePattern = regexp.MustCompile(`^(RELATED_IMAGE_.+|STRIMZI_[A-Z0-9_]*IMAGES?)$`)

// imageRefsFromEnvValue extracts the image references one
// image-carrying env value holds. The Strimzi maps are one
// `version=reference` pair per line; the single-image entries are one
// bare reference. Every extracted token must be an exact digest
// reference — a floating one is returned too, so the caller's
// validation can refuse it.
func imageRefsFromEnvValue(value string) []string {
	var refs []string
	for _, line := range strings.Fields(value) {
		if _, version, found := strings.Cut(line, "="); found {
			line = version
		}
		if strings.Contains(line, "/") && strings.Contains(line, ":") {
			refs = append(refs, line)
		}
	}
	return refs
}

// deploymentImages collects every image reference the CSV's install
// deployment carries: the container images plus the references inside
// the image-carrying env values.
func (c catalogCSV) deploymentImages() []string {
	var images []string
	for _, d := range c.Spec.Install.Spec.Deployments {
		for _, container := range d.Spec.Template.Spec.Containers {
			images = append(images, container.Image)
			for _, env := range container.Env {
				if catalogEnvImagePattern.MatchString(env.Name) {
					images = append(images, imageRefsFromEnvValue(env.Value)...)
				}
			}
		}
	}
	return images
}

// renderCatalog assembles the committed manifests into the
// file-based-catalog stream the serving pod exposes. The bundle entry
// embeds every manifest inline and carries no image: inline objects
// are what OLM installs, so nothing is pulled for the resolution. The
// output is deterministic, the CSV's version must equal the pins
// package's OperatorVersion, and every image reference the CSV carries
// must be an exact digest reference — a regenerated manifest set that
// ships a floating reference fails the example at assembly, before
// anything is applied to a cluster.
func renderCatalog() (string, error) {
	names, err := catalogManifestFiles()
	if err != nil {
		return "", err
	}
	csv, objects, err := decodeCatalogManifests(names)
	if err != nil {
		return "", err
	}

	// The properties OLM's resolver reads: package identity, one GVK
	// per owned API, one inline object per manifest file.
	properties := []catalogProperty{
		{Type: "olm.package", Value: map[string]any{
			"packageName": catalogPackageName,
			"version":     csv.Spec.Version,
		}},
	}
	for _, owned := range csv.Spec.CustomResourceDefinitions.Owned {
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
		properties = append(properties, catalogProperty{
			Type:  "olm.bundle.object",
			Value: map[string]any{"data": base64.StdEncoding.EncodeToString(objects[name])},
		})
	}

	catalog := []catalogDocument{
		{
			Schema:         "olm.package",
			Name:           catalogPackageName,
			DefaultChannel: catalogChannel,
		},
		{
			Schema:  "olm.channel",
			Name:    catalogChannel,
			Package: catalogPackageName,
			// One entry, no replaces: the entry is the channel's head
			// by construction, and a fresh resolution installs it.
			Entries: []catalogChannelEntry{{Name: csv.Metadata.Name}},
		},
		{
			Schema:        "olm.bundle",
			Name:          csv.Metadata.Name,
			Package:       catalogPackageName,
			Properties:    properties,
			RelatedImages: csv.Spec.RelatedImages,
		},
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	for _, doc := range catalog {
		if err := enc.Encode(doc); err != nil {
			return "", fmt.Errorf("encoding the catalog's %s document: %w", doc.Schema, err)
		}
	}
	stream := b.String()
	// The delivery bound is part of the assembly, not only the tests:
	// a stream that cannot ride its ConfigMap fails here, before
	// anything is applied to a cluster.
	if err := catalogFitsItsConfigMap(stream); err != nil {
		return "", err
	}
	return stream, nil
}

// catalogManifestFiles returns the committed manifest file names in a
// stable order.
func catalogManifestFiles() ([]string, error) {
	entries, err := catalogManifests.ReadDir("catalog/manifests")
	if err != nil {
		return nil, fmt.Errorf("listing the committed catalog manifests: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		names = append(names, "catalog/manifests/"+entry.Name())
	}
	if len(names) == 0 {
		return nil, errors.New("the committed catalog carries no manifests")
	}
	sort.Strings(names)
	return names, nil
}

// decodeCatalogManifests reads every committed manifest as YAML,
// converts it to canonical JSON (the encoding the catalog embeds), and
// parses the bundle's single ClusterServiceVersion.
func decodeCatalogManifests(names []string) (csv catalogCSV, objects map[string][]byte, err error) {
	objects = make(map[string][]byte, len(names))
	var csvRaw []byte
	for _, name := range names {
		raw, err := catalogManifests.ReadFile(name)
		if err != nil {
			return csv, nil, fmt.Errorf("reading the committed manifest %s: %w", name, err)
		}
		var doc catalogCSVHeader
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return csv, nil, fmt.Errorf("parsing the committed manifest %s: %w", name, err)
		}
		if doc.Kind == "ClusterServiceVersion" {
			if csvRaw != nil {
				return csv, nil, errors.New("the committed catalog carries more than one ClusterServiceVersion")
			}
			csvRaw = raw
		}
		var value any
		if err := yaml.Unmarshal(raw, &value); err != nil {
			return csv, nil, fmt.Errorf("parsing the committed manifest %s: %w", name, err)
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return csv, nil, fmt.Errorf("encoding the committed manifest %s as JSON: %w", name, err)
		}
		objects[name] = encoded
	}
	if csvRaw == nil {
		return csv, nil, errors.New("the committed catalog carries no ClusterServiceVersion")
	}
	if err := yaml.Unmarshal(csvRaw, &csv); err != nil {
		return csv, nil, fmt.Errorf("parsing the committed ClusterServiceVersion: %w", err)
	}
	if err := validateDecodedCSV(csv); err != nil {
		return csv, nil, err
	}
	return csv, objects, nil
}

// catalogCSVHeader is the kind-bearing header every manifest is
// scanned with to find the CSV.
type catalogCSVHeader struct {
	Kind string `yaml:"kind"`
}

// validateDecodedCSV refuses a parsed CSV the assembly cannot serve:
// one without identity or version, one whose version disagrees with
// the pins package (the committed content and the pin table must move
// together), one that owns no CustomResourceDefinitions (OLM's
// resolver needs the provided APIs), or one whose image references
// are not all exact digest references — the assembly-time half of the
// catalog's determinism contract.
func validateDecodedCSV(csv catalogCSV) error {
	if csv.Metadata.Name == "" || csv.Spec.Version == "" {
		return errors.New("the committed ClusterServiceVersion carries no metadata.name or no spec.version")
	}
	if csv.Spec.Version != strimizipins.OperatorVersion {
		return fmt.Errorf("the committed ClusterServiceVersion is version %s, but the pins package records %s — regenerate the catalog (make pin-strimzi-catalog) or fix the pin", csv.Spec.Version, strimizipins.OperatorVersion)
	}
	if len(csv.Spec.CustomResourceDefinitions.Owned) == 0 {
		return errors.New("the committed ClusterServiceVersion owns no CustomResourceDefinitions")
	}
	return validateCatalogImages(csv)
}

// validateCatalogImages refuses a CSV whose image references are not
// all exact digest references: the assembly-time half of the catalog's
// determinism contract. The relatedImages, the deployment's container
// images, and the image-carrying env values (the Strimzi image maps)
// are all covered — the env maps are what the operator actually
// deploys brokers and MirrorMaker 2 from.
func validateCatalogImages(csv catalogCSV) error {
	var images []string
	for _, ri := range csv.Spec.RelatedImages {
		images = append(images, ri.Image)
	}
	images = append(images, csv.deploymentImages()...)
	if len(images) == 0 {
		return errors.New("the committed ClusterServiceVersion carries no image references at all — the shape the assembly validates has changed")
	}
	for _, image := range images {
		if !catalogDigestPattern.MatchString(image) {
			return fmt.Errorf("the committed ClusterServiceVersion carries the non-digest image reference %q — regenerate the catalog with a complete pin table (make pin-strimzi-catalog)", image)
		}
	}
	return nil
}

// catalogPieceBytes is the delivery bound for the assembled catalog:
// the stream rides one ConfigMap (subPath-mounted as the single served
// file, the CO proof's shape), and a ConfigMap object may not exceed
// 1 MiB. The catalog measures ~605 KB against the pinned bundle
// (2026-11-30), so the bound carries real headroom; the size test
// fails a bump that approaches the cap, so the delivery design is
// revisited at the moment it matters, not mid-run (see PLAN §10).
const catalogConfigMapLimit = 1024 * 1024

// catalogSizeHeadroom is how far from the ConfigMap limit the size
// test demands the assembled catalog stay: a bump that lands within
// this margin of the cap must redesign the delivery (split pieces),
// not discover the API server's refusal on a cluster.
const catalogSizeHeadroom = 64 * 1024

// catalogFitsItsConfigMap reports whether the assembled stream stays
// inside one ConfigMap with the demanded headroom.
func catalogFitsItsConfigMap(catalog string) error {
	if len(catalog) >= catalogConfigMapLimit {
		return fmt.Errorf("the assembled catalog is %d bytes, at or beyond a ConfigMap's %d-byte limit — split the delivery (see PLAN §10)", len(catalog), catalogConfigMapLimit)
	}
	if len(catalog) >= catalogConfigMapLimit-catalogSizeHeadroom {
		return fmt.Errorf("the assembled catalog is %d bytes, within %d bytes of a ConfigMap's %d-byte limit — leave headroom or split the delivery", len(catalog), catalogSizeHeadroom, catalogConfigMapLimit)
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
	Properties    []catalogProperty        `json:"properties,omitempty"`
	RelatedImages []catalogCSVRelatedImage `json:"relatedImages,omitempty"`
}
