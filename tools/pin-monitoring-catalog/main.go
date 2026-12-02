// Command pin-monitoring-catalog regenerates the monitoring layer's
// committed catalog manifests
// (internal/layers/monitoring/catalog/manifests) from the pinned
// operatorhub.io bundle image: the bundle's /manifests content with
// every floating image reference rewritten to an immutable digest
// (the rewrite table in monitoringpins) and the operator Deployment's
// watch scoped to catalog.WatchNamespace (the watch-scope transform,
// inserted as one new argument line so the rest of the file survives
// byte-for-byte), so what OLM installs through the layer's catalog is
// exactly what is committed here.
//
// The registry reads go through the pinned crane (internal/crane):
// built per run into a private directory, run in an explicitly empty
// credential environment, with every trusted manifest bound to its
// pin by the tools' own hash of the exact bytes `crane manifest`
// printed. The CSV validation is the one the layer's assembly shares
// (internal/layers/monitoring/catalog), so the tool's output, the
// committed content, and the pin table cannot drift apart.
//
// The bundle image is a single-platform (linux/amd64) content source,
// never executed anywhere; what must run on clusters — every image
// the rewritten CSV carries, the catalog server, the Prometheus
// operand, and the proof exporter's builder — is verified to be a
// manifest list carrying linux/amd64 and linux/arm64 before anything
// is written, so the layer runs on Apple Silicon. Every floating tag
// the rewrite table records is re-resolved and compared against its
// recorded digest (the same-tag rule): a tag that moved under the
// pin is a refusal, not a silent rewrite.
//
// To bump the layer's prometheus operator: resolve the new
// operatorhub.io bundle digest (the prometheus package's beta channel
// head in the operatorhub.io catalog), edit the pins in
// internal/layers/monitoring/monitoringpins, run `make
// pin-monitoring-catalog`, commit the regenerated manifests, then
// delete and re-create the clusters before running create again —
// the layer's binding gate refuses a cluster whose catalog server was
// staged from different bytes (a pin bump is delete-and-recreate by
// design). The tool refuses to write anything unless every check
// passes.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	goyaml "gopkg.in/yaml.v3"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/guzalv/kind-ocp/internal/crane"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/catalog"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
)

// The crane pin and the bundle and image pins live in
// internal/layers/monitoring/monitoringpins, so the tool, the layer,
// and tools/check-pins read one source.
//
// runTimeout bounds one whole regeneration: the registry reads, and on
// first use the module download and build of the pinned crane.
const runTimeout = 30 * time.Minute

const outputDir = "internal/layers/monitoring/catalog/manifests"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "pin-monitoring-catalog: %v\n", err)
		os.Exit(1)
	}
}

