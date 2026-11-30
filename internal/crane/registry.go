package crane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Platforms is the platform set every image that runs on a cluster is
// verified against: kind-ocp runs on amd64 and arm64 developer
// machines and CI runners, and a manifest list missing either platform
// would make a proof work on one and fail on the other.
var Platforms = [][2]string{{"linux", "amd64"}, {"linux", "arm64"}}

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var digestRefPattern = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// indexMediaTypes are the media types a verified manifest list must
// carry: an OCI image index or a Docker manifest list. Anything else —
// a concrete image manifest, a schema-1 shape, a JSON document that
// merely mentions platforms — is not a manifest list. Both shapes are
// what the real registries serve (quay.io publishes both; measured
// 2026-11-30), so requiring the field costs nothing real and refuses
// the forged.
var indexMediaTypes = map[string]bool{
	"application/vnd.oci.image.index.v1+json":                   true,
	"application/vnd.docker.distribution.manifest.list.v2+json": true,
}

// imageManifestMediaTypes are the concrete image-manifest media types
// the read path is willing to pull: an OCI image manifest or a Docker
// v2 image manifest. A nested index is not a concrete image, and the
// schema-1 shapes are the compatibility path whose digest handling
// this package does not rely on.
var imageManifestMediaTypes = map[string]bool{
	"application/vnd.oci.image.manifest.v1+json":           true,
	"application/vnd.docker.distribution.manifest.v2+json": true,
}

// VerifyManifestList asks the pinned crane for one reference's
// manifest, hashes the exact bytes it printed against the requested
// digest, and refuses anything that is not a manifest list carrying
// every platform the proofs run on. The tools never resolve a tag.
func VerifyManifestList(ctx context.Context, crane Runner, ref string) error {
	_, err := FetchVerifiedIndex(ctx, crane, ref)
	return err
}

// FetchVerifiedIndex reads one reference's index and returns it only
// when the exact bytes `crane manifest` printed hash to the digest the
// reference carries — the tools' own hash, not crane's. The pinned
// crane's fetcher substitutes the registry's Docker-Content-Digest
// header for its own computation when a response is a signed schema-1
// manifest, and `crane manifest` prints those bytes without a
// media-type check, so a lying registry can hand crane bytes that do
// not hash to the requested digest at all. Nothing downstream runs
// before this hash has bound the bytes to the pin.
func FetchVerifiedIndex(ctx context.Context, crane Runner, ref string) (Index, error) {
	manifest, err := fetchVerifiedManifest(ctx, crane, ref)
	if err != nil {
		return Index{}, err
	}
	return parseManifestList(manifest, ref)
}

// VerifyImageManifest reads one reference's manifest and refuses it
// unless the exact bytes `crane manifest` printed hash to the digest
// the reference carries and the manifest is a concrete image manifest
// — an OCI image manifest or a Docker v2 manifest, never a manifest
// list, a nested index, or a schema-1 shape. The single-platform
// bundle feeds use this: the image is a content source, and after the
// check it is pulled by the exact pinned digest.
func VerifyImageManifest(ctx context.Context, crane Runner, ref string) error {
	manifest, err := fetchVerifiedManifest(ctx, crane, ref)
	if err != nil {
		return err
	}
	var header struct {
		MediaType string `json:"mediaType"`
	}
	if err := json.Unmarshal(manifest, &header); err != nil {
		return fmt.Errorf("decoding the manifest of %s: %w", ref, err)
	}
	if !imageManifestMediaTypes[header.MediaType] {
		return fmt.Errorf("the verified manifest of %s has the media type %q, not a concrete image manifest (application/vnd.oci.image.manifest.v1+json or application/vnd.docker.distribution.manifest.v2+json) — the feed's shape has changed", ref, header.MediaType)
	}
	return nil
}

// fetchVerifiedManifest reads one digest-pinned reference's manifest
// and returns the bytes only after the tools' own hash has bound them
// to the reference's digest. A tag is never resolved.
func fetchVerifiedManifest(ctx context.Context, crane Runner, ref string) ([]byte, error) {
	if err := requireDigestRef(ref); err != nil {
		return nil, err
	}
	manifest, err := crane(ctx, nil, "manifest", ref)
	if err != nil {
		return nil, err
	}
	if err := verifyFetchedDigest(manifest, ref); err != nil {
		return nil, err
	}
	return manifest, nil
}

