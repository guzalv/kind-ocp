package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/examples/strimzi/strimizipins"
)

// strimziReleaseFiles serves the given release-listing pages at the
// Strimzi listing walk's URLs.
func strimziReleaseFiles(pages ...[]githubRelease) map[string]fakeResponse {
	files := map[string]fakeResponse{}
	for i, page := range pages {
		files[releasesListingURL(strimziReleasesAPI, i+1)] = fakeResponse{status: 200, body: releaseListingJSON(page...)}
	}
	return files
}

// strimziCurrentListing builds the Strimzi listing's first page from
// the enforcing pin: the pinned version, a pre-release and a draft
// above it the determination must skip, a v-prefixed tag above it
// (Strimzi tags carry no prefix, so it is not a release tag of the
// shape the walk reads), and an older stable release — every value
// derived from the pin, so the fixture survives a pin bump.
func strimziCurrentListing() []githubRelease {
	pin := strimizipins.OperatorVersion
	v, ok := parseReleaseVersion(pin)
	if !ok {
		panic("test bug: strimziCurrentListing needs a plain X.Y.Z pin, got " + pin)
	}
	return []githubRelease{
		prereleaseTag(fmt.Sprintf("%d.%d.%d-rc.1", v[0], v[1], v[2]+1)),
		draftRelease(fmt.Sprintf("%d.%d.%d", v[0], v[1]+1, 0)),
		stableRelease(fmt.Sprintf("v%d.%d.%d", v[0], v[1], v[2]+1)), // v prefix: not the plain tag shape
		stableRelease(pin),
		stableRelease(fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]-1)),
	}
}

// checkStrimziResult runs checkStrimziAgainst over one transport and
// version, failing the test on a structural error.
func checkStrimziResult(t *testing.T, tr *fakeTransport, version string) result {
	t.Helper()
	c := strimziTestClient(tr)
	res, err := checkStrimziAgainst(context.Background(), c, version)
	if err != nil {
		t.Fatalf("checkStrimziAgainst: %v", err)
	}
	return res
}

// The all-clear: no Strimzi release newer than the pin — the decoys
// above it are excluded by their own disciplines.
func TestCheckStrimziCurrent(t *testing.T) {
	tr := &fakeTransport{files: strimziReleaseFiles(strimziCurrentListing())}
	res := checkStrimziResult(t, tr, strimizipins.OperatorVersion)
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	for _, want := range []string{
		"no Strimzi release newer than " + strimizipins.OperatorVersion + " exists",
		"the listing's newest stable release is " + strimizipins.OperatorVersion,
	} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
	if got := tr.requestCount(); got != 1 {
		t.Errorf("the check made %d requests, want 1 (the listing's single partial page)", got)
	}
	if !tr.requested(releasesListingURL(strimziReleasesAPI, 1)) {
		t.Error("the check never consulted the listing's first page")
	}
}

// TestCheckStrimziNewerReleaseDrift pins the newer-release signal: a
// stable Strimzi release above the pin is a newer-release drift naming
// the newest stable release, even when a pre-release, a draft, or a
// v-prefixed tag sits above it — those are skipped, not drift.
func TestCheckStrimziNewerReleaseDrift(t *testing.T) {
	v, ok := parseReleaseVersion(strimizipins.OperatorVersion)
	if !ok {
		t.Fatal("test bug: the Strimzi pin is not a plain X.Y.Z version")
	}
	newer := fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]+1)
	listing := append([]githubRelease{
		prereleaseTag(fmt.Sprintf("%d.%d.%d-rc.1", v[0], v[1], v[2]+2)), // above the newer release; skipped
		draftRelease(fmt.Sprintf("%d.%d.%d", v[0], v[1]+1, 0)),          // above the newer release; skipped
		stableRelease(fmt.Sprintf("v%d.%d.%d", v[0], v[1], v[2]+2)),     // v prefix; skipped
		stableRelease(newer),
	}, strimziCurrentListing()...)
	res := checkStrimziResult(t, &fakeTransport{files: strimziReleaseFiles(listing)}, strimizipins.OperatorVersion)
	if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftNewerRelease {
		t.Fatalf("state %v, details %+v, want drifted with one newer-release detail", res.state, res.details)
	}
	for _, want := range []string{
		"Strimzi " + newer + " is the newest stable release",
		"the pin is " + strimizipins.OperatorVersion,
	} {
		if !strings.Contains(res.details[0].text, want) {
			t.Errorf("the drift detail does not name %q: %s", want, res.details[0].text)
		}
	}
}

