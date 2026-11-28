package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/examples/stackrox/chartpins"
)

// productionChartPins builds the charts pin set from the enforcing
// constants — the values checkCharts binds.
func productionChartPins() chartPins {
	return chartPins{
		repository:     chartpins.Repository,
		centralVersion: chartpins.CentralChartVersion,
		centralSHA256:  chartpins.CentralChartSHA256,
		securedVersion: chartpins.SecuredChartVersion,
		securedSHA256:  chartpins.SecuredChartSHA256,
	}
}

// checkChartsResult runs checkChartsAgainst over one transport and
// the production pin set, failing the test on a structural error.
func checkChartsResult(t *testing.T, tr *fakeTransport) result {
	t.Helper()
	c := chartsTestClient(tr)
	res, err := checkChartsAgainst(context.Background(), c, productionChartPins())
	if err != nil {
		t.Fatalf("checkChartsAgainst: %v", err)
	}
	return res
}

// chartsIndexURLFor is the tests' one spelling of the index URL.
func chartsIndexURLFor(t *testing.T) string {
	t.Helper()
	url, err := chartsIndexURL(chartpins.Repository)
	if err != nil {
		t.Fatalf("building the chart repository index URL: %v", err)
	}
	return url
}

// TestCheckChartsCurrent pins the all-clear: both pinned versions
// present in the index at their recorded digests, no chart version
// newer than the pins (a pre-release-shaped version above the pin
// skipped by the version discipline, an older published version below
// it), and the pinned pair and the newest pair on one appVersion —
// every value derived from the enforcing constants, so the fixture
// survives a pin bump. The index is consulted once, through its real
// URL, with no Referer.
func TestCheckChartsCurrent(t *testing.T) {
	tr := &fakeTransport{files: chartsCurrentFiles(t, nil)}
	res := checkChartsResult(t, tr)
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	for _, want := range []string{
		"both pinned chart digests match the index's records",
		"each chart's pinned version is the index's newest (" + centralChartName + " " + chartpins.CentralChartVersion + ", " + securedChartName + " " + chartpins.SecuredChartVersion + ")",
		"sit on appVersion " + chartsFixtureAppVersion,
	} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
	if got := tr.requestCount(); got != 1 {
		t.Errorf("the check made %d requests, want 1 (the index)", got)
	}
	if !tr.requested(chartsIndexURLFor(t)) {
		t.Errorf("the check never consulted %s", chartsIndexURLFor(t))
	}
	for _, referer := range tr.sentReferers() {
		if referer != "" {
			t.Errorf("a request carried a Referer: %q", referer)
		}
	}
}

// mutateChartEntries rebuilds the served index over mutated entry
// lists — the mutation behind every charts drift and shape fixture.
func mutateChartEntries(t *testing.T, mutate func(charts map[string][]chartIndexEntry)) map[string]fakeResponse {
	t.Helper()
	entries := chartsCurrentEntries()
	mutate(entries)
	return chartsFiles(t, entries, nil)
}

// newerThan renders a plain X.Y.Z version semantically above the
// given one, derived from it so a bump re-derives the fixture. The
// callers pass the pinned entry's version out of the fixture map,
// so the newer entry is derived from the same data the fixture
// serves, not from a second reading of the pin constants.
func newerThan(version string) string {
	v, ok := parseReleaseVersion(version)
	if !ok {
		panic("test bug: newerThan needs a plain X.Y.Z version, got " + version)
	}
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]+1)
}

