package digestcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The resolution's hermetic suite: the four states over fixture
// references spanning the three pinned registries and a foreign-host
// mirror, the handshake sequence, the malformed-refusal, and the
// bounded fetcher's own discipline — each classification asserted
// against the requests it actually made.

// fixtureDigestA/B/C are fabricated digests: the resolution reads
// status and shape, never content hashes, so the digests only need to
// be well-formed.
var (
	fixtureDigestA = strings.Repeat("a", 64)
	fixtureDigestB = strings.Repeat("b", 64)
	fixtureDigestC = strings.Repeat("c", 64)
)

// manifestWithLayers renders one valid registry image manifest body —
// a 200 that is not a manifest is unknown, not existence, and the
// shape check runs on every 200. The descriptor digests are
// well-formed hex: the validation reads shape, never content hashes.
func manifestWithLayers() string {
	body := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.docker.distribution.manifest.v2+json",
		"config": map[string]any{
			"mediaType": "application/vnd.docker.container.image.v1+json",
			"size":      7,
			"digest":    "sha256:" + fixtureDigestA,
		},
		"layers": []any{map[string]any{
			"mediaType": "application/vnd.docker.image.rootfs.diff.tar.gzip",
			"size":      9,
			"digest":    "sha256:" + fixtureDigestA,
		}},
	}
	b, _ := json.Marshal(body)
	return string(b)
}

// tokenJSON renders one token endpoint answer.
func tokenJSON(token string) string {
	b, _ := json.Marshal(map[string]string{"token": token})
	return string(b)
}

// fakeTransport replays canned responses, recording every request's
// URL, Referer, and Authorization header — the assertions below run
// against what the resolution actually sent.
type fakeTransport struct {
	mu       sync.Mutex
	queues   map[string][]fakeResponse
	files    map[string]fakeResponse
	requests []string
	referers []string
	auths    []string
}

// fakeResponse is one canned transport result: a response, or a
// transport error.
type fakeResponse struct {
	status int
	header http.Header
	body   string
	err    error
}

func (f *fakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req.URL.String())
	f.referers = append(f.referers, req.Header.Get("Referer"))
	f.auths = append(f.auths, req.Header.Get("Authorization"))
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if resp, ok := f.files[req.URL.String()]; ok {
		return resp.respond(req), nil
	}
	for prefix, queue := range f.queues {
		if !strings.HasPrefix(req.URL.String(), prefix) {
			continue
		}
		if len(queue) == 0 {
			return nil, fmt.Errorf("fakeTransport: queue for %s is exhausted", prefix)
		}
		resp := queue[0]
		f.queues[prefix] = queue[1:]
		if resp.err != nil {
			return nil, resp.err
		}
		return resp.respond(req), nil
	}
	return nil, fmt.Errorf("fakeTransport: no canned response for %s", req.URL)
}

func (r fakeResponse) respond(req *http.Request) *http.Response {
	header := r.header
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode: r.status,
		Status:     fmt.Sprintf("%d %s", r.status, http.StatusText(r.status)),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(r.body)),
		Request:    req,
	}
}

func (f *fakeTransport) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// requestsSnapshot returns every request URL the transport saw.
func (f *fakeTransport) requestsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// fixtureRef builds one well-formed fixture reference on host.
func fixtureRef(host, repo, digest string) string {
	return host + "/" + repo + "@sha256:" + digest
}

// fetcherOver returns a Fetcher over tr: the resolution tests run
// over the production fetcher, so what they assert is what create
// sends.
func fetcherOver(tr http.RoundTripper) Fetcher {
	return &preflightFetcher{transport: tr}
}

// header builds an http.Header with canonicalized keys (Set), the way
// a real response's headers arrive; a map literal would carry the raw
// key spelling and Header.Get could miss it.
func header(pairs ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(pairs); i += 2 {
		h.Set(pairs[i], pairs[i+1])
	}
	return h
}

