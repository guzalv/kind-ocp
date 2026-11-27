package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"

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
// The configmap registry image is tracked with its release by two
// signals. The version signal is the release's go.mod at the tag: it
// names the operator-registry version the release builds against,
// which is the tag the pinned image must carry — quay.io's tag
// listings are never consulted (they answer "what is the newest tag",
// which is not the question). The digest signal is the same-tag rule:
// the pinned tag's manifest on the registry, read through the same
// registry API and Accept header the Cincinnati checker's payload
// read uses, must still hash to the pinned digest.
//
// The newest OLM release comes from the GitHub latest-release
// endpoint (the most recent non-draft, non-prerelease release),
// compared semantically against the pin — the same determination the
// kind checker makes.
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
)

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
	// The reviewed digests are looked up before any fetch: a table
	// missing one of the release's files is a broken constant, and
	// the refusal must fail the run before a request is issued —
	// the olm layer's own fetch fails the same way.
	reviewed := make(map[string]string, 2)
	for _, file := range []string{olmCrdsFile, olmOlmFile} {
		want, ok := digests[file]
		if !ok {
			return result{}, fmt.Errorf("the reviewed digest table records no digest for OLM %s's %s — the release layout changed, and the olm layer's own fetch fails the same way", olm.DefaultVersion, file)
		}
		reviewed[file] = want
	}
	for _, file := range []string{olmCrdsFile, olmOlmFile} {
		body, err := c.get(ctx, olmAssetBase+"/"+olm.DefaultVersion+"/"+file)
		if err != nil {
			return unknownResult("fetching OLM %s's %s: %v", olm.DefaultVersion, file, err), nil
		}
		if got := sha256HexOf(body); got != reviewed[file] {
			details = append(details, driftDetail{
				kind: driftSameTagDigest,
				text: fmt.Sprintf("OLM %s's %s does not match its reviewed digest: got sha256:%s, want sha256:%s — the release's bytes are not what was reviewed", olm.DefaultVersion, file, got, reviewed[file]),
			})
		}
	}

	latest, err := fetchGitHubRelease(ctx, c, olmReleasesAPI+"/latest")
	if err != nil {
		return unknownResult("the newest-OLM-release fetch failed: %v", err), nil
	}
	latestVersion, ok := releaseTagVersion(latest.TagName)
	if !ok {
		return unknownResult("GitHub's latest-release endpoint names %q for OLM, not a vX.Y.Z release tag", latest.TagName), nil
	}
	if newerRelease(latestVersion, pinnedVersion) {
		details = append(details, driftDetail{
			kind: driftNewerRelease,
			text: fmt.Sprintf("OLM %s is the newest release; the pin is %s", latest.TagName, olm.DefaultVersion),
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
			kind: driftNewerRelease,
			text: fmt.Sprintf("the pinned OLM release's go.mod names %s %s, but the pinned configmap registry image tag is %s — retie DefaultConfigmapRegistryImage to the release", olmOperatorRegistryModule, named, registryTag),
		})
	}

	manifest, err := c.getWith(ctx, manifestURL, manifestAccept)
	if err != nil {
		return unknownResult("reading the pinned configmap registry image's tag on the registry: %v", err), nil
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
			reason: fmt.Sprintf("OLM %s is the newest release; its %s and %s match their reviewed digests; its go.mod names %s %s, matching the pinned configmap registry image's tag; and the pinned tag's manifest on the registry still hashes to the pinned digest",
				olm.DefaultVersion, olmCrdsFile, olmOlmFile, olmOperatorRegistryModule, named),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// operatorRegistryVersion reads the operator-registry version out of
// one OLM release's go.mod — the configmap registry image's version
// signal. Only require directives are consulted (f.Require holds
// requirements alone, so exclude and replace lines naming the module
// cannot fabricate a signal), and the requirements must agree — zero
// or several distinct versions is a shape the checker refuses to
// guess from, never drift.
func operatorRegistryVersion(gomod []byte) (string, error) {
	f, err := modfile.Parse("go.mod", gomod, nil)
	if err != nil {
		return "", fmt.Errorf("the pinned release's go.mod does not parse: %v", err)
	}
	var versions []string
	for _, require := range f.Require {
		if require.Mod.Path == olmOperatorRegistryModule && !slices.Contains(versions, require.Mod.Version) {
			versions = append(versions, require.Mod.Version)
		}
	}
	switch len(versions) {
	case 1:
		return versions[0], nil
	case 0:
		return "", fmt.Errorf("the pinned release's go.mod names no %s requirement — the configmap registry version signal's shape moved", olmOperatorRegistryModule)
	default:
		return "", fmt.Errorf("the pinned release's go.mod carries conflicting %s requirements: %s", olmOperatorRegistryModule, strings.Join(versions, ", "))
	}
}

// registryManifestURL builds the registry API URL that reads one
// pinned image's tag: https://<host>/v2/<path>/manifests/<tag>. The
// host comes from the pinned image reference itself (quay.io today),
// so the pin is read from its enforcing location — and the client's
// allowlist is the policy: a pin naming an unreviewed registry is
// refused at fetch time with the fixed unreviewed-host reason, never
// silently fetched. A name whose first segment is not a registry host
// (no dot, no port — a docker-hub-implied name like kindest/node) or
// whose path carries empty, ".", or ".." segments is a broken pin the
// caller fails the run on.
func registryManifestURL(name, tag string) (string, error) {
	host, path, ok := strings.Cut(name, "/")
	if !ok || path == "" {
		return "", fmt.Errorf("the pinned image %q names no registry host: the registry read cannot address the pinned tag", name)
	}
	if !strings.ContainsAny(host, ".:") && host != "localhost" {
		return "", fmt.Errorf("the pinned image %q names no registry host (first segment %q has no dot or port): the registry read cannot address the pinned tag", name, host)
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("the pinned image %q carries the path segment %q: the registry read refuses it", name, segment)
		}
	}
	return "https://" + host + "/v2/" + path + "/manifests/" + tag, nil
}

// sha256HexOf returns the hex-encoded SHA-256 of b.
func sha256HexOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
