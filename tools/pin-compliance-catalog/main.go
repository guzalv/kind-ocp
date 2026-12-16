// Command pin-compliance-catalog regenerates the Compliance Operator
// fitness proof's committed catalog manifests
// (internal/verify/compliance/catalog/manifests) from pinned image
// digests: the bundle image's /manifests content with every floating
// image reference rewritten to an immutable digest, so what OLM
// installs is exactly what is committed here.
//
// The registry reads go through the pinned crane (internal/crane):
// built per run into a private directory, run in an explicitly empty
// credential environment, with every trusted manifest bound to its
// pin by the tools' own hash of the exact bytes `crane manifest`
// printed. The bundle policy — the rewrite table and the
// cross-platform comparison — is this tool's own.
//
// To bump the Compliance Operator: resolve the new digests, edit the
// pins in internal/verify/compliance, run `make
// pin-compliance-catalog`, commit the regenerated manifests, and
// re-run the live proof. The tool refuses to write anything unless
// every check passes.
package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/stackrox/kind-ocp/internal/crane"
	"github.com/stackrox/kind-ocp/internal/verify/compliance"
)

// The crane pin and the bundle and image pins live in
// internal/verify/compliance, so the tool, the proof, and
// tools/check-pins read one source.
//
// runTimeout bounds one whole regeneration: the registry reads, and on
// first use the module download and build of the pinned crane.
const runTimeout = 30 * time.Minute

const outputDir = "internal/verify/compliance/catalog/manifests"

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "pin-compliance-catalog: %v\n", err)
		os.Exit(1)
	}
}

