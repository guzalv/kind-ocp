package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"go/scanner"
	"go/token"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/stackrox/kind-ocp/internal/digestcheck"
	"github.com/stackrox/kind-ocp/internal/layers/olm"
)

// The release-tag digest coverage (wishlist item 1, gap a): consumers
// pin released versions through the action's kind_ocp_version input,
// but the existence gate above reads only the checked-out tree —
// v0.4.2's dead machine-config digest was invisible while the
// v0.4.3-defaults self-test stayed green, and consumers pinned to the
// dead tag got hard create failures with no warning. This phase
// discovers the PUBLISHED releases from the GitHub API at run time
// (the daily job's checkout is shallow and tagless) and scans ONLY
// the latest — the highest MAJOR.MINOR.PATCH among the published
// releases' tags, drafts and prereleases excluded (a tag is pushed
// before its release is built, validated, and published,
// docs/maintenance.md "Release binaries", so a tag awaiting
// publication must not displace the release a consumer can pin),
// compared numerically per component (owner decision 2026-12-17):
// for an older tag the only
// reaction to a dead digest is retiring the release, and retirement
// breaks pipelines that may still work — consumers keep old tags
// alive by overriding dead pins with live digests (docs/reference.md,
// "Configuration"), and every old-tag remedy (upgrade, override) is
// consumer-driven. The latest release is the escape hatch every
// remedy points at, so its pins are the ones the nightly verifies
// loudly. The scan extracts the tag's digest-pinned image references
// from its own non-test Go source, resolves them through the shared
// internal/digestcheck resolution deduplicated within the tag, and
// reports one entry naming tag, source file, and digest.
//
// The scan is a string-literal scan — the same boundary the main-tree
// gate holds: go/scanner yields string literals and skips comments,
// and the pattern requires a registry host, so bare names (the kind
// node image, which kind itself fails fast on), bare provenance
// digests, and references in comments or test files stay out. Three
// shapes are read: the complete host/repo@sha256:<64hex> literal; the
// pin tables' floating/digest pair (monitoring's and compliance's
// ImagePin, capitalized or the lowercase spelling the oldest tags'
// catalog tool used), whose floating tag and digest split across two
// literals the literal pattern cannot see — the pair is rendered
// exactly the way the pin table's own DigestRef renders it; and the
// OLM release's reviewed olm.yaml digest, which the tag's source
// freezes without ever naming the image its bytes deploy — mapped to
// that image as olmManifestImagePins records it. Nothing else is
// evaluated, and both module eras are covered uniformly: the scan
// reads literals, never the module path.
//
// Missing and not-anonymously-pullable in the scanned tag fail the
// run (main.go's fail-loud pass), exactly like the checked-out tree's
// pins. Everything uncheckable is advisory: a tag whose tarball or
// registry could not be read reports unknown with the reason, and a
// rate-limited GitHub API reads unknown too — the coverage is a
// check, never a refusal, and the tool edits nothing. A malformed
// reference inside a released tag is historical fact, not a broken
// tool constant: it reports unknown as well, never a structural
// failure.
//
// Endpoints: api.github.com lists the published releases (one request
// per page of 100; the repository's releases fit one) and
// codeload.github.com serves the scanned tag's tarball outside the
// API's per-IP request budget. Both address the canonical
// stackrox/kind-ocp home, never a remote, so a renamed or redirected
// origin cannot move the coverage.

const (
	// kindOCPReleasesAPI is the GitHub releases API base for
	// stackrox/kind-ocp: the listing names the PUBLISHED releases
	// whose tags the coverage selects the latest from — never the
	// Git tags, which exist before their release is published.
	kindOCPReleasesAPI = "https://api.github.com/repos/stackrox/kind-ocp/releases"
	// kindOCPTarballURL serves one tag's source tarball (the tag is
	// appended).
	kindOCPTarballURL = "https://codeload.github.com/stackrox/kind-ocp/tar.gz/refs/tags/"
)