// TestCheckChartsDigestDrift pins the same-version digest change per
// chart: an index entry for the pinned version carrying a different
// digest is a same-tag digest change naming the chart and both
// digests — one detail per changed chart, and the unchanged chart is
// not named. The re-published digest is a well-formed sha256, so the
// comparison is completed, and the sha256:-prefixed spelling is
// accepted as the same value (the index's digest field and the
// recorded pins are the same digest in either spelling).
func TestCheckChartsDigestDrift(t *testing.T) {
	t.Run("central re-published, bare digest", func(t *testing.T) {
		tr := &fakeTransport{files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
			charts[centralChartName][1].digest = strings.Repeat("f", 64)
		})}
		res := checkChartsResult(t, tr)
		if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftSameTagDigest {
			t.Fatalf("state %v, details %+v, want drifted with one same-tag detail", res.state, res.details)
		}
		text := res.details[0].text
		for _, want := range []string{centralChartName, chartpins.CentralChartVersion, strings.Repeat("f", 64), chartpins.CentralChartSHA256} {
			if !strings.Contains(text, want) {
				t.Errorf("the drift detail does not name %q: %s", want, text)
			}
		}
		if strings.Contains(text, securedChartName) {
			t.Errorf("the drift detail names the unchanged chart: %s", text)
		}
	})
	t.Run("secured re-published, sha256-prefixed digest", func(t *testing.T) {
		tr := &fakeTransport{files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
			charts[securedChartName][1].digest = "sha256:" + strings.Repeat("e", 64)
		})}
		res := checkChartsResult(t, tr)
		if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftSameTagDigest {
			t.Fatalf("state %v, details %+v, want drifted with one same-tag detail", res.state, res.details)
		}
		text := res.details[0].text
		for _, want := range []string{securedChartName, strings.Repeat("e", 64), chartpins.SecuredChartSHA256} {
			if !strings.Contains(text, want) {
				t.Errorf("the drift detail does not name %q: %s", want, text)
			}
		}
	})
	t.Run("the recorded digest also accepts the sha256-prefixed spelling", func(t *testing.T) {
		// The index spelling the live repository carries is bare
		// hex; a sha256:-prefixed index digest is the same value,
		// so the pinned entry matching the recorded digest in that
		// spelling is still current.
		tr := &fakeTransport{files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
			charts[centralChartName][1].digest = "sha256:" + chartpins.CentralChartSHA256
			charts[securedChartName][1].digest = "sha256:" + chartpins.SecuredChartSHA256
		})}
		res := checkChartsResult(t, tr)
		if res.state != stateCurrent {
			t.Fatalf("state = %v, want current; details %+v", res.state, res.details)
		}
	})
}

// TestCheckChartsNewerReleaseDrift pins the newer-version signal per
// chart: a semantically newer plain X.Y.Z version in the index is a
// newer-release drift naming the chart and the newest version — even
// when the newer entry is listed LAST, below older entries, because
// the determination is semantic, never index order.
func TestCheckChartsNewerReleaseDrift(t *testing.T) {
	t.Run("newer central version listed last", func(t *testing.T) {
		var newer string
		tr := &fakeTransport{files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
			newer = newerThan(charts[centralChartName][1].version)
			charts[centralChartName] = append(charts[centralChartName],
				chartIndexEntry{version: newer, digest: strings.Repeat("a", 64), appVersion: chartsFixtureAppVersion})
		})}
		res := checkChartsResult(t, tr)
		if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftNewerRelease {
			t.Fatalf("state %v, details %+v, want drifted with one newer-release detail", res.state, res.details)
		}
		text := res.details[0].text
		for _, want := range []string{centralChartName, newer, "the pin is " + chartpins.CentralChartVersion} {
			if !strings.Contains(text, want) {
				t.Errorf("the drift detail does not name %q: %s", want, text)
			}
		}
	})
	t.Run("newer secured version listed first", func(t *testing.T) {
		tr := &fakeTransport{files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
			newer := newerThan(charts[securedChartName][1].version)
			charts[securedChartName] = append([]chartIndexEntry{
				{version: newer, digest: strings.Repeat("b", 64), appVersion: chartsFixtureAppVersion},
			}, charts[securedChartName]...)
		})}
		res := checkChartsResult(t, tr)
		if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftNewerRelease {
			t.Fatalf("state %v, details %+v, want drifted with one newer-release detail", res.state, res.details)
		}
		if !strings.Contains(res.details[0].text, securedChartName) {
			t.Errorf("the drift detail does not name the chart: %s", res.details[0].text)
		}
	})
	t.Run("newest-listed-last order alone classifies current", func(t *testing.T) {
		// The current fixture lists the pre-release-shaped newest
		// entry first (the real index's date-descended order); the
		// same entries with the pinned version last must classify
		// identically — index order never decides anything.
		tr := &fakeTransport{files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
			for _, name := range []string{centralChartName, securedChartName} {
				entries := charts[name]
				charts[name] = []chartIndexEntry{entries[2], entries[1], entries[0]}
			}
		})}
		res := checkChartsResult(t, tr)
		if res.state != stateCurrent {
			t.Fatalf("state = %v, want current; details %+v", res.state, res.details)
		}
	})
}

