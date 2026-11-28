package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/internal/verify/compliance"
)

// checkQuayResult runs checkQuayPinsAgainst over one transport and
// the caller-built pin table, failing the test on a structural error.
func checkQuayResult(t *testing.T, tr *fakeTransport, pins []compliance.ImagePin) result {
	t.Helper()
	c := quayPinsTestClient(tr)
	res, err := checkQuayPinsAgainst(context.Background(), c, pins)
	if err != nil {
		t.Fatalf("checkQuayPinsAgainst: %v", err)
	}
	return res
}

// quayTokenJSON renders the auth endpoint's answer: one anonymous
// token value.
func quayTokenJSON(token string) string {
	b, err := json.Marshal(map[string]string{"token": token})
	if err != nil {
		panic(err) // cannot happen: a map of one string
	}
	return string(b)
}

// TestCheckQuayPinsCurrent pins the all-clear: every pinned tag's
// manifest on the registry hashing to its pinned digest — each read
// through its real manifest URL, with the shape proven before the
// hash — classifies current with a reason naming what was verified.
// The pins and manifests are caller-built (the synthetic bodies hash
// to the caller-built digests), so the current path is classifiable
// without embedding any live registry bytes.
func TestCheckQuayPinsCurrent(t *testing.T) {
	pins := testQuayPins()
	tr := &fakeTransport{files: quayPinsFiles(t, pins, testQuayManifests, nil)}
	res := checkQuayResult(t, tr, pins)
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	for _, want := range []string{
		fmt.Sprintf("all %d pinned :master tags", len(pins)),
		"still hash to their pinned digests",
	} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
	// Every manifest was consulted through its real URL, once each;
	// the direct reads were served, so no token handshake ran.
	if got := tr.requestCount(); got != len(pins) {
		t.Errorf("the check made %d requests, want %d (one manifest read per pin)", got, len(pins))
	}
	for _, pin := range pins {
		if !tr.requested(quayManifestURLFor(t, pin.Floating)) {
			t.Errorf("the check never consulted %s", pin.Floating)
		}
	}
	for _, auth := range tr.sentAuthorizations() {
		if auth != "" {
			t.Errorf("a directly-served manifest read carried an Authorization header: %q", auth)
		}
	}
}

// TestCheckQuayPinsDigestDrift pins the same-tag rule: one pin's tag
// resolving to different bytes — a well-formed manifest, its shape
// proven before the hash — is a same-tag digest change naming that
// pin and both digests, and only that pin. A floating development
// feed has no newer-release concept, so digest change is the only
// drift kind the checker reports.
func TestCheckQuayPinsDigestDrift(t *testing.T) {
	pins := testQuayPins()
	bodies := append([]string(nil), testQuayManifests...)
	bodies[2] = manifestWithLayers("a re-published manifest body")
	tr := &fakeTransport{files: quayPinsFiles(t, pins, bodies, nil)}
	res := checkQuayResult(t, tr, pins)
	if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftSameTagDigest {
		t.Fatalf("state %v, details %+v, want drifted with one same-tag detail", res.state, res.details)
	}
	text := res.details[0].text
	for _, want := range []string{
		pins[2].Floating,
		"now resolves to sha256:" + sha256Hex(bodies[2]),
		"not the pinned sha256:" + strings.TrimPrefix(pins[2].Digest, "sha256:"),
		"re-published",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the drift detail does not name %q: %s", want, text)
		}
	}
	for _, pin := range []compliance.ImagePin{pins[0], pins[1], pins[3]} {
		if strings.Contains(text, pin.Floating) {
			t.Errorf("the drift detail names an unchanged pin: %s", text)
		}
	}
}

