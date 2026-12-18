package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stackrox/kind-ocp/internal/digestcheck"
	"github.com/stackrox/kind-ocp/internal/layers/olm"
)

// The release-tag coverage's hermetic suite: tag discovery and its
// pagination, the latest-only selection (numeric per component),
// the tarball string-literal extraction boundary, the single-tag
// classification with within-tag deduplication, the advisory
// unknowns (a rate-limited GitHub API, an unreadable tarball, a
// registry the check does not read), and the run-level fail-loud
// exit — each asserted against the requests it actually made.

// releaseTagFixtureRefA/B are fabricated references on fixture
// repositories, so no canned URL can collide with a real pin's.
var (
	releaseTagFixtureRefA = "quay.io/fixture/tag-scan@sha256:" + strings.Repeat("a", 64)
	releaseTagFixtureRefB = "quay.io/fixture/tag-scan-b@sha256:" + strings.Repeat("b", 64)
)

// releaseTagTestClient builds the phase's client over the fake
// transport with its production allowlist and bounds, replacing the
// sleeper and clock so retry paths don't wait in real time.
func releaseTagTestClient(tr *fakeTransport) *boundedClient {
	c := newBoundedClient(tr, releaseTagHosts...)
	c.sleep = (&recordedSleeper{}).sleep
	c.now = (&pinnedClock{t: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}).now
	return c
}

// tagTarball renders one tag's source tarball over the given
// repository-relative Go files.
func tagTarball(tag string, files map[string]string) string {
	prefixed := make(map[string]string, len(files))
	for name, body := range files {
		prefixed["kind-ocp-"+strings.TrimPrefix(tag, "v")+"/"+name] = body
	}
	return gzippedTar(prefixed)
}

// tagGoSource renders one Go source file declaring the given
// constants; a comment line is optional filler the scanner must skip.
func tagGoSource(ref string, comment string) string {
	src := fmt.Sprintf("package fixture\n\nconst Pinned = %q\n", ref)
	if comment != "" {
		src += fmt.Sprintf("\n// a comment naming %q stays out\nconst Other = \"x\"\n", comment)
	}
	return src
}

