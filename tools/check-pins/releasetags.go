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

	"github.com/stackrox/kind-ocp/internal/digestcheck"
)

// The release-tag digest coverage (wishlist item 1, gap a): consumers
// pin released versions through the action's kind_ocp_version input,
// but the existence gate above reads only the checked-out tree —
// v0.4.2's dead machine-config digest was invisible while the
// v0.4.3-defaults self-test stayed green, and consumers pinned to the
// dead tag got hard create failures with no warning. This phase
// discovers every release tag from the GitHub API at run time (the
// daily job's checkout is shallow and tagless), extracts each tag's
// full host/repo@sha256:<64hex> references from the tag's own
// non-test Go source, resolves them through the shared
// internal/digestcheck resolution deduplicated across tags, and
// reports one entry per tag naming tag, source file, and digest.
//
// The scan is a string-literal scan — the same boundary the main-tree
// gate holds: go/scanner yields string literals and skips comments,
// and the pattern requires a registry host, so bare names (the kind
// node image, which kind itself fails fast on), bare provenance
// digests, and references in comments or test files stay out. Both
// module eras are covered uniformly: the scan reads literals, never
// the module path.
//
// Missing and not-anonymously-pullable in any tag fail the run
// (main.go's fail-loud pass), exactly like the checked-out tree's
// pins. Everything uncheckable is advisory: a tag whose tarball or
// registry could not be read reports unknown with the reason, and a
// rate-limited GitHub API reads unknown too — the coverage is a
// check, never a refusal, and the tool edits nothing. A malformed
// reference inside a released tag is historical fact, not a broken
// tool constant: it reports unknown as well, never a structural
// failure.
//
// Endpoints: api.github.com names the tags (one request per page of
// 100; the repository's tags fit one) and codeload.github.com serves
// each tarball outside the API's per-IP request budget. Both address
// the canonical stackrox/kind-ocp home, never a remote, so a renamed
// or redirected origin cannot move the coverage.

const (
	// kindOCPTagsURL lists the repository's tags from the GitHub API,
	// one page at a time (page number and page size are formatted in).
	kindOCPTagsURL = "https://api.github.com/repos/stackrox/kind-ocp/tags?per_page=%d&page=%d"
	// kindOCPTarballURL serves one tag's source tarball (the tag is
	// appended).
	kindOCPTarballURL = "https://codeload.github.com/stackrox/kind-ocp/tar.gz/refs/tags/"
	// releaseTagPerPage is the tags listing's page size; a short page
	// ends the walk.
	releaseTagPerPage = 100
	// releaseTagPageLimit bounds the tags pagination: ten pages of a
	// hundred tags, two orders of magnitude past the eleven that
	// exist today.
	releaseTagPageLimit = 10
)

// releaseTagName matches one release tag: v-prefixed plain semver,
// the shape of all eleven tags today and the form the action's
// kind_ocp_version default carries. Pre-release or build-suffixed
// tags would stay out; none exist, and covering one is an owner
// decision for the day it appears.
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

// releaseTagEnforcing and releaseTagBump are the report lines every
// per-tag entry shares: where the pin set comes from, and the only
// remedy a released tag's dead digest has.
const releaseTagEnforcing = "the tag's own source tree — api.github.com names the release tags (stackrox/kind-ocp, the canonical home), codeload.github.com serves each tag's tarball, and every full host/repo@sha256:<64hex> string literal in the tag's non-test Go source is resolved by digest at its registry through internal/digestcheck, deduplicated across tags"

const releaseTagBump = "no bump procedure: a dead digest in a released tag is repaired by publishing a new kind-ocp release (docs/design/consumer-github-actions.md) — released tags never move, and the checked-out tree's own pins stay under the internal/ existence entry"

// pinnedRefLocation is one extracted pin: the repository-relative
// file whose source holds it, and the reference as written.
type pinnedRefLocation struct {
	file string
	ref  string
}

