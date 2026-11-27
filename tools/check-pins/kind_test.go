package main

import (
	"context"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/layers/olm"
)

// testKindLibrary is the kind library version the per-checker tests
// pin — the shape of the real go.mod requirement (the run-level tests
// read the real one).
const testKindLibrary = "v0.33.0"

// kindRebuiltDigest stands in for a re-published node image: a
// fabricated full 64-hex digest different from every real one.
var kindRebuiltDigest = strings.Repeat("b", 64)

// kindTestTransport serves the given notes and latest tag for the
// test library's release.
func kindTestTransport(notes, latestTag string) *fakeTransport {
	return &fakeTransport{files: kindFiles(notes, latestTag, testKindLibrary)}
}

// checkKindResult runs the kind check over one transport and fails
// the test on a structural error, returning the classified result.
func checkKindResult(t *testing.T, tr *fakeTransport) result {
	t.Helper()
	c, _ := kindTestClient(tr)
	res, err := checkKind(context.Background(), c, testKindLibrary)
	if err != nil {
		t.Fatalf("checkKind: %v", err)
	}
	return res
}

// TestCheckKindCurrent pins the fast path: the compatible release's
// notes list the real pinned node image (read from its enforcing
// constant) at its pinned digest — twice, the two places the real
// notes name an image — and that release is the latest, so the entry
// is current with a reason naming what was verified. Exactly the two
// releases-API requests run.
func TestCheckKindCurrent(t *testing.T) {
	tr := kindTestTransport(kindCurrentNotes(), testKindLibrary)
	res := checkKindResult(t, tr)
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	name, tag, _, err := splitPinnedImage(config.DefaultKindNodeImage)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{testKindLibrary, name + ":" + tag, "pinned digest", "no kind release newer"} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
	if got := tr.requestCount(); got != 2 {
		t.Errorf("the check made %d requests, want 2 (the release's payload and the latest-release endpoint)", got)
	}
	if !tr.requested(kindReleasesAPI + "/tags/" + testKindLibrary) {
		t.Error("the compatible release's payload was never consulted")
	}
	if !tr.requested(kindReleasesAPI + "/latest") {
		t.Error("the latest-release endpoint was never consulted")
	}
}

// TestCheckKindSameTagDigestDrift pins the re-publish drift: the
// compatible release's notes listing the pinned tag at a different
// digest is a same-tag digest change naming both digests — and only
// that drift, because no newer release exists.
func TestCheckKindSameTagDigestDrift(t *testing.T) {
	_, tag, pinned, err := splitPinnedImage(config.DefaultKindNodeImage)
	if err != nil {
		t.Fatal(err)
	}
	notes := kindNotes("kindest/node:" + tag + "@sha256:" + kindRebuiltDigest)
	res := checkKindResult(t, kindTestTransport(notes, testKindLibrary))
	if res.state != stateDrifted {
		t.Fatalf("state = %v, want drifted; reason %q", res.state, res.reason)
	}
	if len(res.details) != 1 || res.details[0].kind != driftSameTagDigest {
		t.Fatalf("details = %+v, want one same-tag digest change", res.details)
	}
	text := res.details[0].text
	for _, want := range []string{"kindest/node:" + tag, kindRebuiltDigest, pinned, "re-built"} {
		if !strings.Contains(text, want) {
			t.Errorf("the drift detail does not name %q: %s", want, text)
		}
	}
}

// TestCheckKindNewerReleaseDrift pins the newer-release drift: a
// newest kind release above the pin is reported even though the
// pinned release's notes still match, because the library and node
// image bump together.
func TestCheckKindNewerReleaseDrift(t *testing.T) {
	res := checkKindResult(t, kindTestTransport(kindCurrentNotes(), "v0.34.0"))
	if res.state != stateDrifted {
		t.Fatalf("state = %v, want drifted; reason %q", res.state, res.reason)
	}
	if len(res.details) != 1 || res.details[0].kind != driftNewerRelease {
		t.Fatalf("details = %+v, want one newer-release detail", res.details)
	}
	text := res.details[0].text
	for _, want := range []string{"v0.34.0", "the newest release", testKindLibrary} {
		if !strings.Contains(text, want) {
			t.Errorf("the drift detail does not name %q: %s", want, text)
		}
	}
}

