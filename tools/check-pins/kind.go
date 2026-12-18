package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/stackrox/kind-ocp/config"
)

// The kind source: the compatible kubernetes-sigs/kind release's
// notes, which list the release's pre-built node images digest-pinned,
// one bullet per Kubernetes version — the reviewed record of what the
// pinned node image should be. Docker Hub's tag listings are never
// consulted: "what is the newest tag" is not the question; "what does
// this kind release ship" is, and only the release's own notes answer
// it. The compatible release is the one matching the go.mod
// sigs.k8s.io/kind pin — the library and the node image bump together,
// so they are reported in one entry. Two drift kinds: same-tag digest
// change (the release's image was re-built), and a newer kind release.
// The transport is the GitHub releases API (JSON), not the Atom feed:
// the API exposes the release body as data, and the bounded client
// already implements GitHub's rate-limit conventions.
const (
	// /tags/<tag> serves one release's metadata (the notes are its
	// body); the listing serves the newest-release determination.
	kindReleasesAPI = "https://api.github.com/repos/kubernetes-sigs/kind/releases"

	// 100 is the API's per-page maximum; the consulted repos carry 39
	// and 47 releases today. A listing still full at the bound cannot
	// prove a semantic maximum, so the check reports unknown rather
	// than comparing against a truncated record.
	releasesPerPage = 100
	maxListingPages = 5
)

// The node image's digest is read out of the release's notes — no
// registry and no asset download is involved.
var kindHosts = []string{"api.github.com"}