// taggedPins is one tag's extracted pin set, or the reason the set
// could not be read.
type taggedPins struct {
	tag  string
	pins []pinnedRefLocation // sorted by file, then reference
	err  error               // set when the tarball could not be read
}

// checkReleaseTagPins runs the release-tag coverage and returns one
// report entry per discovered tag. It never fails the run by itself:
// discovery, tarball, and upstream trouble all classify unknown, and
// only the fail-loud pass in main.go reads the missing and
// not-anonymously-pullable details.
func checkReleaseTagPins(ctx context.Context, transport http.RoundTripper) []entry {
	c := newBoundedClient(transport, releaseTagHosts...)
	tags, err := discoverReleaseTags(ctx, c)
	if err != nil {
		return []entry{releaseTagUncheckable("the release tags could not be listed from the GitHub API: " + err.Error())}
	}
	if len(tags) == 0 {
		return []entry{releaseTagUncheckable("the GitHub API names no release tags, so no tag's pin set is covered")}
	}
	tagged := make([]taggedPins, 0, len(tags))
	for _, tag := range tags {
		pins, err := extractTagPins(ctx, c, tag)
		tagged = append(tagged, taggedPins{tag: tag, pins: pins, err: err})
	}
	// One resolution per unique reference across all tags, keyed by
	// the canonical spelling so a riding tag cannot double-read.
	verdicts := make(map[string]refVerdict)
	entries := make([]entry, 0, len(tagged))
	for _, tp := range tagged {
		entries = append(entries, releaseTagEntry(ctx, c, tp, verdicts))
	}
	return entries
}

// refVerdict is one reference's resolution, shared by every tag and
// file that names it.
type refVerdict struct {
	resolution digestcheck.Resolution
	reason     string // unknown: why
	err        error  // a malformed reference: no request was issued
}

// resolveRef resolves ref once across the whole phase, memoized in
// verdicts by the reference's canonical spelling.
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
func releaseTagEntry(ctx context.Context, c *boundedClient, tp taggedPins, verdicts map[string]refVerdict) entry {
	e := entry{
		name:      "pinned image digest existence (released tag " + tp.tag + ")",
		enforcing: releaseTagEnforcing,
		bump:      releaseTagBump,
	}
	if tp.err != nil {
		e.pins = []string{"the tag's pin set was not read"}
		e.outcome = result{state: stateUnknown, reason: "the tag's source tarball could not be read: " + tp.err.Error()}
		return e
	}
	e.pins = make([]string, 0, len(tp.pins))
	for _, loc := range tp.pins {
		e.pins = append(e.pins, fmt.Sprintf("%s (%s)", loc.ref, loc.file))
	}
	if len(tp.pins) == 0 {
		e.pins = []string{"none found — the scan covers full host/repo@sha256:<64hex> string literals in the tag's non-test Go source"}
	}
	var missing, unpullable, unknowns []driftDetail
	resolved := 0
	for _, loc := range tp.pins {
		what := fmt.Sprintf("released tag %s, %s", tp.tag, loc.file)
		v := resolveRef(ctx, c, loc.ref, verdicts)
		switch {
		case v.err != nil:
			// A malformed reference in a released tag: historical
			// fact, reported as unknown — never a structural
			// failure the way a malformed pin in the checked-out
			// tree is.
			unknowns = append(unknowns, driftDetail{kind: driftUnreachableDigest, text: fmt.Sprintf("%s: %s could not be classified: %v", what, loc.ref, v.err)})
		case v.resolution == digestcheck.Missing:
			missing = append(missing, driftDetail{kind: driftMissingDigest, text: fmt.Sprintf("%s: %s no longer resolves — the registry answers that the manifest is unknown (404): every create pinned to %s via kind_ocp_version fails at rollout", what, loc.ref, tp.tag)})
		case v.resolution == digestcheck.Unpullable:
			unpullable = append(unpullable, driftDetail{kind: driftUnpullableDigest, text: fmt.Sprintf("%s: %s is not anonymously pullable — the registry refuses the read even with the anonymous token, and kind nodes pull anonymously: every create pinned to %s via kind_ocp_version fails at rollout", what, loc.ref, tp.tag)})
		case v.resolution == digestcheck.Unknown:
			unknowns = append(unknowns, driftDetail{kind: driftUnreachableDigest, text: fmt.Sprintf("%s: %s could not be classified: %s", what, loc.ref, v.reason)})
		default:
			resolved++
		}
	}
	switch total := len(tp.pins); {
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
		e.outcome = result{state: stateCurrent, reason: fmt.Sprintf("all %d pinned image digests resolve at their registries (quay.io, ghcr.io, docker.io), each read anonymously by digest, deduplicated across tags", total)}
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
		name:      "pinned image digest existence (released tags)",
		pins:      []string{"every release tag of stackrox/kind-ocp, discovered from the GitHub API at run time"},
		enforcing: releaseTagEnforcing,
		bump:      releaseTagBump,
		outcome:   result{state: stateUnknown, reason: reason},
	}
}

