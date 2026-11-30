// Command pin-strimzi-catalog regenerates the Strimzi example's
// committed catalog manifests (examples/strimzi/catalog/manifests)
// from the pinned OperatorHub community-operators bundle image: the
// bundle's /manifests content, committed verbatim — the bundle's CSV
// already pins every image by digest, so what OLM installs through
// the example's catalog is exactly what is committed here.
//
// The registry reads go through a pinned crane, built per run into a
// private directory. Every index the tool trusts is bound to its pin
// by the tool's own hash of the exact bytes `crane manifest` printed,
// because the pinned crane's fetcher substitutes the registry's
// Docker-Content-Digest header for its own computation on signed
// schema-1 responses. Blobs are read as pull-then-export so their
// digest check cannot be skipped, and no tag is ever resolved. The
// crane subprocess runs in a private, explicitly empty credential
// environment (craneChildEnv). What the tool vouches for is its own
// hashes on the content that matters, not every byte crane exchanges.
//
// The bundle image is a single-platform (linux/amd64) content source,
// never executed anywhere; what must run on clusters — every image
// the CSV carries and the example's catalog server image — is
// verified to be a manifest list carrying linux/amd64 and linux/arm64
// before anything is written, so the example runs on Apple Silicon.
//
// To bump the example's Strimzi: resolve the new bundle digest from
// the operatorhub.io catalog's strimzi-1.x channel head, edit the
// pins in examples/strimzi/strimizipins, run `make
// pin-strimzi-catalog`, commit the regenerated manifests, and re-run
// the example. The tool refuses to write anything unless every check
// passes.
package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/guzalv/kind-ocp/examples/strimzi/strimizipins"
)

// The crane pin and the bundle and image pins live in
// examples/strimzi/strimizipins, so the tool, the example, and
// tools/check-pins read one source.
//
// runTimeout bounds one whole regeneration: the registry reads, and on
// first use the module download and build of the pinned crane.
const runTimeout = 30 * time.Minute

const outputDir = "examples/strimzi/catalog/manifests"