// All three pinned registries challenge anonymous reads and serve the
// retry: Resolvable, with the handshake's exact request sequence —
// per reference a refused read, a token request, an authorized retry,
// and nothing else; only the retries carry the bearer token. Every
// fixture URL is spelled here, independently of the URL builder under
// test, so a drift in the built URL fails as a missing canned
// response, not as a silent pass.
func TestResolveHandshakeSequence(t *testing.T) {
	refs := []string{
		fixtureRef("quay.io", "openshift/origin-service-ca-operator", fixtureDigestA),
		fixtureRef("ghcr.io", "complianceascode/compliance-operator-catalog", fixtureDigestB),
		fixtureRef("docker.io", "library/golang", fixtureDigestC),
	}
	manifestURLs := map[string]string{
		refs[0]: "https://quay.io/v2/openshift/origin-service-ca-operator/manifests/sha256:" + fixtureDigestA,
		refs[1]: "https://ghcr.io/v2/complianceascode/compliance-operator-catalog/manifests/sha256:" + fixtureDigestB,
		refs[2]: "https://registry-1.docker.io/v2/library/golang/manifests/sha256:" + fixtureDigestC,
	}
	tokenURLs := map[string]string{
		refs[0]: "https://quay.io/v2/auth?scope=repository%3Aopenshift%2Forigin-service-ca-operator%3Apull&service=quay.io",
		refs[1]: "https://ghcr.io/token?scope=repository%3Acomplianceascode%2Fcompliance-operator-catalog%3Apull&service=ghcr.io",
		refs[2]: "https://auth.docker.io/token?scope=repository%3Alibrary%2Fgolang%3Apull&service=registry.docker.io",
	}
	for _, ref := range refs {
		t.Run(ref, func(t *testing.T) {
			manifestURL, tokenURL := manifestURLs[ref], tokenURLs[ref]
			tr := &fakeTransport{
				queues: map[string][]fakeResponse{
					manifestURL: {
						{status: 401, body: `{"errors":[{"code":"UNAUTHORIZED"}]}`},
						{status: 200, body: manifestWithLayers()},
					},
				},
				files: map[string]fakeResponse{
					tokenURL: {status: 200, body: tokenJSON("fixture-anonymous-token")},
				},
			}
			resolution, reason, err := Resolve(context.Background(), fetcherOver(tr), ref)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if resolution != Resolvable || reason != "" {
				t.Fatalf("resolution = %v, reason %q; want Resolvable", resolution, reason)
			}
			if got := tr.requestCount(); got != 3 {
				t.Errorf("the resolution made %d requests, want 3 (a refused read, a token request, an authorized retry)", got)
			}
			authorized := 0
			for _, auth := range tr.auths {
				switch auth {
				case "":
				case "Bearer fixture-anonymous-token":
					authorized++
				default:
					t.Errorf("a request carried an unexpected Authorization header: %q", auth)
				}
			}
			if authorized != 1 {
				t.Errorf("%d requests carried the bearer token, want 1 (the authorized retry alone)", authorized)
			}
			for _, referer := range tr.referers {
				if referer != "" {
					t.Errorf("a request carried a Referer: %q", referer)
				}
			}
		})
	}
}