// TestCheckChartsAppVersionPairDrift pins the pair signals: the two
// pinned entries on different appVersions is a version mismatch (the
// repo's own pins came untied), and the two newest entries on
// different appVersions is its own version mismatch (a bump of both
// charts to their newest would install mismatched appVersions) — the
// closest existing drift kind, not a new one; the choice is stated in
// the increment-4 commit.
func TestCheckChartsAppVersionPairDrift(t *testing.T) {
	t.Run("pinned pair desynced", func(t *testing.T) {
		tr := &fakeTransport{files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
			charts[securedChartName][1].appVersion = "4.4.1-fixture"
		})}
		res := checkChartsResult(t, tr)
		if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftVersionMismatch {
			t.Fatalf("state %v, details %+v, want drifted with one version-mismatch detail", res.state, res.details)
		}
		text := res.details[0].text
		for _, want := range []string{
			"the pinned charts sit on different appVersions",
			centralChartName + " " + chartpins.CentralChartVersion + " on " + chartsFixtureAppVersion,
			securedChartName + " " + chartpins.SecuredChartVersion + " on 4.4.1-fixture",
			"must move together",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("the drift detail does not name %q: %s", want, text)
			}
		}
	})
	t.Run("newest pair desynced", func(t *testing.T) {
		var newerSecured string
		tr := &fakeTransport{files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
			// A newer secured release on a different appVersion:
			// the newest pair desyncs while the pinned pair stays
			// tied, so only the newest-pair detail fires (with
			// the secured newer-release detail).
			newerSecured = newerThan(charts[securedChartName][1].version)
			charts[securedChartName] = append([]chartIndexEntry{
				{version: newerSecured, digest: strings.Repeat("b", 64), appVersion: "5.1.0-fixture"},
			}, charts[securedChartName]...)
		})}
		res := checkChartsResult(t, tr)
		if res.state != stateDrifted || len(res.details) != 2 {
			t.Fatalf("state %v, details %+v, want drifted with a newer-release and a pair detail", res.state, res.details)
		}
		if res.details[0].kind != driftNewerRelease || res.details[1].kind != driftVersionMismatch {
			t.Errorf("drift kinds = [%v %v], want [newer release, version mismatch]", res.details[0].kind, res.details[1].kind)
		}
		text := res.details[1].text
		for _, want := range []string{
			"the index's newest entries sit on different appVersions",
			securedChartName + " " + newerSecured + " on 5.1.0-fixture",
			centralChartName + " " + chartpins.CentralChartVersion + " on " + chartsFixtureAppVersion,
		} {
			if !strings.Contains(text, want) {
				t.Errorf("the drift detail does not name %q: %s", want, text)
			}
		}
	})
}

// TestCheckChartsAllSignalsTogether pins the accumulation and the
// fixed detail order: every signal firing at once reports each
// chart's digest and newer-release details together (central, then
// secured), then the two pair mismatches — and the newest-pair
// detail fires only because central's newest entry is not its pinned
// one; when both charts' newest entries are the pinned ones, the
// pinned-pair detail already reports the same two entries and no
// duplicate follows (the pinned-pair-only shape is pinned by
// TestCheckChartsAppVersionPairDrift).
func TestCheckChartsAllSignalsTogether(t *testing.T) {
	tr := &fakeTransport{files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
		charts[centralChartName][1].digest = strings.Repeat("f", 64)
		charts[securedChartName][1].digest = strings.Repeat("e", 64)
		charts[securedChartName][1].appVersion = "4.4.1-fixture"
		newerCentral := newerThan(charts[centralChartName][1].version)
		charts[centralChartName] = append([]chartIndexEntry{
			{version: newerCentral, digest: strings.Repeat("a", 64), appVersion: "5.1.0-fixture"},
		}, charts[centralChartName]...)
	})}
	res := checkChartsResult(t, tr)
	if res.state != stateDrifted || len(res.details) != 5 {
		t.Fatalf("state %v, details %+v, want drifted with 5 details", res.state, res.details)
	}
	wantKinds := []driftKind{
		driftSameTagDigest, driftNewerRelease,
		driftSameTagDigest,
		driftVersionMismatch, driftVersionMismatch,
	}
	for i, want := range wantKinds {
		if res.details[i].kind != want {
			t.Errorf("detail %d kind = %v, want %v", i, res.details[i].kind, want)
		}
	}
}