// TestCheckKindBothDriftKindsTogether pins the accumulation: a
// re-published image and a newer release both report, each as its own
// drift kind.
func TestCheckKindBothDriftKindsTogether(t *testing.T) {
	_, tag, _, err := splitPinnedImage(config.DefaultKindNodeImage)
	if err != nil {
		t.Fatal(err)
	}
	notes := kindNotes("kindest/node:" + tag + "@sha256:" + kindRebuiltDigest)
	res := checkKindResult(t, kindTestTransport(notes, "v0.34.0"))
	if res.state != stateDrifted || len(res.details) != 2 {
		t.Fatalf("state %v with %d details, want drifted with 2; reason %q", res.state, len(res.details), res.reason)
	}
	if res.details[0].kind != driftSameTagDigest || res.details[1].kind != driftNewerRelease {
		t.Errorf("drift kinds = [%v %v], want [same-tag digest change, newer release]", res.details[0].kind, res.details[1].kind)
	}
}

// TestCheckKindOlderLatestIsNotNewer pins the semantic comparison
// behind the newest-release determination: the latest-release
// endpoint orders by publication, so a patch of an older line
// published late must not read as newer than the pin — the entry
// stays current, and the reason still names what the endpoint said.
func TestCheckKindOlderLatestIsNotNewer(t *testing.T) {
	res := checkKindResult(t, kindTestTransport(kindCurrentNotes(), "v0.32.9"))
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current for an older latest tag; reason %q, details %+v", res.state, res.reason, res.details)
	}
	if !strings.Contains(res.reason, "v0.32.9") {
		t.Errorf("the current reason does not name the endpoint's answer: %s", res.reason)
	}
}

// TestCheckKindUnknownOnOutage pins the outage rule: a source that
// fails after its bounded retries is an unknown result with the
// reason, never drift and never a failed run — and the retry budget
// was actually spent.
func TestCheckKindUnknownOnOutage(t *testing.T) {
	tr := kindTestTransport(kindCurrentNotes(), testKindLibrary)
	tr.files[kindReleasesAPI+"/tags/"+testKindLibrary] = fakeResponse{status: 503, body: "down"}
	c, sleeper := kindTestClient(tr)
	res, err := checkKind(context.Background(), c, testKindLibrary)
	if err != nil {
		t.Fatalf("an outage failed the run: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown for an outage", res.state)
	}
	if !strings.Contains(res.reason, "the kind v0.33.0 release fetch failed") {
		t.Errorf("the unknown reason does not name the failed stage: %q", res.reason)
	}
	if got := tr.requestCount(); got != 4 {
		t.Errorf("the outage made %d requests, want the 4 bounded attempts", got)
	}
	if got := len(sleeper.recorded()); got != 3 {
		t.Errorf("the outage recorded %d backoff waits, want 3", got)
	}
}

// TestCheckKindUnknownOnALatestFailure pins the second source's
// outage: the pinned release's payload answering but the
// latest-release endpoint failing is an unknown result naming that
// stage — an incomplete check never classifies as current or drifted.
func TestCheckKindUnknownOnALatestFailure(t *testing.T) {
	tr := kindTestTransport(kindCurrentNotes(), testKindLibrary)
	tr.files[kindReleasesAPI+"/latest"] = fakeResponse{status: 503, body: "down"}
	res := checkKindResult(t, tr)
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
	}
	if !strings.Contains(res.reason, "the newest-kind-release fetch failed") {
		t.Errorf("the unknown reason does not name the failed stage: %q", res.reason)
	}
	if got := tr.requestCount(); got != 5 {
		t.Errorf("the check made %d requests, want 5 (one release payload plus the 4 bounded latest attempts)", got)
	}
}

