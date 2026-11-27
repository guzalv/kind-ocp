package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/guzalv/kind-ocp/config"
)

// The kind source: the compatible kubernetes-sigs/kind release's
// notes. Every kind release's notes list the node images pre-built
// for that release, digest-pinned — `kindest/node:v1.36.4@sha256:…`
// one bullet per Kubernetes version — and that list is the reviewed
// record of what the pinned node image should be. Docker Hub's tag
// listings are never consulted: they answer "what is the newest tag",
// which is not the question — the question is "what does this kind
// release ship", and the release's own notes answer it.
//
// The compatible release is the one matching the kind library pin
// (go.mod's sigs.k8s.io/kind requirement — the library and the node
// image bump together, so they are reported in one entry and checked
// by one checker). Two drift kinds:
//
//   - same-tag digest change: the compatible release's notes list the
//     pinned node-image tag at a different digest — the release's
//     image was re-built or re-published;
//   - newer release: a newer kind release exists (both pins would
//     bump together).
//
// The transport is the GitHub releases API (JSON), not the Atom feed:
// the API exposes the release body as data, and the bounded client
// already implements GitHub's rate-limit conventions (403/429 with
// Retry-After or the X-RateLimit pair). The newest-release
// determination uses the latest-release endpoint — the most recent
// non-draft, non-prerelease release, exactly "the newest stable
// release" — and compares semantically, so a patch of an older line
// published late (the endpoint orders by publication) never reads as
// newer than the pin.
const (
	// kindReleasesAPI is the GitHub releases API base for
	// kubernetes-sigs/kind: /tags/<tag> serves one release's metadata
	// (the notes are its body), /latest serves the newest stable one.
	kindReleasesAPI = "https://api.github.com/repos/kubernetes-sigs/kind/releases"
)

// kindHosts lists exactly the hosts the kind check consults: the
// GitHub releases API. The node image's digest is read out of the
// release's notes — no registry and no asset download is involved, so
// no other host is needed. The driver builds the checker's bounded
// client over this allowlist.
var kindHosts = []string{"api.github.com"}