// releaseTagName matches one published release's tag: v-prefixed
// plain semver, the shape of all eleven releases today and the form
// the action's kind_ocp_version default carries. The listing walk has
// already excluded drafts and prereleases by flag; a pre-release or
// build-suffixed tag_name would stay out besides, and covering one is
// an owner decision for the day it appears.
var releaseTagName = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// pinnedRefLiteral matches one full digest-pinned image reference
// inside a Go string literal: a registry host carrying a dot (an
// optional port), at least one repository path segment, an optional
// riding tag in the pullers' grammar, and a bare sha256 digest in the
// lowercase hex the resolution itself accepts. The host's dot is what
// keeps bare names and library images out; the digest's shape keeps
// provenance digests and shorter hashes out.
var pinnedRefLiteral = regexp.MustCompile(`[a-zA-Z0-9][a-zA-Z0-9.-]*\.[a-zA-Z0-9.-]+(?::[0-9]+)?(?:/[a-zA-Z0-9._-]+)+(?::[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127})?@sha256:[0-9a-f]{64}`)

// releaseTagHosts lists exactly the hosts the coverage consults: the
// two GitHub endpoints and the three registries' API and token hosts
// (quay.io and ghcr.io serve their own tokens). One allowlist for the
// whole phase — the phase builds its own client, so it widens no
// other entry's allowlist.
var releaseTagHosts = []string{"api.github.com", "codeload.github.com", "quay.io", "ghcr.io", "registry-1.docker.io", "auth.docker.io"}

// releaseTagEnforcing and releaseTagBump are the report lines the
// released-tag entry carries: where the pin set comes from, and the
// remedy the scanned tag's dead digest has.
const releaseTagEnforcing = "the latest published release's own source tree — api.github.com lists the published releases (stackrox/kind-ocp, the canonical home; drafts and prereleases excluded), the highest MAJOR.MINOR.PATCH tag_name is selected by numeric comparison, codeload.github.com serves that tag's tarball, and every full host/repo@sha256:<64hex> string literal, Floating/Digest (or lowercase floating/digest) pin-table pair, and reviewed OLM manifest digest mapped to its verified operator image in the tag's non-test Go source is resolved by digest at its registry through internal/digestcheck, deduplicated within the tag"

const releaseTagBump = "remedy: a new kind-ocp release, which re-pins what died and moves the scan to it (released tags never move, ruleset 29674398) — this entry covers the latest tag only, the one every remedy points at; an older tag's dead digests are recorded knowledge (docs/maintenance.md), and a consumer pinned to one upgrades or overrides the dead pin with a live digest (docs/reference.md, 'Configuration'); the checked-out tree's own pins stay under the internal/ existence entry"

// pinnedRefLocation is one extracted pin: the repository-relative
// file whose source holds it, and the reference as written.
type pinnedRefLocation struct {
	file string
	ref  string
}

// checkReleaseTagPins runs the release-tag coverage and returns the
// single report entry for the latest released tag. It never fails
// the run by itself: discovery, tarball, and upstream trouble all
// classify unknown, and only the fail-loud pass in main.go reads the
// missing and not-anonymously-pullable details.
func checkReleaseTagPins(ctx context.Context, transport http.RoundTripper) []entry {
	c := newBoundedClient(transport, releaseTagHosts...)
	tags, err := discoverReleaseTags(ctx, c)
	if err != nil {
		return []entry{releaseTagUncheckable("the published releases could not be listed from the GitHub API: " + err.Error())}
	}
	tag, ok := latestReleaseTag(tags)
	if !ok {
		return []entry{releaseTagUncheckable("no canonical-semver release tag was discovered among the published releases, so no tag's pin set is covered")}
	}
	pins, err := extractTagPins(ctx, c, tag)
	// One resolution per unique reference within the tag, keyed by
	// the canonical spelling so a riding tag cannot double-read.
	verdicts := make(map[string]refVerdict)
	return []entry{releaseTagEntry(ctx, c, tag, pins, err, verdicts)}
}