// platforms is the platform set every image that runs on a cluster is
// verified against: kind-ocp runs on amd64 and arm64 developer
// machines and CI runners, and a manifest list missing either platform
// would make the example work on one and fail on the other.
var platforms = [][2]string{{"linux", "amd64"}, {"linux", "arm64"}}

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var digestRefPattern = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// manifestNamePattern matches the file names the committed catalog can
// carry: the assembly embeds catalog/manifests/*.yaml exactly, so a
// subdirectory, a path escape, or a non-YAML file would be silently
// dropped by the example — the writer refuses those names.
var manifestNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*\.yaml$`)

// envImagePattern matches the env names whose values carry image
// references: OLM's RELATED_IMAGE_* convention and the Strimzi
// operator's STRIMZI_*IMAGE / STRIMZI_*IMAGES maps. The values of
// every other env are configuration, never image references.
var envImagePattern = regexp.MustCompile(`^(RELATED_IMAGE_.+|STRIMZI_[A-Z0-9_]*IMAGES?)$`)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "pin-strimzi-catalog: %v\n", err)
		os.Exit(1)
	}
}

// run is one whole regeneration: it owns the pinned crane's private
// workspace for the run — created first, removed by a deferred cleanup,
// so every path out of the run removes it.
func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()

	root, err := os.MkdirTemp("", "pin-strimzi-catalog-crane-")
	if err != nil {
		return fmt.Errorf("creating the pinned crane's private directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(root) }()
	ws, err := newCraneWorkspace(root)
	if err != nil {
		return err
	}
	// Built once per run; every invocation goes through the one bound
	// runner.
	if err := buildCrane(ctx, ws); err != nil {
		return err
	}
	crane := craneRunnerFor(ws)

	// The example's catalog server image first: the one image the
	// example runs outside the CSV's own set, verified through the
	// example's pin so the tool and the example cannot drift apart.
	if err := verifyManifestList(ctx, crane, strimizipins.CatalogServerImage); err != nil {
		return err
	}
	fmt.Printf("verified the example's catalog server %s (linux/amd64 and linux/arm64 present)\n", strimizipins.CatalogServerImage)

	// The bundle: a single-platform content source, proven by the
	// tool's own hash to be the pinned manifest, then pulled by that
	// exact digest and unpacked.
	manifests, err := exportBundleManifests(ctx, crane, strimizipins.BundleImage)
	if err != nil {
		return err
	}
	fmt.Printf("verified %s carries %d manifest files\n", strimizipins.BundleImage, len(manifests))

	csv, err := validateCSV(manifests)
	if err != nil {
		return err
	}
	fmt.Printf("validated the CSV %s (version %s): every image reference carries a digest, the Kafka %s image matches the pin\n", csv.Name, csv.Version, strimizipins.KafkaVersion)

	// The effective workload references — what the CSV carries, not
	// what the pin table says — verified the same way: a reference
	// that is not a manifest list on both platforms must fail here,
	// not on a single-platform host at run time.
	for _, ref := range dedupe(csv.Images) {
		if err := verifyManifestList(ctx, crane, ref); err != nil {
			return err
		}
	}
	fmt.Printf("verified all %d image references the CSV carries are manifest lists on linux/amd64 and linux/arm64\n", len(dedupe(csv.Images)))

	written, err := writeManifests(outputDir, manifests)
	if err != nil {
		return err
	}
	fmt.Printf("wrote %d manifest files (%d bytes) to %s\n", written.files, written.bytes, outputDir)
	fmt.Println("commit the result together with the pin bump; run the example on the default two clusters")
	return nil
}

// craneRunner runs the pinned crane with the given arguments and
// returns its stdout. The read-path helpers take it as a parameter so
// the tests can supply a fake without a network.
type craneRunner func(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error)

// craneRunnerFor binds one workspace into a crane runner: every
// invocation is the built binary, executed directly — not through
// `go run` — so an expired context kills crane itself rather than a
// wrapper whose child keeps the output pipes open.
func craneRunnerFor(ws *craneWorkspace) craneRunner {
	return func(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
		cmd := newCraneCmd(ctx, ws, args...)
		cmd.Stdin = stdin
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("crane %s: %w: %s", strings.Join(args, " "), err, truncate(stderr.Bytes(), 500))
		}
		return stdout.Bytes(), nil
	}
}

func newCraneCmd(ctx context.Context, ws *craneWorkspace, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, ws.bin, args...)
	cmd.Env = craneChildEnv(os.Environ(), ws)
	return cmd
}

// craneWorkspace is the pinned crane's private per-run world: the
// built binary and the isolated credential environment every crane
// invocation runs in.
type craneWorkspace struct {
	bin          string
	dockerConfig string
	home         string
	xdgRuntime   string
}

func newCraneWorkspace(root string) (*craneWorkspace, error) {
	ws := &craneWorkspace{
		bin:          filepath.Join(root, "bin", "crane"),
		dockerConfig: filepath.Join(root, "docker-config"),
		home:         filepath.Join(root, "home"),
		xdgRuntime:   filepath.Join(root, "xdg-runtime"),
	}
	for _, dir := range []string{filepath.Join(root, "bin"), ws.dockerConfig, ws.home, ws.xdgRuntime} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("creating the crane workspace's %s: %w", dir, err)
		}
	}
	// The Docker config must exist and be valid, not merely be pointed
	// at: the pinned keychain treats an absent config as "look
	// somewhere else" (the home config, then the Podman files).
	if err := os.WriteFile(filepath.Join(ws.dockerConfig, "config.json"), []byte("{}\n"), 0o600); err != nil {
		return nil, fmt.Errorf("writing the empty Docker config: %w", err)
	}
	return ws, nil
}

// buildCrane builds the pinned crane into the workspace's private bin
// directory. The build keeps the maintainer's environment — it talks
// to the module proxy, never to the image registries.
func buildCrane(ctx context.Context, ws *craneWorkspace) error {
	cmd := exec.CommandContext(ctx, "go", "install", strimizipins.CraneModule+"@"+strimizipins.CraneVersion)
	cmd.Env = append(os.Environ(), "GOBIN="+filepath.Dir(ws.bin))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("building the pinned crane %s: %w: %s", strimizipins.CraneVersion, err, truncate(stderr.Bytes(), 500))
	}
	return nil
}

// craneEnvPassthrough is the allowlist of environment variables the
// crane subprocess inherits: what it needs to reach the registries —
// PATH, the temporary directory, proxy configuration, and CA bundle
// locations — and nothing else.
var craneEnvPassthrough = []string{
	"PATH",
	"TMPDIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
}

// craneChildEnv builds the environment the crane subprocess runs in:
// the passthrough allowlist, with every variable the pinned crane's
// credential lookup reads replaced by a private, empty counterpart.
// The keychain reads $HOME/.docker/config.json, $DOCKER_CONFIG,
// $REGISTRY_AUTH_FILE, and $XDG_RUNTIME_DIR/containers/auth.json, and
// the root command adds the Docker config's HTTPHeaders to every
// request. HOME is replaced rather than dropped because the keychain's
// home lookup falls back to querying the operating system when the
// variable is empty. A registry's auth challenge therefore cannot be
// answered with the maintainer's credentials — though crane can still
// obtain anonymous bearer tokens, so what the tool trusts is its own
// hashes on the verified manifests and layers.
func craneChildEnv(parent []string, ws *craneWorkspace) []string {
	var env []string
	for _, entry := range parent {
		name, _, _ := strings.Cut(entry, "=")
		if slices.Contains(craneEnvPassthrough, name) {
			env = append(env, entry)
		}
	}
	return append(env,
		"HOME="+ws.home,
		"DOCKER_CONFIG="+ws.dockerConfig,
		"XDG_RUNTIME_DIR="+ws.xdgRuntime,
	)
}

// verifyManifestList asks the pinned crane for one reference's
// manifest, hashes the exact bytes it printed against the requested
// digest, and refuses anything that is not a manifest list carrying
// every platform the example runs on. The tool never resolves a tag.
func verifyManifestList(ctx context.Context, crane craneRunner, ref string) error {
	if !digestRefPattern.MatchString(ref) {
		return fmt.Errorf("%q is not an exact digest-pinned image reference — the tool never resolves a tag", ref)
	}
	_, err := fetchVerifiedIndex(ctx, crane, ref)
	return err
}

// fetchVerifiedIndex reads one reference's index and returns it only
// when the exact bytes `crane manifest` printed hash to the digest the
// reference carries — the tool's own hash, not crane's. The pinned
// crane's fetcher substitutes the registry's Docker-Content-Digest
// header for its own computation when a response is a signed schema-1
// manifest, and `crane manifest` prints those bytes without a
// media-type check, so a lying registry can hand crane bytes that do
// not hash to the requested digest at all. Nothing downstream runs
// before this hash has bound the bytes to the pin.
func fetchVerifiedIndex(ctx context.Context, crane craneRunner, ref string) (imageIndex, error) {
	manifest, err := crane(ctx, nil, "manifest", ref)
	if err != nil {
		return imageIndex{}, err
	}
	if err := verifyFetchedDigest(manifest, ref); err != nil {
		return imageIndex{}, err
	}
	return parseManifestList(manifest, ref)
}

func verifyFetchedDigest(manifest []byte, ref string) error {
	_, want, _ := strings.Cut(ref, "@")
	sum := sha256.Sum256(manifest)
	got := "sha256:" + hex.EncodeToString(sum[:])
	if got != want {
		return fmt.Errorf("the manifest fetched for %s hashes to %s, not the pinned %s — the registry served bytes the pin does not vouch for", ref, got, want)
	}
	return nil
}

func parseManifestList(manifest []byte, ref string) (imageIndex, error) {
	var index imageIndex
	if err := json.Unmarshal(manifest, &index); err != nil {
		return imageIndex{}, fmt.Errorf("decoding the manifest of %s: %w", ref, err)
	}
	if len(index.Manifests) == 0 {
		return imageIndex{}, fmt.Errorf("%s is not a manifest list", ref)
	}
	if missing := missingPlatforms(index.Manifests); len(missing) > 0 {
		return imageIndex{}, fmt.Errorf("%s carries no entry for %s", ref, strings.Join(missing, " or "))
	}
	return index, nil
}

type imageIndex struct {
	MediaType string       `json:"mediaType"`
	Manifests []indexEntry `json:"manifests"`
}

// indexEntry is one child of a manifest list. An attestation entry
// carries the unknown/unknown platform or none; entries without an
// exact platform match are not matches.
type indexEntry struct {
	MediaType string         `json:"mediaType"`
	Digest    string         `json:"digest"`
	Platform  *indexPlatform `json:"platform"`
}

// imageManifestMediaTypes are the concrete image-manifest media types
// the tool is willing to pull: an OCI image manifest or a Docker v2
// image manifest. A nested index is not a concrete image, and the
// schema-1 shapes are the compatibility path whose digest handling
// this tool does not rely on.
var imageManifestMediaTypes = map[string]bool{
	"application/vnd.oci.image.manifest.v1+json":           true,
	"application/vnd.docker.distribution.manifest.v2+json": true,
}

func missingPlatforms(manifests []indexEntry) []string {
	var missing []string
	for _, platform := range platforms {
		os, arch := platform[0], platform[1]
		carried := false
		for _, m := range manifests {
			if m.Platform != nil && m.Platform.OS == os && m.Platform.Architecture == arch {
				carried = true
				break
			}
		}
		if !carried {
			missing = append(missing, os+"/"+arch)
		}
	}
	return missing
}

type indexPlatform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
}

// exportBundleManifests returns the bundle image's /manifests files.
// The OperatorHub bundle feed publishes single-platform images, so
// unlike the CO proof's bundle there is no cross-platform comparison
// to make: the manifest is hash-bound to the pin, its media type must
// be one of the concrete image-manifest types (never a nested index
// or a schema-1 shape), and the image is pulled by the exact pinned
// digest — the bundle is a content source, and its YAML manifests are
// platform-independent bytes.
func exportBundleManifests(ctx context.Context, crane craneRunner, image string) (map[string][]byte, error) {
	if !digestRefPattern.MatchString(image) {
		return nil, fmt.Errorf("%q is not an exact digest-pinned image reference — the tool never resolves a tag", image)
	}
	manifest, err := crane(ctx, nil, "manifest", image)
	if err != nil {
		return nil, err
	}
	if err := verifyFetchedDigest(manifest, image); err != nil {
		return nil, err
	}
	var header imageIndex
	if err := json.Unmarshal(manifest, &header); err != nil {
		return nil, fmt.Errorf("decoding the manifest of %s: %w", image, err)
	}
	if !imageManifestMediaTypes[header.MediaType] {
		return nil, fmt.Errorf("the verified manifest of %s has media type %q, not a concrete image manifest (application/vnd.oci.image.manifest.v1+json or application/vnd.docker.distribution.manifest.v2+json) — the OperatorHub bundle feed's shape has changed", image, header.MediaType)
	}
	files, err := pullAndExportBundle(ctx, crane, image)
	if err != nil {
		return nil, fmt.Errorf("reading the bundle image %s: %w", image, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s carries no files under /manifests", image)
	}
	return files, nil
}

// pullAndExportBundle reads the bundle image's /manifests files in
// two steps, so every blob byte is digest-verified before anything is
// parsed: `crane pull` writes a local archive first (its writer copies
// each compressed layer through EOF, which is exactly when crane
// checks the blob digest), and `crane export - -` then unpacks that
// archive without contacting a registry again. Reading the export
// straight from the registry instead (`crane export --platform`)
// would stop at the tar end marker inside each layer — before the
// checksum check — so the exported bytes would be trusted without
// verification.
func pullAndExportBundle(ctx context.Context, crane craneRunner, image string) (map[string][]byte, error) {
	dir, err := os.MkdirTemp("", "pin-strimzi-catalog-")
	if err != nil {
		return nil, fmt.Errorf("creating the pull directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	archive := filepath.Join(dir, "bundle.tar")
	if _, err := crane(ctx, nil, "pull", image, archive); err != nil {
		return nil, err
	}
	pulled, err := os.Open(archive)
	if err != nil {
		return nil, fmt.Errorf("opening the pulled archive: %w", err)
	}
	defer func() { _ = pulled.Close() }()
	exported, err := crane(ctx, pulled, "export", "-", "-")
	if err != nil {
		return nil, err
	}
	files, err := readBundleFiles(exported)
	if err != nil {
		return nil, fmt.Errorf("reading the pulled image's export: %w", err)
	}
	return files, nil
}

// readBundleFiles reads one crane export tarball and returns every
// regular file under manifests/, keyed by its path with the prefix
// stripped. The read is strict: a corrupt archive, an unreadable
// entry, two entries claiming the same name, or a missing tar end
// marker fail instead of yielding a partial file set. The end-marker
// check covers the truncations Go's own tar reader accepts; it does
// not try to tell a real marker from zero-filled entry data, which
// the digest-verified pull is what bounds.
func readBundleFiles(tarball []byte) (map[string][]byte, error) {
	files := map[string][]byte{}
	source := bytes.NewReader(tarball)
	reader := tar.NewReader(source)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			// The reader stops inside the end marker: after two zero
			// blocks in a complete archive, after one, or at a header
			// boundary when the archive is cut short. Require the full
			// two-block marker: the last 1024 bytes the reader
			// consumed must be zero.
			consumed := len(tarball) - source.Len()
			if consumed < 1024 || !allZeros(tarball[consumed-1024:]) {
				return nil, errors.New("the export's two-block tar end marker is missing — the archive is truncated or corrupt")
			}
			return files, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading the export: %w", err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			return nil, fmt.Errorf("reading %s from the export: %w", header.Name, err)
		}
		if rest, found := strings.CutPrefix(header.Name, "manifests/"); found && rest != "" {
			if _, duplicate := files[rest]; duplicate {
				return nil, fmt.Errorf("the export carries %s twice", header.Name)
			}
			files[rest] = data
		}
	}
}

func allZeros(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

type csvSummary struct {
	Name    string
	Version string
	Images  []string // every image reference the CSV carries, digest-checked
}

// validateCSV finds the bundle's single ClusterServiceVersion and
// checks that every image reference it carries is an exact digest
// reference, that its version is the one the pins package records,
// and that the Kafka image map carries the pins package's Kafka image
// for the pins package's Kafka version — the coherence check that
// keeps the example's proof pods, its brokers, and its committed
// catalog from drifting apart.
func validateCSV(manifests map[string][]byte) (*csvSummary, error) {
	var csvName string
	for name, content := range manifests {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
		}
		if err := yaml.Unmarshal(content, &doc); err != nil {
			return nil, fmt.Errorf("parsing %s as YAML: %w", name, err)
		}
		if doc.Kind == "ClusterServiceVersion" {
			if csvName != "" {
				return nil, fmt.Errorf("the bundle carries two ClusterServiceVersions: %s and %s", csvName, name)
			}
			csvName = name
		}
	}
	if csvName == "" {
		return nil, errors.New("the bundle carries no ClusterServiceVersion")
	}
	var csv struct {
		Metadata struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
		Spec struct {
			Version       string `yaml:"version"`
			RelatedImages []struct {
				Name  string `yaml:"name"`
				Image string `yaml:"image"`
			} `yaml:"relatedImages"`
			Install struct {
				Strategy string `yaml:"strategy"`
				Spec     struct {
					Deployments []struct {
						Name string `yaml:"name"`
						Spec struct {
							Template struct {
								Spec struct {
									Containers []struct {
										Name  string `yaml:"name"`
										Image string `yaml:"image"`
										Env   []struct {
											Name  string `yaml:"name"`
											Value string `yaml:"value"`
										} `yaml:"env"`
									} `yaml:"containers"`
								} `yaml:"spec"`
							} `yaml:"template"`
						} `yaml:"spec"`
					} `yaml:"deployments"`
				} `yaml:"spec"`
			} `yaml:"install"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(manifests[csvName], &csv); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", csvName, err)
	}
	if csv.Metadata.Name == "" || csv.Spec.Version == "" {
		return nil, fmt.Errorf("%s carries no metadata.name or no spec.version", csvName)
	}
	if csv.Spec.Version != strimizipins.OperatorVersion {
		return nil, fmt.Errorf("%s is version %s, but the pins package records %s — move the pin and the bundle together", csvName, csv.Spec.Version, strimizipins.OperatorVersion)
	}
	summary := &csvSummary{Name: csv.Metadata.Name, Version: csv.Spec.Version}
	kafkaImages := map[string]string{}
	for _, ri := range csv.Spec.RelatedImages {
		summary.Images = append(summary.Images, ri.Image)
	}
	for _, d := range csv.Spec.Install.Spec.Deployments {
		for _, c := range d.Spec.Template.Spec.Containers {
			summary.Images = append(summary.Images, c.Image)
			for _, env := range c.Env {
				if !envImagePattern.MatchString(env.Name) {
					continue
				}
				if env.Name == "STRIMZI_KAFKA_IMAGES" {
					for _, line := range strings.Fields(env.Value) {
						version, ref, found := strings.Cut(line, "=")
						if found {
							kafkaImages[version] = ref
						}
					}
				}
				summary.Images = append(summary.Images, imageRefsFromEnvValue(env.Value)...)
			}
		}
	}
	if len(summary.Images) == 0 {
		return nil, fmt.Errorf("%s carries no image references at all — the shape this tool validates has changed", csvName)
	}
	for _, image := range summary.Images {
		if _, digest, found := strings.Cut(image, "@"); !found || !digestPattern.MatchString(digest) {
			return nil, fmt.Errorf("%s still carries the non-digest image reference %q — the OperatorHub bundle feed's shape has changed", csvName, image)
		}
	}
	pinnedKafka, ok := kafkaImages[strimizipins.KafkaVersion]
	if !ok {
		return nil, fmt.Errorf("%s carries no STRIMZI_KAFKA_IMAGES entry for Kafka %s — move the Kafka version pin with the bundle", csvName, strimizipins.KafkaVersion)
	}
	if pinnedKafka != strimizipins.KafkaImage {
		return nil, fmt.Errorf("%s maps Kafka %s to %s, but the pins package records %s — move the Kafka image pin with the bundle", csvName, strimizipins.KafkaVersion, pinnedKafka, strimizipins.KafkaImage)
	}
	return summary, nil
}

