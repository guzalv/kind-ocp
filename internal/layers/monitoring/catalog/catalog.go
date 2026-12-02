// Package catalog holds the monitoring layer's committed OLM catalog:
// the pinned operatorhub.io bundle's /manifests content, embedded here
// as committed files with every floating image reference closed to an
// immutable digest (the CO proof's compare-and-rewrite pattern, the
// pin table in monitoringpins) and the operator Deployment's watch
// scoped to WatchNamespace (the regeneration tool's watch-scope
// transform), the one CSV validator the layer's assembly and the
// regeneration tool (tools/pin-monitoring-catalog) share, and the
// assembly that renders the manifests into the file-based-catalog
// stream the layer's catalog server serves.
//
// The bundle entry the assembly emits embeds the manifests inline and
// carries no image reference of its own, so OLM resolves the
// Subscription against exactly the bytes committed here — the
// monitoring.coreos.com/v1 CRDs ride the CSV the way OLM installs
// them on a real cluster, which is the whole point of the OLM path.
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

	goyaml "gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
)

//go:embed manifests/*.yaml
var catalogManifests embed.FS

// The names of the catalog's published package and channel — the
// operatorhub.io catalog's own annotations for the pinned bundle, so
// the Subscription cannot drift from the catalog. Exported because
// the layer names them in its CatalogSource and Subscription; the
// assembly and the install read the same constants.
const (
	Package        = "prometheus"
	DefaultChannel = "beta"
)

// WatchNamespace is the one namespace the committed CSV scopes the
// operator's reconciliation to. The pinned binary defaults to
// NamespaceAll (its Finalize inserts the all-namespaces wildcard when
// no allow list is given), and the CSV's clusterPermissions are bound
// cluster-wide by OLM regardless of the OperatorGroup's scope — so
// without this argument a writer of a workload-generating monitoring
// CR in any other namespace could make the operator create workloads
// there without holding any workload-creation right of its own. The
// argument is the boundary: with it, every informer the operator
// builds (the Prometheus and PrometheusAgent custom resources, the
// ServiceMonitors, PodMonitors, Probes, and PrometheusRules, the
// Secrets and ConfigMaps, the StatefulSets) is scoped to this one
// namespace, and custom resources elsewhere are invisible to it. The
// namespace is where the charts' OpenShift mode lands its monitoring
// objects, so the consumer's own inputs are inside the boundary.
const WatchNamespace = "openshift-monitoring"

// watchNamespacesArgPrefix is the operator's namespace allow-list
// argument, the form the watch scope is carried through.
const watchNamespacesArgPrefix = "--namespaces="

// WatchScopeArg is the exact argument the committed CSV's operator
// containers must carry. Exported so the regeneration tool inserts
// the same argument the validator requires — the two cannot construct
// different scopes.
const WatchScopeArg = watchNamespacesArgPrefix + WatchNamespace

// kubeletServiceArg is the first of the three arguments the committed
// CSV's operator container carries: the kubelet-endpoints
// controller's Service target, which the operator instantiates
// independent of the namespace arguments (it keeps writing its
// kube-system Service either way).
const kubeletServiceArg = "--kubelet-service=kube-system/kubelet"

// digestRefPattern matches an exact digest-pinned image reference, the
// only shape a validated CSV may carry.
var digestRefPattern = regexp.MustCompile(`^[^,@=\s]+@sha256:[0-9a-f]{64}$`)

// ReloaderArgPrefix is the operator Deployment argument that carries
// the config-reloader image — the one image-carrying argument of this
// CSV (read from the committed CSV; OLM renders args verbatim, so the
// image every Prometheus pod's reloader sidecar runs is this value),
// and the second of the three arguments the validator requires.
// Exported so the regeneration tool anchors its watch-scope splice on
// the same argument the validator requires — the anchor and the
// required shape cannot drift apart.
const ReloaderArgPrefix = "--prometheus-config-reloader="

// csv is the parsed shape of the bundle's ClusterServiceVersion — the
// fields the validator and the assembly read. The install deployments
// parse through the Kubernetes YAML utilities into the API's own
// types, the typed shape OLM renders the operator Deployment from and
// the live apiserver serves.
type csv struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Version string `json:"version"`
		Install struct {
			Spec struct {
				Deployments []DeploymentSpec `json:"deployments"`
			} `json:"spec"`
		} `json:"install"`
		CustomResourceDefinitions struct {
			Owned []CRD `json:"owned"`
		} `json:"customresourcedefinitions"`
	} `json:"spec"`
}