// discoverReleaseTags lists the repository's release tags from the
// GitHub API, oldest first. Any upstream trouble is an error the
// caller turns into the uncheckable entry.
func discoverReleaseTags(ctx context.Context, c *boundedClient) ([]string, error) {
	var tags []string
	seen := make(map[string]bool)
	for page := 1; page <= releaseTagPageLimit; page++ {
		body, err := c.get(ctx, fmt.Sprintf(kindOCPTagsURL, releaseTagPerPage, page))
		if err != nil {
			return nil, err
		}
		var listed []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(body, &listed); err != nil {
			return nil, fmt.Errorf("the tags answer is not the JSON array the GitHub API documents: %w", err)
		}
		for _, t := range listed {
			if releaseTagName.MatchString(t.Name) && !seen[t.Name] {
				seen[t.Name] = true
				tags = append(tags, t.Name)
			}
		}
		if len(listed) < releaseTagPerPage {
			break
		}
	}
	sort.Strings(tags)
	return tags, nil
}

// extractTagPins downloads one tag's tarball and extracts its pin
// set. A download or tarball failure is an error the caller turns
// into that tag's unknown reason; the tag's own coverage then stays
// advisory while every other tag reports.
func extractTagPins(ctx context.Context, c *boundedClient, tag string) ([]pinnedRefLocation, error) {
	body, err := c.get(ctx, kindOCPTarballURL+tag)
	if err != nil {
		return nil, err
	}
	return extractPinnedRefs(body)
}

// extractPinnedRefs scans one gzipped source tarball for full
// digest-pinned image references in its non-test Go source. The
// result is sorted by file, then reference, and deduplicated per
// (file, reference) — the same reference in two files is two report
// lines; the same reference twice in one file is one.
func extractPinnedRefs(tarball []byte) ([]pinnedRefLocation, error) {
	gz, err := gzip.NewReader(bytes.NewReader(tarball))
	if err != nil {
		return nil, fmt.Errorf("the tarball is not gzip data: %w", err)
	}
	tr := tar.NewReader(gz)
	found := make(map[pinnedRefLocation]bool)
	for {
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

// pinnedRefsInSource extracts every full digest-pinned image
// reference from one Go source file's string literals. go/scanner
// yields string literals as tokens and skips comments (mode 0), so a
// reference in a comment can never reach the pattern, and a released
// tag's source tokenizes — the scan is extraction, not compilation,
// and the scanner recovers past lexical errors on its own.
func pinnedRefsInSource(src []byte) []string {
	fset := token.NewFileSet()
	file := fset.AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, 0)
	var refs []string
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return refs
		}
		if tok != token.STRING {
			continue
		}
		value, err := strconv.Unquote(lit)
		if err != nil {
			continue
		}
		refs = append(refs, pinnedRefLiteral.FindAllString(value, -1)...)
	}
}