// checkKind runs the kind source check over the go.mod-read kind
// library version (the compatible release's tag — the one value a
// checker needs that lives in a file run() reads, which is why the
// inventory binds it when the entry is built; see sourceCheck). It
// returns an error only for broken repo-side pins — a library
// requirement that is not a plain release tag, or a malformed
// DefaultKindNodeImage — which fail the run before any request is
// issued; every upstream problem is an unknown result.
func checkKind(ctx context.Context, c *boundedClient, library string) (result, error) {
	if err := kindReleaseTag(library); err != nil {
		return result{}, err
	}
	name, tag, pinnedDigest, err := splitPinnedImage(config.DefaultKindNodeImage)
	if err != nil {
		return result{}, err
	}

	release, err := fetchGitHubRelease(ctx, c, kindReleasesAPI+"/tags/"+library)
	if err != nil {
		return unknownResult("the kind %s release fetch failed: %v", library, err), nil
	}
	if release.TagName != library {
		return unknownResult("the release served for tag %s carries tag_name %q, not the tag it was asked for: not the reviewed source's shape", library, release.TagName), nil
	}
	notesDigest, err := nodeImageDigestFromNotes(release.Body, name, tag)
	if err != nil {
		return unknownResult("the kind %s release's notes: %v", library, err), nil
	}

	var details []driftDetail
	if notesDigest != pinnedDigest {
		details = append(details, driftDetail{
			kind: driftSameTagDigest,
			text: fmt.Sprintf("the kind %s release's notes list %s:%s at sha256:%s, not the pinned sha256:%s — the release's image was re-built", library, name, tag, notesDigest, pinnedDigest),
		})
	}

	latest, err := fetchGitHubRelease(ctx, c, kindReleasesAPI+"/latest")
	if err != nil {
		return unknownResult("the newest-kind-release fetch failed: %v", err), nil
	}
	latestVersion, ok := releaseTagVersion(latest.TagName)
	if !ok {
		return unknownResult("GitHub's latest-release endpoint names %q for kind, not a vX.Y.Z release tag", latest.TagName), nil
	}
	pinnedVersion, _ := releaseTagVersion(library)
	if newerRelease(latestVersion, pinnedVersion) {
		details = append(details, driftDetail{
			kind: driftNewerRelease,
			text: fmt.Sprintf("kind %s is the newest release; the pin is the kind %s release's image", latest.TagName, library),
		})
	}

	if len(details) == 0 {
		return result{
			state: stateCurrent,
			reason: fmt.Sprintf("the kind %s release's notes list %s:%s at the pinned digest, and no kind release newer than %s exists (the latest-release endpoint names %s)",
				library, name, tag, library, latest.TagName),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// kindReleaseTag validates that the go.mod kind library requirement is
// a plain vX.Y.Z release tag — the shape the releases API addresses
// releases by. A pseudo-version or pre-release requirement cannot name
// the compatible release, so the refusal is structural and fires
// before any request exists to issue.
func kindReleaseTag(library string) error {
	if _, ok := releaseTagVersion(library); !ok {
		return fmt.Errorf("the go.mod sigs.k8s.io/kind requirement %q is not a plain vX.Y.Z release tag: the release-notes source consults releases by tag, and a pseudo-version or pre-release pin cannot name the compatible release", library)
	}
	return nil
}

// githubRelease is the subset of a GitHub releases-API payload the
// checkers read: the release's tag and its body — the notes.
type githubRelease struct {
	TagName string `json:"tag_name"`
	Body    string `json:"body"`
}

// fetchGitHubRelease fetches one releases-API payload and reduces it
// to the subset above. A payload that does not parse as JSON is an
// error the caller classifies as an unknown result, never drift.
func fetchGitHubRelease(ctx context.Context, c *boundedClient, url string) (githubRelease, error) {
	body, err := c.get(ctx, url)
	if err != nil {
		return githubRelease{}, err
	}
	var release githubRelease
	if err := json.Unmarshal(body, &release); err != nil {
		return githubRelease{}, fmt.Errorf("the release payload does not parse as JSON: %v", err)
	}
	return release, nil
}

// notesImagePattern builds the pattern that finds one image reference
// in release notes: the exact name:tag (quoted — the tag is
// pin-derived text), then @sha256: and the hex digest. The hex run is
// unbounded in the pattern and validated to be exactly 64 characters
// afterwards, so a longer run cannot pass as a digest by matching its
// first 64 characters.
func notesImagePattern(name, tag string) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(name+":"+tag) + `@sha256:([0-9a-f]+)`)
}

// nodeImageDigestFromNotes reads the digest a kind release's notes
// carry for one node image tag. The notes list every pre-built image
// of the release and may name the default image a second time, so the
// tag can appear more than once — but every occurrence must agree and
// every digest must be a full sha256: a tag the notes do not list, a
// digest that is not 64 hex characters, or conflicting occurrences
// are all shapes the checker refuses to guess from.
func nodeImageDigestFromNotes(notes, name, tag string) (string, error) {
	matches := notesImagePattern(name, tag).FindAllStringSubmatch(notes, -1)
	if len(matches) == 0 {
		return "", fmt.Errorf("carry no digest for %s:%s — the release lists only the images it built, so the node image pin and the kind library pin may be out of sync", name, tag)
	}
	var seen []string
	for _, match := range matches {
		digest := match[1]
		if !digestHex.MatchString(digest) {
			return "", fmt.Errorf("carry a malformed digest for %s:%s (%d hex characters, not 64)", name, tag, len(digest))
		}
		if !slices.Contains(seen, digest) {
			seen = append(seen, digest)
		}
	}
	if len(seen) > 1 {
		return "", fmt.Errorf("carry conflicting digests for %s:%s (%d distinct values)", name, tag, len(seen))
	}
	return seen[0], nil
}

// releaseTagVersion parses a vX.Y.Z release tag into a comparable
// triple, reusing the Cincinnati checker's plain-version parser.
// Pre-release suffixes and unprefixed versions are not release tags
// of the shape the checkers compare.
func releaseTagVersion(tag string) ([3]int, bool) {
	v, ok := strings.CutPrefix(tag, "v")
	if !ok {
		return [3]int{}, false
	}
	return parseReleaseVersion(v)
}

// pinnedTagPattern matches one image tag per the distribution
// reference grammar's tag rule: word characters, dots, and dashes,
// not starting with a dot or a dash. Validating the tag before it is
// interpolated into any URL or pattern is the same discipline the olm
// layer applies to its version pin.
var pinnedTagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// splitPinnedImage splits a digest-pinned image reference
// name:tag@sha256:<hex> into its name, tag, and bare digest hex. The
// reference must carry exactly one digest, a full 64-hex-character
// sha256, one tag separator, and a well-formed tag — a malformed
// reference is a broken repo-side pin, so callers fail the run on the
// refusal before any request is issued. The name's shape is not
// validated here: the kind checker only searches notes text with it,
// and the OLM checker's registry URL builder applies its own host
// rule.
func splitPinnedImage(ref string) (name, tag, digest string, err error) {
	left, digestPart, found := strings.Cut(ref, "@")
	if !found {
		return "", "", "", fmt.Errorf("the pinned image reference %q carries no @sha256 digest", ref)
	}
	hex, ok := strings.CutPrefix(digestPart, "sha256:")
	if !ok || !digestHex.MatchString(hex) {
		return "", "", "", fmt.Errorf("the pinned image reference %q carries digest %q, not sha256:<64 hex characters>", ref, digestPart)
	}
	i := strings.LastIndex(left, ":")
	if i < 0 {
		return "", "", "", fmt.Errorf("the pinned image reference %q carries no :<tag>", ref)
	}
	name, tag = left[:i], left[i+1:]
	if name == "" || tag == "" {
		return "", "", "", fmt.Errorf("the pinned image reference %q carries an empty name or tag", ref)
	}
	if !pinnedTagPattern.MatchString(tag) {
		return "", "", "", fmt.Errorf("the pinned image reference %q carries tag %q, not a well-formed image tag", ref, tag)
	}
	return name, tag, hex, nil
}