// TestCheckQuayPinsTokenHandshake pins the registry's anonymous
// bearer handshake: a direct manifest read refused with 401 is the
// challenge; the checker obtains one token per repository from the
// auth endpoint and re-reads the manifest with it — the retry carries
// the bearer token, the first read and the token request carry no
// Authorization header, and the classification is the same as a
// direct read (current against matching digests, drifted against
// mismatching ones). One token per pin: the scope names the pin's own
// repository.
func TestCheckQuayPinsTokenHandshake(t *testing.T) {
	t.Run("all pins challenged and served after the handshake", func(t *testing.T) {
		pins := testQuayPins()
		queues := map[string][]fakeResponse{}
		files := map[string]fakeResponse{}
		for i, pin := range pins {
			manifestURL := quayManifestURLFor(t, pin.Floating)
			name, _, err := splitFloatingImage(pin.Floating)
			if err != nil {
				t.Fatal(err)
			}
			repository := strings.TrimPrefix(name, "quay.io/")
			// The manifest read is a queue: the direct read is
			// refused with 401, the authorized retry is served.
			queues[manifestURL] = []fakeResponse{
				{status: 401, body: `{"errors":[{"code":"UNAUTHORIZED"}]}`},
				{status: 200, body: testQuayManifests[i]},
			}
			files[quayTokenURL(repository)] = fakeResponse{status: 200, body: quayTokenJSON("fixture-anonymous-token")}
		}
		tr := &fakeTransport{queues: queues, files: files}
		res := checkQuayResult(t, tr, pins)
		if res.state != stateCurrent {
			t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
		}
		// Per pin: one refused read, one token request, one
		// authorized retry — and only the retries carry the token.
		if got := tr.requestCount(); got != 3*len(pins) {
			t.Errorf("the check made %d requests, want %d (per pin: a refused read, a token request, an authorized retry)", got, 3*len(pins))
		}
		auths := tr.sentAuthorizations()
		var authorized int
		for _, auth := range auths {
			switch auth {
			case "":
			case "Bearer fixture-anonymous-token":
				authorized++
			default:
				t.Errorf("a request carried an unexpected Authorization header: %q", auth)
			}
		}
		if authorized != len(pins) {
			t.Errorf("%d requests carried the bearer token, want %d (one authorized retry per pin)", authorized, len(pins))
		}
		for _, referer := range tr.sentReferers() {
			if referer != "" {
				t.Errorf("a request carried a Referer: %q", referer)
			}
		}
	})
	t.Run("a challenged read with mismatching digests classifies drifted", func(t *testing.T) {
		pins := []compliance.ImagePin{testQuayPins()[0]}
		manifestURL := quayManifestURLFor(t, pins[0].Floating)
		tr := &fakeTransport{
			queues: map[string][]fakeResponse{
				manifestURL: {
					{status: 401},
					{status: 200, body: manifestWithLayers("different bytes entirely")},
				},
			},
			files: map[string]fakeResponse{
				quayTokenURL("ocp-isc-tenant/fixture-0"): {status: 200, body: quayTokenJSON("t")},
			},
		}
		res := checkQuayResult(t, tr, pins)
		if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftSameTagDigest {
			t.Fatalf("state %v, details %+v, want drifted with one same-tag detail", res.state, res.details)
		}
		if !strings.Contains(res.details[0].text, pins[0].Floating) {
			t.Errorf("the drift detail does not name the pin: %s", res.details[0].text)
		}
	})
	t.Run("each pin's token request is scoped to its own repository", func(t *testing.T) {
		pins := testQuayPins()
		queues := map[string][]fakeResponse{}
		files := map[string]fakeResponse{}
		tokenURLs := make([]string, 0, len(pins))
		for i, pin := range pins {
			manifestURL := quayManifestURLFor(t, pin.Floating)
			name, _, err := splitFloatingImage(pin.Floating)
			if err != nil {
				t.Fatal(err)
			}
			tokenURL := quayTokenURL(strings.TrimPrefix(name, "quay.io/"))
			tokenURLs = append(tokenURLs, tokenURL)
			queues[manifestURL] = []fakeResponse{
				{status: 401},
				{status: 200, body: testQuayManifests[i]},
			}
			files[tokenURL] = fakeResponse{status: 200, body: quayTokenJSON("token-for-this-repository")}
		}
		tr := &fakeTransport{queues: queues, files: files}
		if res := checkQuayResult(t, tr, pins); res.state != stateCurrent {
			t.Fatalf("state = %v, want current; reason %q", res.state, res.reason)
		}
		for _, url := range tokenURLs {
			if !tr.requested(url) {
				t.Errorf("the check never consulted the token endpoint %s", url)
			}
		}
		// One token request per pin, no more: 3 requests per pin
		// (refused read, token, authorized retry) proves no pin
		// asked for another pin's token or repeated its own.
		if got := tr.requestCount(); got != 3*len(pins) {
			t.Errorf("the check made %d requests, want %d (one token handshake per pin, no shared or repeated tokens)", got, 3*len(pins))
		}
	})
}

