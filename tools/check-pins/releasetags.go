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

// The release-tag digest coverage: consumers pin released versions
// through the action's kind_ocp_version input, but the existence gate
// reads only the checked-out tree, so a dead digest in a published tag
// would surface as consumer create failures with no warning. This
// phase discovers the PUBLISHED releases from the GitHub API at run
// time (the daily job's checkout is shallow and tagless) and scans
// ONLY the latest — the highest MAJOR.MINOR.PATCH among published
// tags, drafts and prereleases excluded (a tag is pushed before its
// release is published, docs/maintenance.md "Release binaries").
// Latest-only is an owner decision: an old tag's only reaction to a
// dead digest is retiring the release, which breaks pipelines that may
// still work; every old-tag remedy (upgrade, override a dead pin with
// a live digest) points at the latest release, so its pins are the
// ones the nightly verifies loudly.
//
// The scan is a string-literal scan — the same boundary the main-tree
// gate holds: go/scanner yields string literals and skips comments,
// and the pattern requires a registry host, so bare names, bare
// provenance digests, and references in comments or test files stay
// out. Three shapes are read: the complete host/repo@sha256:<64hex>
// literal; the pin tables' floating/digest pair, whose tag and digest
// split across two literals the literal pattern cannot see, rendered
// exactly the way the pin table's own DigestRef renders it; and the
// reviewed olm.yaml digest, which the tag's source freezes without
// naming the image its bytes deploy — mapped to that image as
// olmManifestImagePins records it.
//
// Missing and not-anonymously-pullable in the scanned tag fail the run
// (main.go's fail-loud pass), exactly like the checked-out tree's
// pins. Everything uncheckable is advisory: an unreadable tag or
// registry, a rate-limited GitHub API, or a malformed reference inside
// a released tag (historical fact, not a broken tool constant) all
// report unknown — the coverage is a check, never a refusal. Both
// GitHub endpoints address the canonical stackrox/kind-ocp home, so a
// renamed origin cannot move the coverage.

const (
	// The listing names the PUBLISHED releases, never the Git tags,
	// which exist before their release is published.
	kindOCPReleasesAPI = "https://api.github.com/repos/stackrox/kind-ocp/releases"
	kindOCPTarballURL  = "https://codeload.github.com/stackrox/kind-ocp/tar.gz/refs/tags/"
)

// releaseTagName matches one published release's tag: v-prefixed
// plain semver, the form the repository's VERSION file carries.
// Drafts and prereleases are already excluded by flag; a pre-release or
// build-suffixed tag_name stays out besides.
var releaseTagName = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// The host's dot keeps bare names and library images out; the digest's
// shape keeps provenance digests and shorter hashes out.
var pinnedRefLiteral = regexp.MustCompile(`[a-zA-Z0-9][a-zA-Z0-9.-]*\.[a-zA-Z0-9.-]+(?::[0-9]+)?(?:/[a-zA-Z0-9._-]+)+(?::[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127})?@sha256:[0-9a-f]{64}`)

// One allowlist for the whole phase — it builds its own client, so it
// widens no other entry's allowlist (quay.io and ghcr.io serve their
// own tokens).
var releaseTagHosts = []string{"api.github.com", "codeload.github.com", "quay.io", "ghcr.io", "registry-1.docker.io", "auth.docker.io"}

// releaseTagEnforcing and releaseTagBump are the report lines the
// released-tag entry carries: where the pin set comes from, and the
// remedy the scanned tag's dead digest has.
const releaseTagEnforcing = "the latest published release's own source tree — api.github.com lists the published releases (stackrox/kind-ocp, the canonical home; drafts and prereleases excluded), the highest MAJOR.MINOR.PATCH tag_name is selected by numeric comparison, codeload.github.com serves that tag's tarball, and every full host/repo@sha256:<64hex> string literal, Floating/Digest (or lowercase floating/digest) pin-table pair, and reviewed OLM manifest digest mapped to its verified operator image in the tag's non-test Go source is resolved by digest at its registry through internal/digestcheck, deduplicated within the tag"

