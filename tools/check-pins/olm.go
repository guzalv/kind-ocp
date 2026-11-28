package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"

	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/olm"
)

// The OLM source: the pinned release's own published artifacts, read
// the same way the olm layer reads them. GitHub release assets are
// mutable — an asset can be replaced without touching its tag — so
// the version pin alone binds nothing; the checker re-fetches the
// pinned release's two manifest assets and hashes them against the
// reviewed digest table (the same table the layer verifies every
// cluster create against), reporting a same-tag digest change per
// changed asset.
//
// A changed digest is drift only once the body proves it is the
// release's manifest at all: on a mismatch the bytes are decoded
// through the same manifest decoder the olm layer applies the assets
// with (kube.DecodeManifests — multi-document YAML or JSON, every
// document an object, at least one object), and a body that does not
// decode is an unknown result with a fixed reason. GitHub's asset CDN
// can answer 200 with an HTML maintenance page, and hashing that
// would report a same-tag digest change that is really an
// outage-shaped unknown — the same before-the-hash shape rule the
// registry read's validation enforces on its side.
//
// The configmap registry image is tracked with its release by two
// signals. The version signal is the release's go.mod at the tag: it
// names the operator-registry version the release builds against,
// which is the tag the pinned image must carry — quay.io's tag
// listings are never consulted (they answer "what is the newest tag",
// which is not the question), and a go.mod naming anything but a
// plain vX.Y.Z release tag is a shape change, never a mismatch. The
// digest signal is the same-tag rule: the pinned tag's manifest on
// the registry, read through the same registry API and Accept header
// the Cincinnati checker's payload read uses, must still hash to the
// pinned digest — and must first prove it is a manifest or manifest
// index at all, because a registry error page behind a 200 is not the
// tag's record.
//
// The newest OLM release comes from the GitHub release listing — the
// same determination the kind checker makes: the semantically newest
// stable release (drafts, prereleases, and non-release tags skipped),
// compared against the pin, so a date-ordered or maintainer-designated
// "latest" pointer can never decide the comparison. A version
// mismatch between the release's go.mod and the pinned image's tag is
// its own drift kind, distinct from a newer release: the pin being
// untied from its release says nothing about which one moved.
const (
	// olmReleasesAPI is the GitHub releases API base for OLM.
	olmReleasesAPI = "https://api.github.com/repos/operator-framework/operator-lifecycle-manager/releases"

	// olmAssetBase is the GitHub release-asset prefix the pinned
	// release's manifest assets are fetched from — the same URLs the
	// olm layer fetches (its releaseBaseURL). The download redirects
	// to GitHub's release-asset CDN with signed query values, which
	// the client's redirect policy handles (https, reviewed host, no
	// Referer, fixed-reason diagnostics).
	olmAssetBase = "https://github.com/operator-framework/operator-lifecycle-manager/releases/download"

	// olmRawBase serves the release's go.mod at the tag — the
	// configmap registry image's version signal.
	olmRawBase = "https://raw.githubusercontent.com/operator-framework/operator-lifecycle-manager"

	// olmOperatorRegistryModule is the module whose version in the
	// release's go.mod names the configmap registry image's tag.
	olmOperatorRegistryModule = "github.com/operator-framework/operator-registry"

	// olmCrdsFile and olmOlmFile are the pinned release's two
	// manifest assets — the fixed file list the olm layer fetches and
	// the reviewed digest table is keyed by.
	olmCrdsFile = "crds.yaml"
	olmOlmFile  = "olm.yaml"

	// configmapRegistryHost is the one registry the configmap
	// registry image's tag is read from. The URL builder refuses a
	// pin naming any other host structurally, so the registry read
	// can never ride the client's wider OLM allowlist to a
	// non-registry destination.
	configmapRegistryHost = "quay.io"
)

// olmReleaseFiles is the pinned release's manifest asset list, in the
// olm layer's own fetch order — the one list both the table
// validation and the fetch loop walk.
var olmReleaseFiles = []string{olmCrdsFile, olmOlmFile}