// TestExtractPinnedRefs pins the extraction boundary: only full
// host/repo@sha256:<64hex> string literals, Floating/Digest
// pin-table pairs (either spelling), and the reviewed OLM manifest
// digest in non-test Go source are pins — comments, test files,
// bare provenance digests, bare names, non-Go files, and
// pair-shaped fragments stay out, and a pair forms only inside the
// single composite literal that holds both fields — with one line
// per (file, reference), sorted, and deduplicated within a file.
func TestExtractPinnedRefs(t *testing.T) {
	refQuoted := "quay.io/fixture/quoted@sha256:" + strings.Repeat("1", 64)
	refBackquoted := "quay.io/fixture/backquoted@sha256:" + strings.Repeat("2", 64)
	refRidingTag := "docker.io/library/golang:1.27.4-alpine@sha256:" + strings.Repeat("3", 64)
	refOtherFile := "quay.io/fixture/other-file@sha256:" + strings.Repeat("4", 64)
	refInComment := "quay.io/fixture/comment@sha256:" + strings.Repeat("5", 64)
	refInTest := "quay.io/fixture/test-file@sha256:" + strings.Repeat("6", 64)
	pairFloating := "quay.io/fixture/pair:v9.9.9"
	pairRendered := "quay.io/fixture/pair@sha256:" + strings.Repeat("9", 64)
	lowerPairFloating := "quay.io/fixture/lower-pair:v0.1.0"
	lowerPairRendered := "quay.io/fixture/lower-pair@sha256:" + strings.Repeat("d", 64)
	refUnderFloatingField := "quay.io/fixture/under-floating@sha256:" + strings.Repeat("c", 64)
	refUnderDigestField := "quay.io/fixture/under-digest@sha256:" + strings.Repeat("f", 64)
	pins := map[string]string{
		"internal/layers/machineconfig/pins.go": "package machineconfig\n\n" +
			"// OperatorImage is pinned: " + refInComment + "\n" +
			fmt.Sprintf("const OperatorImage = %q\n", refQuoted) +
			fmt.Sprintf("const OperatorImageAgain = %q\n", refQuoted) +
			fmt.Sprintf("const Raw = `%s`\n", refBackquoted) +
			fmt.Sprintf("const BareDigest = %q\n", "sha256:"+strings.Repeat("7", 64)) +
			fmt.Sprintf("const BareName = %q\n", "kindest/node@sha256:"+strings.Repeat("8", 64)),
		"internal/layers/machineconfig/pins_test.go": fmt.Sprintf("package machineconfig\n\nconst Fixture = %q\n", refInTest),
		"config/defaults.go":                         fmt.Sprintf("package config\n\nconst DefaultBuilder = %q\n", refRidingTag),
		"internal/other/pins.go":                     fmt.Sprintf("package other\n\nconst Pinned = %q\n", refOtherFile),
		// The pin tables' Floating/Digest pair: rendered with the
		// floating tag cut, exactly the way the released tag's own
		// DigestRef deploys it. The broken shapes stay out — a
		// digest that is not a full sha256, a Digest with no pending
		// Floating, and the var/const forms whose identifier is not
		// a composite-literal field key.
		"internal/layers/monitoring/monitoringpins/pins.go": "package monitoringpins\n\n" +
			"type ImagePin struct{ Floating, Digest string }\n\n" +
			"var ImagePins = []ImagePin{\n" +
			fmt.Sprintf("\t{Floating: %q, Digest: %q},\n", pairFloating, "sha256:"+strings.Repeat("9", 64)) +
			fmt.Sprintf("\t{Floating: %q, Digest: %q},\n", "quay.io/fixture/short-digest:v1", "sha256:deadbeef") +
			fmt.Sprintf("\t{Digest: %q},\n", "sha256:"+strings.Repeat("a", 64)) +
			"}\n\n" +
			fmt.Sprintf("var Floating = %q\n", "quay.io/fixture/orphan:v1") +
			fmt.Sprintf("const Digest = %q\n", "sha256:"+strings.Repeat("b", 64)),
		// The oldest tags' catalog tool spelled the pair fields
		// lowercase (v0.1.0's imagePin); the pair renders the same
		// way. The unclosed floating value and the digest in the
		// next literal stay unpaired — the brace clears the slot —
		// and a complete reference under a pair field name is still
		// scanned as a literal.
		"tools/pin-compliance-catalog/main.go": "package main\n\n" +
			"type imagePin struct{ floating, digest string }\n\n" +
			"var imagePins = []imagePin{\n" +
			fmt.Sprintf("\t{floating: %q, digest: %q},\n", lowerPairFloating, "sha256:"+strings.Repeat("d", 64)) +
			fmt.Sprintf("\t{floating: %q},\n", "quay.io/fixture/unclosed:v1") +
			fmt.Sprintf("\t{digest: %q},\n", "sha256:"+strings.Repeat("e", 64)) +
			fmt.Sprintf("\t{floating: %q},\n", refUnderFloatingField) +
			fmt.Sprintf("\t{digest: %q},\n", refUnderDigestField) +
			"}\n",
		"assets/webhook.yaml": "image: " + refInComment + "\n",
	}
	got, err := extractPinnedRefs(context.Background(), []byte(tagTarball("v9.9.9", pins)))
	if err != nil {
		t.Fatalf("extractPinnedRefs: %v", err)
	}
	want := []pinnedRefLocation{
		{file: "config/defaults.go", ref: refRidingTag},
		{file: "internal/layers/machineconfig/pins.go", ref: refBackquoted},
		{file: "internal/layers/machineconfig/pins.go", ref: refQuoted},
		{file: "internal/layers/monitoring/monitoringpins/pins.go", ref: pairRendered},
		{file: "internal/other/pins.go", ref: refOtherFile},
		{file: "tools/pin-compliance-catalog/main.go", ref: lowerPairRendered},
		{file: "tools/pin-compliance-catalog/main.go", ref: refUnderDigestField},
		{file: "tools/pin-compliance-catalog/main.go", ref: refUnderFloatingField},
	}
	if len(got) != len(want) {
		t.Fatalf("extracted %d pins, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("pin %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	for _, ref := range got {
		if strings.Contains(ref.ref, "unclosed") {
			t.Errorf("a pair formed across composite literals: %+v", ref)
		}
	}
	if _, err := extractPinnedRefs(context.Background(), []byte("not gzip data")); err == nil {
		t.Error("a non-gzip tarball extracted, want the read error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := extractPinnedRefs(ctx, []byte(tagTarball("v9.9.9", pins))); err == nil {
		t.Error("a cancelled context still extracted, want the context error")
	}
}

// TestDiscoverLatestReleaseTag pins the listing walk: only
// v-prefixed plain-semver names of PUBLISHED releases can win — a
// draft or a prerelease sits out by its flag alone — a full page
// requests the next, and a short page ends the walk. The winner
// v0.10.0 sits on page two above the lexicographic trap v0.9.0, so
// the walk must reach it and compare numerically; the draft v0.99.0
// and the prerelease v1.3.0-rc1 above it never displace it, and the
// published weekly-drift tag name can never win by shape.
func TestDiscoverLatestReleaseTag(t *testing.T) {
	// Page one carries a full page of 100 published releases (99
	// numbered plus v0.1.0 — the API never returns more than
	// per_page), so the walk requests page two; the short page ends
	// it.
	full := make([]githubRelease, 0, releasesPerPage)
	for i := 0; i < releasesPerPage-1; i++ {
		full = append(full, stableRelease(fmt.Sprintf("v0.0.%d", i)))
	}
	full = append(full, stableRelease("v0.1.0"))
	short := []githubRelease{
		stableRelease("v0.10.0"),
		stableRelease("v0.9.0"),
		prereleaseTag("v1.3.0-rc1"),
		draftRelease("v0.99.0"),
		stableRelease("weekly-drift"),
	}
	files := map[string]fakeResponse{
		releasesListingURL(kindOCPReleasesAPI, 1): {status: 200, body: releaseListingJSON(full...)},
		releasesListingURL(kindOCPReleasesAPI, 2): {status: 200, body: releaseListingJSON(short...)},
	}
	tr := &fakeTransport{queues: map[string][]fakeResponse{}, files: files}
	got, err := discoverLatestReleaseTag(context.Background(), releaseTagTestClient(tr))
	if err != nil {
		t.Fatalf("discoverLatestReleaseTag: %v", err)
	}
	if got != "v0.10.0" {
		t.Errorf("the latest tag is %q, want v0.10.0 — the walk must reach page two, compare numerically (v0.10.0 outranks v0.9.0), and keep the unpublished v0.99.0 and the rc out", got)
	}
	if !tr.requested(releasesListingURL(kindOCPReleasesAPI, 2)) {
		t.Error("a full page did not continue the walk to page two")
	}
	if tr.requested(releasesListingURL(kindOCPReleasesAPI, 3)) {
		t.Error("a short page did not end the walk; page 3 was requested")
	}
}

// TestDiscoverLatestReleaseTagComparison pins the numeric selection
// rule on all three components through the walk: past-single-digit
// minors, patches, and majors — each a case lexicographic order gets
// wrong — plus the traps an int-triple selector falls into: a
// zero-padded name passes the listing regex but is not canonical
// semver, and a component past int's range must still win.
// Duplicates are inert (a strict greater-than never displaces an
// equal version); no tie case exists, because canonical semver
// spells each version exactly one way. The empty result means the
// published releases carried no canonical-semver tag.
func TestDiscoverLatestReleaseTagComparison(t *testing.T) {
	for _, tc := range []struct {
		listed []string
		want   string
	}{
		{[]string{"v0.10.0", "v0.9.0"}, "v0.10.0"},
		{[]string{"v1.2.9", "v1.2.10", "v1.2.2"}, "v1.2.10"},
		{[]string{"v9.0.0", "v10.0.0"}, "v10.0.0"},
		{[]string{"v2.0.0", "v2.0.1", "v1.99.99"}, "v2.0.1"},
		{[]string{"v00.4.4", "v0.4.4"}, "v0.4.4"},
		{[]string{"v0.4.4", "v00.4.4"}, "v0.4.4"},
		{[]string{"v0.4.4", "v0.4.4", "v0.4.3"}, "v0.4.4"},
		{[]string{"v18446744073709551616.0.0", "v0.4.4"}, "v18446744073709551616.0.0"},
		{[]string{"v0.4.4", "v18446744073709551616.0.0"}, "v18446744073709551616.0.0"},
		{[]string{"v00.4.4"}, ""},
		{[]string{}, ""},
	} {
		published := make([]githubRelease, 0, len(tc.listed))
		for _, name := range tc.listed {
			published = append(published, stableRelease(name))
		}
		tr := &fakeTransport{queues: map[string][]fakeResponse{}, files: map[string]fakeResponse{
			releasesListingURL(kindOCPReleasesAPI, 1): {status: 200, body: releaseListingJSON(published...)},
		}}
		got, err := discoverLatestReleaseTag(context.Background(), releaseTagTestClient(tr))
		if err != nil {
			t.Fatalf("listed %v: %v", tc.listed, err)
		}
		if got != tc.want {
			t.Errorf("listed %v: the latest tag is %q, want %q", tc.listed, got, tc.want)
		}
	}
}

// TestCheckReleaseTagPinsSelectsCanonicalLatest pins the two
// selection traps through the scan: a zero-padded v00.4.4 passes the
// listing regex but is not canonical semver, so v0.4.4 is scanned
// whichever order the API lists them in, and a valid tag whose
// major component passes int's range must still win over v0.4.4 — an
// int-triple selector drops it in both orders. The winning tag's
// tarball alone is requested. When the published releases carry no
// canonical-semver tag — only drafts and prereleases, a lone
// zero-padded release, or an empty listing — the coverage reports
// the advisory unknown entry and reads no tarball.
func TestCheckReleaseTagPinsSelectsCanonicalLatest(t *testing.T) {
	listingURL := releasesListingURL(kindOCPReleasesAPI, 1)
	for _, tc := range []struct {
		listed []string
		scan   string // the tag whose tarball the scan must read alone
	}{
		{[]string{"v00.4.4", "v0.4.4"}, "v0.4.4"},
		{[]string{"v0.4.4", "v00.4.4"}, "v0.4.4"},
		{[]string{"v18446744073709551616.0.0", "v0.4.4"}, "v18446744073709551616.0.0"},
	} {
		published := make([]githubRelease, 0, len(tc.listed))
		for _, name := range tc.listed {
			published = append(published, stableRelease(name))
		}
		files := map[string]fakeResponse{
			listingURL:                  {status: 200, body: releaseListingJSON(published...)},
			kindOCPTarballURL + tc.scan: {status: 200, body: tagTarball(tc.scan, nil)},
		}
		tr := &fakeTransport{queues: map[string][]fakeResponse{}, files: files}
		entries := checkReleaseTagPins(context.Background(), tr)
		if len(entries) != 1 {
			t.Fatalf("listed %v: the phase returned %d entries, want one", tc.listed, len(entries))
		}
		if want := "pinned image digest existence (released tag " + tc.scan + ")"; entries[0].name != want {
			t.Errorf("listed %v: the entry is %q, want the scan of %s alone", tc.listed, entries[0].name, tc.scan)
		}
		if !tr.requested(kindOCPTarballURL + tc.scan) {
			t.Errorf("listed %v: the winning tag %s had no tarball requested", tc.listed, tc.scan)
		}
		for _, tag := range tc.listed {
			if tag != tc.scan && tr.requested(kindOCPTarballURL+tag) {
				t.Errorf("listed %v: the skipped tag %s had its tarball requested", tc.listed, tag)
			}
		}
	}
	for _, tc := range []struct {
		name    string
		listing string
	}{
		{"only a draft and a prerelease", releaseListingJSON(prereleaseTag("v0.4.5"), draftRelease("v0.4.4"))},
		{"only a zero-padded release", releaseListingJSON(stableRelease("v00.4.4"))},
		{"an empty listing", "[]"},
	} {
		tr := &fakeTransport{queues: map[string][]fakeResponse{}, files: map[string]fakeResponse{
			listingURL: {status: 200, body: tc.listing},
		}}
		entries := checkReleaseTagPins(context.Background(), tr)
		if len(entries) != 1 {
			t.Fatalf("%s: the phase returned %d entries, want the single advisory unknown", tc.name, len(entries))
		}
		if entries[0].outcome.state != stateUnknown {
			t.Errorf("%s: the entry is %v, want the advisory unknown", tc.name, entries[0].outcome.state)
		}
		if !strings.Contains(entries[0].outcome.reason, "no canonical-semver release tag") {
			t.Errorf("%s: the unknown reason does not name the selection failure: %s", tc.name, entries[0].outcome.reason)
		}
		if got := tr.requestCount(); got != 1 {
			t.Errorf("%s: the phase made %d requests, want the listing alone", tc.name, got)
		}
	}
}

// TestCheckReleaseTagPinsScansOnlyTheLatestTag pins the latest-only
// scope and the within-tag classification: with v9.8.7 and v9.9.9
// discovered, only v9.9.9 is scanned — its tarball alone is fetched —
// one resolution per unique reference however many files name it,
// and the missing detail naming tag, source file, and digest.
func TestCheckReleaseTagPinsScansOnlyTheLatestTag(t *testing.T) {
	sharedURL, _, _, err := digestcheck.PinnedDigestURL(releaseTagFixtureRefA)
	if err != nil {
		t.Fatalf("the fixture ref does not parse: %v", err)
	}
	deadURL, _, _, err := digestcheck.PinnedDigestURL(releaseTagFixtureRefB)
	if err != nil {
		t.Fatalf("the fixture ref does not parse: %v", err)
	}
	files := map[string]fakeResponse{
		releasesListingURL(kindOCPReleasesAPI, 1): {status: 200, body: releaseListingJSON(stableRelease("v9.9.9"), stableRelease("v9.8.7"))},
		// The v9.8.7 tarball is deliberately absent: any request for
		// it fails the fake transport, so the older tag cannot be
		// scanned silently.
		kindOCPTarballURL + "v9.9.9": {status: 200, body: tagTarball("v9.9.9", map[string]string{
			"internal/layers/machineconfig/pins.go": tagGoSource(releaseTagFixtureRefA, ""),
			"internal/layers/serviceca/pins.go":     tagGoSource(releaseTagFixtureRefA, ""),
			"internal/layers/olm/olm.go":            tagGoSource(releaseTagFixtureRefB, ""),
		})},
		sharedURL: {status: 200, body: manifestWithLayers("canned release-tag fixture body")},
		deadURL:   {status: 404, body: `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`},
	}
	tr := &fakeTransport{queues: map[string][]fakeResponse{}, files: files}
	entries := checkReleaseTagPins(context.Background(), tr)
	if len(entries) != 1 {
		t.Fatalf("the phase returned %d entries, want the one for the latest tag alone", len(entries))
	}
	missing := entries[0]
	if missing.name != "pinned image digest existence (released tag v9.9.9)" {
		t.Errorf("the entry is %q, want the latest tag v9.9.9", missing.name)
	}
	if missing.outcome.state != stateMissing {
		t.Errorf("v9.9.9 is %v, want missing: %s", missing.outcome.state, missing.outcome.reason)
	}
	if got, want := missing.outcome.reason, "2 of 3 pinned image digests resolve; 1 missing, 0 not anonymously pullable, 0 unknown"; got != want {
		t.Errorf("the missing reason is %q, want %q", got, want)
	}
	if len(missing.outcome.details) != 1 {
		t.Fatalf("the missing entry carries %d details, want 1", len(missing.outcome.details))
	}
	for _, want := range []string{
		"released tag v9.9.9, internal/layers/olm/olm.go: " + releaseTagFixtureRefB,
		"no longer resolves — the registry answers that the manifest is unknown (404)",
		"every workload that must pull it fails",
		"a create pinned to v9.9.9 via kind_ocp_version that deploys this pin pulls it",
	} {
		if !strings.Contains(missing.outcome.details[0].text, want) {
			t.Errorf("the missing detail is missing %q: %s", want, missing.outcome.details[0].text)
		}
	}
	if missing.outcome.details[0].kind != driftMissingDigest {
		t.Errorf("the missing detail's kind is %q, want %q", missing.outcome.details[0].kind, driftMissingDigest)
	}
	// One listing, the latest tag's tarball alone, and one resolution
	// per unique reference: the shared reference is read once however
	// many files name it, and the older tag's tarball is never read.
	if tr.requested(kindOCPTarballURL + "v9.8.7") {
		t.Error("the older tag's tarball was requested, want the latest tag alone scanned")
	}
	if got, want := tr.requestCount(), 4; got != want {
		t.Errorf("the phase made %d requests, want %d (the listing, the latest tag's tarball, and one read per unique reference)", got, want)
	}
	// The pins lines name the reference and the file that holds it;
	// the shared reference is one line per file that holds it.
	if got, want := missing.pins[0], releaseTagFixtureRefA+" (internal/layers/machineconfig/pins.go)"; got != want {
		t.Errorf("the pin line is %q, want %q", got, want)
	}
	if got, want := missing.pins[1], releaseTagFixtureRefB+" (internal/layers/olm/olm.go)"; got != want {
		t.Errorf("the pin line is %q, want %q", got, want)
	}
	if got, want := missing.pins[2], releaseTagFixtureRefA+" (internal/layers/serviceca/pins.go)"; got != want {
		t.Errorf("the pin line is %q, want %q", got, want)
	}
}

// TestCheckReleaseTagPinsUnpullableTag pins the not-anonymously-
// pullable classification: a registry that refuses the read even
// after the anonymous token handshake fails the tag's entry, with
// the detail naming the refusal.
func TestCheckReleaseTagPinsUnpullableTag(t *testing.T) {
	manifestURL, repo, auth, err := digestcheck.PinnedDigestURL(releaseTagFixtureRefA)
	if err != nil {
		t.Fatalf("the fixture ref does not parse: %v", err)
	}
	queues := map[string][]fakeResponse{
		manifestURL: {{status: 401, body: `{"errors":[{"code":"UNAUTHORIZED"}]}`}, {status: 401, body: `{"errors":[{"code":"UNAUTHORIZED"}]}`}},
	}
	files := map[string]fakeResponse{
		releasesListingURL(kindOCPReleasesAPI, 1): {status: 200, body: releaseListingJSON(stableRelease("v9.8.7"))},
		kindOCPTarballURL + "v9.8.7": {status: 200, body: tagTarball("v9.8.7", map[string]string{
			"internal/layers/machineconfig/pins.go": tagGoSource(releaseTagFixtureRefA, ""),
		})},
		digestcheck.AnonymousTokenURL(*auth, repo): {status: 200, body: quayTokenJSON("fixture-anonymous-token")},
	}
	tr := &fakeTransport{queues: queues, files: files}
	entries := checkReleaseTagPins(context.Background(), tr)
	if len(entries) != 1 {
		t.Fatalf("the phase returned %d entries, want one", len(entries))
	}
	if entries[0].outcome.state != stateUnpullable {
		t.Errorf("the tag is %v, want not-anonymously-pullable: %s", entries[0].outcome.state, entries[0].outcome.reason)
	}
	if !strings.Contains(entries[0].outcome.details[0].text, "is not anonymously pullable — the registry refuses the read even with the anonymous token") {
		t.Errorf("the detail does not name the refusal: %s", entries[0].outcome.details[0].text)
	}
}

// TestCheckReleaseTagPinsUncheckableAdvisory pins the advisory side:
// a rate-limited GitHub API, a tarball that will not serve, a
// registry outside the reviewed three, and a malformed reference in
// the released tag all report unknown with the reason — never a run
// failure, and never a request to an unreviewed host.
func TestCheckReleaseTagPinsUncheckableAdvisory(t *testing.T) {
	tagsURL := releasesListingURL(kindOCPReleasesAPI, 1)
	rateLimited := http.Header{"X-RateLimit-Remaining": {"0"}, "X-RateLimit-Reset": {"1795780830"}}
	throttled := &fakeTransport{
		queues: map[string][]fakeResponse{
			tagsURL: {
				{status: 403, header: rateLimited},
				{status: 403, header: rateLimited},
				{status: 403, header: rateLimited},
				{status: 403, header: rateLimited},
			},
		},
		files: map[string]fakeResponse{},
	}
	entries := checkReleaseTagPins(context.Background(), throttled)
	if len(entries) != 1 {
		t.Fatalf("a throttled listing produced %d entries, want the single coverage entry", len(entries))
	}
	if entries[0].name != "pinned image digest existence (latest released tag)" {
		t.Errorf("the coverage entry is named %q", entries[0].name)
	}
	if entries[0].outcome.state != stateUnknown {
		t.Errorf("a throttled listing classified %v, want unknown", entries[0].outcome.state)
	}
	if !strings.Contains(entries[0].outcome.reason, "could not be listed from the GitHub API") {
		t.Errorf("the unknown reason does not name the listing failure: %s", entries[0].outcome.reason)
	}

	// The latest tag's tarball answers 404: the entry reports unknown
	// naming the tarball — advisory, never a run failure.
	files := map[string]fakeResponse{
		tagsURL:                      {status: 200, body: releaseListingJSON(stableRelease("v9.9.9"))},
		kindOCPTarballURL + "v9.9.9": {status: 404, body: "not found"},
	}
	tr := &fakeTransport{queues: map[string][]fakeResponse{}, files: files}
	entries = checkReleaseTagPins(context.Background(), tr)
	if len(entries) != 1 {
		t.Fatalf("the phase returned %d entries, want one", len(entries))
	}
	if entries[0].outcome.state != stateUnknown || !strings.Contains(entries[0].outcome.reason, "tarball could not be read") {
		t.Errorf("the unreadable tag is %v (%s), want unknown naming the tarball", entries[0].outcome.state, entries[0].outcome.reason)
	}

	// A reference on a registry the check does not read, and a
	// malformed one: unknown with the reason, and no request ever
	// addresses the unreviewed host.
	offTable := "gcr.io/fixture/off-table@sha256:" + strings.Repeat("d", 64)
	malformed := "quay.io/UPPER/Case@sha256:" + strings.Repeat("e", 64)
	files = map[string]fakeResponse{
		tagsURL: {status: 200, body: releaseListingJSON(stableRelease("v9.8.7"))},
		kindOCPTarballURL + "v9.8.7": {status: 200, body: tagTarball("v9.8.7", map[string]string{
			"internal/layers/machineconfig/pins.go": tagGoSource(offTable, ""),
			"internal/layers/olm/olm.go":            tagGoSource(malformed, ""),
		})},
	}
	tr = &fakeTransport{queues: map[string][]fakeResponse{}, files: files}
	entries = checkReleaseTagPins(context.Background(), tr)
	if len(entries) != 1 {
		t.Fatalf("the phase returned %d entries, want one", len(entries))
	}
	if entries[0].outcome.state != stateUnknown {
		t.Errorf("the tag is %v, want unknown: %s", entries[0].outcome.state, entries[0].outcome.reason)
	}
	if len(entries[0].outcome.details) != 2 {
		t.Fatalf("the tag carries %d details, want one per uncheckable reference", len(entries[0].outcome.details))
	}
	if !strings.Contains(entries[0].outcome.details[0].text, "not one of the reviewed sources") {
		t.Errorf("the off-table detail does not name the reviewed-sources refusal: %s", entries[0].outcome.details[0].text)
	}
	if !strings.Contains(entries[0].outcome.details[1].text, "could not be classified") {
		t.Errorf("the malformed-reference detail does not name its reason: %s", entries[0].outcome.details[1].text)
	}
	if tr.requestedMatching("gcr.io") {
		t.Error("a request addressed the unreviewed registry")
	}
}

// TestRunFailsWhenAReleasedTagDigestIsMissing pins the fail-loud exit
// over a released tag: run() fails naming the tag, the source file,
// and the digest, after rendering the full report — the main tree's
// own entries stay current, so the refusal comes from the tag
// coverage alone (the gap-a scenario: v0.4.2's dead digest while the
// checked-out tree stays green).
func TestRunFailsWhenAReleasedTagDigestIsMissing(t *testing.T) {
	tr := cannedSourcesTransport(t)
	manifestURL, _, _, err := digestcheck.PinnedDigestURL(releaseTagFixtureRefA)
	if err != nil {
		t.Fatalf("the fixture ref does not parse: %v", err)
	}
	tr.files[manifestURL] = fakeResponse{status: 404, body: `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`}

	var b strings.Builder
	err = run(context.Background(), &b, nil, realRepoFiles(), tr)
	if err == nil {
		t.Fatal("run exited nil with a dead released-tag digest, want the fail-loud refusal")
	}
	for _, want := range []string{
		"pinned image digest(s) no longer resolve",
		"released tag v9.9.9",
		"internal/layers/machineconfig/pins.go",
		releaseTagFixtureRefA,
		"via kind_ocp_version that deploys this pin pulls it",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q:\n%s", want, err)
		}
	}
	// Only the latest tag is scanned: the older discovered tag never
	// reaches the refusal.
	if strings.Contains(err.Error(), "released tag v9.8.7") {
		t.Errorf("the refusal names the older tag v9.8.7, want the latest tag alone:\n%s", err)
	}
	// The report rendered first, and the scanned tag reports its dead
	// digest missing.
	got := b.String()
	if !strings.Contains(got, "status:    missing — 1 of 2 pinned image digests resolve") {
		t.Errorf("the v9.9.9 entry does not carry its missing status line; got:\n%s", firstLines(got))
	}
	if !strings.Contains(got, "29 entries: 11 current, 7 drifted, 1 missing, 0 not-anonymously-pullable, 1 unknown, 9 excluded") {
		t.Errorf("the summary does not count the scanned tag's missing digest; got:\n%s", firstLines(got))
	}
}

// TestRunFailsWhenAnUnpublishedTagCannotDisplaceThePublishedRelease
// pins the security gate's medium finding on 654b085: a Git tag exists
// the moment it is pushed, but the release procedure publishes its
// release only after building and validating it
// (docs/maintenance.md, "Release binaries"), so a tags listing can
// carry a higher unpublished tag. The coverage selects from the
// PUBLISHED releases: a draft and a prerelease above the latest
// published release never displace it and never have their tarballs
// read — and a dead digest in the published release still fails the
// run naming it.
func TestRunFailsWhenAnUnpublishedTagCannotDisplaceThePublishedRelease(t *testing.T) {
	tr := cannedSourcesTransport(t)
	manifestURL, _, _, err := digestcheck.PinnedDigestURL(releaseTagFixtureRefA)
	if err != nil {
		t.Fatalf("the fixture ref does not parse: %v", err)
	}
	tr.files[manifestURL] = fakeResponse{status: 404, body: `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`}
	// The listing carries a published v9.8.7 under a canonical-named
	// prerelease v9.9.8 and draft v9.9.9 — both higher, both
	// unpublished. The canned v9.9.9 tarball still serves below, so a
	// regressed selector scans it silently unless the request is
	// asserted; v9.9.8's tarball is absent and fails the transport.
	tr.files[releasesListingURL(kindOCPReleasesAPI, 1)] = fakeResponse{status: 200, body: releaseListingJSON(
		stableRelease("v9.8.7"),
		prereleaseTag("v9.9.8"),
		draftRelease("v9.9.9"),
	)}

	var b strings.Builder
	err = run(context.Background(), &b, nil, realRepoFiles(), tr)
	if err == nil {
		t.Fatal("run exited nil with a dead digest in the latest published release, want the fail-loud refusal")
	}
	for _, want := range []string{
		"pinned image digest(s) no longer resolve",
		"released tag v9.8.7",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q:\n%s", want, err)
		}
	}
	for _, unpublished := range []string{"v9.9.8", "v9.9.9"} {
		if strings.Contains(err.Error(), "released tag "+unpublished) {
			t.Errorf("the refusal names the unpublished tag %s, want the published release alone:\n%s", unpublished, err)
		}
		if tr.requested(kindOCPTarballURL + unpublished) {
			t.Errorf("the unpublished tag %s had its tarball requested, want the published release alone scanned", unpublished)
		}
	}
}

// TestRunFailLoudSanitizesUpstreamDetailText pins the stderr half of
// the report's escaping contract (the security gate's finding on
// c20985e): the fail-loud refusal repeats the failing details on
// stderr, outside render's sanitization, and those details carry
// upstream-derived text — a released tag's tar member name, which a
// tag author controls. A member name forging a runner workflow
// command after a raw newline, a terminal escape, and a legacy ##[
// sequence reaches the error and the report only in their escaped
// forms, while the formatter's own line breaks survive.
func TestRunFailLoudSanitizesUpstreamDetailText(t *testing.T) {
	tr := cannedSourcesTransport(t)
	// Still a scanned member: the name ends in ".go" and is not a
	// test file; everything before the suffix is the forged payload.
	forgedFile := "internal/layers/machineconfig/\n::error::title=forged\x1b[31m##[error]also forged\npins.go"
	manifestURL, _, _, err := digestcheck.PinnedDigestURL(releaseTagFixtureRefA)
	if err != nil {
		t.Fatalf("the fixture ref does not parse: %v", err)
	}
	tr.files[manifestURL] = fakeResponse{status: 404, body: `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`}
	tr.files[releasesListingURL(kindOCPReleasesAPI, 1)] = fakeResponse{status: 200, body: releaseListingJSON(stableRelease("v9.8.7"))}
	tr.files[kindOCPTarballURL+"v9.8.7"] = fakeResponse{status: 200, body: tagTarball("v9.8.7", map[string]string{
		forgedFile: tagGoSource(releaseTagFixtureRefA, ""),
	})}

	var b strings.Builder
	err = run(context.Background(), &b, nil, realRepoFiles(), tr)
	if err == nil {
		t.Fatal("run exited nil with a dead released-tag digest, want the fail-loud refusal")
	}
	escaped := "internal/layers/machineconfig/\\u000a::error::title=forged\\u001b[31m\\#\\#[error]also forged\\u000apins.go"
	if !strings.Contains(err.Error(), escaped) {
		t.Errorf("the refusal does not carry the member name in its escaped form:\n%s", err)
	}
	got := b.String()
	if !strings.Contains(got, escaped) {
		t.Errorf("the report does not carry the member name in its escaped form; got:\n%s", firstLines(got))
	}
	// No raw forging sequence survives in either output.
	for _, forged := range []string{"machineconfig/\n::error::", "\x1b[31m", "##[error]"} {
		if strings.Contains(err.Error(), forged) {
			t.Errorf("the refusal carries the raw forged sequence %q:\n%s", forged, err)
		}
		if strings.Contains(got, forged) {
			t.Errorf("the report carries the raw forged sequence %q; got:\n%s", forged, firstLines(got))
		}
	}
	// The formatter's own line breaks survive: the header ends and
	// the first detail starts on the next line.
	if !strings.Contains(err.Error(), "every workload that must pull one fails (the full report is above):\nreleased tag v9.8.7") {
		t.Errorf("the refusal does not keep its own line break before the first detail:\n%s", err)
	}
}

// TestRunFailsWhenAReleasedTagPairDigestIsMissing pins the
// review-found coverage hole: a released tag's deployed pin can live
// as a Floating/Digest pair in a pin table (v0.4.4's monitoring
// ImagePins), not a complete literal. A pair whose digest resolves
// missing fails run() naming the tag, the pin-table file, and the
// rendered immutable reference — the floating tag never appears.
func TestRunFailsWhenAReleasedTagPairDigestIsMissing(t *testing.T) {
	tr := cannedSourcesTransport(t)
	pairFloating := "quay.io/fixture/pin-table:v9.9.9"
	pairRendered := "quay.io/fixture/pin-table@sha256:" + strings.Repeat("f", 64)
	manifestURL, _, _, err := digestcheck.PinnedDigestURL(pairRendered)
	if err != nil {
		t.Fatalf("the rendered pair ref does not parse: %v", err)
	}
	tr.files[manifestURL] = fakeResponse{status: 404, body: `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`}
	tr.files[releasesListingURL(kindOCPReleasesAPI, 1)] = fakeResponse{status: 200, body: releaseListingJSON(stableRelease("v9.9.9"))}
	tr.files[kindOCPTarballURL+"v9.9.9"] = fakeResponse{status: 200, body: tagTarball("v9.9.9", map[string]string{
		"internal/layers/monitoring/monitoringpins/pins.go": "package monitoringpins\n\n" +
			"type ImagePin struct{ Floating, Digest string }\n\n" +
			"var OperatorImagePin = ImagePin{\n" +
			fmt.Sprintf("\tFloating: %q,\n", pairFloating) +
			fmt.Sprintf("\tDigest:   %q,\n", "sha256:"+strings.Repeat("f", 64)) +
			"}\n",
	})}

	var b strings.Builder
	err = run(context.Background(), &b, nil, realRepoFiles(), tr)
	if err == nil {
		t.Fatal("run exited nil with a dead released-tag pair digest, want the fail-loud refusal")
	}
	for _, want := range []string{
		"pinned image digest(s) no longer resolve",
		"released tag v9.9.9",
		"internal/layers/monitoring/monitoringpins/pins.go",
		pairRendered,
		"via kind_ocp_version that deploys this pin pulls it",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q:\n%s", want, err)
		}
	}
	if strings.Contains(err.Error(), pairFloating) {
		t.Errorf("the refusal carries the floating tag, want the rendered immutable reference:\n%s", err)
	}
	if got := b.String(); !strings.Contains(got, pairRendered+" (internal/layers/monitoring/monitoringpins/pins.go)") {
		t.Errorf("the report does not carry the pair's pin line; got:\n%s", firstLines(got))
	}
}

