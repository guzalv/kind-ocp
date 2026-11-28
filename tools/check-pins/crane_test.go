package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/internal/verify/compliance"
)

// craneAPIBaseFor is the tests' one spelling of the listing base.
func craneAPIBaseFor(t *testing.T) string {
	t.Helper()
	apiBase, err := craneReleasesAPI(compliance.CraneModule)
	if err != nil {
		t.Fatalf("building the crane listing base: %v", err)
	}
	return apiBase
}

// checkCraneResult runs checkCraneAgainst over one transport, module,
// and version, failing the test on a structural error.
func checkCraneResult(t *testing.T, tr *fakeTransport, module, version string) result {
	t.Helper()
	c := craneTestClient(tr)
	res, err := checkCraneAgainst(context.Background(), c, module, version)
	if err != nil {
		t.Fatalf("checkCraneAgainst: %v", err)
	}
	return res
}

// craneFiles serves the given release-listing pages at the listing
// walk's URLs for the real pinned module.
func craneFiles(t *testing.T, pages ...[]githubRelease) map[string]fakeResponse {
	t.Helper()
	apiBase := craneAPIBaseFor(t)
	files := map[string]fakeResponse{}
	for i, page := range pages {
		files[releasesListingURL(apiBase, i+1)] = fakeResponse{status: 200, body: releaseListingJSON(page...)}
	}
	return files
}

// TestCheckCraneCurrent pins the all-clear: no go-containerregistry
// release newer than the pin — the listing's newest stable release is
// the pin, with a draft, a prerelease, and a stable non-plain tag
// above it all excluded from the determination by their own
// disciplines, and an older patch published after the pin not reading
// as newer. Every decoy is derived from the pin, so the fixture
// survives a pin bump.
func TestCheckCraneCurrent(t *testing.T) {
	tr := &fakeTransport{files: craneFiles(t, craneCurrentListing())}
	res := checkCraneResult(t, tr, compliance.CraneModule, compliance.CraneVersion)
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	for _, want := range []string{
		"no go-containerregistry release newer than " + compliance.CraneVersion + " exists",
		"the listing's newest stable release is " + compliance.CraneVersion,
	} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
	if got := tr.requestCount(); got != 1 {
		t.Errorf("the check made %d requests, want 1 (the listing's single partial page)", got)
	}
	if !tr.requested(releasesListingURL(craneAPIBaseFor(t), 1)) {
		t.Error("the check never consulted the listing's first page")
	}
}

// TestCheckCraneNewerReleaseDrift pins the newer-release signal: a
// stable go-containerregistry release above the pin is a newer-release
// drift naming the newest stable release, even when a draft, a
// prerelease, or a non-plain tag sits above it — those are skipped,
// not drift.
func TestCheckCraneNewerReleaseDrift(t *testing.T) {
	v, ok := releaseTagVersion(compliance.CraneVersion)
	if !ok {
		t.Fatal("test bug: the crane pin is not a plain release tag")
	}
	newer := fmt.Sprintf("v%d.%d.%d", v[0], v[1], v[2]+1)
	listing := append([]githubRelease{
		draftRelease(fmt.Sprintf("v%d.%d.%d", v[0], v[1]+2, v[2])),  // above the newer release; skipped
		prereleaseTag(fmt.Sprintf("v%d.%d.%d", v[0], v[1]+1, v[2])), // above the newer release; skipped
		stableRelease(fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]+2)),  // no v prefix; skipped
		stableRelease(newer),
	}, craneCurrentListing()...)
	res := checkCraneResult(t, &fakeTransport{files: craneFiles(t, listing)}, compliance.CraneModule, compliance.CraneVersion)
	if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftNewerRelease {
		t.Fatalf("state %v, details %+v, want drifted with one newer-release detail", res.state, res.details)
	}
	for _, want := range []string{
		"go-containerregistry " + newer + " is the newest stable release",
		"the pin is " + compliance.CraneVersion,
	} {
		if !strings.Contains(res.details[0].text, want) {
			t.Errorf("the drift detail does not name %q: %s", want, res.details[0].text)
		}
	}
}