func requireDigestRef(ref string) error {
	if !digestRefPattern.MatchString(ref) {
		return fmt.Errorf("%q is not an exact digest-pinned image reference — the tool never resolves a tag", ref)
	}
	return nil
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

// Index is one decoded manifest list.
type Index struct {
	SchemaVersion int     `json:"schemaVersion"`
	MediaType     string  `json:"mediaType"`
	Manifests     []Entry `json:"manifests"`
}

// Entry is one child of a manifest list. An attestation entry carries
// the unknown/unknown platform or none; entries without an exact
// platform match are not matches.
type Entry struct {
	MediaType string    `json:"mediaType"`
	Digest    string    `json:"digest"`
	Size      int64     `json:"size"`
	Platform  *Platform `json:"platform"`
}

// Platform is one child entry's target platform.
type Platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
}

// parseManifestList decodes one hash-verified manifest as a manifest
// list, and refuses everything that is not one: a media type other
// than an OCI index or a Docker manifest list, a schema version other
// than the 2 both carry, an empty descriptor list, an entry whose
// digest, size, or media type is not a well-formed image descriptor,
// or a list with no concrete image entry for either required
// platform.
func parseManifestList(manifest []byte, ref string) (Index, error) {
	var index Index
	if err := json.Unmarshal(manifest, &index); err != nil {
		return Index{}, fmt.Errorf("decoding the manifest of %s: %w", ref, err)
	}
	if !indexMediaTypes[index.MediaType] {
		return Index{}, fmt.Errorf("%s carries the media type %q, not an OCI image index or a Docker manifest list", ref, index.MediaType)
	}
	if index.SchemaVersion != 2 {
		return Index{}, fmt.Errorf("%s carries schemaVersion %d, not the 2 every OCI index and Docker manifest list declares", ref, index.SchemaVersion)
	}
	if len(index.Manifests) == 0 {
		return Index{}, fmt.Errorf("%s is not a manifest list: it carries no image descriptors", ref)
	}
	for _, entry := range index.Manifests {
		if !digestPattern.MatchString(entry.Digest) {
			return Index{}, fmt.Errorf("%s carries an image descriptor whose digest %q is not a sha256 digest", ref, entry.Digest)
		}
		// A concrete image manifest or a nested index: attestation
		// manifests arrive as concrete manifests under the
		// unknown/unknown platform, and some registries nest
		// per-platform indexes.
		if !imageManifestMediaTypes[entry.MediaType] && !indexMediaTypes[entry.MediaType] {
			return Index{}, fmt.Errorf("%s carries an image descriptor with the media type %q, not a concrete image manifest or a nested index", ref, entry.MediaType)
		}
		if entry.Size <= 0 {
			return Index{}, fmt.Errorf("%s carries an image descriptor whose size %d is not a positive byte count", ref, entry.Size)
		}
	}
	if missing := missingPlatforms(index.Manifests); len(missing) > 0 {
		return Index{}, fmt.Errorf("%s carries no concrete image entry for %s — a nested index labeled with the platform names no image itself", ref, strings.Join(missing, " or "))
	}
	return index, nil
}

// ConcreteImageChild returns the child the verified index names for
// one platform, as a digest-pinned reference in the index's own
// repository. An entry that matches the platform but carries another
// media type — a nested index, a schema-1 manifest — is not a
// candidate.
func ConcreteImageChild(index Index, ref, os, arch string) (string, error) {
	repo, _, _ := strings.Cut(ref, "@")
	for _, m := range index.Manifests {
		if m.Platform == nil || m.Platform.OS != os || m.Platform.Architecture != arch {
			continue
		}
		if !imageManifestMediaTypes[m.MediaType] || !digestPattern.MatchString(m.Digest) {
			continue
		}
		return repo + "@" + m.Digest, nil
	}
	return "", fmt.Errorf("the verified index of %s names no concrete image manifest (media type application/vnd.oci.image.manifest.v1+json or application/vnd.docker.distribution.manifest.v2+json) for %s/%s", ref, os, arch)
}

func missingPlatforms(manifests []Entry) []string {
	var missing []string
	for _, platform := range Platforms {
		os, arch := platform[0], platform[1]
		carried := false
		for _, m := range manifests {
			if m.Platform == nil || m.Platform.OS != os || m.Platform.Architecture != arch {
				continue
			}
			// Only a concrete image manifest counts as coverage: a
			// nested index labeled with the platform names no image
			// itself, so counting it would let an unverified document
			// stand in for the platform's image.
			if !imageManifestMediaTypes[m.MediaType] {
				continue
			}
			carried = true
			break
		}
		if !carried {
			missing = append(missing, os+"/"+arch)
		}
	}
	return missing
}