// TestCheckChartsUnknownOnUnexpectedShapes pins the shape rule: an
// index the checker cannot reduce to the reviewed source's shape is
// unknown, never a guess — never drift. The cases cover the outage
// (the index fetch failing after its bounded retries), the malformed
// document (not YAML, more than one document, not a mapping, no
// entries mapping, entries not a mapping), the missing chart or
// pinned version, the ambiguous duplicate pinned version, the
// malformed entries (a non-mapping entry, an entry without a string
// version, the pinned entry without a digest, a digest that is not a
// full sha256, the pinned or newest entry without an appVersion, no
// plain X.Y.Z version at all), and the bounded-parse refusals (a
// document past the byte bound, a duplicate mapping key).
func TestCheckChartsUnknownOnUnexpectedShapes(t *testing.T) {
	indexURL := chartsIndexURLFor(t)
	dropChart := func(name string) func(map[string][]chartIndexEntry) {
		return func(charts map[string][]chartIndexEntry) {
			delete(charts, name)
		}
	}
	cases := []struct {
		name   string
		files  map[string]fakeResponse
		reason string
	}{
		{
			name: "index fetch failing",
			files: chartsCurrentFiles(t, func(url string, resp fakeResponse) fakeResponse {
				if url == indexURL {
					return fakeResponse{status: 503, body: "down"}
				}
				return resp
			}),
			reason: "fetching the chart repository index",
		},
		{
			name: "index not YAML (an unclosed flow collection)",
			files: map[string]fakeResponse{
				indexURL: {status: 200, body: "entries: {unclosed\n"},
			},
			reason: "does not parse as YAML",
		},
		{
			name: "index a YAML scalar (an HTML maintenance page)",
			files: map[string]fakeResponse{
				indexURL: {status: 200, body: "<html>maintenance</html>"},
			},
			reason: "is not a YAML mapping",
		},
		{
			name: "index carrying two documents",
			files: map[string]fakeResponse{
				indexURL: {status: 200, body: chartIndexYAML(chartsCurrentEntries()) + "---\napiVersion: v2\n"},
			},
			reason: "more than one YAML document",
		},
		{
			name: "index not a mapping",
			files: map[string]fakeResponse{
				indexURL: {status: 200, body: "- one\n- two\n"},
			},
			reason: "is not a YAML mapping",
		},
		{
			name:   "no entries mapping",
			files:  map[string]fakeResponse{indexURL: {status: 200, body: "apiVersion: v1\ngenerated: \"x\"\n"}},
			reason: "carries no entries mapping",
		},
		{
			name: "entries not a mapping",
			files: map[string]fakeResponse{
				indexURL: {status: 200, body: "entries:\n  - one\n"},
			},
			reason: "carries no entries mapping",
		},
		{
			name:   "missing chart",
			files:  mutateChartEntries(t, dropChart(securedChartName)),
			reason: "carries no entry list for the " + securedChartName + " chart",
		},
		{
			name: "missing pinned version",
			files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
				entries := charts[centralChartName]
				charts[centralChartName] = []chartIndexEntry{entries[0], entries[2]}
			}),
			reason: "carries no entry for " + centralChartName + " " + chartpins.CentralChartVersion,
		},
		{
			name: "duplicate pinned version",
			files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
				entries := charts[centralChartName]
				charts[centralChartName] = append(entries, entries[1])
			}),
			reason: "record is ambiguous",
		},
		{
			name: "non-mapping entry",
			files: map[string]fakeResponse{
				indexURL: {status: 200, body: "entries:\n  " + centralChartName + ":\n    - just a scalar\n"},
			},
			reason: "non-mapping entry",
		},
		{
			name: "entry with a non-string version",
			files: map[string]fakeResponse{
				indexURL: {status: 200, body: "entries:\n  " + centralChartName + ":\n    - version: 500\n"},
			},
			reason: "without a string version",
		},
		{
			name: "pinned entry without a digest",
			files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
				charts[centralChartName][1].noDigest = true
			}),
			reason: "carries no digest for " + centralChartName + " " + chartpins.CentralChartVersion,
		},
		{
			name: "pinned entry with a short digest",
			files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
				charts[centralChartName][1].digest = "sha256:short"
			}),
			reason: "not a full sha256",
		},
		{
			name: "pinned entry without an appVersion",
			files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
				charts[centralChartName][1].noAppVersion = true
			}),
			reason: "carries no appVersion for " + centralChartName + " " + chartpins.CentralChartVersion,
		},
		{
			name: "newest entry without an appVersion",
			files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
				// A newer entry without an appVersion: the pinned
				// entry reads fine, and the newest-entry read is the
				// one that cannot run.
				newer := newerThan(charts[securedChartName][1].version)
				charts[securedChartName] = append(charts[securedChartName],
					chartIndexEntry{version: newer, digest: strings.Repeat("c", 64), noAppVersion: true})
			}),
			reason: "(the newest version)",
		},
		{
			name: "no plain X.Y.Z version at all (the pinned version absent with them)",
			files: mutateChartEntries(t, func(charts map[string][]chartIndexEntry) {
				charts[centralChartName] = []chartIndexEntry{
					{version: "500.0.0-rc.1", digest: strings.Repeat("a", 64), appVersion: chartsFixtureAppVersion},
					{version: "500.0.0-rc.2", digest: strings.Repeat("b", 64), appVersion: chartsFixtureAppVersion},
				}
			}),
			reason: "carries no entry for " + centralChartName,
		},
		{
			name: "document past the byte bound",
			files: map[string]fakeResponse{
				indexURL: {status: 200, body: strings.Repeat("#", maxChartIndexBytes+1)},
			},
			reason: "past the 4194304-byte bound",
		},
		{
			name: "duplicate mapping key",
			files: map[string]fakeResponse{
				indexURL: {status: 200, body: "entries: {}\nentries: {}\n"},
			},
			reason: "duplicate mapping key",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := checkChartsResult(t, &fakeTransport{files: tc.files})
			if res.state != stateUnknown {
				t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
			}
			if !strings.Contains(res.reason, tc.reason) {
				t.Errorf("the unknown reason %q does not name %q", res.reason, tc.reason)
			}
		})
	}
}