// refVerdict is one reference's resolution, shared by every file
// that names it in the scanned tag.
type refVerdict struct {
	resolution digestcheck.Resolution
	reason     string // unknown: why
	err        error  // a malformed reference: no request was issued
}

// resolveRef resolves ref once per scanned tag, memoized in verdicts
// by the reference's canonical spelling.
func resolveRef(ctx context.Context, c *boundedClient, ref string, verdicts map[string]refVerdict) refVerdict {
	key := ref
	if canon, err := digestcheck.CanonicalRef(ref); err == nil {
		key = canon
	}
	if v, ok := verdicts[key]; ok {
		return v
	}
	resolution, reason, err := digestcheck.Resolve(ctx, c, ref)
	v := refVerdict{resolution: resolution, reason: reason, err: err}
	verdicts[key] = v
	return v
}

// releaseTagEntry aggregates one tag's pin set into its report entry.
func releaseTagEntry(ctx context.Context, c *boundedClient, tag string, pins []pinnedRefLocation, readErr error, verdicts map[string]refVerdict) entry {
	e := entry{
		name:      "pinned image digest existence (released tag " + tag + ")",
		enforcing: releaseTagEnforcing,
		bump:      releaseTagBump,
	}
	if readErr != nil {
		e.pins = []string{"the tag's pin set was not read"}
		e.outcome = result{state: stateUnknown, reason: "the tag's source tarball could not be read: " + readErr.Error()}
		return e
	}
	e.pins = make([]string, 0, len(pins))
	for _, loc := range pins {
		e.pins = append(e.pins, fmt.Sprintf("%s (%s)", loc.ref, loc.file))
	}
	if len(pins) == 0 {
		e.pins = []string{"none found — the scan covers full host/repo@sha256:<64hex> string literals, Floating/Digest pin-table pairs, and the reviewed OLM manifest digest in the tag's non-test Go source"}
	}
	var missing, unpullable, unknowns []driftDetail
	resolved := 0
	for _, loc := range pins {
		what := fmt.Sprintf("released tag %s, %s", tag, loc.file)
		v := resolveRef(ctx, c, loc.ref, verdicts)
		switch {
		case v.err != nil:
			// A malformed reference in a released tag: historical
			// fact, reported as unknown — never a structural
			// failure the way a malformed pin in the checked-out
			// tree is.
			unknowns = append(unknowns, driftDetail{kind: driftUnreachableDigest, text: fmt.Sprintf("%s: %s could not be classified: %v", what, loc.ref, v.err)})
		case v.resolution == digestcheck.Missing:
			missing = append(missing, driftDetail{kind: driftMissingDigest, text: fmt.Sprintf("%s: %s no longer resolves — the registry answers that the manifest is unknown (404): every workload that must pull it fails, and a create pinned to %s via kind_ocp_version that deploys this pin pulls it", what, loc.ref, tag)})
		case v.resolution == digestcheck.Unpullable:
			unpullable = append(unpullable, driftDetail{kind: driftUnpullableDigest, text: fmt.Sprintf("%s: %s is not anonymously pullable — the registry refuses the read even with the anonymous token, and kind nodes pull anonymously: every workload that must pull it fails, and a create pinned to %s via kind_ocp_version that deploys this pin pulls it", what, loc.ref, tag)})
		case v.resolution == digestcheck.Unknown:
			unknowns = append(unknowns, driftDetail{kind: driftUnreachableDigest, text: fmt.Sprintf("%s: %s could not be classified: %s", what, loc.ref, v.reason)})
		default:
			resolved++
		}
	}
	switch total := len(pins); {
	case len(missing) > 0 || len(unpullable) > 0:
		state, reason := releaseTagFailureState(missing, unpullable, unknowns, resolved, total)
		e.outcome = result{state: state, reason: reason, details: append(append(missing, unpullable...), unknowns...)}
	case len(unknowns) > 0:
		e.outcome = result{state: stateUnknown,
			reason:  fmt.Sprintf("%d of %d pinned image digests resolve; %d could not be classified (the registry was unreachable, served an error, or rate-limited the read)", resolved, total, len(unknowns)),
			details: unknowns}
	case total == 0:
		e.outcome = result{state: stateCurrent, reason: "the tag's non-test Go source carries no full digest-pinned image references"}
	default:
		e.outcome = result{state: stateCurrent, reason: fmt.Sprintf("all %d pinned image digests resolve at their registries (quay.io, ghcr.io, docker.io), each read anonymously by digest, deduplicated within the tag", total)}
	}
	return e
}