// CRD is one CustomResourceDefinition the CSV owns.
type CRD struct {
	Group   string `yaml:"group"`
	Kind    string `yaml:"kind"`
	Version string `yaml:"version"`
}

// DeploymentSpec is one install-strategy deployment the CSV declares:
// the name OLM creates it under, and the pod template spec in the
// Kubernetes API's own types — the runtime inputs OLM renders from
// this declaration (its one fixed env addition aside), so a difference
// on the live operator Deployment is an injected override (the
// layer's wait names it).
type DeploymentSpec struct {
	Name string `json:"name"`
	// Spec is the deployment spec exactly as the CSV declares it.
	Spec appsv1.DeploymentSpec `json:"spec"`
}

// Validated is the manifest set's single ClusterServiceVersion after
// validation: the identity the resolution wait requires, the image
// references the regeneration tool verifies multi-arch, the owned
// APIs the catalog assembly renders, and the install-strategy
// deployments OLM creates — the names the layer's rollout wait polls
// and the declared runtime inputs its proof compares against the live
// operator Deployment. Every image reference it carries is an exact
// digest reference.
type Validated struct {
	Name        string
	Version     string
	Images      []string
	Deployments []DeploymentSpec
	OwnedCRDs   []CRD
}

// ValidateManifests finds a manifest set's single
// ClusterServiceVersion, parses it, and validates it against the pins
// package: one without identity or version, one whose version
// disagrees with the pins package (the committed content and the pin
// table must move together), one that owns no
// CustomResourceDefinitions (OLM's resolver needs the provided APIs),
// one whose image references are not all exact digest references — a
// floating reference anywhere the validator reads (deployment and
// init-container images, the image-carrying argument) fails here — or
// one whose image references disagree with the rewrite table's
// digests, or one whose operator Deployment is not exactly the
// pinned bundle's process shape — no init containers, the one
// operator container, the image's own entrypoint, and the three
// pinned arguments, the shape that scopes the operator's watch to
// WatchNamespace. The layer's
// assembly and the regeneration tool call the same function, so the
// committed catalog, the tool's output, and the pin table cannot
// drift apart.
func ValidateManifests(manifests map[string][]byte) (*Validated, error) {
	var csvName string
	for name, content := range manifests {
		var doc struct {
			Kind string `yaml:"kind"`
		}
		if err := goyaml.Unmarshal(content, &doc); err != nil {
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
	if err := sigsyaml.Unmarshal(manifests[csvName], &parsed); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", csvName, err)
	}
	if parsed.Metadata.Name == "" || parsed.Spec.Version == "" {
		return nil, fmt.Errorf("%s carries no metadata.name or no spec.version", csvName)
	}
	if parsed.Spec.Version != monitoringpins.OperatorVersion {
		return nil, fmt.Errorf("%s is version %s, but the pins package records %s — the pin table and the bundle must move together (make pin-monitoring-catalog regenerates the committed manifests)", csvName, parsed.Spec.Version, monitoringpins.OperatorVersion)
	}
	if len(parsed.Spec.CustomResourceDefinitions.Owned) == 0 {
		return nil, fmt.Errorf("%s owns no CustomResourceDefinitions — OLM's resolver needs the provided APIs", csvName)
	}

	deployments := parsed.Spec.Install.Spec.Deployments
	for _, d := range deployments {
		if d.Name == "" {
			return nil, fmt.Errorf("%s declares a deployment with no name — the rollout wait would poll nothing", csvName)
		}
		if len(d.Spec.Template.Spec.Containers) == 0 {
			return nil, fmt.Errorf("%s declares the deployment %s with no containers — the rollout proof would compare no runtime inputs", csvName, d.Name)
		}
		for _, c := range d.Spec.Template.Spec.Containers {
			if c.Name == "" {
				return nil, fmt.Errorf("%s declares a nameless container of the deployment %s — the rollout proof keys containers by name", csvName, d.Name)
			}
		}
	}

	images, err := deploymentImages(parsed)
	if err != nil {
		return nil, err
	}
	if len(images) == 0 {
		return nil, fmt.Errorf("%s carries no image references at all — the shape the validator reads has changed", csvName)
	}
	if err := operatorProcessShapeIsPinned(parsed); err != nil {
		return nil, err
	}

	return &Validated{
		Name:        parsed.Metadata.Name,
		Version:     parsed.Spec.Version,
		Images:      images,
		Deployments: deployments,
		OwnedCRDs:   parsed.Spec.CustomResourceDefinitions.Owned,
	}, nil
}

// operatorProcessShapeIsPinned refuses a CSV whose operator
// Deployment is not exactly the pinned bundle's process shape: no
// init containers, the one operator container, the image's own
// entrypoint, and exactly the pinned bundle's three arguments — the
// kubelet-endpoints Service target, the config-reloader image
// argument, and the watch scope. The whole shape is the check, not
// only the scope argument's presence, because each field is a way to
// run code the argument predicate never reads: the pinned OLM v0.46.0
// renders the CSV's declared pod spec into the live Deployment
// verbatim (its one env addition aside), and an init container with
// restartPolicy Always — a native sidecar on the v1.36 clusters this
// repo serves — starts before the operator container and runs beside
// it for the pod's life without stalling the rollout, so a watch can
// ride one; a second container is a process the layer never
// reviewed; an explicit command changes the process invocation
// without changing the arguments; and the pinned operator's
// operand-specific namespace flags (--prometheus-instance-namespaces
// and its siblings, v0.70.0 cmd/operator/main.go) take precedence
// over the allow list for their operand's custom resources, so a
// namespace argument beyond the scope silently widens the watch. The
// regeneration tool inserts the scope argument
// (tools/pin-monitoring-catalog's checked splice); this check is
// what makes the splice checked — a regenerated bundle committed
// without the splice, or a hand edit touching the process shape,
// fails here at assembly time, before anything reaches a cluster.
func operatorProcessShapeIsPinned(parsed csv) error {
	for _, d := range parsed.Spec.Install.Spec.Deployments {
		pod := d.Spec.Template.Spec
		if len(pod.InitContainers) != 0 {
			return fmt.Errorf("the CSV's deployment %s declares %d init containers, want none — the pinned bundle declares none, and a restartable one (restartPolicy Always, a native sidecar on this Kubernetes) runs beside the operator without stalling the rollout, so a watch can ride it unseen by the container checks; an upstream change to revisit, not to forgive (make pin-monitoring-catalog regenerates the committed manifests)", d.Name, len(pod.InitContainers))
		}
		if len(pod.Containers) != 1 {
			return fmt.Errorf("the CSV's deployment %s declares %d containers, want exactly the one operator container the pinned bundle carries — a second process in the operator's pod is upstream content this layer has not reviewed; an upstream change to revisit, not to forgive (make pin-monitoring-catalog regenerates the committed manifests)", d.Name, len(pod.Containers))
		}
		c := pod.Containers[0]
		if len(c.Command) != 0 {
			return fmt.Errorf("the %s container of the CSV's deployment %s carries an explicit command, want the pinned image's own entrypoint — a command changes the process invocation without changing the arguments, so the argument shape would not see it; an upstream change to revisit, not to forgive (make pin-monitoring-catalog regenerates the committed manifests)", c.Name, d.Name)
		}
		if len(c.Args) != 3 ||
			c.Args[0] != kubeletServiceArg ||
			!strings.HasPrefix(c.Args[1], ReloaderArgPrefix) ||
			c.Args[2] != WatchScopeArg {
			return fmt.Errorf("the %s container of the CSV's deployment %s carries the arguments %q, want exactly the pinned bundle's three — %q, the %s image argument, and %q scoping the operator's watch to %s — the pinned operator's operand-specific namespace flags (--prometheus-instance-namespaces and its siblings) take precedence over the allow list for their operand's custom resources, so no namespace argument may ride beside the scope, and any argument beyond the pinned shape is an upstream change to revisit, not to forgive (make pin-monitoring-catalog regenerates the committed manifests with the watch-scope splice)", c.Name, d.Name, c.Args, kubeletServiceArg, ReloaderArgPrefix, WatchScopeArg, WatchNamespace)
		}
	}
	return nil
}

// deploymentImages collects every image reference the CSV's install
// deployments carry — the images of the containers and the init
// containers, and the reference inside the image-carrying argument —
// and binds each to the rewrite table's digest: the committed content
// is the pinned bundle with its floating references closed, so a
// reference that disagrees with the pin table (a regenerated bundle
// committed without the table moving, or a table edited without
// regenerating) is a refusal here, before anything reaches a cluster.
func deploymentImages(parsed csv) ([]string, error) {
	pins := map[string]string{}
	for _, pin := range monitoringpins.ImagePins {
		pins[pin.DigestRef()] = pin.Floating
	}
	var images []string
	for _, d := range parsed.Spec.Install.Spec.Deployments {
		pod := d.Spec.Template.Spec
		for _, group := range []struct {
			noun       string
			containers []corev1.Container
		}{
			{"container", pod.Containers},
			{"init container", pod.InitContainers},
		} {
			for _, c := range group.containers {
				if !digestRefPattern.MatchString(c.Image) {
					return nil, fmt.Errorf("the %s %s of the CSV's deployment %s carries %q, not an exact digest-pinned image reference (make pin-monitoring-catalog regenerates the committed manifests from a complete pin table)", group.noun, c.Name, d.Name, c.Image)
				}
				images = append(images, c.Image)
			}
		}
		for _, c := range pod.Containers {
			for _, arg := range c.Args {
				value, found := strings.CutPrefix(arg, ReloaderArgPrefix)
				if !found {
					continue
				}
				if !digestRefPattern.MatchString(value) {
					return nil, fmt.Errorf("the %s container's %s argument carries %q, not an exact digest-pinned image reference — the config-reloader every Prometheus pod runs comes from this argument", c.Name, ReloaderArgPrefix, value)
				}
				images = append(images, value)
			}
		}
	}
	// Every collected reference must be one the rewrite table records:
	// the table's floating form is what the upstream bundle ships, and
	// its digest form is what the committed content carries.
	for _, image := range images {
		if _, ok := pins[image]; !ok {
			return nil, fmt.Errorf("the CSV's deployment carries %q, which the pin table's rewrite entries do not record — the committed content and the pins must move together (make pin-monitoring-catalog regenerates the committed manifests from a complete pin table)", image)
		}
	}
	return images, nil
}

// Assembled is the committed catalog after one assembly: the
// file-based-catalog stream the layer's catalog server delivers, the
// stream's SHA-256 — the content identity the delivery binds into the
// catalog server pod's immutable spec and the layer's binding gate
// compares against a reused server — and the validated CSV the same
// assembly validated: the identity the resolution wait requires and
// the Deployment names and runtime inputs the rollout wait polls. One
// assembly carries all of them, so the delivery and the waits cannot
// drift apart.
type Assembled struct {
	Stream       string
	StreamSHA256 string
	CSV          Validated
}

// Assemble assembles the committed catalog once. The bundle entry
// embeds every manifest inline and carries no image of its own:
// inline objects are what OLM installs, so nothing is pulled for the
// resolution. The output is deterministic, and the shared validator
// has already bound the CSV's version and image references to the
// pins package — a regenerated manifest set that ships a floating
// reference fails here, before anything is applied to a cluster. The
// returned identity (the stream's SHA-256) is derived from the same
// bytes, so a cluster's delivery can be bound to exactly what this
// run assembled.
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
		if err := goyaml.Unmarshal(raw[name], &value); err != nil {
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

	// The related images the bundle entry records: the pinned bundle
	// itself and every image the validated CSV carries, all digest
	// references — the operatorhub.io catalog's own entry shape.
	relatedImages := []relatedImage{{Image: monitoringpins.BundleImage}}
	for _, image := range validated.Images {
		duplicate := false
		for _, ri := range relatedImages {
			if ri.Image == image {
				duplicate = true
				break
			}
		}
		if !duplicate {
			relatedImages = append(relatedImages, relatedImage{Image: image})
		}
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
			RelatedImages: relatedImages,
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
// may not exceed 1 MiB. The catalog measures ~780 KB against the
// pinned bundle (2026-12-02: the bundle's 12 manifests, ~26k lines of
// CRD YAML, compact to ~660 KB of canonical JSON before the base64 of
// the olm.bundle.object properties) — inside one ConfigMap with real
// headroom; the size test fails a bump that approaches the cap, so
// the delivery design is revisited at the moment it matters, not
// mid-run (see PLAN §11).
const catalogConfigMapLimit = 1024 * 1024

// catalogSizeHeadroom is how far from the ConfigMap limit the size
// test demands the assembled catalog stay: a bump that lands within
// this margin of the cap must redesign the delivery, not discover the
// API server's refusal on a cluster.
const catalogSizeHeadroom = 64 * 1024

// catalogFitsItsConfigMap reports whether the assembled stream stays
// inside one ConfigMap with the demanded headroom.
func catalogFitsItsConfigMap(catalog string) error {
	if len(catalog) >= catalogConfigMapLimit {
		return fmt.Errorf("the assembled catalog is %d bytes, at or beyond a ConfigMap's %d-byte limit — redesign the delivery (see PLAN §11)", len(catalog), catalogConfigMapLimit)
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

// relatedImage is one named image reference the bundle records.
type relatedImage struct {
	Name  string `json:"name,omitempty"`
	Image string `json:"image"`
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
	RelatedImages []relatedImage    `json:"relatedImages,omitempty"`
}