// TestCheckReleaseTagPinsOLMOperatorImage pins the OLM mapping (the
// review's P1): a released tag pins its OLM release by reviewed
// manifest digests alone — the operator image the release's olm.yaml
// deploys never appears as a string literal — so the scan maps the
// reviewed digest it recognizes in the tag's source to the image the
// current tree verified against those bytes. A dead operator digest
// fails the tag's entry naming the tag and the OLM layer's own file,
// and no URL the tag's source names is ever fetched.
func TestCheckReleaseTagPinsOLMOperatorImage(t *testing.T) {
	operatorURL, _, _, err := digestcheck.PinnedDigestURL(olm.DefaultOperatorImage)
	if err != nil {
		t.Fatalf("the operator image pin does not parse: %v", err)
	}
	files := map[string]fakeResponse{
		releasesListingURL(kindOCPReleasesAPI, 1): {status: 200, body: releaseListingJSON(stableRelease("v9.8.7"))},
		kindOCPTarballURL + "v9.8.7": {status: 200, body: tagTarball("v9.8.7", map[string]string{
			// The tags' own spelling: the reviewed olm.yaml digest
			// as a bare hex literal in the olm layer's table.
			"internal/layers/olm/olm.go": "package olm\n\n" +
				"var reviewedReleaseDigests = map[string]string{\n" +
				fmt.Sprintf("\tolmManifest: %q,\n", olm.ReviewedReleaseDigests()[olmOlmFile]) +
				"}\n",
		})},
		operatorURL: {status: 404, body: `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`},
	}
	tr := &fakeTransport{queues: map[string][]fakeResponse{}, files: files}
	entries := checkReleaseTagPins(context.Background(), tr)
	if len(entries) != 1 {
		t.Fatalf("the phase returned %d entries, want one", len(entries))
	}
	e := entries[0]
	if e.outcome.state != stateMissing {
		t.Fatalf("the tag is %v, want missing: %s", e.outcome.state, e.outcome.reason)
	}
	if len(e.outcome.details) != 1 {
		t.Fatalf("the entry carries %d details, want the mapped operator image alone", len(e.outcome.details))
	}
	for _, want := range []string{
		"released tag v9.8.7, internal/layers/olm/olm.go",
		olm.DefaultOperatorImage,
		"no longer resolves — the registry answers that the manifest is unknown (404)",
	} {
		if !strings.Contains(e.outcome.details[0].text, want) {
			t.Errorf("the missing detail is missing %q: %s", want, e.outcome.details[0].text)
		}
	}
	if got, want := e.pins[0], olm.DefaultOperatorImage+" (internal/layers/olm/olm.go)"; got != want {
		t.Errorf("the pin line is %q, want %q", got, want)
	}
}