// run is one whole regeneration: it owns the pinned crane's private
// workspace for the run — created first, removed by a deferred cleanup,
// so every path out of the run removes it.
func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()

	root, err := os.MkdirTemp("", "pin-monitoring-catalog-crane-")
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
	if err := crane.Build(ctx, ws, monitoringpins.CraneModule, monitoringpins.CraneVersion); err != nil {
		return err
	}
	runner := crane.RunnerFor(ws)

	// Every rewrite pin first, both ways: the digest must still be a
	// manifest list on both platforms, and the floating tag must still
	// resolve to it — a tag that moved under the pin is a respin the
	// recorded digest no longer describes, and the bump must
	// re-resolve it, not rewrite against a moved tag.
	for _, pin := range monitoringpins.ImagePins {
		if err := crane.VerifyManifestList(ctx, runner, pin.DigestRef()); err != nil {
			return err
		}
		if err := verifyTagDigest(ctx, runner, pin); err != nil {
			return err
		}
		fmt.Printf("verified %s -> %s (linux/amd64 and linux/arm64 present, the tag resolves to the pin)\n", pin.Floating, pin.Digest)
	}

	// The images the layer runs outside the CSV's own set: the catalog
	// server, the Prometheus operand (with its tag re-resolved against
	// the recorded digest), and the proof exporter's builder.
	if err := crane.VerifyManifestList(ctx, runner, monitoringpins.CatalogServerImage); err != nil {
		return err
	}
	fmt.Printf("verified the layer's catalog server %s (linux/amd64 and linux/arm64 present)\n", monitoringpins.CatalogServerImage)
	if err := crane.VerifyManifestList(ctx, runner, monitoringpins.PrometheusImage); err != nil {
		return err
	}
	prometheusRepo, _, _ := strings.Cut(monitoringpins.PrometheusImage, "@")
	if err := verifyExactTagDigest(ctx, runner, prometheusRepo+":"+monitoringpins.PrometheusImageTag, digestOf(monitoringpins.PrometheusImage)); err != nil {
		return err
	}
	fmt.Printf("verified the layer's Prometheus operand %s (linux/amd64 and linux/arm64 present, the tag resolves to the pin)\n", monitoringpins.PrometheusImage)
	if err := crane.VerifyManifestList(ctx, runner, monitoringpins.BuilderImage); err != nil {
		return err
	}
	fmt.Printf("verified the proof exporter's builder %s (linux/amd64 and linux/arm64 present)\n", monitoringpins.BuilderImage)

	// The bundle: a single-platform content source, proven by the
	// tool's own hash to be the pinned manifest, then pulled by that
	// exact digest and unpacked.
	manifests, err := exportBundleManifests(ctx, runner, monitoringpins.BundleImage)
	if err != nil {
		return err
	}
	fmt.Printf("verified %s carries %d manifest files\n", monitoringpins.BundleImage, len(manifests))

	// The rewrite: every floating reference the pin table records,
	// closed to its digest.
	rewritten, err := rewriteManifests(manifests, monitoringpins.ImagePins)
	if err != nil {
		return err
	}

	// The watch-scope transform: the committed CSV is the bundle's
	// content with the operator's watch scoped, so a regeneration
	// must reproduce the scoping or the shared validator below
	// refuses the tool's own output.
	scoped, err := scopeOperatorWatch(rewritten)
	if err != nil {
		return err
	}

	// The CSV validation the layer's assembly shares: version, the
	// digest rule, the pin-table binding, and the watch scope.
	validated, err := catalog.ValidateManifests(scoped)
	if err != nil {
		return err
	}
	fmt.Printf("validated the CSV %s (version %s): every image reference carries a digest the pin table records, and the operator's watch is scoped to %s\n", validated.Name, validated.Version, catalog.WatchNamespace)

	// The effective workload references — what the rewritten CSV
	// carries, not what the pin table says — verified the same way: a
	// reference that is not a manifest list on both platforms must
	// fail here, not on a single-platform host at run time.
	for _, ref := range crane.Dedupe(validated.Images) {
		if err := crane.VerifyManifestList(ctx, runner, ref); err != nil {
			return err
		}
	}
	fmt.Printf("verified all %d image references the CSV carries are manifest lists on linux/amd64 and linux/arm64\n", len(crane.Dedupe(validated.Images)))

	written, err := crane.WriteManifests(outputDir, scoped)
	if err != nil {
		return err
	}
	fmt.Printf("wrote %d manifest files (%d bytes) to %s\n", written.Files, written.Bytes, outputDir)
	fmt.Println("commit the result together with the pin bump; delete and re-create the clusters, then run create with the full profile")
	return nil
}

// verifyTagDigest re-resolves one rewrite pin's floating tag and
// refuses a tag that no longer resolves to the recorded digest: a
// same-tag change is a respin, and rewriting against it would commit
// bytes the recorded pin does not describe.
func verifyTagDigest(ctx context.Context, runner crane.Runner, pin monitoringpins.ImagePin) error {
	return verifyExactTagDigest(ctx, runner, pin.Floating, pin.Digest)
}