// releaseTagFailureState picks the failing state and its reason line:
// missing outranks not-anonymously-pullable, matching the existence
// gate's aggregation.
func releaseTagFailureState(missing, unpullable, unknowns []driftDetail, resolved, total int) (state, string) {
	state := stateUnpullable
	if len(missing) > 0 {
		state = stateMissing
	}
	return state, fmt.Sprintf("%d of %d pinned image digests resolve; %d missing, %d not anonymously pullable, %d unknown",
		resolved, total, len(missing), len(unpullable), len(unknowns))
}

// releaseTagUncheckable is the single entry the report carries when
// no tag could be covered at all — discovery itself failed. Advisory:
// the run fails only through its own dead digests, never here.
func releaseTagUncheckable(reason string) entry {
	return entry{
		name:      "pinned image digest existence (latest released tag)",
		pins:      []string{"the latest published release's tag of stackrox/kind-ocp, discovered from the GitHub API at run time"},
		enforcing: releaseTagEnforcing,
		bump:      releaseTagBump,
		outcome:   result{state: stateUnknown, reason: reason},
	}
}

// discoverReleaseTags lists the tags of the repository's PUBLISHED
// releases from the GitHub API, in listing order — the walk assumes
// nothing about that order; the latest is selected by version at the
// call site. Drafts and prereleases stay out: the release procedure
// pushes a tag before its release is built, validated, and published
// (docs/maintenance.md, "Release binaries"), so a tag awaiting
// publication must not displace the release a consumer can pin
// through kind_ocp_version — the published listing, never the Git
// tags and never the latest-release endpoint (whose order proves
// nothing about the semantic maximum), is the record. Any upstream
// trouble is an error the caller turns into the uncheckable entry;
// a listing still full at the page bound is an error too, because a
// truncated listing cannot prove the latest.
func discoverReleaseTags(ctx context.Context, c *boundedClient) ([]string, error) {
	var tags []string
	seen := make(map[string]bool)
	for page := 1; page <= maxListingPages; page++ {
		body, err := c.get(ctx, releasesListingURL(kindOCPReleasesAPI, page))
		if err != nil {
			return nil, err
		}
		// A listing page is the reviewed API's shape only as a JSON
		// array of release objects; the JSON literal null decodes
		// into a nil slice without an error and would end the walk
		// early, so a nil slice is refused too. An entry omitting a
		// flag is not the reviewed shape either — reading the
		// omission as false would fabricate a published release.
		var listed []githubRelease
		if err := json.Unmarshal(body, &listed); err != nil || listed == nil {
			return nil, fmt.Errorf("the release listing page is not a JSON array")
		}
		for _, release := range listed {
			if release.TagName == "" || release.Draft == nil || release.Prerelease == nil {
				return nil, fmt.Errorf("the release listing carries an entry without the fields the latest-release selection reads (tag_name, draft, prerelease)")
			}
			if *release.Draft || *release.Prerelease {
				continue
			}
			if releaseTagName.MatchString(release.TagName) && !seen[release.TagName] {
				seen[release.TagName] = true
				tags = append(tags, release.TagName)
			}
		}
		if len(listed) < releasesPerPage {
			return tags, nil
		}
	}
	return nil, fmt.Errorf("the release listing is longer than %d pages of %d releases: a truncated listing cannot prove the latest", maxListingPages, releasesPerPage)
}