// run is one whole regeneration: it owns the pinned crane's private
// workspace for the run — created first, removed by a deferred cleanup,
// so every path out of the run removes it.
func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()

	root, err := os.MkdirTemp("", "pin-compliance-catalog-crane-")
	if err != nil {
		return fmt.Errorf("creating the pinned crane's private directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(root) }()
	ws, err := crane.NewWorkspace(root)
	if err != nil {
		return err
	}
	// Built once per run; every invocation goes through the one bound
	// runner.
	if err := crane.Build(ctx, ws, compliance.CraneModule, compliance.CraneVersion); err != nil {
		return err
	}
	runner := crane.RunnerFor(ws)

	// Every workload pin first: a pin that does not resolve, or that
	// stops carrying both platforms, fails the run before anything is
	// fetched for the bundle.
	for _, pin := range compliance.ImagePins {
		if err := crane.VerifyManifestList(ctx, runner, pin.DigestRef()); err != nil {
			return err
		}
		fmt.Printf("verified %s -> %s (linux/amd64 and linux/arm64 present)\n", pin.Floating, pin.Digest)
	}

	// The proof's catalog server image, verified through the proof's
	// own pin so the tool and the proof cannot drift apart.
	if err := crane.VerifyManifestList(ctx, runner, compliance.DefaultCatalogServerImage); err != nil {
		return err
	}
	fmt.Printf("verified the proof's catalog server %s (linux/amd64 and linux/arm64 present)\n", compliance.DefaultCatalogServerImage)

	// The bundle: proven to be a manifest list on both platforms, then
	// pulled and unpacked per platform and compared.
	manifests, err := exportBundleManifests(ctx, runner, compliance.BundleImage)
	if err != nil {
		return err
	}
	fmt.Printf("verified %s carries %d identical manifest files on linux/amd64 and linux/arm64\n", compliance.BundleImage, len(manifests))

	rewritten, err := rewriteManifests(manifests, compliance.ImagePins)
	if err != nil {
		return err
	}
	csv, err := validateCSV(rewritten)
	if err != nil {
		return err
	}
	fmt.Printf("validated the CSV %s (version %s): every image reference carries a digest\n", csv.Name, csv.Version)

	// The effective workload references — what the rewritten CSV
	// carries, not what the pin table says — verified the same way: a
	// reference the CSV pins outside the rewrite table must fail here,
	// not on a single-platform host at proof time.
	for _, ref := range crane.Dedupe(csv.Images) {
		if err := crane.VerifyManifestList(ctx, runner, ref); err != nil {
			return err
		}
	}
	fmt.Printf("verified all %d image references the CSV carries are manifest lists on linux/amd64 and linux/arm64\n", len(crane.Dedupe(csv.Images)))

	written, err := crane.WriteManifests(outputDir, rewritten)
	if err != nil {
		return err
	}
	fmt.Printf("wrote %d manifest files (%d bytes) to %s\n", written.Files, written.Bytes, outputDir)
	fmt.Println("commit the result together with the pin bump; re-run the live proof on the default single cluster")
	return nil
}

// exportBundleManifests returns the bundle image's /manifests files,
// read separately for both required platforms and returned only when
// the two carry byte-identical content: the committed catalog is
// platform-independent by construction. Each platform's image is
// pulled by the concrete child digest the verified index names for it
// — never through crane's --platform resolution, which fetches the
// child through the index entry's media type instead of the
// response's own and so skips the schema-1 rejection a direct pull
// applies.
func exportBundleManifests(ctx context.Context, runner crane.Runner, image string) (map[string][]byte, error) {
	index, err := crane.FetchVerifiedIndex(ctx, runner, image)
	if err != nil {
		return nil, err
	}
	// Every child is selected from the verified index before any blob
	// is fetched: what will be pulled is decided by the pinned bytes
	// alone, never by a response that arrives mid-read.
	children := make([]string, len(crane.Platforms))
	for i, platform := range crane.Platforms {
		child, err := crane.ConcreteImageChild(index, image, platform[0], platform[1])
		if err != nil {
			return nil, err
		}
		children[i] = child
	}
	perPlatform := map[string]map[string][]byte{}
	for i, platform := range crane.Platforms {
		name := platform[0] + "/" + platform[1]
		files, err := crane.PullAndExportBundle(ctx, runner, children[i])
		if err != nil {
			return nil, fmt.Errorf("the bundle's %s image: %w", name, err)
		}
		perPlatform[name] = files
	}
	first := crane.Platforms[0]
	reference := perPlatform[first[0]+"/"+first[1]]
	for _, platform := range crane.Platforms[1:] {
		other := perPlatform[platform[0]+"/"+platform[1]]
		if err := compareManifestSets(reference, other, first, platform); err != nil {
			return nil, err
		}
	}
	if len(reference) == 0 {
		return nil, fmt.Errorf("%s carries no files under /manifests", image)
	}
	return reference, nil
}

// compareManifestSets refuses two platform reads of the same bundle
// whose file sets or contents differ, naming the file.
func compareManifestSets(a, b map[string][]byte, aPlatform, bPlatform [2]string) error {
	aName := aPlatform[0] + "/" + aPlatform[1]
	bName := bPlatform[0] + "/" + bPlatform[1]
	for name := range a {
		if _, ok := b[name]; !ok {
			return fmt.Errorf("the bundle's /manifests differs across platforms: %s has %q, %s does not", aName, name, bName)
		}
	}
	for name := range b {
		if _, ok := a[name]; !ok {
			return fmt.Errorf("the bundle's /manifests differs across platforms: %s has %q, %s does not", bName, name, aName)
		}
	}
	for name, content := range a {
		if !bytes.Equal(content, b[name]) {
			return fmt.Errorf("the bundle's /manifests differs across platforms: %q is not byte-identical between %s and %s", name, aName, bName)
		}
	}
	return nil
}

type csvSummary struct {
	Name    string
	Version string
	Images  []string // every image reference the CSV carries, digest-checked
}

// validateCSV finds the bundle's single ClusterServiceVersion and
// checks that every image reference it carries is an exact digest
// reference — the rewrite must have left nothing floating.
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
		return nil, fmt.Errorf("the bundle carries no ClusterServiceVersion")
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
	summary := &csvSummary{Name: csv.Metadata.Name, Version: csv.Spec.Version}
	for _, ri := range csv.Spec.RelatedImages {
		summary.Images = append(summary.Images, ri.Image)
	}
	for _, d := range csv.Spec.Install.Spec.Deployments {
		for _, c := range d.Spec.Template.Spec.Containers {
			summary.Images = append(summary.Images, c.Image)
			for _, env := range c.Env {
				if strings.HasPrefix(env.Name, "RELATED_IMAGE_") {
					summary.Images = append(summary.Images, env.Value)
				}
			}
		}
	}
	if len(summary.Images) == 0 {
		return nil, fmt.Errorf("%s carries no image references at all — the shape this tool validates has changed", csvName)
	}
	for _, image := range summary.Images {
		if _, digest, found := strings.Cut(image, "@"); !found || !digestPattern.MatchString(digest) {
			return nil, fmt.Errorf("%s still carries the non-digest image reference %q (was a pin missed from the rewrite table?)", csvName, image)
		}
	}
	return summary, nil
}

// rewriteManifests applies every pin to every manifest file, and
// refuses the result when any file still mentions a floating :master
// or :latest reference.
func rewriteManifests(manifests map[string][]byte, pins []compliance.ImagePin) (map[string][]byte, error) {
	rewritten := make(map[string][]byte, len(manifests))
	for name, content := range manifests {
		out := content
		for _, pin := range pins {
			out = bytes.ReplaceAll(out, []byte(pin.Floating), []byte(pin.DigestRef()))
		}
		rewritten[name] = out
	}
	names := make([]string, 0, len(rewritten))
	for name := range rewritten {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, line := range strings.Split(string(rewritten[name]), "\n") {
			trimmed := strings.TrimSpace(line)
			for _, field := range []string{"image:", "value:", "must-gather-image:"} {
				if value, found := strings.CutPrefix(trimmed, field); found {
					value = strings.TrimSpace(value)
					if strings.HasSuffix(value, ":master") || strings.HasSuffix(value, ":latest") {
						return nil, fmt.Errorf("%s still carries the floating reference %q after the rewrite (was a pin missed from the rewrite table?)", name, value)
					}
				}
			}
		}
	}
	return rewritten, nil
}
