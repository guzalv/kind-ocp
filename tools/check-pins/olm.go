package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"

	"github.com/stackrox/kind-ocp/internal/digestcheck"
	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/layers/olm"
)

// The OLM source: the pinned release's own published artifacts, read
// the same way the olm layer reads them. GitHub release assets are
// mutable — an asset can be replaced without touching its tag — so the
// version pin alone binds nothing; the checker re-fetches the release's
// two manifest assets and hashes them against the reviewed digest table
// (the same table the layer verifies every cluster create against). A
// changed digest is drift only once the body decodes through the same
// manifest decoder the olm layer applies: GitHub's asset CDN can answer
// 200 with an HTML maintenance page, and hashing that would report a
// same-tag digest change that is really an outage-shaped unknown.
//
// The configmap registry image is tracked with its release by two
// signals. Version: the release's go.mod at the tag names the
// operator-registry version, which is the tag the pinned image must
// carry — quay.io's tag listings are never consulted ("what is the
// newest tag" is not the question), and a go.mod naming anything but a
// plain vX.Y.Z tag is a shape change, never a mismatch. Digest: the
// pinned tag's manifest must still hash to the pinned digest, and must
// first prove it is a manifest at all (a registry error page behind a
// 200 is not the tag's record). A version mismatch between go.mod and
// the image tag is its own drift kind, distinct from a newer release:
// it says nothing about which one moved. The newest-release
// determination is the kind checker's listing walk, never a
// maintainer-designated "latest" pointer.
const (
	olmReleasesAPI = "https://api.github.com/repos/operator-framework/operator-lifecycle-manager/releases"

	// The download redirects to GitHub's release-asset CDN with signed
	// query values, which the client's redirect policy handles.
	olmAssetBase = "https://github.com/operator-framework/operator-lifecycle-manager/releases/download"

	// Serves the release's go.mod at the tag — the configmap registry
	// image's version signal.
	olmRawBase = "https://raw.githubusercontent.com/operator-framework/operator-lifecycle-manager"

	// The module whose version in the release's go.mod names the
	// configmap registry image's tag.
	olmOperatorRegistryModule = "github.com/operator-framework/operator-registry"

	// The fixed file list the olm layer fetches and the reviewed
	// digest table is keyed by.
	olmCrdsFile = "crds.yaml"
	olmOlmFile  = "olm.yaml"

	// The URL builder refuses a pin naming any other host structurally.
	configmapRegistryHost = "quay.io"
)

var olmReleaseFiles = []string{olmCrdsFile, olmOlmFile}

// The release-asset CDN is the redirect target — a redirect to any
// other host is a visible unknown, never a silent fetch. Manifest
// reads do not redirect to the blob CDN, so no *.quay.io entries are
// needed.
var olmHosts = []string{
	"github.com",
	"release-assets.githubusercontent.com",
	"api.github.com",
	"raw.githubusercontent.com",
	"quay.io",
}

// Error return means broken repo-side pins, which fail the run before
// any request is issued; every upstream problem is an unknown result.
func checkOLM(ctx context.Context, c *boundedClient) (result, error) {
	return checkOLMAgainst(ctx, c, olm.ReviewedReleaseDigests())
}

// checkOLM with the reviewed-digest table as a parameter, so the tests
// compare against caller-built tables — the production table binds the
// real release bytes, which the unit suite does not embed.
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
	// A missing file fails the run before a request is issued — the
	// olm layer's own fetch fails the same way.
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
			// Prove the body decodes as a manifest before reading the
			// mismatch as drift — the asset CDN can answer 200 with an
			// HTML maintenance page.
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

// Reads the operator-registry version out of one OLM release's go.mod.
// Only require directives are consulted (exclude and replace lines
// naming the module cannot fabricate a signal), the requirements must
// agree, and the named version must be a plain vX.Y.Z release tag —
// anything else is a shape change reported as unknown, never drift.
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

// Aliases of internal/digestcheck's registry shape validation, so the
// same-tag checks read the same rules — a 200 body that is not a
// manifest or manifest index is unknown, never drift, and the digest
// form is the one the enforcing pins carry.
func validateRegistryManifest(body []byte) error {
	return digestcheck.ValidateManifest(body)
}

func validDescriptorDigest(digest string) bool {
	return digestcheck.ValidDescriptorDigest(digest)
}

// A pin naming any other host is a broken pin the caller fails the run
// on; a name whose path carries empty, ".", or ".." segments is refused
// the same way.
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

func sha256HexOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