// TestCheckKindUnknownOnUnexpectedShapes pins the shape rule: a
// payload or notes body the checker cannot reduce to the reviewed
// source's shape is unknown, never a guess — never drift.
func TestCheckKindUnknownOnUnexpectedShapes(t *testing.T) {
	_, tag, _, err := splitPinnedImage(config.DefaultKindNodeImage)
	if err != nil {
		t.Fatal(err)
	}
	otherTag := "kindest/node:v0.0.9-other@sha256:" + strings.Repeat("c", 64)
	cases := []struct {
		name   string
		files  func() map[string]fakeResponse
		reason string
	}{
		{
			name: "unparseable release payload",
			files: func() map[string]fakeResponse {
				files := kindFiles(kindCurrentNotes(), testKindLibrary, testKindLibrary)
				files[kindReleasesAPI+"/tags/"+testKindLibrary] = fakeResponse{status: 200, body: "<html>maintenance</html>"}
				return files
			},
			reason: "does not parse as JSON",
		},
		{
			name: "release served under the wrong tag_name",
			files: func() map[string]fakeResponse {
				files := kindFiles(kindCurrentNotes(), testKindLibrary, testKindLibrary)
				files[kindReleasesAPI+"/tags/"+testKindLibrary] = fakeResponse{status: 200, body: githubReleaseJSON("v0.32.0", kindCurrentNotes())}
				return files
			},
			reason: "not the tag it was asked for",
		},
		{
			name: "notes listing no image for the pinned tag",
			files: func() map[string]fakeResponse {
				return kindFiles(kindNotes(otherTag), testKindLibrary, testKindLibrary)
			},
			reason: "carry no digest for kindest/node:" + tag,
		},
		{
			name: "notes mentioning the pinned tag without a digest",
			files: func() map[string]fakeResponse {
				notes := "Images pre-built for this release:\n\n* " + tag + ": kindest/node:" + tag + " (floating mention, no digest)\n"
				return kindFiles(notes, testKindLibrary, testKindLibrary)
			},
			reason: "carry no digest for kindest/node:" + tag,
		},
		{
			name: "notes with conflicting digests for the pinned tag",
			files: func() map[string]fakeResponse {
				notes := kindNotes("kindest/node:"+tag+"@sha256:"+kindRebuiltDigest, "kindest/node:"+tag+"@sha256:"+strings.Repeat("d", 64))
				return kindFiles(notes, testKindLibrary, testKindLibrary)
			},
			reason: "conflicting digests",
		},
		{
			name: "notes with a digest that is not 64 hex characters",
			files: func() map[string]fakeResponse {
				notes := kindNotes("kindest/node:" + tag + "@sha256:" + strings.Repeat("e", 65))
				return kindFiles(notes, testKindLibrary, testKindLibrary)
			},
			reason: "malformed digest",
		},
		{
			name: "unparseable latest payload",
			files: func() map[string]fakeResponse {
				files := kindFiles(kindCurrentNotes(), testKindLibrary, testKindLibrary)
				files[kindReleasesAPI+"/latest"] = fakeResponse{status: 200, body: "<html>maintenance</html>"}
				return files
			},
			reason: "does not parse as JSON",
		},
		{
			name: "latest tag not a release tag",
			files: func() map[string]fakeResponse {
				return kindFiles(kindCurrentNotes(), "v0.34", testKindLibrary)
			},
			reason: "not a vX.Y.Z release tag",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := checkKindResult(t, &fakeTransport{files: tc.files()})
			if res.state != stateUnknown {
				t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
			}
			if !strings.Contains(res.reason, tc.reason) {
				t.Errorf("the unknown reason %q does not name %q", res.reason, tc.reason)
			}
		})
	}
}