// TestCheckStrimziUnknownOnUnexpectedShapes pins the outage rules: a
// listing fetch failing, a listing page that is not a JSON array, and
// a listing still full at the page bound are unknown, never drift.
func TestCheckStrimziUnknownOnUnexpectedShapes(t *testing.T) {
	fullPage := make([]githubRelease, releasesPerPage)
	for i := range fullPage {
		fullPage[i] = stableRelease(strimizipins.OperatorVersion)
	}
	cases := []struct {
		name   string
		files  map[string]fakeResponse
		reason string
	}{
		{
			name: "listing fetch failing",
			files: map[string]fakeResponse{
				releasesListingURL(strimziReleasesAPI, 1): {status: 503, body: "down"},
			},
			reason: "the newest-Strimzi-release determination failed",
		},
		{
			name: "listing page not a JSON array",
			files: map[string]fakeResponse{
				releasesListingURL(strimziReleasesAPI, 1): {status: 200, body: "<html>maintenance</html>"},
			},
			reason: "the release listing page is not a JSON array",
		},
		{
			name: "listing longer than the page bound",
			files: strimziReleaseFiles(
				fullPage, fullPage, fullPage, fullPage, fullPage,
			),
			reason: "longer than 5 pages",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := checkStrimziResult(t, &fakeTransport{files: tc.files}, strimizipins.OperatorVersion)
			if res.state != stateUnknown {
				t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
			}
			if !strings.Contains(res.reason, tc.reason) {
				t.Errorf("the unknown reason %q does not name %q", res.reason, tc.reason)
			}
		})
	}
}

// TestCheckStrimziRefusesBrokenPins pins the structural side: a
// version that is not a plain X.Y.Z — a pre-release, or a v-prefixed
// tag, which is the spelling the walk refuses — fails the run before
// any request exists to issue.
func TestCheckStrimziRefusesBrokenPins(t *testing.T) {
	for _, version := range []string{
		strimizipins.OperatorVersion + "-rc.1",
		"v" + strimizipins.OperatorVersion,
		"latest",
	} {
		t.Run(version, func(t *testing.T) {
			tr := &fakeTransport{files: strimziReleaseFiles(strimziCurrentListing())}
			_, err := checkStrimziAgainst(context.Background(), strimziTestClient(tr), version)
			if err == nil {
				t.Fatalf("checkStrimziAgainst accepted %q, want the fail-closed refusal", version)
			}
			if got := tr.requestCount(); got != 0 {
				t.Errorf("the refusal still made %d requests, want 0", got)
			}
		})
	}
}

// strimziOPMManifestURL builds the manifest URL the opm same-tag read
// consults for one pinned reference.
func strimziOPMManifestURL(t *testing.T, pin string) string {
	t.Helper()
	name, tag, _, err := splitPinnedImage(pin)
	if err != nil {
		t.Fatalf("the fixture pin %q does not parse: %v", pin, err)
	}
	url, err := registryManifestURL(name, tag)
	if err != nil {
		t.Fatalf("building the fixture pin %q manifest URL: %v", pin, err)
	}
	return url
}

// checkStrimziOPMResult runs checkStrimziOPMAgainst over one
// transport and pinned reference, failing the test on a structural
// error.
func checkStrimziOPMResult(t *testing.T, tr *fakeTransport, pin string) result {
	t.Helper()
	res, err := checkStrimziOPMAgainst(context.Background(), strimziOPMTestClient(tr), pin)
	if err != nil {
		t.Fatalf("checkStrimziOPMAgainst: %v", err)
	}
	return res
}

// TestCheckStrimziOPMCurrent pins the same-tag rule's all-clear: a
// manifest at the pinned tag that hashes to the pinned digest — the
// registry's anonymous token is not needed when the read is served
// directly.
func TestCheckStrimziOPMCurrent(t *testing.T) {
	body := manifestWithLayers("strimzi opm current fixture body")
	pin := "quay.io/operator-framework/opm:v9.9.9@sha256:" + sha256Hex(body)
	tr := &fakeTransport{files: map[string]fakeResponse{
		strimziOPMManifestURL(t, pin): {status: 200, body: body},
	}}
	res := checkStrimziOPMResult(t, tr, pin)
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	if !strings.Contains(res.reason, "still hashes to the pinned digest") {
		t.Errorf("the current reason does not name what was verified: %s", res.reason)
	}
	for _, auth := range tr.sentAuthorizations() {
		if auth != "" {
			t.Errorf("a directly-served manifest read carried an Authorization header: %q", auth)
		}
	}
}