// The Docker Hub spellings the pullers rewrite all read one canonical
// URL: a name with no host, the library/ namespace spelled or implied,
// the legacy alias index.docker.io, and a riding tag — each resolves
// the same manifest through the same handshake, and each canonicalizes
// to one deduplication key. The API host registry-1.docker.io is no
// alias: the pullers keep its spelling and its path (next test).
func TestResolveNormalizesDockerHubAliases(t *testing.T) {
	refs := []string{
		"golang@sha256:" + fixtureDigestC,
		"golang:1.27.4-alpine@sha256:" + fixtureDigestC,
		"docker.io/golang@sha256:" + fixtureDigestC,
		"docker.io/library/golang:1.27.4-alpine@sha256:" + fixtureDigestC,
		"index.docker.io/library/golang@sha256:" + fixtureDigestC,
	}
	canonicalManifest := "https://registry-1.docker.io/v2/library/golang/manifests/sha256:" + fixtureDigestC
	canonicalToken := "https://auth.docker.io/token?scope=repository%3Alibrary%2Fgolang%3Apull&service=registry.docker.io"
	for _, ref := range refs {
		t.Run(ref, func(t *testing.T) {
			tr := &fakeTransport{
				queues: map[string][]fakeResponse{
					canonicalManifest: {
						{status: 401, body: `{}`},
						{status: 200, body: manifestWithLayers()},
					},
				},
				files: map[string]fakeResponse{
					canonicalToken: {status: 200, body: tokenJSON("anon")},
				},
			}
			resolution, _, err := Resolve(context.Background(), fetcherOver(tr), ref)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if resolution != Resolvable {
				t.Fatalf("resolution = %v, want Resolvable", resolution)
			}
			if got := tr.requestCount(); got != 3 {
				t.Fatalf("the resolution made %d requests, want 3 (all against the canonical URLs)", got)
			}
			for i, request := range tr.requestsSnapshot() {
				if request != canonicalManifest && request != canonicalToken {
					t.Errorf("request %d went to %q, not one of the canonical URLs", i, request)
				}
			}
			canonical, err := CanonicalRef(ref)
			if err != nil {
				t.Fatalf("CanonicalRef: %v", err)
			}
			if want := "docker.io/library/golang@sha256:" + fixtureDigestC; canonical != want {
				t.Errorf("CanonicalRef = %q, want %q", canonical, want)
			}
		})
	}
	// A namespaced (non-official) repository gains no library/ prefix,
	// and the API host spelling keeps both its host and its path — the
	// pullers rewrite neither.
	for ref, want := range map[string]string{
		"myorg/myimage@sha256:" + fixtureDigestA:                       "docker.io/myorg/myimage@sha256:" + fixtureDigestA,
		"docker.io/myorg/myimage@sha256:" + fixtureDigestA:             "docker.io/myorg/myimage@sha256:" + fixtureDigestA,
		"registry-1.docker.io/library/golang@sha256:" + fixtureDigestC: "registry-1.docker.io/library/golang@sha256:" + fixtureDigestC,
	} {
		canonical, err := CanonicalRef(ref)
		if err != nil {
			t.Fatalf("CanonicalRef(%q): %v", ref, err)
		}
		if canonical != want {
			t.Errorf("CanonicalRef(%q) = %q, want %q", ref, canonical, want)
		}
	}
}