// verifyExactTagDigest re-resolves one floating tag and requires it to
// resolve to the given digest.
func verifyExactTagDigest(ctx context.Context, runner crane.Runner, floating, digest string) error {
	body, err := runner(ctx, nil, "digest", floating)
	if err != nil {
		return fmt.Errorf("resolving the current digest of %s: %w", floating, err)
	}
	current := strings.TrimSpace(string(body))
	if current != digest {
		return fmt.Errorf("the tag %s now resolves to %s, but the pin table records %s — the tag moved under the pin (a same-version respin); re-resolve the digest, edit the pin, and re-run this tool", floating, current, digest)
	}
	return nil
}

// digestOf extracts the digest suffix of one digest-pinned reference.
func digestOf(ref string) string {
	_, digest, _ := strings.Cut(ref, "@")
	return digest
}

// exportBundleManifests returns the bundle image's /manifests files.
// The OperatorHub bundle feed publishes single-platform images, so
// unlike the CO proof's bundle there is no cross-platform comparison
// to make: the manifest is hash-bound to the pin, its media type must
// be one of the concrete image-manifest types (never a nested index
// or a schema-1 shape), and the image is pulled by the exact pinned
// digest — the bundle is a content source, and its YAML manifests are
// platform-independent bytes.
func exportBundleManifests(ctx context.Context, runner crane.Runner, image string) (map[string][]byte, error) {
	if err := crane.VerifyImageManifest(ctx, runner, image); err != nil {
		return nil, err
	}
	files, err := crane.PullAndExportBundle(ctx, runner, image)
	if err != nil {
		return nil, fmt.Errorf("reading the bundle image %s: %w", image, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s carries no files under /manifests", image)
	}
	return files, nil
}

// rewriteManifests replaces every floating reference the rewrite table
// records with its digest, wherever it appears in the bundle
// manifests. A floating reference the table does not record is left
// as it is — the shared validator refuses it, so an upstream shape
// change fails loudly instead of silently half-rewritten.
func rewriteManifests(manifests map[string][]byte, pins []monitoringpins.ImagePin) (map[string][]byte, error) {
	rewritten := make(map[string][]byte, len(manifests))
	for name, content := range manifests {
		rewritten[name] = content
		for _, pin := range pins {
			if !bytes.Contains(content, []byte(pin.Floating)) {
				continue
			}
			rewritten[name] = bytes.ReplaceAll(rewritten[name], []byte(pin.Floating), []byte(pin.DigestRef()))
		}
	}
	// Every pin must have matched somewhere: a pin whose floating
	// reference the bundle no longer carries is a pin the committed
	// content cannot reach, and keeping it would let the table and the
	// content drift apart silently.
	for _, pin := range pins {
		found := false
		for _, content := range rewritten {
			if bytes.Contains(content, []byte(pin.DigestRef())) {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("the pin table records %s, but the bundle's manifests carry no occurrence of it — the upstream shape changed; revisit the rewrite table", pin.Floating)
		}
	}
	return rewritten, nil
}

// scopedCSV is the slice of the bundle's ClusterServiceVersion the
// watch-scope transform reads: the deployments' container arguments,
// the same path the shared validator reads.
type scopedCSV struct {
	Spec struct {
		Install struct {
			Spec struct {
				Deployments []struct {
					Name string `json:"name"`
					Spec struct {
						Template struct {
							Spec struct {
								Containers []struct {
									Name string   `json:"name"`
									Args []string `json:"args"`
								} `json:"containers"`
							} `json:"spec"`
						} `json:"template"`
					} `json:"spec"`
				} `json:"deployments"`
			} `json:"spec"`
		} `json:"install"`
	} `json:"spec"`
}

// scopeOperatorWatch appends the watch-scope argument to the one
// container of every deployment the bundle's CSV declares, so the
// committed content is the bundle's manifests plus the scoping — the
// shape the shared validator requires. The splice is byte-level: the
// argument is inserted as a new sequence entry right after the
// container's last argument line, with the same indentation, so
// everything else in the file survives byte-for-byte (the committed
// content stays the bundle's own bytes, rewritten and scoped, not a
// re-serialization). The upstream bundle declares one container per
// deployment — the operator itself — and every argument the transform
// could misplace is a refusal instead: a deployment with more than one
// container (which one runs the operator is a shape question this
// transform must not guess), a container already carrying a namespace
// argument (an upstream shape change to revisit, not a value to
// overwrite), or a container with no arguments to anchor on.
func scopeOperatorWatch(manifests map[string][]byte) (map[string][]byte, error) {
	csvName := ""
	for name, content := range manifests {
		var doc struct {
			Kind string `yaml:"kind"`
		}
		if err := goyaml.Unmarshal(content, &doc); err != nil || doc.Kind != "ClusterServiceVersion" {
			continue
		}
		if csvName != "" {
			return nil, fmt.Errorf("the manifest set carries two ClusterServiceVersions: %s and %s", csvName, name)
		}
		csvName = name
	}
	if csvName == "" {
		return nil, errors.New("the manifest set carries no ClusterServiceVersion")
	}

	var parsed scopedCSV
	if err := sigsyaml.Unmarshal(manifests[csvName], &parsed); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", csvName, err)
	}
	content := manifests[csvName]
	for _, d := range parsed.Spec.Install.Spec.Deployments {
		if len(d.Spec.Template.Spec.Containers) != 1 {
			return nil, fmt.Errorf("the bundle's deployment %s declares %d containers, want exactly the one operator container — the upstream shape changed; revisit the watch-scope transform", d.Name, len(d.Spec.Template.Spec.Containers))
		}
		c := d.Spec.Template.Spec.Containers[0]
		for _, arg := range c.Args {
			if strings.HasPrefix(arg, "--namespaces=") || strings.HasPrefix(arg, "--deny-namespaces=") {
				return nil, fmt.Errorf("the %s container of the bundle's deployment %s already carries the namespace argument %q — the upstream shape changed; revisit the watch-scope transform", c.Name, d.Name, arg)
			}
		}
		if len(c.Args) == 0 {
			return nil, fmt.Errorf("the %s container of the bundle's deployment %s declares no arguments — the watch-scope transform has no anchor to insert beside; revisit it", c.Name, d.Name)
		}
		// The anchor is the container's last argument's line: the
		// transform inserts the scope as the sequence's next entry,
		// at the anchor's own indentation. An argument line that is
		// not unique in the file is a shape the splice must not
		// guess at.
		anchor := "- " + c.Args[len(c.Args)-1]
		at := -1
		indent := ""
		for i, line := range bytes.Split(content, []byte("\n")) {
			if string(bytes.TrimSpace(line)) != anchor {
				continue
			}
			if at >= 0 {
				return nil, fmt.Errorf("the argument line %q appears more than once in %s — the watch-scope transform must not guess which to insert beside; revisit it", anchor, csvName)
			}
			at = i
			indent = string(line[:len(line)-len(bytes.TrimLeft(line, " \t"))])
		}
		if at < 0 {
			return nil, fmt.Errorf("the argument line %q does not appear as its own line in %s — the watch-scope transform must anchor on the bundle's own block style; revisit it", anchor, csvName)
		}
		lines := bytes.Split(content, []byte("\n"))
		scoped := make([][]byte, 0, len(lines)+1)
		scoped = append(scoped, lines[:at+1]...)
		scoped = append(scoped, []byte(indent+"- "+catalog.WatchScopeArg))
		scoped = append(scoped, lines[at+1:]...)
		content = bytes.Join(scoped, []byte("\n"))
	}
	out := make(map[string][]byte, len(manifests))
	for name, body := range manifests {
		out[name] = body
	}
	out[csvName] = content
	return out, nil
}