// olmHosts lists exactly the hosts the OLM check consults: GitHub's
// release-asset download endpoint and its release-asset CDN (the
// redirect target — verified against old and new releases of this
// repo and kind's, all served from release-assets.githubusercontent.com;
// a redirect to any other host is a visible unknown, never a silent
// fetch), the releases API, raw content for the release's go.mod, and
// the quay.io registry API for the configmap registry image's tag
// (manifest reads do not redirect to the blob CDN, so no *.quay.io
// entries are needed). The driver builds the checker's bounded client
// over this allowlist.
var olmHosts = []string{
	"github.com",
	"release-assets.githubusercontent.com",
	"api.github.com",
	"raw.githubusercontent.com",
	"quay.io",
}

// checkOLM runs the OLM source check over the production reviewed
// digest table. It returns an error only for broken repo-side pins —
// a DefaultVersion that is not a plain vX.Y.Z release tag, a
// malformed DefaultConfigmapRegistryImage, or a reviewed digest table
// missing one of the release's files — which fail the run before any
// request is issued; every upstream problem is an unknown result.
func checkOLM(ctx context.Context, c *boundedClient) (result, error) {
	return checkOLMAgainst(ctx, c, olm.ReviewedReleaseDigests())
}

// checkOLMAgainst is checkOLM with the reviewed-digest table as a
// parameter, so the tests compare against caller-built tables the way
// the olm package's own tests do — the production pins bind the real
// release bytes (1.2 MB of crds.yaml among them), which the unit
// suite does not embed; the production table stays fixed package data
// that no test touches.
func checkOLMAgainst(ctx context.Context, c *boundedClient, digests map[string]string) (result, error) {
	pinnedVersion, ok := releaseTagVersion(olm.DefaultVersion)
	if !ok {
		return result{}, fmt.Errorf("the pinned OLM version %q is not a plain vX.Y.Z release tag: the newest-release comparison consults releases by tag", olm.DefaultVersion)
	}
	registryName, registryTag, registryDigest, err := splitPinnedImage(olm.DefaultConfigmapRegistryImage)
	if err != nil {
		return result{}, err
	}
	manifestURL, err := registryManifestURL(registryName, registryTag)
	if err != nil {
		return result{}, err
	}

	var details []driftDetail
	// The reviewed digests are validated before any fetch: a table
	// missing one of the release's files is a broken constant, and
	// the refusal must fail the run before a request is issued —
	// the olm layer's own fetch fails the same way.
	for _, file := range olmReleaseFiles {
		if _, ok := digests[file]; !ok {
			return result{}, fmt.Errorf("the reviewed digest table records no digest for OLM %s's %s — the release layout changed, and the olm layer's own fetch fails the same way", olm.DefaultVersion, file)
		}
	}
	for _, file := range olmReleaseFiles {
		body, err := c.get(ctx, olmAssetBase+"/"+olm.DefaultVersion+"/"+file)
		if err != nil {
			return unknownResult("fetching OLM %s's %s: %v", olm.DefaultVersion, file, err), nil
		}
		if got := sha256HexOf(body); got != digests[file] {
			// The bytes are not what was reviewed. Before reading
			// that as a same-tag digest change, prove the body is
			// the release's manifest at all — decoded the same way
			// the olm layer decodes the assets it applies —
			// because the asset CDN can answer 200 with an HTML
			// maintenance page, and hashing that would report a
			// digest change that is really an unknown. The refusal
			// is a fixed reason; no body bytes are echoed into it.
			if _, err := kube.DecodeManifests(bytes.NewReader(body)); err != nil {
				return unknownResult("OLM %s's %s does not match its reviewed digest, and the response does not decode as the release's manifest — whatever the asset endpoint served is not the release's bytes, so the digest comparison is not a completed comparison", olm.DefaultVersion, file), nil
			}
			details = append(details, driftDetail{
				kind: driftSameTagDigest,
				text: fmt.Sprintf("OLM %s's %s does not match its reviewed digest: got sha256:%s, want sha256:%s — the release's bytes are not what was reviewed", olm.DefaultVersion, file, got, digests[file]),
			})
		}
	}

	newest, newestVersion, err := newestStableRelease(ctx, c, olmReleasesAPI)
	if err != nil {
		return unknownResult("the newest-OLM-release determination failed: %v", err), nil
	}
	if newerRelease(newestVersion, pinnedVersion) {
		details = append(details, driftDetail{
			kind: driftNewerRelease,
			text: fmt.Sprintf("OLM %s is the newest stable release; the pin is %s", newest, olm.DefaultVersion),
		})
	}

	gomodBody, err := c.get(ctx, olmRawBase+"/"+olm.DefaultVersion+"/go.mod")
	if err != nil {
		return unknownResult("fetching the pinned release's go.mod (the configmap registry version signal): %v", err), nil
	}
	named, err := operatorRegistryVersion(gomodBody)
	if err != nil {
		return unknownResult("%v", err), nil
	}
	if named != registryTag {
		details = append(details, driftDetail{
			kind: driftVersionMismatch,
			text: fmt.Sprintf("the pinned OLM release's go.mod names %s %s, but the pinned configmap registry image tag is %s — retie DefaultConfigmapRegistryImage to the release", olmOperatorRegistryModule, named, registryTag),
		})
	}

	manifest, err := c.getWith(ctx, manifestURL, manifestAccept)
	if err != nil {
		return unknownResult("reading the pinned configmap registry image's tag on the registry: %v", err), nil
	}
	if err := validateRegistryManifest(manifest); err != nil {
		return unknownResult("%v", err), nil
	}
	if got := sha256HexOf(manifest); got != registryDigest {
		details = append(details, driftDetail{
			kind: driftSameTagDigest,
			text: fmt.Sprintf("the pinned configmap registry tag %s now resolves to sha256:%s, not the pinned sha256:%s — the tag was re-published", registryTag, got, registryDigest),
		})
	}

	if len(details) == 0 {
		return result{
			state: stateCurrent,
			reason: fmt.Sprintf("no OLM release newer than %s exists (the listing's newest stable release is %s); the pinned release's %s and %s match their reviewed digests; its go.mod names %s %s, matching the pinned configmap registry image's tag; and the pinned tag's manifest on the registry still hashes to the pinned digest",
				olm.DefaultVersion, newest, olmCrdsFile, olmOlmFile, olmOperatorRegistryModule, named),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// operatorRegistryVersion reads the operator-registry version out of
// one OLM release's go.mod — the configmap registry image's version
// signal. Only require directives are consulted (f.Require holds
// requirements alone, so exclude and replace lines naming the module
// cannot fabricate a signal), the requirements must agree, and the
// named version must be a plain vX.Y.Z release tag — the shape the
// pinned image's tag carries, so anything else (a pre-release, a
// pseudo-version, a v2+ module path change) is a shape change the
// checker reports as an unknown result, never drift. Every refusal is
// a fixed reason; no upstream version string is echoed into one.
func operatorRegistryVersion(gomod []byte) (string, error) {
	f, err := modfile.Parse("go.mod", gomod, nil)
	if err != nil {
		return "", fmt.Errorf("the pinned release's go.mod does not parse as a go.mod file")
	}
	var versions []string
	for _, require := range f.Require {
		if require.Mod.Path == olmOperatorRegistryModule && !slices.Contains(versions, require.Mod.Version) {
			versions = append(versions, require.Mod.Version)
		}
	}
	switch len(versions) {
	case 1:
	case 0:
		return "", fmt.Errorf("the pinned release's go.mod names no %s requirement — the configmap registry version signal's shape moved", olmOperatorRegistryModule)
	default:
		return "", fmt.Errorf("the pinned release's go.mod carries conflicting %s requirements — the configmap registry version signal's shape moved", olmOperatorRegistryModule)
	}
	named := versions[0]
	if _, ok := releaseTagVersion(named); !ok {
		return "", fmt.Errorf("the pinned release's go.mod names %s at a version that is not a plain vX.Y.Z release tag — the configmap registry version signal's shape moved", olmOperatorRegistryModule)
	}
	return named, nil
}

// registryDescriptor is the descriptor subset the shape validation
// reads: the mediaType, size, and digest every OCI descriptor
// carries. Size is a pointer so its absence is detectable — a
// missing size must not read as a zero-sized descriptor.
type registryDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      *int64 `json:"size"`
}

// registryManifestShape is the subset of a registry image manifest or
// manifest index that the shape validation reads: the schema version,
// the image manifest's config and layer descriptors, and the index's
// manifest descriptors.
type registryManifestShape struct {
	SchemaVersion int                  `json:"schemaVersion"`
	Manifests     []registryDescriptor `json:"manifests"`
	Config        *registryDescriptor  `json:"config"`
	Layers        []registryDescriptor `json:"layers"`
}

// validateRegistryManifest refuses a 200 body that is not a registry
// image manifest or manifest index — the two shapes the same-tag
// digest rule is defined on. A registry can answer 200 with an error
// document or a maintenance page; hashing such a body would report a
// same-tag digest change that is really an unknown, so the shape is
// proven before the hash. Recognizable means valid descriptors: an
// image manifest carries a config and at least one layer, an index
// carries at least one manifest, and every descriptor carries a
// mediaType, a full sha256 digest, and a size that is present and
// not negative — a body whose descriptors are absent, digest-less,
// or missing their metadata is not the tag's record either. Every
// refusal is a fixed reason; no body bytes are echoed into one.
func validateRegistryManifest(body []byte) error {
	var shape registryManifestShape
	if err := json.Unmarshal(body, &shape); err != nil {
		return fmt.Errorf("the pinned tag's registry body does not parse as JSON")
	}
	if shape.SchemaVersion != 2 {
		return fmt.Errorf("the pinned tag's registry body does not carry schemaVersion 2")
	}
	switch {
	case len(shape.Manifests) > 0:
		for _, manifest := range shape.Manifests {
			if !validDescriptor(manifest) {
				return fmt.Errorf("the pinned tag's registry body is a manifest index with an invalid manifest descriptor")
			}
		}
	case shape.Config != nil:
		if !validDescriptor(*shape.Config) {
			return fmt.Errorf("the pinned tag's registry body is an image manifest with an invalid config descriptor")
		}
		if len(shape.Layers) == 0 {
			return fmt.Errorf("the pinned tag's registry body is an image manifest with no layer descriptors")
		}
		for _, layer := range shape.Layers {
			if !validDescriptor(layer) {
				return fmt.Errorf("the pinned tag's registry body is an image manifest with an invalid layer descriptor")
			}
		}
	default:
		return fmt.Errorf("the pinned tag's registry body is neither an image manifest nor a manifest index (no image config, no manifest list)")
	}
	return nil
}

// validDescriptor reports whether one descriptor carries every field
// the OCI descriptor schema requires: a mediaType, a full sha256
// digest, and a size that is present and not negative.
func validDescriptor(d registryDescriptor) bool {
	return d.MediaType != "" && validDescriptorDigest(d.Digest) && d.Size != nil && *d.Size >= 0
}

// validDescriptorDigest reports whether digest is a full sha256
// digest — the digest form the enforcing pins and every descriptor
// the checkers read carry.
func validDescriptorDigest(digest string) bool {
	hexRun, ok := strings.CutPrefix(digest, "sha256:")
	return ok && digestHex.MatchString(hexRun)
}

// registryManifestURL builds the registry API URL that reads the
// pinned configmap registry image's tag on quay.io — the one registry
// the reviewed source policy consults:
// https://quay.io/v2/<path>/manifests/<tag>. A pin naming any other
// host is a broken pin the caller fails the run on, so the registry
// read can never ride the client's wider OLM allowlist to a
// non-registry destination, and a name whose path carries empty,
// ".", or ".." segments is refused the same way.
func registryManifestURL(name, tag string) (string, error) {
	host, path, ok := strings.Cut(name, "/")
	if !ok || host != configmapRegistryHost {
		return "", fmt.Errorf("the pinned image %q is not on %s: the registry read consults quay.io only, and a pin on another registry is a source-policy change, not a bump", name, configmapRegistryHost)
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("the pinned image %q carries the path segment %q: the registry read refuses it", name, segment)
		}
	}
	return "https://" + configmapRegistryHost + "/v2/" + path + "/manifests/" + tag, nil
}

// sha256HexOf returns the hex-encoded SHA-256 of b.
func sha256HexOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
