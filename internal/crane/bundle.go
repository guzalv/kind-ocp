package crane

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// manifestNamePattern matches the file names a committed catalog can
// carry: the assemblies embed catalog/manifests/*.yaml exactly, so a
// subdirectory, a path escape, or a non-YAML file would be silently
// dropped by the consumer — the writer refuses those names.
var manifestNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*\.yaml$`)

// PullAndExportBundle reads one image's /manifests files in two steps,
// so every blob byte is digest-verified before anything is parsed:
// `crane pull` writes a local archive first (its writer copies each
// compressed layer through EOF, which is exactly when crane checks the
// blob digest), and `crane export - -` then unpacks that archive
// without contacting a registry again. Reading the export straight
// from the registry instead (`crane export --platform`) would stop at
// the tar end marker inside each layer — before the checksum check —
// so the exported bytes would be trusted without verification.
func PullAndExportBundle(ctx context.Context, crane Runner, image string) (map[string][]byte, error) {
	dir, err := os.MkdirTemp("", "crane-bundle-")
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

// WriteSummary counts what WriteManifests wrote: how many manifest
// files, covering how many bytes.
type WriteSummary struct {
	Files int
	Bytes int
}

// WriteManifests writes the manifest set to dir and removes stale
// .yaml files the new set no longer carries. Every output name is
// validated before anything is written, created, or removed, so a bad
// input leaves the working tree alone.
func WriteManifests(dir string, manifests map[string][]byte) (WriteSummary, error) {
	names := make([]string, 0, len(manifests))
	for name := range manifests {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !manifestNamePattern.MatchString(name) {
			return WriteSummary{}, fmt.Errorf("%q is not a flat .yaml file name: the committed catalog embeds catalog/manifests/*.yaml exactly, and a subdirectory, a path escape, or a non-YAML file would be silently dropped by the assembly", name)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return WriteSummary{}, fmt.Errorf("creating %s: %w", dir, err)
	}
	var summary WriteSummary
	for _, name := range names {
		path := filepath.Join(dir, name)
		// A file whose content would not change is not written, so
		// regenerating in-sync pins is a no-op for the working tree.
		if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, manifests[name]) {
			summary.Files++
			summary.Bytes += len(manifests[name])
			continue
		}
		if err := os.WriteFile(path, manifests[name], 0o644); err != nil {
			return summary, fmt.Errorf("writing %s: %w", path, err)
		}
		summary.Files++
		summary.Bytes += len(manifests[name])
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