// Error return means broken repo-side pins, which fail the run before
// any request is issued; every upstream problem is an unknown result.
func checkKind(ctx context.Context, c *boundedClient, library string) (result, error) {
	// A non-plain-vX.Y.Z requirement cannot name the compatible
	// release, and the release-notes source consults releases by tag.
	pinnedVersion, ok := releaseTagVersion(library)
	if !ok {
		return result{}, fmt.Errorf("the go.mod sigs.k8s.io/kind requirement %q is not a plain vX.Y.Z release tag: the release-notes source consults releases by tag, and a pseudo-version or pre-release pin cannot name the compatible release", library)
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
		return unknownResult("the release served for the kind %s tag carries a different tag_name: not the reviewed source's shape", library), nil
	}
	notesDigest, err := nodeImageDigestFromNotes(release.Body, name, tag)
	if err != nil {
		return unknownResult("the kind %s release's notes %v", library, err), nil
	}

	var details []driftDetail
	if notesDigest != pinnedDigest {
		details = append(details, driftDetail{
			kind: driftSameTagDigest,
			text: fmt.Sprintf("the kind %s release's notes list %s:%s at sha256:%s, not the pinned sha256:%s — the release's image was re-built", library, name, tag, notesDigest, pinnedDigest),
		})
	}

	newest, newestVersion, err := newestStableRelease(ctx, c, kindReleasesAPI)
	if err != nil {
		return unknownResult("the newest-kind-release determination failed: %v", err), nil
	}
	if newerRelease(newestVersion, pinnedVersion) {
		details = append(details, driftDetail{
			kind: driftNewerRelease,
			text: fmt.Sprintf("kind %s is the newest stable release; the pin is the kind %s release's image", newest, library),
		})
	}

	if len(details) == 0 {
		return result{
			state: stateCurrent,
			reason: fmt.Sprintf("the kind %s release's notes list %s:%s at the pinned digest, and no kind release newer than %s exists (the listing's newest stable release is %s)",
				library, name, tag, library, newest),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// The flags are pointers so their absence is detectable: reading an
// omitted flag as false would fabricate a stable release.
type githubRelease struct {
	TagName    string `json:"tag_name"`
	Body       string `json:"body"`
	Draft      *bool  `json:"draft"`
	Prerelease *bool  `json:"prerelease"`
}

// The walker's and the tests' one spelling of the page URL, so a
// fixture can never drift from the walk.
func releasesListingURL(apiBase string, page int) string {
	return fmt.Sprintf("%s?per_page=%d&page=%d", apiBase, releasesPerPage, page)
}

// A payload that does not parse as JSON is an error with a fixed
// reason — never the parser's own diagnostic, which quotes upstream
// bytes.
func fetchGitHubRelease(ctx context.Context, c *boundedClient, url string) (githubRelease, error) {
	body, err := c.get(ctx, url)
	if err != nil {
		return githubRelease{}, err
	}
	var release githubRelease
	if err := json.Unmarshal(body, &release); err != nil {
		return githubRelease{}, fmt.Errorf("the release payload does not parse as JSON")
	}
	return release, nil
}

// The semantically newest stable release (highest vX.Y.Z among
// non-draft, non-prerelease) from the listing — never the
// latest-release endpoint, which names whatever GitHub's publication
// order puts first (maintainers can deselect it with make_latest) and
// proves nothing about the semantic maximum. The walk stops only on a
// partial page; a listing still full at the page bound, a page that is
// not a JSON array, or an entry without the fields the determination
// reads is an error — never a record to guess from. Every error
// carries a fixed reason; no upstream tag string is echoed.
func newestStableRelease(ctx context.Context, c *boundedClient, apiBase string) (string, [3]int, error) {
	return newestStableReleaseParsing(ctx, c, apiBase, releaseTagVersion)
}

// The same walk for repositories whose release tags carry no v prefix
// (Strimzi's plain X.Y.Z).
func newestStablePlainRelease(ctx context.Context, c *boundedClient, apiBase string) (string, [3]int, error) {
	return newestStableReleaseParsing(ctx, c, apiBase, parseReleaseVersion)
}

func newestStableReleaseParsing(ctx context.Context, c *boundedClient, apiBase string, parseTag func(string) ([3]int, bool)) (string, [3]int, error) {
	var newestTag string
	var newest [3]int
	found := false
	for page := 1; page <= maxListingPages; page++ {
		body, err := c.get(ctx, releasesListingURL(apiBase, page))
		if err != nil {
			return "", [3]int{}, fmt.Errorf("fetching the release listing: %w", err)
		}
		// The JSON literal null decodes into a nil slice without an
		// error and would end the walk early, so a nil slice is refused
		// too; an empty array stays a valid end page.
		var listing []githubRelease
		if err := json.Unmarshal(body, &listing); err != nil || listing == nil {
			return "", [3]int{}, fmt.Errorf("the release listing page is not a JSON array")
		}
		for _, release := range listing {
			// Reading an omitted flag as false would fabricate a
			// stable release; an entry with no tag cannot be classified.
			if release.TagName == "" || release.Draft == nil || release.Prerelease == nil {
				return "", [3]int{}, fmt.Errorf("the release listing carries an entry without the fields the newest-release determination reads (tag_name, draft, prerelease)")
			}
			if *release.Draft || *release.Prerelease {
				continue
			}
			version, ok := parseTag(release.TagName)
			if !ok {
				continue
			}
			if !found || newerRelease(version, newest) {
				newest, newestTag, found = version, release.TagName, true
			}
		}
		if len(listing) < releasesPerPage {
			if !found {
				return "", [3]int{}, fmt.Errorf("the release listing carries no stable release of the tag shape the newest-release comparison reads")
			}
			return newestTag, newest, nil
		}
	}
	return "", [3]int{}, fmt.Errorf("the release listing is longer than %d pages of %d releases: a truncated listing cannot prove the newest stable release", maxListingPages, releasesPerPage)
}

const refTokenChars = `A-Za-z0-9._/:@-`

// One maximal run of image-reference characters. The notes are split
// into these tokens once and each token compared against the exact
// pinned reference, so every occurrence is always visible: a pattern
// that consumes a delimiter to bound one match could accept the first
// of two references sharing that delimiter where the record disagrees
// with itself.
var refTokenPattern = regexp.MustCompile(`[` + refTokenChars + `]+`)

// Reads the digest a kind release's notes carry for one node image
// tag. The notes may name the default image twice, but every
// occurrence must agree. A token carries the pin's record only when
// it is exactly name:tag@sha256:<64hex>: a digest run that does not
// end there, or a reference nested in a different registry's name, is
// a different token. Zero valid tokens, or occurrences that disagree,
// are shapes the checker refuses to guess from.
func nodeImageDigestFromNotes(notes, name, tag string) (string, error) {
	prefix := name + ":" + tag + "@sha256:"
	digest, found := "", false
	for _, token := range refTokenPattern.FindAllString(notes, -1) {
		hexRun, ok := strings.CutPrefix(token, prefix)
		if !ok || !digestHex.MatchString(hexRun) {
			continue
		}
		// The first valid token is the record; every further one
		// must agree with it.
		if found && hexRun != digest {
			return "", fmt.Errorf("carry conflicting digests for %s:%s — the release's own record disagrees with itself", name, tag)
		}
		digest, found = hexRun, true
	}
	if !found {
		return "", fmt.Errorf("carry no image-reference token for %s:%s — the release lists only the images it built, so the node image pin and the kind library pin may be out of sync", name, tag)
	}
	return digest, nil
}

// Parses a vX.Y.Z release tag via the Cincinnati checker's
// plain-version parser; pre-release suffixes and unprefixed versions
// are not release tags of the shape the checkers compare.
func releaseTagVersion(tag string) ([3]int, bool) {
	v, ok := strings.CutPrefix(tag, "v")
	if !ok {
		return [3]int{}, false
	}
	return parseReleaseVersion(v)
}

// One image tag per the distribution reference grammar's tag rule.
var pinnedTagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// Splits name:tag@sha256:<hex>. A malformed reference is a broken
// repo-side pin: callers fail the run on the refusal before any
// request is issued. The name's shape is not validated here — the
// kind checker only searches notes text with it, and the OLM
// checker's registry URL builder applies its own quay.io rule.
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