const releaseTagBump = "remedy: a new kind-ocp release, which re-pins what died and moves the scan to it (released tags never move, ruleset 29674398) — this entry covers the latest tag only, the one every remedy points at; an older tag's dead digests are recorded knowledge (docs/maintenance.md), and a consumer pinned to one upgrades or overrides the dead pin with a live digest (docs/reference.md, 'Configuration'); the checked-out tree's own pins stay under the internal/ existence entry"

type pinnedRefLocation struct {
	file string
	ref  string
}

// Never fails the run by itself: discovery, tarball, and upstream
// trouble all classify unknown; only the fail-loud pass in main.go
// reads the missing and not-anonymously-pullable details.
func checkReleaseTagPins(ctx context.Context, transport http.RoundTripper) []entry {
	c := newBoundedClient(transport, releaseTagHosts...)
	tag, err := discoverLatestReleaseTag(ctx, c)
	if err != nil {
		return []entry{releaseTagUncheckable("the published releases could not be listed from the GitHub API: " + err.Error())}
	}
	if tag == "" {
		return []entry{releaseTagUncheckable("no canonical-semver release tag was discovered among the published releases, so no tag's pin set is covered")}
	}
	pins, err := extractTagPins(ctx, c, tag)
	// One resolution per unique reference within the tag.
	verdicts := make(map[string]refVerdict)
	return []entry{releaseTagEntry(ctx, c, tag, pins, err, verdicts)}
}

type refVerdict struct {
	resolution digestcheck.Resolution
	reason     string // unknown: why
	err        error  // a malformed reference: no request was issued
}

// Resolves ref once per scanned tag, memoized by canonical spelling.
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
			// Historical fact in a released tag, reported as unknown —
			// never a structural failure the way a malformed pin in the
			// checked-out tree is.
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

// Missing outranks not-anonymously-pullable, matching the existence
// gate's aggregation.
func releaseTagFailureState(missing, unpullable, unknowns []driftDetail, resolved, total int) (state, string) {
	state := stateUnpullable
	if len(missing) > 0 {
		state = stateMissing
	}
	return state, fmt.Sprintf("%d of %d pinned image digests resolve; %d missing, %d not anonymously pullable, %d unknown",
		resolved, total, len(missing), len(unpullable), len(unknowns))
}

// The single entry when no tag could be covered at all: advisory — the
// run fails only through its own dead digests, never here.
func releaseTagUncheckable(reason string) entry {
	return entry{
		name:      "pinned image digest existence (latest released tag)",
		pins:      []string{"the latest published release's tag of stackrox/kind-ocp, discovered from the GitHub API at run time"},
		enforcing: releaseTagEnforcing,
		bump:      releaseTagBump,
		outcome:   result{state: stateUnknown, reason: reason},
	}
}

// The tag of the repository's LATEST PUBLISHED release, or "" when
// the published releases carry no canonical-semver tag. The walk
// assumes nothing about the listing's order: the best tag is tracked
// by version and returned after the final page. The published listing
// — never the Git tags and never the latest-release endpoint, whose
// order proves nothing about the semantic maximum — is the record,
// because a tag is pushed before its release is published.
//
// Comparison is golang.org/x/mod/semver: numeric per component, never
// lexicographic (v0.10.0 outranks v0.9.0) and never through int (a
// component past int's range still compares). A candidate needs the
// plain tag shape and canonical semver both: the listing regex admits
// zero-padded names like v00.4.4, which semver.IsValid skips, so the
// same version cannot win by spelling. A listing still full at the
// page bound is an error: a truncated listing cannot prove the latest.
func discoverLatestReleaseTag(ctx context.Context, c *boundedClient) (string, error) {
	latest := ""
	for page := 1; page <= maxListingPages; page++ {
		body, err := c.get(ctx, releasesListingURL(kindOCPReleasesAPI, page))
		if err != nil {
			return "", err
		}
		// The JSON literal null decodes into a nil slice without an
		// error and would end the walk early, so a nil slice is refused
		// too; an entry omitting a flag is not the reviewed shape
		// either — reading the omission as false would fabricate a
		// published release.
		var listed []githubRelease
		if err := json.Unmarshal(body, &listed); err != nil || listed == nil {
			return "", fmt.Errorf("the release listing page is not a JSON array")
		}
		for _, release := range listed {
			if release.TagName == "" || release.Draft == nil || release.Prerelease == nil {
				return "", fmt.Errorf("the release listing carries an entry without the fields the latest-release selection reads (tag_name, draft, prerelease)")
			}
			if *release.Draft || *release.Prerelease {
				continue
			}
			if !releaseTagName.MatchString(release.TagName) || !semver.IsValid(release.TagName) {
				continue
			}
			if latest == "" || semver.Compare(release.TagName, latest) > 0 {
				latest = release.TagName
			}
		}
		if len(listed) < releasesPerPage {
			return latest, nil
		}
	}
	return "", fmt.Errorf("the release listing is longer than %d pages of %d releases: a truncated listing cannot prove the latest", maxListingPages, releasesPerPage)
}