// TestCheckChartsRefusesBrokenPins pins the structural side: a
// repository constant off the reviewed host, a pinned version that is
// not a plain X.Y.Z, or a recorded SHA-256 that is not a full digest
// is a broken repo-side pin, and the check refuses before any request
// exists to issue.
func TestCheckChartsRefusesBrokenPins(t *testing.T) {
	broken := []chartPins{
		{repository: "https://evil.example.com", centralVersion: "1.2.3", centralSHA256: strings.Repeat("a", 64), securedVersion: "1.2.3", securedSHA256: strings.Repeat("b", 64)},
		{repository: "http://charts.stackrox.io", centralVersion: "1.2.3", centralSHA256: strings.Repeat("a", 64), securedVersion: "1.2.3", securedSHA256: strings.Repeat("b", 64)},
		{repository: "https://charts.stackrox.io/charts", centralVersion: "1.2.3", centralSHA256: strings.Repeat("a", 64), securedVersion: "1.2.3", securedSHA256: strings.Repeat("b", 64)},
		{repository: chartpins.Repository, centralVersion: "500.x.0", centralSHA256: strings.Repeat("a", 64), securedVersion: "1.2.3", securedSHA256: strings.Repeat("b", 64)},
		{repository: chartpins.Repository, centralVersion: "1.2.3", centralSHA256: strings.Repeat("a", 64), securedVersion: "v1.2.3", securedSHA256: strings.Repeat("b", 64)},
		{repository: chartpins.Repository, centralVersion: "1.2.3", centralSHA256: "short", securedVersion: "1.2.3", securedSHA256: strings.Repeat("b", 64)},
		{repository: chartpins.Repository, centralVersion: "1.2.3", centralSHA256: strings.Repeat("a", 64), securedVersion: "1.2.3", securedSHA256: "sha256:short"},
	}
	for _, pins := range broken {
		tr := &fakeTransport{files: chartsCurrentFiles(t, nil)}
		c := chartsTestClient(tr)
		_, err := checkChartsAgainst(context.Background(), c, pins)
		if err == nil {
			t.Errorf("checkChartsAgainst accepted the broken pin set %+v, want the fail-closed refusal", pins)
		}
		if got := tr.requestCount(); got != 0 {
			t.Errorf("the refusal still made %d requests, want 0", got)
		}
	}
}

// TestChartsIndexURL pins the URL builder's positive side directly:
// the real repository constant builds the reviewed index URL, and
// every other shape — another host, plain http, a path, a query, a
// fragment — is refused.
func TestChartsIndexURL(t *testing.T) {
	got, err := chartsIndexURL(chartpins.Repository)
	if err != nil {
		t.Fatalf("chartsIndexURL(%q) = %v, want the pinned repository to build", chartpins.Repository, err)
	}
	if want := "https://charts.stackrox.io/index.yaml"; got != want {
		t.Errorf("chartsIndexURL = %q, want %q", got, want)
	}
	for _, bad := range []string{
		"https://evil.example.com",
		"http://charts.stackrox.io",
		"https://charts.stackrox.io/charts",
		"https://charts.stackrox.io/index.yaml",
		"https://charts.stackrox.io?x=1",
		"https://charts.stackrox.io#f",
		"https://user@charts.stackrox.io",
		"charts.stackrox.io",
	} {
		if _, err := chartsIndexURL(bad); err == nil {
			t.Errorf("chartsIndexURL(%q) succeeded, want a refusal", bad)
		}
	}
}