// imageRefsFromEnvValue extracts the image references one
// image-carrying env value holds. The Strimzi maps are one
// `version=reference` pair per line; the single-image entries are one
// bare reference. A floating reference is returned too, so the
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

// dedupe returns refs without duplicates, first occurrence first.
func dedupe(refs []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out
}

// writeManifests writes the manifest set to dir and removes stale
// .yaml files the new set no longer carries. Every output name is
// validated before anything is written, created, or removed, so a bad
// input leaves the working tree alone.
type writeSummary struct {
	files int
	bytes int
}

func writeManifests(dir string, manifests map[string][]byte) (writeSummary, error) {
	names := make([]string, 0, len(manifests))
	for name := range manifests {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !manifestNamePattern.MatchString(name) {
			return writeSummary{}, fmt.Errorf("%q is not a flat .yaml file name: the committed catalog embeds catalog/manifests/*.yaml exactly, and a subdirectory, a path escape, or a non-YAML file would be silently dropped by the assembly", name)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return writeSummary{}, fmt.Errorf("creating %s: %w", dir, err)
	}
	var summary writeSummary
	for _, name := range names {
		path := filepath.Join(dir, name)
		// A file whose content would not change is not written, so
		// regenerating in-sync pins is a no-op for the working tree.
		if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, manifests[name]) {
			summary.files++
			summary.bytes += len(manifests[name])
			continue
		}
		if err := os.WriteFile(path, manifests[name], 0o644); err != nil {
			return summary, fmt.Errorf("writing %s: %w", path, err)
		}
		summary.files++
		summary.bytes += len(manifests[name])
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return summary, fmt.Errorf("reading %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".yaml" {
			continue
		}
		if _, ok := manifests[entry.Name()]; ok {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return summary, fmt.Errorf("removing the stale %s: %w", entry.Name(), err)
		}
		fmt.Printf("removed the stale %s (the pinned bundle no longer carries it)\n", entry.Name())
	}
	return summary, nil
}

func truncate(body []byte, limit int) string {
	if len(body) <= limit {
		return string(body)
	}
	return string(body[:limit]) + "…"
}