// A download or tarball failure is an error the caller turns into the
// tag's unknown reason.
func extractTagPins(ctx context.Context, c *boundedClient, tag string) ([]pinnedRefLocation, error) {
	body, err := c.get(ctx, kindOCPTarballURL+tag)
	if err != nil {
		return nil, err
	}
	return extractPinnedRefs(ctx, body)
}

// The HTTP cap bounds only the compressed body, so the decompressed
// stream gets its own hard limit; past it, the tag reports unknown.
const releaseTagDecompressLimit = 256 << 20

// Scans one gzipped source tarball for digest-pinned references in its
// non-test Go source. Sorted by file then reference, deduplicated per
// (file, reference): the same reference in two files is two report
// lines, twice in one file is one.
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
		// the report names the repository-relative path.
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

var pairDigestValue = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Maps the reviewed olm.yaml digest a released tag's olm layer freezes
// to the operator image those verified bytes deploy: the tag's source
// pins the release by manifest digest alone — the image its
// Deployments run never appears as a literal — and the OLM source
// check verifies the manifest still hashes to that digest in the same
// run, so a tag freezing the same digest deploys the same image.
//
// shortcut: only the default release's olm.yaml digest is mapped; when
// DefaultVersion moves, carry the superseded digest→image pair here so
// tags pinning the old release keep their coverage.
var olmManifestImagePins = map[string]string{
	olm.ReviewedReleaseDigests()[olmOlmFile]: olm.DefaultOperatorImage,
}

// Extracts every digest-pinned image reference from one Go source
// file: full host/repo@sha256:<64hex> literals, pin-table
// Floating/Digest pairs, and the OLM manifest digests mapped above.
// go/scanner yields string literals as tokens and skips comments
// (mode 0), so a reference in a comment can never reach the pattern,
// and the scanner recovers past lexical errors on its own — the scan
// is extraction, not compilation.
func pinnedRefsInSource(src []byte) []string {
	fset := token.NewFileSet()
	file := fset.AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, 0)
	var refs []string
	// The pin-table field key whose value the next string literal
	// holds; only a field key followed by its key-value colon opens a
	// slot.
	var expectField string
	// The pending Floating value of an unterminated pair, cleared at
	// every composite literal's opening brace so a pair can only form
	// inside the single literal that holds both fields.
	var floating string
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return refs
		}
		switch tok {
		case token.IDENT:
			expectField = ""
			// Both spellings open the same slot: the tables are
			// capitalized today, the oldest tags' catalog tool spelled
			// them lowercase.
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
			// precedes it: a full reference under a floating or digest
			// key is still a pin.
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

// Renders one pin-table pair as the immutable reference the released
// tag's own DigestRef deploys. ok is false when the rendered reference
// is not the full host/repo@sha256:<64hex> shape the literal scan
// itself requires — so a stray pair-shaped struct or a malformed
// historical pin cannot steer a probe.
func pairRef(floating, digest string) (string, bool) {
	if floating == "" || !pairDigestValue.MatchString(digest) {
		return "", false
	}
	rest, _, _ := strings.Cut(floating, "@")
	rest, _, _ = strings.Cut(rest, ":")
	ref := rest + "@" + digest
	return ref, pinnedRefLiteral.FindString(ref) == ref
}