// TestCheckQuayPinsUnknownOnUnexpectedShapes pins the outage and
// shape rules: any pin unreadable — a manifest read failing after its
// bounded retries, a read still refused after the token handshake
// (a rate-limited or flapping auth service is an outage), the token
// endpoint itself failing or answering an unusable token — makes the
// whole entry unknown, because an incomplete comparison never
// classifies; and a 200 body that is not the tag's record (a registry
// error page behind a 200) is unknown too, never digest drift. The
// token value never appears in any reason.
func TestCheckQuayPinsUnknownOnUnexpectedShapes(t *testing.T) {
	pins := testQuayPins()
	direct := func(mutate func(url string, resp fakeResponse) fakeResponse) *fakeTransport {
		return &fakeTransport{files: quayPinsFiles(t, pins, testQuayManifests, mutate)}
	}
	firstManifestURL := quayManifestURLFor(t, pins[0].Floating)
	cases := []struct {
		name   string
		tr     *fakeTransport
		reason string
	}{
		{
			name: "manifest read failing (503 after retries)",
			tr: direct(func(url string, resp fakeResponse) fakeResponse {
				if url == firstManifestURL {
					return fakeResponse{status: 503, body: "down"}
				}
				return resp
			}),
			reason: "unexpected status 503",
		},
		{
			name: "manifest read still refused after the handshake",
			tr: &fakeTransport{
				queues: map[string][]fakeResponse{
					firstManifestURL: {
						{status: 401},
						{status: 401, body: `{"errors":[{"code":"UNAUTHORIZED"}]}`},
					},
				},
				files: map[string]fakeResponse{
					quayTokenURL("ocp-isc-tenant/fixture-0"): {status: 200, body: quayTokenJSON("rate-limited-empty-token")},
				},
			},
			reason: "unexpected status 401",
		},
		{
			name: "token endpoint failing",
			tr: &fakeTransport{
				queues: map[string][]fakeResponse{
					firstManifestURL: {{status: 401}},
				},
				files: map[string]fakeResponse{
					quayTokenURL("ocp-isc-tenant/fixture-0"): {status: 503, body: "down"},
				},
			},
			reason: "obtaining the registry's anonymous read token",
		},
		{
			name: "token endpoint answering a non-JSON body",
			tr: &fakeTransport{
				queues: map[string][]fakeResponse{
					firstManifestURL: {{status: 401}},
				},
				files: map[string]fakeResponse{
					quayTokenURL("ocp-isc-tenant/fixture-0"): {status: 200, body: "<html>maintenance</html>"},
				},
			},
			reason: "did not answer a usable token",
		},
		{
			name: "token endpoint answering an empty token",
			tr: &fakeTransport{
				queues: map[string][]fakeResponse{
					firstManifestURL: {{status: 401}},
				},
				files: map[string]fakeResponse{
					quayTokenURL("ocp-isc-tenant/fixture-0"): {status: 200, body: quayTokenJSON("")},
				},
			},
			reason: "did not answer a usable token",
		},
		{
			name: "registry error page behind a 200",
			tr: direct(func(url string, resp fakeResponse) fakeResponse {
				if url == firstManifestURL {
					return fakeResponse{status: 200, body: `{"errors":[{"code":"UNAUTHORIZED","message":"access to the requested resource is not authorized"}]}`}
				}
				return resp
			}),
			reason: "the pinned tag's registry body does not carry schemaVersion 2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := checkQuayResult(t, tc.tr, pins)
			if res.state != stateUnknown {
				t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
			}
			if !strings.Contains(res.reason, tc.reason) {
				t.Errorf("the unknown reason %q does not name %q", res.reason, tc.reason)
			}
			if strings.Contains(res.reason, "rate-limited-empty-token") || strings.Contains(res.reason, "Bearer ") {
				t.Errorf("the unknown reason names the token value: %q", res.reason)
			}
		})
	}
}