// The probe queries the repository the node will pull, never a
// friendlier one. The pullers' host rule reads an uppercase first
// segment as a registry host, so Registry/service-ca-operator pulls
// from the host Registry — rerouting it to Docker Hub turned a valid
// override into a hard refusal. A pin spelled with Docker Hub's API
// host keeps its repository untouched: registry-1.docker.io/golang is
// not docker.io/library/golang, and only the latter exists. Each form
// resolves at its own request URL and dedupes under its own canonical
// key.
func TestResolveProbesTheRepositoryTheNodePulls(t *testing.T) {
	t.Run("an uppercase first segment is a registry host", func(t *testing.T) {
		ref := "Registry/service-ca-operator@sha256:" + fixtureDigestA
		manifestURL := "https://Registry/v2/service-ca-operator/manifests/sha256:" + fixtureDigestA
		tr := &fakeTransport{files: map[string]fakeResponse{
			manifestURL: {status: 200, body: manifestWithLayers()},
		}}
		resolution, _, err := Resolve(context.Background(), fetcherOver(tr), ref)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if resolution != Resolvable {
			t.Fatalf("resolution = %v, want Resolvable", resolution)
		}
		if got := tr.requestsSnapshot(); !slices.Equal(got, []string{manifestURL}) {
			t.Fatalf("requests = %v, want the direct read of the host the pin names alone — no Docker Hub routing, no handshake", got)
		}
		canonical, err := CanonicalRef(ref)
		if err != nil {
			t.Fatal(err)
		}
		if want := "Registry/service-ca-operator@sha256:" + fixtureDigestA; canonical != want {
			t.Errorf("CanonicalRef = %q, want %q", canonical, want)
		}
	})
	t.Run("the API host spelling keeps its repository", func(t *testing.T) {
		ref := "registry-1.docker.io/golang@sha256:" + fixtureDigestC
		manifestURL := "https://registry-1.docker.io/v2/golang/manifests/sha256:" + fixtureDigestC
		tokenURL := "https://auth.docker.io/token?scope=repository%3Agolang%3Apull&service=registry.docker.io"
		tr := &fakeTransport{
			queues: map[string][]fakeResponse{
				manifestURL: {
					{status: 401, body: `{}`},
					{status: 404, body: `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`},
				},
			},
			files: map[string]fakeResponse{
				tokenURL: {status: 200, body: tokenJSON("anon")},
			},
		}
		resolution, _, err := Resolve(context.Background(), fetcherOver(tr), ref)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if resolution != Missing {
			t.Fatalf("resolution = %v, want Missing", resolution)
		}
		if got, want := tr.requestsSnapshot(), []string{manifestURL, tokenURL, manifestURL}; !slices.Equal(got, want) {
			t.Fatalf("requests = %v, want the challenge, the handshake, and the authorized read of the unchanged repository %v", got, want)
		}
		canonical, err := CanonicalRef(ref)
		if err != nil {
			t.Fatal(err)
		}
		if want := "registry-1.docker.io/golang@sha256:" + fixtureDigestC; canonical != want {
			t.Errorf("CanonicalRef = %q, want %q", canonical, want)
		}
	})
}

// A dotted name with no slash is a docker.io repository, not a
// registry prefix: docker reads example.builder@sha256:… as
// docker.io/library/example.builder@sha256:… (the shape the scc
// builder validator accepts), so the resolution must query Docker
// Hub's library namespace instead of refusing the reference as a
// registry with no repository.
func TestResolveDottedBareNameIsADockerIORepository(t *testing.T) {
	ref := "example.builder@sha256:" + fixtureDigestC
	canonicalManifest := "https://registry-1.docker.io/v2/library/example.builder/manifests/sha256:" + fixtureDigestC
	canonicalToken := "https://auth.docker.io/token?scope=repository%3Alibrary%2Fexample.builder%3Apull&service=registry.docker.io"
	tr := &fakeTransport{
		queues: map[string][]fakeResponse{
			canonicalManifest: {
				{status: 401, body: `{}`},
				{status: 200, body: manifestWithLayers()},
			},
		},
		files: map[string]fakeResponse{
			canonicalToken: {status: 200, body: tokenJSON("anon")},
		},
	}
	resolution, _, err := Resolve(context.Background(), fetcherOver(tr), ref)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolution != Resolvable {
		t.Fatalf("resolution = %v, want Resolvable", resolution)
	}
	for i, request := range tr.requestsSnapshot() {
		if request != canonicalManifest && request != canonicalToken {
			t.Errorf("request %d went to %q, not one of the canonical docker.io URLs", i, request)
		}
	}
	canonical, err := CanonicalRef(ref)
	if err != nil {
		t.Fatalf("CanonicalRef: %v", err)
	}
	if want := "docker.io/library/example.builder@sha256:" + fixtureDigestC; canonical != want {
		t.Errorf("CanonicalRef = %q, want %q", canonical, want)
	}
}

