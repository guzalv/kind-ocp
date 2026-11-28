package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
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
// Retry-After or the X-RateLimit pair). The notes are read for exact
// image-reference tokens (see nodeImageDigestFromNotes), and the
// newest-release determination walks the release listing (see
// newestStableRelease).
const (
	// kindReleasesAPI is the GitHub releases API base for
	// kubernetes-sigs/kind: /tags/<tag> serves one release's metadata
	// (the notes are its body), and the listing serves every release
	// for the newest-release determination.
	kindReleasesAPI = "https://api.github.com/repos/kubernetes-sigs/kind/releases"

	// releasesPerPage and maxListingPages bound the release-listing
	// walk behind the newest-release determination. 100 is the API's
	// per-page maximum; the consulted repos carry 39 and 47 releases
	// today, so five pages (500 releases) is an order of magnitude of
	// headroom while staying bounded. A listing still full at the
	// bound cannot prove a semantic maximum, so the check reports
	// unknown rather than comparing against a truncated record.
	releasesPerPage = 100
	maxListingPages = 5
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
	// The library pin is parsed exactly once and its refusal is
	// structural: a requirement that is not a plain vX.Y.Z release tag
	// (a pseudo-version or a pre-release) cannot name the compatible
	// release, and the release-notes source consults releases by tag,
	// so the run fails before any request exists to issue.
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

// githubRelease is the subset of a GitHub releases-API payload the
// checkers read: the release's tag, its body (the notes), and the two
// flags that keep a listing entry out of the newest-stable-release
// determination. The flags are pointers so their absence is
// detectable: the listing walk requires every entry to carry them,
// because an omitted flag read as false would fabricate a stable
// release.
type githubRelease struct {
	TagName    string `json:"tag_name"`
	Body       string `json:"body"`
	Draft      *bool  `json:"draft"`
	Prerelease *bool  `json:"prerelease"`
}

// releasesListingURL builds one release-listing page's URL — the
// walker's and the tests' one spelling of it, so a fixture can never
// drift from the walk.
func releasesListingURL(apiBase string, page int) string {
	return fmt.Sprintf("%s?per_page=%d&page=%d", apiBase, releasesPerPage, page)
}

// fetchGitHubRelease fetches one releases-API payload and reduces it
// to the subset above. A payload that does not parse as JSON is an
// error with a fixed reason — never the parser's own diagnostic,
// which quotes the offending upstream bytes — that the caller
// classifies as an unknown result, never drift.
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

// newestStableRelease walks a repository's release listing over the
// releases API and returns the tag and parsed version of the
// semantically newest stable release: the highest vX.Y.Z among the
// non-draft, non-prerelease releases. The listing — not the
// latest-release endpoint — is the record: that endpoint names
// whatever GitHub's publication order puts first (maintainers can
// even deselect it with make_latest), so it proves nothing about the
// semantic maximum, while the complete listing does. The walk is
// complete by construction: it stops only on a partial page (the
// listing's own end — the API serves an empty page past it), and a
// listing still full at the page bound is an error, because a
// truncated listing cannot prove a maximum. A page that is not a
// JSON array, or an entry without the fields the determination
// reads, is an error too — never a record to guess from. Drafts,
// prereleases, and tags that are not plain vX.Y.Z release tags are
// skipped — the same discipline the Cincinnati checker applies to
// non-GA channel nodes — and a listing with no stable release at all
// is an error too. Every error carries a fixed reason: no upstream
// tag string is echoed.
func newestStableRelease(ctx context.Context, c *boundedClient, apiBase string) (string, [3]int, error) {
	var newestTag string
	var newest [3]int
	found := false
	for page := 1; page <= maxListingPages; page++ {
		body, err := c.get(ctx, releasesListingURL(apiBase, page))
		if err != nil {
			return "", [3]int{}, fmt.Errorf("fetching the release listing: %w", err)
		}
		// A listing page is the reviewed API's shape only as a JSON
		// array. The JSON literal null also unmarshals into a nil
		// slice without error, which would end the walk early and
		// return the pages read so far as a complete record, so the
		// page's JSON kind is proven before its entries are read. An
		// empty array stays a valid end page.
		var rawPage json.RawMessage
		if err := json.Unmarshal(body, &rawPage); err != nil {
			return "", [3]int{}, fmt.Errorf("the release listing does not parse as JSON")
		}
		if len(rawPage) == 0 || rawPage[0] != '[' {
			return "", [3]int{}, fmt.Errorf("the release listing page is not a JSON array")
		}
		var listing []githubRelease
		if err := json.Unmarshal(rawPage, &listing); err != nil {
			return "", [3]int{}, fmt.Errorf("the release listing does not parse as JSON")
		}
		for _, release := range listing {
			// Every entry must carry the three fields the
			// determination reads. The API always serves them; an
			// entry that omits a flag is not the reviewed listing's
			// shape (reading the omission as false would fabricate a
			// stable release), and an entry with no tag cannot be
			// classified at all.
			if release.TagName == "" || release.Draft == nil || release.Prerelease == nil {
				return "", [3]int{}, fmt.Errorf("the release listing carries an entry without the fields the newest-release determination reads (tag_name, draft, prerelease)")
			}
			if *release.Draft || *release.Prerelease {
				continue
			}
			version, ok := releaseTagVersion(release.TagName)
			if !ok {
				continue
			}
			if !found || newerRelease(version, newest) {
				newest, newestTag, found = version, release.TagName, true
			}
		}
		if len(listing) < releasesPerPage {
			if !found {
				return "", [3]int{}, fmt.Errorf("the release listing carries no stable vX.Y.Z release")
			}
			return newestTag, newest, nil
		}
	}
	return "", [3]int{}, fmt.Errorf("the release listing is longer than %d pages of %d releases: a truncated listing cannot prove the newest stable release", maxListingPages, releasesPerPage)
}

// refTokenChars is the character class that can continue an image
// reference token: registry hosts and ports, repository paths, tags,
// digest algorithms, and hex digests — plus the separators between
// them. A maximal run of these characters is a complete token,
// bounded on both sides by a character that cannot continue an image
// reference.
const refTokenChars = `A-Za-z0-9._/:@-`

// refTokenPattern finds one maximal run of image-reference token
// characters — one complete reference token. The notes are split
// into these tokens once and each token is compared against the
// exact pinned reference, so every occurrence is always visible: a
// pattern that consumes a delimiter to bound one match would hide a
// reference sharing that delimiter (two references separated by a
// single space or newline), and the first of such a pair could be
// accepted where the record disagrees with itself.
var refTokenPattern = regexp.MustCompile(`[` + refTokenChars + `]+`)

// nodeImageDigestFromNotes reads the digest a kind release's notes
// carry for one node image tag. The notes record every pre-built
// image of the release as an exact digest-pinned reference token and
// may name the default image a second time, so the tag can appear
// more than once — but every occurrence must agree. A token carries
// the pin's record only when it is exactly name:tag@sha256: followed
// by a full 64-hex-character sha256: a digest run that does not end
// there (a 65th hex character, or any token character glued to the
// 64th) and a reference nested in a different registry's name
// (…/kindest/node:v1.36.4@…) are different tokens, not the pin's
// record. Zero valid tokens, or occurrences that disagree, are
// shapes the checker refuses to guess from.
func nodeImageDigestFromNotes(notes, name, tag string) (string, error) {
	prefix := name + ":" + tag + "@sha256:"
	var digests []string
	for _, token := range refTokenPattern.FindAllString(notes, -1) {
		hexRun, ok := strings.CutPrefix(token, prefix)
		if !ok || !digestHex.MatchString(hexRun) {
			continue
		}
		digests = append(digests, hexRun)
	}
	if len(digests) == 0 {
		return "", fmt.Errorf("carry no image-reference token for %s:%s — the release lists only the images it built, so the node image pin and the kind library pin may be out of sync", name, tag)
	}
	for _, digest := range digests[1:] {
		if digest != digests[0] {
			return "", fmt.Errorf("carry conflicting digests for %s:%s — the release's own record disagrees with itself", name, tag)
		}
	}
	return digests[0], nil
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
// and the OLM checker's registry URL builder applies its own
// quay.io rule.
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
