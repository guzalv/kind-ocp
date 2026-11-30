// Package cranetest holds the registry-answer fixtures the hermetic
// tests of internal/crane and the catalog pinning tools share:
// digest-pinned references that hash to their bodies, concrete image
// manifests, proper manifest lists, and crane-export-shaped tarballs.
// Nothing here touches a network.
package cranetest

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

// DigestRefFor renders the digest-pinned reference whose manifest is
// exactly body: a registry serving body verbatim is an honest answer
// for the reference.
func DigestRefFor(body []byte) string {
	sum := sha256.Sum256(body)
	return "quay.io/org/repo@sha256:" + hex.EncodeToString(sum[:])
}

// ManifestListBody builds one proper OCI image index naming both
// required platforms with concrete image-manifest children: schema
// version 2 and positive descriptor sizes, the fields the structure
// check reads.
func ManifestListBody(amdDigest, armDigest string) []byte {
	list := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests": []any{
			map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": amdDigest, "size": 741, "platform": map[string]any{"os": "linux", "architecture": "amd64"}},
			map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": armDigest, "size": 742, "platform": map[string]any{"os": "linux", "architecture": "arm64"}},
		},
	}
	encoded, err := json.Marshal(list)
	if err != nil {
		panic(err)
	}
	return encoded
}

// SingleManifestBody builds one concrete Docker v2 image manifest.
func SingleManifestBody() []byte {
	manifest := map[string]any{
		"mediaType": "application/vnd.docker.distribution.manifest.v2+json",
		"config":    map[string]any{"mediaType": "application/vnd.docker.container.image.v1+json", "digest": "sha256:" + strings.Repeat("e", 64), "size": 7023},
		"layers":    []any{},
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		panic(err)
	}
	return encoded
}

// ExportTarball builds one crane-export-shaped tarball carrying files
// (Go's tar.Writer writes the two-block end marker on Close — the
// marker readBundleFiles requires).
func ExportTarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range names {
		WriteTarFile(t, tw, name, files[name])
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// WriteTarFile writes one regular file entry.
func WriteTarFile(t *testing.T, tw *tar.Writer, name, content string) {
	t.Helper()
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
}

// WriteTarDir writes one directory entry.
func WriteTarDir(t *testing.T, tw *tar.Writer, name string) {
	t.Helper()
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
}