// TestCheckStrimziOPMDigestDrift pins the same-tag rule's drift: the
// pinned tag's manifest on the registry no longer hashes to the
// pinned digest — the tag was re-published. The real pin's digest
// binds registry bytes the unit suite does not embed, so the canned
// body classifies drifted, which is exactly the signal.
func TestCheckStrimziOPMDigestDrift(t *testing.T) {
	tr := &fakeTransport{files: map[string]fakeResponse{
		strimziOPMManifestURL(t, strimizipins.CatalogServerImage): {status: 200, body: manifestWithLayers("canned strimzi opm fixture body")},
	}}
	res := checkStrimziOPMResult(t, tr, strimizipins.CatalogServerImage)
	if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftSameTagDigest {
		t.Fatalf("state %v, details %+v, want drifted with one same-tag digest detail", res.state, res.details)
	}
	for _, want := range []string{
		"now resolves to sha256:",
		"not the pinned sha256:",
		"the tag was re-published",
	} {
		if !strings.Contains(res.details[0].text, want) {
			t.Errorf("the drift detail does not name %q: %s", want, res.details[0].text)
		}
	}
}

// TestCheckStrimziOPMUnknownOnUnexpectedShapes pins the outage rules:
// a manifest read failing after its bounded retries, a 200 body that
// is not a registry manifest (a registry error page), and the
// registry's anonymous token handshake itself failing are unknown,
// never drift.
func TestCheckStrimziOPMUnknownOnUnexpectedShapes(t *testing.T) {
	pin := strimizipins.CatalogServerImage
	manifestURL := strimziOPMManifestURL(t, pin)
	name, _, _, err := splitPinnedImage(pin)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		files  map[string]fakeResponse
		reason string
	}{
		{
			name: "manifest fetch failing",
			files: map[string]fakeResponse{
				manifestURL: {status: 503, body: "down"},
			},
			reason: "reading the pinned",
		},
		{
			name: "body not a registry manifest",
			files: map[string]fakeResponse{
				manifestURL: {status: 200, body: "<html>maintenance</html>"},
			},
			reason: "registry record",
		},
		{
			name: "anonymous token handshake failing",
			files: map[string]fakeResponse{
				manifestURL: {status: 401, body: "unauthorized"},
				quayTokenURL(strings.TrimPrefix(name, "quay.io/")): {status: 503, body: "down"},
			},
			reason: "obtaining the registry's anonymous read token",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := checkStrimziOPMResult(t, &fakeTransport{files: tc.files}, pin)
			if res.state != stateUnknown {
				t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
			}
			if !strings.Contains(res.reason, tc.reason) {
				t.Errorf("the unknown reason %q does not name %q", res.reason, tc.reason)
			}
		})
	}
}

// TestCheckStrimziOPMRefusesBrokenPins pins the structural side: a
// pinned reference without a tag or digest, or one on a registry the
// read does not consult, fails the run before any request exists to
// issue.
func TestCheckStrimziOPMRefusesBrokenPins(t *testing.T) {
	for _, pin := range []string{
		"quay.io/operator-framework/opm@sha256:" + strings.Repeat("a", 64), // no tag
		"quay.io/operator-framework/opm:v1.73.0",                           // no digest
		"ghcr.io/operator-framework/opm:v1.73.0@sha256:" + strings.Repeat("b", 64),
	} {
		t.Run(pin, func(t *testing.T) {
			tr := &fakeTransport{files: map[string]fakeResponse{
				strimziOPMManifestURL(t, strimizipins.CatalogServerImage): {status: 200, body: manifestWithLayers("unused")},
			}}
			_, err := checkStrimziOPMAgainst(context.Background(), strimziOPMTestClient(tr), pin)
			if err == nil {
				t.Fatalf("checkStrimziOPMAgainst accepted %q, want the fail-closed refusal", pin)
			}
			if got := tr.requestCount(); got != 0 {
				t.Errorf("the refusal still made %d requests, want 0", got)
			}
		})
	}
}