// The public-repository fast path: quay.io serves some repositories'
// manifests without a token, and a direct 200 resolves without any
// handshake.
func TestResolveDirectReadResolves(t *testing.T) {
	ref := fixtureRef("quay.io", "openshift/origin-service-ca-operator", fixtureDigestA)
	manifestURL, _, _, err := PinnedDigestURL(ref)
	if err != nil {
		t.Fatal(err)
	}
	tr := &fakeTransport{files: map[string]fakeResponse{
		manifestURL: {status: 200, body: manifestWithLayers()},
	}}
	resolution, _, err := Resolve(context.Background(), fetcherOver(tr), ref)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolution != Resolvable {
		t.Fatalf("resolution = %v, want Resolvable", resolution)
	}
	if got := tr.requestCount(); got != 1 {
		t.Errorf("the resolution made %d requests, want 1 (the direct read alone)", got)
	}
}

// A 404 is Missing — no token is requested for a manifest the
// registry says is unknown.
func TestResolveMissing(t *testing.T) {
	ref := fixtureRef("quay.io", "openshift/origin-machine-config-operator", fixtureDigestA)
	manifestURL, _, _, err := PinnedDigestURL(ref)
	if err != nil {
		t.Fatal(err)
	}
	tr := &fakeTransport{files: map[string]fakeResponse{
		manifestURL: {status: 404, body: `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`},
	}}
	resolution, _, err := Resolve(context.Background(), fetcherOver(tr), ref)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolution != Missing {
		t.Fatalf("resolution = %v, want Missing", resolution)
	}
	if got := tr.requestCount(); got != 1 {
		t.Errorf("the resolution made %d requests, want 1 (no handshake for a 404)", got)
	}
}

// A challenge that persists after the anonymous token is Unpullable:
// the token was already tried, so what the registry still refuses an
// anonymous pull cannot read. A plain 403 — no rate-limit signal — is
// the denial shape too.
func TestResolveUnpullableAfterTheHandshake(t *testing.T) {
	for name, finalStatus := range map[string]int{"a persistent 401": 401, "a plain 403": 403} {
		t.Run(name, func(t *testing.T) {
			ref := fixtureRef("ghcr.io", "complianceascode/compliance-operator-catalog", fixtureDigestB)
			manifestURL, repo, auth, err := PinnedDigestURL(ref)
			if err != nil {
				t.Fatal(err)
			}
			tr := &fakeTransport{
				queues: map[string][]fakeResponse{
					manifestURL: {{status: 401}, {status: finalStatus}},
				},
				files: map[string]fakeResponse{
					AnonymousTokenURL(*auth, repo): {status: 200, body: tokenJSON("grants-nothing")},
				},
			}
			resolution, _, err := Resolve(context.Background(), fetcherOver(tr), ref)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if resolution != Unpullable {
				t.Fatalf("resolution = %v, want Unpullable", resolution)
			}
		})
	}
}