// latestReleaseTag returns the highest-versioned valid-semver tag in
// tags, or ok=false when none is. Comparison is golang.org/x/mod/
// semver's — numeric per component, never lexicographic (v0.10.0
// outranks v0.9.0) and never through int (a component past int's
// range still compares; an Atoi-based triple would silently drop
// v18446744073709551616.0.0 behind v0.4.4). The listing regex admits
// zero-padded names like v00.4.4, which are not canonical semver;
// semver.IsValid skips them, so the same version cannot win by
// listing order. A tie cannot occur after deduplication: canonical
// semver spells each version exactly one way (no leading zeros, and
// the regex already excludes suffixes and shorthand), so two
// distinct valid names never compare equal.
func latestReleaseTag(tags []string) (string, bool) {
	latest := ""
	for _, tag := range tags {
		if !semver.IsValid(tag) {
			continue
		}
		if latest == "" || semver.Compare(tag, latest) > 0 {
			latest = tag
		}
	}
	return latest, latest != ""
}

// extractTagPins downloads one tag's tarball and extracts its pin
// set. A download or tarball failure is an error the caller turns
// into the tag's unknown reason; the coverage then stays advisory.
func extractTagPins(ctx context.Context, c *boundedClient, tag string) ([]pinnedRefLocation, error) {
	body, err := c.get(ctx, kindOCPTarballURL+tag)
	if err != nil {
		return nil, err
	}
	return extractPinnedRefs(ctx, body)
}

// releaseTagDecompressLimit bounds the decompressed bytes one
// tarball may expand to: the HTTP cap bounds only the compressed
// body, so a gzip stream that expands past this limit is refused as
// unreadable and the tag reports unknown.
const releaseTagDecompressLimit = 256 << 20

// extractPinnedRefs scans one gzipped source tarball for full
// digest-pinned image references in its non-test Go source. The
// result is sorted by file, then reference, and deduplicated per
// (file, reference) — the same reference in two files is two report
// lines; the same reference twice in one file is one. The walk
// honors ctx between entries.
func extractPinnedRefs(ctx context.Context, tarball []byte) ([]pinnedRefLocation, error) {
	gz, err := gzip.NewReader(bytes.NewReader(tarball))
	if err != nil {
		return nil, fmt.Errorf("the tarball is not gzip data: %w", err)
	}
	// The HTTP cap does not bound gzip expansion, so the whole
	// stream is read through a hard limit before the walk.
	decompressed, err := io.ReadAll(io.LimitReader(gz, releaseTagDecompressLimit+1))
	if err != nil {
		return nil, fmt.Errorf("the tarball did not decompress: %w", err)
	}
	if len(decompressed) > releaseTagDecompressLimit {
		return nil, fmt.Errorf("the tarball expands past %d MiB", releaseTagDecompressLimit>>20)
	}
	tr := tar.NewReader(bytes.NewReader(decompressed))
	found := make(map[pinnedRefLocation]bool)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("walking the tarball: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || !strings.HasSuffix(hdr.Name, ".go") || strings.HasSuffix(hdr.Name, "_test.go") {
			continue
		}
		src, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("reading %s from the tarball: %w", hdr.Name, err)
		}
		// The tarball's entries carry the "<repo>-<version>/" prefix;
		// the report names the repository-relative path, and the tag
		// already names the tree.
		file := hdr.Name
		if i := strings.IndexByte(file, '/'); i >= 0 {
			file = file[i+1:]
		}
		for _, ref := range pinnedRefsInSource(src) {
			found[pinnedRefLocation{file: file, ref: ref}] = true
		}
	}
	out := make([]pinnedRefLocation, 0, len(found))
	for loc := range found {
		out = append(out, loc)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].file != out[j].file {
			return out[i].file < out[j].file
		}
		return out[i].ref < out[j].ref
	})
	return out, nil
}