// TestCheckKindRefusesNonReleaseTags pins the structural side of the
// library pin: a go.mod sigs.k8s.io/kind requirement that is not a
// plain vX.Y.Z release tag cannot name the compatible release, so the
// check refuses before any request exists to issue — a
// pseudo-version pin (what `go get sigs.k8s.io/kind@main` would
// write), a pre-release, an unprefixed, and a partial version all
// fail the run with the policy named.
func TestCheckKindRefusesNonReleaseTags(t *testing.T) {
	for _, library := range []string{
		"v0.33",
		"0.33.0",
		"v0.34.0-rc.1",
		"v0.33.1-0.20260101000000-abcdefabcdef",
		"",
	} {
		tr := &fakeTransport{files: kindFiles(kindCurrentNotes(), testKindLibrary, testKindLibrary)}
		c, _ := kindTestClient(tr)
		_, err := checkKind(context.Background(), c, library)
		if err == nil {
			t.Errorf("checkKind accepted library %q, want the release-tag refusal", library)
			continue
		}
		if !strings.Contains(err.Error(), "not a plain vX.Y.Z release tag") {
			t.Errorf("the refusal for %q does not name the policy: %v", library, err)
		}
		if got := tr.requestCount(); got != 0 {
			t.Errorf("the refusal for %q still made %d requests, want 0", library, got)
		}
	}
}

// TestReleaseTagVersion pins the release-tag parser directly: plain
// vX.Y.Z tags parse into comparable triples, and everything else —
// unprefixed, partial, pre-release, and uppercase shapes — does not.
func TestReleaseTagVersion(t *testing.T) {
	for _, tc := range []struct {
		tag  string
		want [3]int
		ok   bool
	}{
		{"v0.33.0", [3]int{0, 33, 0}, true},
		{"v1.36.4", [3]int{1, 36, 4}, true},
		{"v0.0.0", [3]int{}, true},
		{"0.33.0", [3]int{}, false},
		{"v0.33", [3]int{}, false},
		{"v0.33.0-rc.1", [3]int{}, false},
		{"V0.33.0", [3]int{}, false},
		{"vx.y.z", [3]int{}, false},
		{"", [3]int{}, false},
	} {
		got, ok := releaseTagVersion(tc.tag)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("releaseTagVersion(%q) = %v, %v, want %v, %v", tc.tag, got, ok, tc.want, tc.ok)
		}
	}
}

// TestSplitPinnedImage pins the pinned-image parser directly: the two
// real enforcing constants round-trip, and every malformed shape — a
// missing digest, a non-sha256 or short digest, a missing tag, an
// empty name, a second @, and a tag with a slash — is refused.
func TestSplitPinnedImage(t *testing.T) {
	for _, ref := range []string{config.DefaultKindNodeImage, olm.DefaultConfigmapRegistryImage} {
		name, tag, digest, err := splitPinnedImage(ref)
		if err != nil {
			t.Errorf("splitPinnedImage(%q) = %v, want the real pin to parse", ref, err)
			continue
		}
		if roundTrip := name + ":" + tag + "@sha256:" + digest; roundTrip != ref {
			t.Errorf("splitPinnedImage(%q) round-trips to %q", ref, roundTrip)
		}
		if !digestHex.MatchString(digest) {
			t.Errorf("splitPinnedImage(%q) returned digest %q, not 64 hex characters", ref, digest)
		}
	}
	hex64 := strings.Repeat("a", 64)
	for _, ref := range []string{
		"kindest/node:v1.36.4",
		"kindest/node@sha256:" + hex64,
		"kindest/node:v1.36.4@sha256:short",
		"kindest/node:v1.36.4@md5:" + hex64,
		"kindest/node:v1.36.4@sha256:" + hex64 + "@extra",
		"kindest/node:v1/36@sha256:" + hex64,
		":v1.36.4@sha256:" + hex64,
		"",
	} {
		if _, _, _, err := splitPinnedImage(ref); err == nil {
			t.Errorf("splitPinnedImage(%q) succeeded, want a refusal", ref)
		}
	}
}