// TestCheckCraneUnknownOnUnexpectedShapes pins the outage rules: a
// listing fetch failing after its bounded retries, a listing page
// that is not a JSON array, and a listing still full at the five-page
// bound — a truncated listing cannot prove a semantic maximum — are
// unknown, never drift.
func TestCheckCraneUnknownOnUnexpectedShapes(t *testing.T) {
	fullPage := make([]githubRelease, releasesPerPage)
	for i := range fullPage {
		fullPage[i] = stableRelease(compliance.CraneVersion)
	}
	cases := []struct {
		name   string
		files  map[string]fakeResponse
		reason string
	}{
		{
			name: "listing fetch failing",
			files: map[string]fakeResponse{
				releasesListingURL(craneAPIBaseFor(t), 1): {status: 503, body: "down"},
			},
			reason: "the newest-go-containerregistry-release determination failed",
		},
		{
			name: "listing page not a JSON array",
			files: map[string]fakeResponse{
				releasesListingURL(craneAPIBaseFor(t), 1): {status: 200, body: "<html>maintenance</html>"},
			},
			reason: "the release listing page is not a JSON array",
		},
		{
			name: "listing longer than the page bound",
			files: craneFiles(t,
				fullPage, fullPage, fullPage, fullPage, fullPage,
			),
			reason: "longer than 5 pages",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := checkCraneResult(t, &fakeTransport{files: tc.files}, compliance.CraneModule, compliance.CraneVersion)
			if res.state != stateUnknown {
				t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
			}
			if !strings.Contains(res.reason, tc.reason) {
				t.Errorf("the unknown reason %q does not name %q", res.reason, tc.reason)
			}
		})
	}
}

// TestCheckCraneRefusesBrokenPins pins the structural side: a module
// that is not the crane command's module (the listing derives its
// repository from the module path, so a different shape is a
// source-policy change) or a version that is not a plain vX.Y.Z
// release tag fails the run before any request exists to issue.
func TestCheckCraneRefusesBrokenPins(t *testing.T) {
	for _, tc := range []struct {
		name    string
		module  string
		version string
	}{
		{name: "module without the crane command suffix", module: "github.com/google/go-containerregistry", version: compliance.CraneVersion},
		{name: "module for a different command", module: "github.com/google/go-containerregistry/cmd/gcrane", version: compliance.CraneVersion},
		{name: "version not a release tag", module: compliance.CraneModule, version: "v0.21.5-rc.1"},
		{name: "version without the v prefix", module: compliance.CraneModule, version: "0.21.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &fakeTransport{files: craneFiles(t, craneCurrentListing())}
			c := craneTestClient(tr)
			_, err := checkCraneAgainst(context.Background(), c, tc.module, tc.version)
			if err == nil {
				t.Fatalf("checkCraneAgainst accepted %s, want the fail-closed refusal", tc.name)
			}
			if got := tr.requestCount(); got != 0 {
				t.Errorf("the refusal still made %d requests, want 0", got)
			}
		})
	}
}

// TestCraneReleasesAPI pins the listing-base derivation directly: the
// real pinned module builds the go-containerregistry releases URL, so
// the comparison stays tied to the pin's own repository — and any
// other module shape is refused.
func TestCraneReleasesAPI(t *testing.T) {
	got, err := craneReleasesAPI(compliance.CraneModule)
	if err != nil {
		t.Fatalf("craneReleasesAPI(%q) = %v, want the pinned module to build", compliance.CraneModule, err)
	}
	if want := "https://api.github.com/repos/google/go-containerregistry/releases"; got != want {
		t.Errorf("craneReleasesAPI = %q, want %q", got, want)
	}
	for _, bad := range []string{
		"github.com/google/go-containerregistry",
		"github.com/google/go-containerregistry/cmd/gcrane",
		"/cmd/crane",
		"example.com/google/go-containerregistry/cmd/crane",
		"github.com/google/nested/go-containerregistry/cmd/crane",
	} {
		if _, err := craneReleasesAPI(bad); err == nil {
			t.Errorf("craneReleasesAPI(%q) succeeded, want a refusal", bad)
		}
	}
}