// TestCheckQuayPinsRefusesBrokenPins pins the structural side: an
// empty pin table, a floating reference with no tag, a tag that is
// not well-formed, a name on any host but quay.io (the registry read
// consults quay.io only — a pin elsewhere is a source-policy change,
// not a bump), a name with a path segment the URL builder refuses, or
// a digest that is not sha256:<64 hex characters> — each fails the
// run before any request exists to issue.
func TestCheckQuayPinsRefusesBrokenPins(t *testing.T) {
	good := compliance.ImagePin{Floating: "quay.io/ocp-isc-tenant/fixture:master", Digest: "sha256:" + strings.Repeat("a", 64)}
	for _, tc := range []struct {
		name string
		pins []compliance.ImagePin
	}{
		{name: "empty table", pins: nil},
		{name: "no tag", pins: []compliance.ImagePin{{Floating: "quay.io/ocp-isc-tenant/fixture", Digest: good.Digest}}},
		{name: "empty tag", pins: []compliance.ImagePin{{Floating: "quay.io/ocp-isc-tenant/fixture:", Digest: good.Digest}}},
		{name: "malformed tag", pins: []compliance.ImagePin{{Floating: "quay.io/ocp-isc-tenant/fixture:-bad-", Digest: good.Digest}}},
		{name: "another registry", pins: []compliance.ImagePin{{Floating: "ghcr.io/complianceascode/fixture:master", Digest: good.Digest}}},
		{name: "path traversal segment", pins: []compliance.ImagePin{{Floating: "quay.io/ocp-isc-tenant/../fixture:master", Digest: good.Digest}}},
		{name: "digest not sha256-prefixed", pins: []compliance.ImagePin{{Floating: good.Floating, Digest: strings.Repeat("a", 64)}}},
		{name: "digest short", pins: []compliance.ImagePin{{Floating: good.Floating, Digest: "sha256:short"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &fakeTransport{files: quayPinsFiles(t, []compliance.ImagePin{good}, testQuayManifests[:1], nil)}
			c := quayPinsTestClient(tr)
			_, err := checkQuayPinsAgainst(context.Background(), c, tc.pins)
			if err == nil {
				t.Fatalf("checkQuayPinsAgainst accepted %s, want the fail-closed refusal", tc.name)
			}
			if got := tr.requestCount(); got != 0 {
				t.Errorf("the refusal still made %d requests, want 0", got)
			}
		})
	}
}

// TestSplitFloatingImage pins the floating-reference splitter
// directly: the production pins split into their quay.io names and
// :master tags, and a reference with no tag separator, an empty side,
// or a malformed tag is refused.
func TestSplitFloatingImage(t *testing.T) {
	for _, pin := range compliance.ImagePins {
		name, tag, err := splitFloatingImage(pin.Floating)
		if err != nil {
			t.Fatalf("splitFloatingImage(%q) = %v, want the production pin to split", pin.Floating, err)
		}
		if want := strings.TrimSuffix(pin.Floating, ":"+tag); name != want {
			t.Errorf("splitFloatingImage(%q) name = %q, want %q", pin.Floating, name, want)
		}
		if tag != "master" {
			t.Errorf("splitFloatingImage(%q) tag = %q, want master", pin.Floating, tag)
		}
	}
	for _, bad := range []string{
		"quay.io/ocp-isc-tenant/fixture",
		"quay.io/ocp-isc-tenant/fixture:",
		":master",
		"quay.io/ocp-isc-tenant/fixture:not a tag",
	} {
		if _, _, err := splitFloatingImage(bad); err == nil {
			t.Errorf("splitFloatingImage(%q) succeeded, want a refusal", bad)
		}
	}
}

// TestQuayTokenURL pins the token request URL's one spelling: the
// production pins' repositories build the reviewed auth endpoint with
// their pull scope, service and scope properly encoded.
func TestQuayTokenURL(t *testing.T) {
	got := quayTokenURL("redhat-user-workloads/ocp-isc-tenant/compliance-operator-dev")
	want := "https://quay.io/v2/auth?scope=repository%3Aredhat-user-workloads%2Focp-isc-tenant%2Fcompliance-operator-dev%3Apull&service=quay.io"
	if got != want {
		t.Errorf("quayTokenURL = %q, want %q", got, want)
	}
}

// TestFetchQuayManifestServesDirectly pins the handshake's skip rule
// directly: a manifest served to the direct read is returned without
// any token request — the handshake runs only on the 401 challenge.
func TestFetchQuayManifestServesDirectly(t *testing.T) {
	pins := testQuayPins()
	tr := &fakeTransport{files: quayPinsFiles(t, pins, testQuayManifests, nil)}
	c := quayPinsTestClient(tr)
	body, err := fetchQuayManifest(context.Background(), c, quayManifestURLFor(t, pins[1].Floating), "ocp-isc-tenant/fixture-1")
	if err != nil {
		t.Fatalf("fetchQuayManifest: %v", err)
	}
	if got := sha256HexOf(body); got != strings.TrimPrefix(pins[1].Digest, "sha256:") {
		t.Errorf("the served manifest hashes to %s, not the pin's %s", got, pins[1].Digest)
	}
	if tr.requestedMatching("/v2/auth") {
		t.Error("a directly-served manifest read still consulted the auth endpoint")
	}
}
