// Command pin-strimzi-catalog regenerates the Strimzi example's
// committed catalog manifests (examples/strimzi/catalog/manifests)
// from the pinned OperatorHub community-operators bundle image: the
// bundle's /manifests content, committed verbatim — the bundle's CSV
// already pins every image by digest, so what OLM installs through
// the example's catalog is exactly what is committed here.
//
// The registry reads go through the pinned crane (internal/crane):
// built per run into a private directory, run in an explicitly empty
// credential environment, with every trusted manifest bound to its
// pin by the tools' own hash of the exact bytes `crane manifest`
// printed. The CSV validation is the one the example's assembly
// shares (examples/strimzi/catalog), so the tool's output, the
// committed content, and the pin table cannot drift apart.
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
// pin-strimzi-catalog`, commit the regenerated manifests, then
// delete and re-create the clusters and re-run the example — the
// install's binding gate refuses a cluster whose catalog server was
// staged from the previous pin's bytes (a pin bump is
// delete-and-recreate by design). The tool refuses to write anything
// unless every check passes.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/stackrox/kind-ocp/examples/strimzi/catalog"
	"github.com/stackrox/kind-ocp/examples/strimzi/strimizipins"
	"github.com/stackrox/kind-ocp/internal/crane"
)

// The crane pin and the bundle and image pins live in
// examples/strimzi/strimizipins, so the tool, the example, and
// tools/check-pins read one source.
//
// runTimeout bounds one whole regeneration: the registry reads, and on
// first use the module download and build of the pinned crane.
const runTimeout = 30 * time.Minute

const outputDir = "examples/strimzi/catalog/manifests"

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
	ws, err := crane.NewWorkspace(root)
	if err != nil {
		return err
	}
	// Built once per run; every invocation goes through the one bound
	// runner.
	if err := crane.Build(ctx, ws, strimizipins.CraneModule, strimizipins.CraneVersion); err != nil {
		return err
	}
	runner := crane.RunnerFor(ws)

	// The example's catalog server image first: the one image the
	// example runs outside the CSV's own set, verified through the
	// example's pin so the tool and the example cannot drift apart.
	if err := crane.VerifyManifestList(ctx, runner, strimizipins.CatalogServerImage); err != nil {
		return err
	}
	fmt.Printf("verified the example's catalog server %s (linux/amd64 and linux/arm64 present)\n", strimizipins.CatalogServerImage)

	// The bundle: a single-platform content source, proven by the
	// tool's own hash to be the pinned manifest, then pulled by that
	// exact digest and unpacked.
	manifests, err := exportBundleManifests(ctx, runner, strimizipins.BundleImage)
	if err != nil {
		return err
	}
	fmt.Printf("verified %s carries %d manifest files\n", strimizipins.BundleImage, len(manifests))

	// The CSV validation the example's assembly shares: version,
	// Kafka pair, and every image reference an immutable digest.
	validated, err := catalog.ValidateManifests(manifests)
	if err != nil {
		return err
	}
	fmt.Printf("validated the CSV %s (version %s): every image reference carries a digest, the Kafka %s image matches the pin\n", validated.Name, validated.Version, strimizipins.KafkaVersion)

	// The effective workload references — what the CSV carries, not
	// what the pin table says — verified the same way: a reference
	// that is not a manifest list on both platforms must fail here,
	// not on a single-platform host at run time.
	for _, ref := range crane.Dedupe(validated.Images) {
		if err := crane.VerifyManifestList(ctx, runner, ref); err != nil {
			return err
		}
	}
	fmt.Printf("verified all %d image references the CSV carries are manifest lists on linux/amd64 and linux/arm64\n", len(crane.Dedupe(validated.Images)))

	written, err := crane.WriteManifests(outputDir, manifests)
	if err != nil {
		return err
	}
	fmt.Printf("wrote %d manifest files (%d bytes) to %s\n", written.Files, written.Bytes, outputDir)
	fmt.Println("commit the result together with the pin bump; run the example on the default two clusters")
	return nil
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