// A refusal carrying a rate-limit signal is not a denial: the registry
// throttled the read (a 429, or a 403 carrying Retry-After or the
// GitHub-style X-RateLimit pair), so the digest was never judged —
// Unknown, never Unpullable, and a rate-limited registry cannot
// refuse a healthy create. The post-token cases are the security
// finding's exact shape: a successful token request followed by a
// throttled 403. The direct 403 cases pin the handshake
// short-circuit: the throttle returns before any token is requested,
// so a later denial can never replace the advisory verdict — one
// manifest request, no token.
func TestResolveThrottledRefusalIsUnknown(t *testing.T) {
	cases := []struct {
		name          string
		manifestQueue []fakeResponse
		wantRequests  []string
	}{
		{
			name:          "post-token 403 with Retry-After",
			manifestQueue: []fakeResponse{{status: 401}, {status: 403, header: header("Retry-After", "120")}},
			wantRequests:  []string{"manifest", "token", "manifest"},
		},
		{
			name:          "post-token 403 with the X-RateLimit pair",
			manifestQueue: []fakeResponse{{status: 401}, {status: 403, header: header("X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "1795780830")}},
			wantRequests:  []string{"manifest", "token", "manifest"},
		},
		{
			name:          "a direct 403 with Retry-After",
			manifestQueue: []fakeResponse{{status: 403, header: header("Retry-After", "120")}},
			wantRequests:  []string{"manifest"},
		},
		{
			name:          "a direct 403 with the X-RateLimit pair",
			manifestQueue: []fakeResponse{{status: 403, header: header("X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "1795780830")}},
			wantRequests:  []string{"manifest"},
		},
		{
			name:          "a direct 429",
			manifestQueue: []fakeResponse{{status: 429, header: header("Retry-After", "60")}},
			wantRequests:  []string{"manifest"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref := fixtureRef("ghcr.io", "complianceascode/compliance-operator-catalog", fixtureDigestB)
			manifestURL, repo, auth, err := PinnedDigestURL(ref)
			if err != nil {
				t.Fatal(err)
			}
			tokenURL := AnonymousTokenURL(*auth, repo)
			tr := &fakeTransport{
				queues: map[string][]fakeResponse{
					manifestURL: tc.manifestQueue,
				},
				files: map[string]fakeResponse{
					tokenURL: {status: 200, body: tokenJSON("throttled-anyway")},
				},
			}
			resolution, reason, err := Resolve(context.Background(), fetcherOver(tr), ref)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if resolution != Unknown {
				t.Fatalf("resolution = %v, want Unknown", resolution)
			}
			if !strings.Contains(reason, "rate-limited") {
				t.Errorf("reason %q does not name the throttle", reason)
			}
			want := make([]string, 0, len(tc.wantRequests))
			for _, r := range tc.wantRequests {
				switch r {
				case "manifest":
					want = append(want, manifestURL)
				case "token":
					want = append(want, tokenURL)
				}
			}
			if got := tr.requestsSnapshot(); !slices.Equal(got, want) {
				t.Errorf("requests = %v, want %v", got, want)
			}
		})
	}
}

// The unknown state carries a reason: a 5xx the bounded retries
// cannot clear, and a 200 body that is not a manifest, both classify
// unknown — an outage is advisory, never a refusal.
func TestResolveUnknownIsAdvisory(t *testing.T) {
	cases := []struct {
		name   string
		ref    string
		tr     *fakeTransport
		wantIn string
	}{
		{
			name: "a 200 error page is not a manifest",
			ref:  fixtureRef("quay.io", "openshift/foo", fixtureDigestA),
			tr: func() *fakeTransport {
				ref := fixtureRef("quay.io", "openshift/foo", fixtureDigestA)
				manifestURL, _, _, _ := PinnedDigestURL(ref)
				return &fakeTransport{files: map[string]fakeResponse{
					manifestURL: {status: 200, body: "<html>maintenance</html>"},
				}}
			}(),
			wantIn: "not a manifest",
		},
		{
			name: "a persistent 5xx",
			ref:  fixtureRef("ghcr.io", "complianceascode/foo", fixtureDigestB),
			tr: func() *fakeTransport {
				ref := fixtureRef("ghcr.io", "complianceascode/foo", fixtureDigestB)
				manifestURL, _, _, _ := PinnedDigestURL(ref)
				return &fakeTransport{queues: map[string][]fakeResponse{
					manifestURL: {{status: 503}, {status: 503}, {status: 503}},
				}}
			}(),
			wantIn: "unexpected status 503",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolution, reason, err := Resolve(context.Background(), fetcherOver(tc.tr), tc.ref)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if resolution != Unknown {
				t.Fatalf("resolution = %v, want Unknown", resolution)
			}
			if !strings.Contains(reason, tc.wantIn) {
				t.Errorf("reason %q does not carry %q", reason, tc.wantIn)
			}
		})
	}
}

// A broken token endpoint is an outage, not a pullability verdict:
// the handshake could not run, so no authorized manifest request was
// ever made and the reference is unknown — whatever the auth endpoint
// answered. A 404 from the token endpoint must not read as a missing
// manifest, and a 401/403 must not read as an unpullable one; only a
// refusal on the authorized manifest request itself (the test above)
// is Unpullable.
func TestResolveBrokenAuthEndpointIsUnknown(t *testing.T) {
	ref := fixtureRef("docker.io", "library/golang", fixtureDigestC)
	manifestURL, repo, auth, err := PinnedDigestURL(ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{404, 401, 403, 500} {
		t.Run(fmt.Sprintf("token endpoint %d", status), func(t *testing.T) {
			tr := &fakeTransport{
				queues: map[string][]fakeResponse{
					manifestURL: {{status: 401}},
				},
				files: map[string]fakeResponse{
					AnonymousTokenURL(*auth, repo): {status: status, body: "down"},
				},
			}
			resolution, reason, err := Resolve(context.Background(), fetcherOver(tr), ref)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if resolution != Unknown {
				t.Fatalf("resolution = %v, want Unknown", resolution)
			}
			if !strings.Contains(reason, "anonymous read token") {
				t.Errorf("reason %q does not name the broken handshake", reason)
			}
		})
	}
}

// A malformed reference is an error, never a classification: no
// digest, a bad digest, an empty repository, a traversal segment, and
// a name the pullers' reference grammar refuses all fail before any
// request exists to issue — the grammar cases are the steering
// attempts ("?", "#", "%", an uppercase repository, a malformed port)
// a settings mistake could otherwise turn into a request's path or
// query.
func TestResolveRefusesMalformedRefs(t *testing.T) {
	cases := []struct {
		ref  string
		want string
	}{
		{"quay.io/repo/image:tag", "carries no @sha256 digest"},
		{"quay.io/repo/image@sha256:zz", "not sha256:<64 hex characters>"},
		{"quay.io/repo/image@md5:abc", "not sha256:<64 hex characters>"},
		{"quay.io/@sha256:" + fixtureDigestA, `path segment ""`},
		{"quay.io/repo/../image@sha256:" + fixtureDigestA, `path segment ".."`},
		{"quay.io/repo/ima?ge@sha256:" + fixtureDigestA, "is not a pullable image name"},
		{"quay.io/repo/ima#ge@sha256:" + fixtureDigestA, "is not a pullable image name"},
		{"quay.io/repo/ima%2fge@sha256:" + fixtureDigestA, "is not a pullable image name"},
		{"mirror.example.com/repo?steered=query@sha256:" + fixtureDigestA, "is not a pullable image name"},
		{"quay.io/repo/ImaGe@sha256:" + fixtureDigestA, "is not a pullable image name"},
		{"quay.io/repo/-image@sha256:" + fixtureDigestA, "is not a pullable image name"},
		// The empty and invalid tags: stripping them would probe a
		// different, valid reference while the configured spelling
		// fails the pullers' own parse at rollout.
		{"quay.io/openshift/origin-service-ca-operator:@sha256:" + fixtureDigestA, "is not a valid tag"},
		{"quay.io/repo/image:with space@sha256:" + fixtureDigestA, "is not a valid tag"},
		{"mirror.example.com/internal/repo@sha256:" + fixtureDigestA + "?x=1", "not sha256:<64 hex characters>"},
		{"mirror.example.com:443x/internal/repo@sha256:" + fixtureDigestA, "is not a registry host"},
		{"[::1/intl/repo@sha256:" + fixtureDigestA, "is not a registry host"},
		{"_mirror.example.com/internal/repo@sha256:" + fixtureDigestA, "is not a registry host"},
	}
	for _, tc := range cases {
		_, _, err := Resolve(context.Background(), fetcherOver(rejectingTransport{}), tc.ref)
		if err == nil {
			t.Errorf("the malformed reference %q resolved without an error", tc.ref)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("the error for %q = %q, want it to carry %q", tc.ref, err, tc.want)
		}
	}
}

// ReviewedRefHost classifies a reference by its normalized host: the
// four table spellings — docker.io gained through every bare name,
// index.docker.io alias, and explicit spelling — are reviewed; a
// mirror override, a local registry, and an uppercase bare name
// (the pullers' host split makes it a host) are not. A malformed
// reference errors, per parsePinned.
func TestReviewedRefHost(t *testing.T) {
	for _, ref := range []string{
		"quay.io/okd/scos-content@sha256:" + fixtureDigestA,
		"ghcr.io/org/image@sha256:" + fixtureDigestA,
		"golang@sha256:" + fixtureDigestC,
		"index.docker.io/library/golang@sha256:" + fixtureDigestC,
		"docker.io/library/golang@sha256:" + fixtureDigestC,
		"registry-1.docker.io/library/golang@sha256:" + fixtureDigestC,
		"example.builder@sha256:" + fixtureDigestC,
	} {
		reviewed, err := ReviewedRefHost(ref)
		if err != nil {
			t.Errorf("ReviewedRefHost(%q): %v", ref, err)
			continue
		}
		if !reviewed {
			t.Errorf("ReviewedRefHost(%q) = false, want the reviewed registry", ref)
		}
	}
	for _, ref := range []string{
		fixtureRef("mirror.example.com", "internal/service-ca-operator", fixtureDigestA),
		"registry:5000/internal/repo@sha256:" + fixtureDigestA,
		"[::1]:5000/internal/repo@sha256:" + fixtureDigestA,
		"Registry/service-ca-operator@sha256:" + fixtureDigestA,
	} {
		reviewed, err := ReviewedRefHost(ref)
		if err != nil {
			t.Errorf("ReviewedRefHost(%q): %v", ref, err)
			continue
		}
		if reviewed {
			t.Errorf("ReviewedRefHost(%q) = true, want an unreviewed host", ref)
		}
	}
	if _, err := ReviewedRefHost("quay.io/repo/ImaGe@sha256:" + fixtureDigestA); err == nil {
		t.Error("ReviewedRefHost accepted a malformed reference")
	}
}

// rejectingTransport fails any request: the malformed-ref cases must
// be refused before one exists to issue.
type rejectingTransport struct{}

func (rejectingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("rejectingTransport: no request may be issued")
}

// A host outside the three-registries table — a layer setting's
// mirror override — is read directly and anonymously: resolvable on a
// 200, missing on a 404, and a challenge reads unknown (never
// unpullable), with no token request ever issued.
func TestResolveForeignHostIsDirectOnly(t *testing.T) {
	ref := fixtureRef("mirror.example.com", "internal/service-ca-operator", fixtureDigestA)
	manifestURL, _, auth, err := PinnedDigestURL(ref)
	if err != nil {
		t.Fatal(err)
	}
	if auth != nil {
		t.Fatalf("the foreign-host reference carries a handshake: %+v", auth)
	}
	if !strings.HasPrefix(manifestURL, "https://mirror.example.com/v2/internal/service-ca-operator/manifests/sha256:") {
		t.Fatalf("the manifest URL %q is not the mirror's own /v2 API", manifestURL)
	}
	cases := []struct {
		name       string
		status     int
		body       string
		want       Resolution
		wantReason string
	}{
		{"resolves directly", 200, manifestWithLayers(), Resolvable, ""},
		{"missing", 404, "{}", Missing, ""},
		{"challenge reads unknown", 401, "{}", Unknown, "challenged"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &fakeTransport{files: map[string]fakeResponse{
				manifestURL: {status: tc.status, body: tc.body},
			}}
			resolution, reason, err := Resolve(context.Background(), fetcherOver(tr), ref)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if resolution != tc.want {
				t.Fatalf("resolution = %v, want %v", resolution, tc.want)
			}
			if tc.wantReason != "" && !strings.Contains(reason, tc.wantReason) {
				t.Errorf("reason %q does not carry %q", reason, tc.wantReason)
			}
			if got := tr.requestCount(); got != 1 {
				t.Errorf("the resolution made %d requests, want 1 (no handshake for a foreign host)", got)
			}
		})
	}
}