// pairDigestValue matches the Digest field's value in the pin
// tables' Floating/Digest pair: a bare full sha256 digest.
var pairDigestValue = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// olmManifestImagePins maps the reviewed olm.yaml digest a released
// tag's olm layer freezes to the operator image those verified bytes
// deploy. The tag's Go source pins the release by manifest digests
// alone — the image its Deployments run never appears as a literal —
// so the literal scan cannot see it. The current tree mirrors that
// image as olm.DefaultOperatorImage, and the OLM source check
// verifies the manifest still hashes to the reviewed digest in the
// same run: a tag freezing the same digest deploys the same image.
// Nothing is fetched from the tag's bytes beyond its tarball, and no
// historical code runs.
//
// shortcut: only the default release's olm.yaml digest is mapped; when
// DefaultVersion moves, carry the superseded digest→image pair here so
// tags pinning the old release keep their coverage.
var olmManifestImagePins = map[string]string{
	olm.ReviewedReleaseDigests()[olmOlmFile]: olm.DefaultOperatorImage,
}

// pinnedRefsInSource extracts every full digest-pinned image
// reference from one Go source file. Three shapes: the complete
// host/repo@sha256:<64hex> string literal; the pin tables'
// Floating/Digest pair (monitoring's and compliance's ImagePin, or
// the lowercase spelling the oldest tags' catalog tool used), whose
// floating tag and digest split across two literals the literal
// pattern cannot see; and the reviewed OLM manifest digest mapped to
// its verified operator image. go/scanner yields string literals as
// tokens and skips comments (mode 0), so a reference in a comment can
// never reach the pattern, and a released tag's source tokenizes —
// the scan is extraction, not compilation, and the scanner recovers
// past lexical errors on its own.
func pinnedRefsInSource(src []byte) []string {
	fset := token.NewFileSet()
	file := fset.AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, 0)
	var refs []string
	// expectField is the pin-table field key whose value the next
	// string literal holds; any token but the key-value colon clears
	// it, so only a floating or digest field key can open a slot.
	var expectField string
	// floating is the pending Floating value of an unterminated pair,
	// cleared at every composite literal's opening brace so a pair can
	// only form inside the single literal that holds both fields.
	var floating string
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return refs
		}
		switch tok {
		case token.IDENT:
			expectField = ""
			// Both spellings of the pair fields open the same slot: the
			// tables are capitalized today, the oldest tags' catalog
			// tool spelled them lowercase.
			switch lit {
			case "Floating", "floating":
				expectField = "Floating"
			case "Digest", "digest":
				expectField = "Digest"
			}
		case token.COLON:
			// the separator between a pin-table field key and its
			// value: the opened slot stays open
		case token.LBRACE:
			expectField = ""
			floating = ""
		case token.STRING:
			field := expectField
			expectField = ""
			value, err := strconv.Unquote(lit)
			if err != nil {
				continue
			}
			// A complete literal is scanned whatever field key
			// precedes it: a full reference under a floating or
			// digest key is still a pin.
			refs = append(refs, pinnedRefLiteral.FindAllString(value, -1)...)
			if image, ok := olmManifestImagePins[value]; ok {
				refs = append(refs, image)
			}
			switch field {
			case "Floating":
				floating = value
			case "Digest":
				if ref, ok := pairRef(floating, value); ok {
					refs = append(refs, ref)
				}
				floating = ""
			}
		default:
			expectField = ""
		}
	}
}

// pairRef renders one pin-table pair as the immutable reference the
// released tag's own DigestRef deploys: the floating tag cut, the
// digest appended. ok is false when no Floating value is pending, the
// digest is not a full sha256, or the rendered reference is not the
// full host/repo@sha256:<64hex> shape the literal scan itself
// requires — so a stray pair-shaped struct or a malformed historical
// pin cannot steer a probe.
func pairRef(floating, digest string) (string, bool) {
	if floating == "" || !pairDigestValue.MatchString(digest) {
		return "", false
	}
	rest, _, _ := strings.Cut(floating, "@")
	rest, _, _ = strings.Cut(rest, ":")
	ref := rest + "@" + digest
	return ref, pinnedRefLiteral.FindString(ref) == ref
}