// releaseTagCannedFiles serves the release-tag coverage's reads for
// the run-level report: a listing whose drafts, prereleases, and
// non-release names stay out — the prerelease v9.9.10 and the draft
// v9.9.11 carry canonical tag names ABOVE the winner, so a broken
// flag filter selects one of them and every run-level fixture fails —
// and both fixture tags' tarballs; only the latest published release
// (v9.9.9) may be read, and its canned tarball would silently serve
// should the selector regress. The older tag's canned tarball is the
// trap that fails the request counts should the scan ever widen
// again.
func releaseTagCannedFiles(t *testing.T) map[string]fakeResponse {
	t.Helper()
	files := map[string]fakeResponse{
		releasesListingURL(kindOCPReleasesAPI, 1): {status: 200, body: releaseListingJSON(
			stableRelease("v9.9.9"),
			prereleaseTag("v9.9.10"),
			draftRelease("v9.9.11"),
			stableRelease("weekly-drift"),
			stableRelease("v9.8.7"),
		)},
		kindOCPTarballURL + "v9.8.7": {status: 200, body: tagTarball("v9.8.7", map[string]string{
			// The pin, its copy in a comment, a test file's pin, and
			// a bare provenance digest: only the first is extracted.
			"internal/layers/machineconfig/pins.go":      tagGoSource(releaseTagFixtureRefA, releaseTagFixtureRefB),
			"internal/layers/machineconfig/pins_test.go": tagGoSource(releaseTagFixtureRefB, ""),
			"internal/layers/serviceca/pins.go":          fmt.Sprintf("package serviceca\n\nconst SourceDigest = %q\n", "sha256:"+strings.Repeat("c", 64)),
		})},
		kindOCPTarballURL + "v9.9.9": {status: 200, body: tagTarball("v9.9.9", map[string]string{
			"internal/layers/machineconfig/pins.go": tagGoSource(releaseTagFixtureRefA, ""),
			"internal/layers/olm/olm.go":            tagGoSource(releaseTagFixtureRefB, ""),
		})},
	}
	for _, ref := range []string{releaseTagFixtureRefA, releaseTagFixtureRefB} {
		url, repo, _, err := digestcheck.PinnedDigestURL(ref)
		if err != nil {
			t.Fatalf("the fixture ref %q does not parse: %v", ref, err)
		}
		files[url] = fakeResponse{status: 200, body: manifestWithLayers("canned release-tag fixture body " + repo)}
	}
	return files
}
