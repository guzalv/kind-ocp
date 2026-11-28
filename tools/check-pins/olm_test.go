package main

import (
	"context"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/internal/layers/olm"
)

// callerTable builds one reviewed-digest table over the synthetic
// canned asset bodies — the caller-built tables the olm package's own
// test doctrine prescribes (the production pins bind the real release
// bytes, which the unit suite does not embed).
func callerTable() map[string]string {
	return map[string]string{
		olmCrdsFile: sha256Hex(testOLMCrdsBody),
		olmOlmFile:  sha256Hex(testOLMOlmBody),
	}
}

// checkOLMResult runs checkOLMAgainst over one transport and digest
// table, failing the test on a structural error.
func checkOLMResult(t *testing.T, tr *fakeTransport, table map[string]string) result {
	t.Helper()
	c, _ := olmTestClient(tr)
	res, err := checkOLMAgainst(context.Background(), c, table)
	if err != nil {
		t.Fatalf("checkOLMAgainst: %v", err)
	}
	return res
}

// TestCheckOLMCurrent pins the all-clear: the pinned release's two
// assets matching the (caller-built) reviewed digests, no OLM release
// newer than the pin existing (the listing's newest stable release
// being the pin), the release's go.mod naming the operator-registry
// version the pinned image carries, and the recorded quay.io manifest
// for the pinned tag still hashing to the pinned digest — every URL
// derived from the enforcing constants. The asset downloads go
// through GitHub's signed release-asset redirect, which is followed
// to the CDN with no Referer sent.
func TestCheckOLMCurrent(t *testing.T) {
	files := olmCurrentFiles(t, nil)
	tr := &fakeTransport{files: files}
	res := checkOLMResult(t, tr, callerTable())
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	for _, want := range []string{
		"no OLM release newer than " + olm.DefaultVersion + " exists",
		"the listing's newest stable release is " + olm.DefaultVersion,
		"match their reviewed digests",
		olmOperatorRegistryModule,
		"matching the pinned configmap registry image's tag",
		"still hashes to the pinned digest",
	} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
	// Every source was consulted through its real URL: both release
	// assets (each a download redirect plus a CDN fetch), the release
	// listing, the release's go.mod, and the registry manifest for
	// the pinned tag.
	if got := tr.requestCount(); got != 7 {
		t.Errorf("the check made %d requests, want 7 (two assets through their redirects, the listing, go.mod, registry manifest)", got)
	}
	for _, url := range []string{
		olmAssetURL(olm.DefaultVersion, olmCrdsFile),
		olmAssetURL(olm.DefaultVersion, olmOlmFile),
		olmAssetCDNURL(olmCrdsFile),
		olmAssetCDNURL(olmOlmFile),
		releasesListingURL(olmReleasesAPI, 1),
		olmRawBase + "/" + olm.DefaultVersion + "/go.mod",
	} {
		if !tr.requested(url) {
			t.Errorf("the check never consulted %s", url)
		}
	}
	name, tag, _ := pinnedConfigmapRegistry(t)
	manifestURL, err := registryManifestURL(name, tag)
	if err != nil {
		t.Fatal(err)
	}
	if !tr.requested(manifestURL) {
		t.Errorf("the check never consulted %s", manifestURL)
	}
	// The signed release-asset redirect was followed without a
	// Referer: the CDN request carries none.
	for _, referer := range tr.sentReferers() {
		if referer != "" {
			t.Errorf("a request carried a Referer: %q", referer)
		}
	}
}

// TestCheckOLMAssetDigestDrift pins the same-release digest change:
// a release asset whose bytes no longer hash to its reviewed digest
// is a same-tag digest change naming the file and both digests — per
// changed asset, so one changed asset reports one detail.
func TestCheckOLMAssetDigestDrift(t *testing.T) {
	t.Run("one changed asset", func(t *testing.T) {
		table := map[string]string{
			olmCrdsFile: sha256Hex("different bytes entirely"),
			olmOlmFile:  sha256Hex(testOLMOlmBody),
		}
		tr := &fakeTransport{files: olmCurrentFiles(t, nil)}
		res := checkOLMResult(t, tr, table)
		if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftSameTagDigest {
			t.Fatalf("state %v, details %+v, want drifted with one same-tag detail", res.state, res.details)
		}
		text := res.details[0].text
		for _, want := range []string{olmCrdsFile, "not what was reviewed", sha256Hex("different bytes entirely")} {
			if !strings.Contains(text, want) {
				t.Errorf("the drift detail does not name %q: %s", want, text)
			}
		}
		if strings.Contains(text, olmOlmFile) {
			t.Errorf("the drift detail names the unchanged asset: %s", text)
		}
	})
	t.Run("both changed assets", func(t *testing.T) {
		table := map[string]string{
			olmCrdsFile: sha256Hex("other crds"),
			olmOlmFile:  sha256Hex("other olm"),
		}
		tr := &fakeTransport{files: olmCurrentFiles(t, nil)}
		res := checkOLMResult(t, tr, table)
		if res.state != stateDrifted || len(res.details) != 2 {
			t.Fatalf("state %v, details %+v, want drifted with two details", res.state, res.details)
		}
		if res.details[0].kind != driftSameTagDigest || res.details[1].kind != driftSameTagDigest {
			t.Errorf("drift kinds = [%v %v], want two same-tag digest changes", res.details[0].kind, res.details[1].kind)
		}
	})
}

// mutateOLMListing replaces the canned OLM release listing with the
// given one — the mutation behind every newest-release fixture.
func mutateOLMListing(listing ...githubRelease) func(url string, resp fakeResponse) fakeResponse {
	return func(url string, resp fakeResponse) fakeResponse {
		if url == releasesListingURL(olmReleasesAPI, 1) {
			return fakeResponse{status: 200, body: releaseListingJSON(listing...)}
		}
		return resp
	}
}

// TestCheckOLMNewerReleaseDrift pins the newer-release drift: a
// newest OLM release above the pin is its own drift kind, even though
// the pinned release's own artifacts all still match.
func TestCheckOLMNewerReleaseDrift(t *testing.T) {
	files := olmCurrentFiles(t, mutateOLMListing(
		stableRelease("v0.47.0"),
		stableRelease(olm.DefaultVersion),
	))
	res := checkOLMResult(t, &fakeTransport{files: files}, callerTable())
	if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftNewerRelease {
		t.Fatalf("state %v, details %+v, want drifted with one newer-release detail", res.state, res.details)
	}
	for _, want := range []string{"v0.47.0", "the newest stable release", olm.DefaultVersion} {
		if !strings.Contains(res.details[0].text, want) {
			t.Errorf("the drift detail does not name %q: %s", want, res.details[0].text)
		}
	}
}

// TestCheckOLMVersionSignalDrift pins the configmap registry image's
// tie to its release: the release's go.mod naming an operator-registry
// version the pinned image does not carry is drift of its own kind —
// a version mismatch, not a newer release, because which pin moved is
// not implied — telling the maintainer to retie the image pin. The
// signal comes from the release's go.mod at the tag, never from
// quay.io's tag listings (no registry tag-list URL is ever consulted).
func TestCheckOLMVersionSignalDrift(t *testing.T) {
	_, tag, _ := pinnedConfigmapRegistry(t)
	files := olmCurrentFiles(t, func(url string, resp fakeResponse) fakeResponse {
		if url == olmRawBase+"/"+olm.DefaultVersion+"/go.mod" {
			return fakeResponse{status: 200, body: olmReleaseGoMod("v1.99.0")}
		}
		return resp
	})
	tr := &fakeTransport{files: files}
	res := checkOLMResult(t, tr, callerTable())
	if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftVersionMismatch {
		t.Fatalf("state %v, details %+v, want drifted with one version-mismatch detail", res.state, res.details)
	}
	text := res.details[0].text
	for _, want := range []string{olmOperatorRegistryModule + " v1.99.0", "configmap registry image tag is " + tag, "retie"} {
		if !strings.Contains(text, want) {
			t.Errorf("the drift detail does not name %q: %s", want, text)
		}
	}
	// The signal never consults the registry's tag listings.
	for _, listing := range []string{"/tags/", "_catalog"} {
		if tr.requestedMatching(listing) {
			t.Errorf("the version signal consulted a tag listing (%s): %v", listing, tr.requests)
		}
	}
}

// republishedManifestBody stands in for a re-published image: a
// well-formed image manifest (the shape validation accepts — a config
// descriptor and at least one layer descriptor, every digest a full
// sha256) whose bytes hash to something other than the recorded
// manifest's digest.
func republishedManifestBody() string {
	return manifestWithLayers(baseLayerBody)
}

// TestCheckOLMQuayTagDigestDrift pins the same-tag rule on the
// configmap registry image: the pinned tag's manifest on the registry
// — a well-formed manifest, its shape proven before the hash —
// hashing to anything but the pinned digest is a same-tag digest
// change naming both digests.
func TestCheckOLMQuayTagDigestDrift(t *testing.T) {
	name, tag, digest := pinnedConfigmapRegistry(t)
	manifestURL, err := registryManifestURL(name, tag)
	if err != nil {
		t.Fatal(err)
	}
	files := olmCurrentFiles(t, func(url string, resp fakeResponse) fakeResponse {
		if url == manifestURL {
			return fakeResponse{status: 200, body: republishedManifestBody()}
		}
		return resp
	})
	res := checkOLMResult(t, &fakeTransport{files: files}, callerTable())
	if res.state != stateDrifted || len(res.details) != 1 || res.details[0].kind != driftSameTagDigest {
		t.Fatalf("state %v, details %+v, want drifted with one same-tag detail", res.state, res.details)
	}
	text := res.details[0].text
	for _, want := range []string{"tag " + tag, "now resolves to", digest, "re-published"} {
		if !strings.Contains(text, want) {
			t.Errorf("the drift detail does not name %q: %s", want, text)
		}
	}
}

// TestCheckOLMAllDriftKindsTogether pins the accumulation: every drift
// surface firing at once reports five details — both assets, the
// newer release, the untied image, and the re-published tag — each as
// its own line in a fixed order.
func TestCheckOLMAllDriftKindsTogether(t *testing.T) {
	name, tag, _ := pinnedConfigmapRegistry(t)
	manifestURL, err := registryManifestURL(name, tag)
	if err != nil {
		t.Fatal(err)
	}
	files := olmCurrentFiles(t, func(url string, resp fakeResponse) fakeResponse {
		switch url {
		case releasesListingURL(olmReleasesAPI, 1):
			return fakeResponse{status: 200, body: releaseListingJSON(
				stableRelease("v0.47.0"),
				stableRelease(olm.DefaultVersion),
			)}
		case olmRawBase + "/" + olm.DefaultVersion + "/go.mod":
			return fakeResponse{status: 200, body: olmReleaseGoMod("v1.99.0")}
		case manifestURL:
			return fakeResponse{status: 200, body: republishedManifestBody()}
		}
		return resp
	})
	table := map[string]string{
		olmCrdsFile: sha256Hex("other crds"),
		olmOlmFile:  sha256Hex("other olm"),
	}
	res := checkOLMResult(t, &fakeTransport{files: files}, table)
	if res.state != stateDrifted || len(res.details) != 5 {
		t.Fatalf("state %v, details %+v, want drifted with 5 details", res.state, res.details)
	}
	wantKinds := []driftKind{driftSameTagDigest, driftSameTagDigest, driftNewerRelease, driftVersionMismatch, driftSameTagDigest}
	for i, want := range wantKinds {
		if res.details[i].kind != want {
			t.Errorf("detail %d kind = %v, want %v", i, res.details[i].kind, want)
		}
	}
}

// TestCheckOLMUnknownOnOutage pins the outage rule on the real
// redirect flow: a release asset whose CDN fetch fails after its
// bounded retries is an unknown result naming the reviewed download
// URL and the status — never the CDN target or its signed query
// values — and never drift.
func TestCheckOLMUnknownOnOutage(t *testing.T) {
	files := olmCurrentFiles(t, func(url string, resp fakeResponse) fakeResponse {
		if url == olmAssetCDNURL(olmCrdsFile) {
			return fakeResponse{status: 503, body: "down"}
		}
		return resp
	})
	tr := &fakeTransport{files: files}
	c, sleeper := olmTestClient(tr)
	res, err := checkOLMAgainst(context.Background(), c, callerTable())
	if err != nil {
		t.Fatalf("an outage failed the run: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown for an outage; details %+v", res.state, res.details)
	}
	for _, want := range []string{"fetching OLM " + olm.DefaultVersion + "'s " + olmCrdsFile, "unexpected status 503"} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the unknown reason does not name %q: %q", want, res.reason)
		}
	}
	if strings.Contains(res.reason, "SIGNED-QUERY-VALUE") || strings.Contains(res.reason, "release-assets.githubusercontent.com") {
		t.Errorf("the unknown reason names the redirect target or its signed value: %q", res.reason)
	}
	// Four attempts, each a download redirect plus a CDN request.
	if got := tr.requestCount(); got != 8 {
		t.Errorf("the outage made %d requests, want 8 (four attempts of redirect plus CDN)", got)
	}
	if got := len(sleeper.recorded()); got != 3 {
		t.Errorf("the outage recorded %d backoff waits, want 3", got)
	}
}

// TestCheckOLMUnknownOnUnexpectedShapes pins the shape rule: a
// payload the checker cannot reduce to the reviewed source's shape is
// unknown, never a guess — never drift. Every new refusal path is
// covered: a listing page that is not a JSON array, a go.mod naming a
// version that is not a plain release tag, and a registry body that
// is not a manifest or manifest index (not JSON, not schemaVersion 2,
// neither shape, or recognizable only with invalid descriptors — a
// digest-less or empty descriptor, or a valid digest on a descriptor
// missing its mediaType or size or carrying a negative size, is not
// the tag's record) — the shape is proven before the same-tag hash,
// so a registry error page behind a 200 can never read as a digest
// change.
func TestCheckOLMUnknownOnUnexpectedShapes(t *testing.T) {
	registryName, registryTag, _ := pinnedConfigmapRegistry(t)
	manifestURL, err := registryManifestURL(registryName, registryTag)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		mutate func(url string, resp fakeResponse) fakeResponse
		reason string
	}{
		{
			name: "unparseable release listing",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == releasesListingURL(olmReleasesAPI, 1) {
					return fakeResponse{status: 200, body: "<html>maintenance</html>"}
				}
				return resp
			},
			reason: "the release listing page is not a JSON array",
		},
		{
			name: "listing fetch failing",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == releasesListingURL(olmReleasesAPI, 1) {
					return fakeResponse{status: 503, body: "down"}
				}
				return resp
			},
			reason: "the newest-OLM-release determination failed",
		},
		{
			name: "unparseable go.mod",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == olmRawBase+"/"+olm.DefaultVersion+"/go.mod" {
					return fakeResponse{status: 200, body: "<html>maintenance</html>"}
				}
				return resp
			},
			reason: "go.mod does not parse",
		},
		{
			name: "go.mod naming no operator-registry requirement",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == olmRawBase+"/"+olm.DefaultVersion+"/go.mod" {
					return fakeResponse{status: 200, body: "module github.com/operator-framework/operator-lifecycle-manager\n\ngo 1.26.3\n"}
				}
				return resp
			},
			reason: "names no " + olmOperatorRegistryModule + " requirement",
		},
		{
			name: "go.mod naming a non-release-tag version",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == olmRawBase+"/"+olm.DefaultVersion+"/go.mod" {
					return fakeResponse{status: 200, body: olmReleaseGoMod("v1.73.0-rc.1")}
				}
				return resp
			},
			reason: "not a plain vX.Y.Z release tag",
		},
		{
			name: "registry body not JSON",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: "<html>maintenance</html>"}
				}
				return resp
			},
			reason: "the pinned tag's registry body does not parse as JSON",
		},
		{
			name: "registry body not schemaVersion 2",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":1,"manifests":[{"digest":"sha256:` + strings.Repeat("f", 64) + `"}]}`}
				}
				return resp
			},
			reason: "does not carry schemaVersion 2",
		},
		{
			name: "registry body neither manifest nor index",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":2,"errors":[{"message":"maintenance"}]}`}
				}
				return resp
			},
			reason: "neither an image manifest nor a manifest index",
		},
		{
			name: "registry body a manifest index with an empty descriptor",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":2,"manifests":[{}]}`}
				}
				return resp
			},
			reason: "manifest index with an invalid manifest descriptor",
		},
		{
			name: "registry body an image manifest with a digest-less config",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":2,"config":{}}`}
				}
				return resp
			},
			reason: "image manifest with an invalid config descriptor",
		},
		{
			name: "registry body an image manifest with no layers",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":2,"config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":"sha256:` + strings.Repeat("f", 64) + `","size":3215}}`}
				}
				return resp
			},
			reason: "image manifest with no layer descriptors",
		},
		{
			name: "registry body an image manifest with an invalid layer digest",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":2,"config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":"sha256:` + strings.Repeat("f", 64) + `","size":3215},"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:short","size":123},{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:` + strings.Repeat("e", 64) + `","size":456}]}`}
				}
				return resp
			},
			reason: "image manifest with an invalid layer descriptor",
		},
		{
			name: "registry body a manifest index whose descriptor is missing its mediaType",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":2,"manifests":[{"digest":"sha256:` + strings.Repeat("f", 64) + `","size":123}]}`}
				}
				return resp
			},
			reason: "manifest index with an invalid manifest descriptor",
		},
		{
			name: "registry body a manifest index whose descriptor is missing its size",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("f", 64) + `"}]}`}
				}
				return resp
			},
			reason: "manifest index with an invalid manifest descriptor",
		},
		{
			name: "registry body a manifest index whose descriptor carries a negative size",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("f", 64) + `","size":-1}]}`}
				}
				return resp
			},
			reason: "manifest index with an invalid manifest descriptor",
		},
		{
			name: "registry body an image manifest whose config is missing its metadata",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":2,"config":{"digest":"sha256:` + strings.Repeat("f", 64) + `"},"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:` + strings.Repeat("e", 64) + `","size":123}]}`}
				}
				return resp
			},
			reason: "image manifest with an invalid config descriptor",
		},
		{
			name: "registry body an image manifest whose layer is missing its size",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 200, body: `{"schemaVersion":2,"config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":"sha256:` + strings.Repeat("f", 64) + `","size":3215},"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:` + strings.Repeat("e", 64) + `"}]}`}
				}
				return resp
			},
			reason: "image manifest with an invalid layer descriptor",
		},
		{
			name: "registry manifest read failing",
			mutate: func(url string, resp fakeResponse) fakeResponse {
				if url == manifestURL {
					return fakeResponse{status: 404, body: "no such tag"}
				}
				return resp
			},
			reason: "reading the pinned configmap registry image's tag on the registry",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := olmCurrentFiles(t, tc.mutate)
			res := checkOLMResult(t, &fakeTransport{files: files}, callerTable())
			if res.state != stateUnknown {
				t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
			}
			if !strings.Contains(res.reason, tc.reason) {
				t.Errorf("the unknown reason %q does not name %q", res.reason, tc.reason)
			}
		})
	}
}

// TestValidateRegistryManifest pins the registry shape guard
// directly: the recorded real quay.io manifest, a well-formed image
// manifest, and a well-formed manifest index are the tag's record —
// a zero size is a present size, distinct from a missing one — and
// every descriptor-shape refusal carries its fixed reason.
func TestValidateRegistryManifest(t *testing.T) {
	hex64 := strings.Repeat("f", 64)
	const manifestMediaType = "application/vnd.oci.image.manifest.v1+json"
	for _, tc := range []struct {
		name   string
		body   string
		reason string // empty: the body is the tag's record
	}{
		{
			name: "the recorded real image manifest",
			body: recordedConfigmapRegistryManifest(t),
		},
		{
			name: "a well-formed image manifest",
			body: manifestWithLayers(baseLayerBody),
		},
		{
			name: "a well-formed manifest index",
			body: `{"schemaVersion":2,"manifests":[{"mediaType":"` + manifestMediaType + `","digest":"sha256:` + hex64 + `","size":123}]}`,
		},
		{
			name: "a zero-sized descriptor is a present size",
			body: `{"schemaVersion":2,"manifests":[{"mediaType":"` + manifestMediaType + `","digest":"sha256:` + hex64 + `","size":0}]}`,
		},
		{
			name:   "not JSON",
			body:   "<html>maintenance</html>",
			reason: "does not parse as JSON",
		},
		{
			name:   "not schemaVersion 2",
			body:   `{"schemaVersion":1,"manifests":[]}`,
			reason: "does not carry schemaVersion 2",
		},
		{
			name:   "neither manifest nor index",
			body:   `{"schemaVersion":2,"errors":[{"message":"maintenance"}]}`,
			reason: "neither an image manifest nor a manifest index",
		},
		{
			name:   "index descriptor missing its mediaType",
			body:   `{"schemaVersion":2,"manifests":[{"digest":"sha256:` + hex64 + `","size":123}]}`,
			reason: "manifest index with an invalid manifest descriptor",
		},
		{
			name:   "index descriptor missing its size",
			body:   `{"schemaVersion":2,"manifests":[{"mediaType":"` + manifestMediaType + `","digest":"sha256:` + hex64 + `"}]}`,
			reason: "manifest index with an invalid manifest descriptor",
		},
		{
			name:   "index descriptor with a negative size",
			body:   `{"schemaVersion":2,"manifests":[{"mediaType":"` + manifestMediaType + `","digest":"sha256:` + hex64 + `","size":-1}]}`,
			reason: "manifest index with an invalid manifest descriptor",
		},
		{
			name:   "image manifest config missing its metadata",
			body:   `{"schemaVersion":2,"config":{"digest":"sha256:` + hex64 + `"},"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:` + hex64 + `","size":123}]}`,
			reason: "image manifest with an invalid config descriptor",
		},
		{
			name:   "image manifest layer missing its size",
			body:   `{"schemaVersion":2,"config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":"sha256:` + hex64 + `","size":3215},"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:` + hex64 + `"}]}`,
			reason: "image manifest with an invalid layer descriptor",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRegistryManifest([]byte(tc.body))
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("validateRegistryManifest refused the tag's record: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("validateRegistryManifest = %v, want a refusal naming %q", err, tc.reason)
			}
		})
	}
}

// TestCheckOLMRefusesATableMissingAFile pins the structural side of
// the reviewed-digest table: a table missing one of the release's
// files is a broken constant the layer's own fetch would fail on too,
// so the check refuses before any request exists to issue.
func TestCheckOLMRefusesATableMissingAFile(t *testing.T) {
	tr := &fakeTransport{files: olmCurrentFiles(t, nil)}
	c, _ := olmTestClient(tr)
	_, err := checkOLMAgainst(context.Background(), c, map[string]string{olmCrdsFile: sha256Hex(testOLMCrdsBody)})
	if err == nil {
		t.Fatal("checkOLMAgainst accepted a table missing olm.yaml, want the fail-closed refusal")
	}
	if !strings.Contains(err.Error(), "no digest for OLM "+olm.DefaultVersion+"'s "+olmOlmFile) {
		t.Errorf("the refusal does not name the missing file: %v", err)
	}
	if got := tr.requestCount(); got != 0 {
		t.Errorf("the refusal still made %d requests, want 0", got)
	}
}

// TestOperatorRegistryVersion pins the version signal's reader
// directly: a go.mod naming exactly one operator-registry requirement
// yields it, and an unparseable file, a missing requirement,
// conflicting requirements, or a named version that is not a plain
// vX.Y.Z release tag (the shape the pinned image's tag carries) are
// errors naming the shape.
func TestOperatorRegistryVersion(t *testing.T) {
	if got, err := operatorRegistryVersion([]byte(olmReleaseGoMod("v1.73.0"))); err != nil || got != "v1.73.0" {
		t.Errorf("operatorRegistryVersion(synthetic go.mod) = %q, %v, want v1.73.0, nil", got, err)
	}
	for _, tc := range []struct {
		name   string
		gomod  string
		reason string
	}{
		{
			name:   "unparseable",
			gomod:  "<html>maintenance</html>",
			reason: "does not parse",
		},
		{
			name:   "no operator-registry requirement",
			gomod:  "module example.com/m\n\ngo 1.26.3\n",
			reason: "names no " + olmOperatorRegistryModule,
		},
		{
			name:   "conflicting requirements",
			gomod:  "module example.com/m\n\ngo 1.26.3\n\nrequire (\n\t" + olmOperatorRegistryModule + " v1.73.0\n\t" + olmOperatorRegistryModule + " v1.74.0\n)\n",
			reason: "conflicting",
		},
		{
			name:   "non-release-tag version",
			gomod:  olmReleaseGoMod("v1.73.0-rc.1"),
			reason: "not a plain vX.Y.Z release tag",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := operatorRegistryVersion([]byte(tc.gomod))
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("operatorRegistryVersion(%s) = %v, want an error naming %q", tc.name, err, tc.reason)
			}
		})
	}
}

// TestRegistryManifestURL pins the registry URL builder directly: the
// real pinned image's name yields the quay.io manifests URL for its
// tag, and a name on any other host (the quay.io-only rule — a pin
// elsewhere is a source-policy change, not a bump), a hostless name,
// or a path with empty, ".", or ".." segments is refused.
func TestRegistryManifestURL(t *testing.T) {
	name, tag, _ := pinnedConfigmapRegistry(t)
	got, err := registryManifestURL(name, tag)
	if err != nil {
		t.Fatalf("registryManifestURL(%q) = %v, want the pinned image to build", name, err)
	}
	want := "https://quay.io/v2/operator-framework/configmap-operator-registry/manifests/" + tag
	if got != want {
		t.Errorf("registryManifestURL = %q, want %q", got, want)
	}
	for _, bad := range []string{
		"kindest/node",
		"kindest",
		"ghcr.io/operator-framework/configmap-operator-registry",
		"quay.io/operator-framework//configmap-operator-registry",
		"quay.io/operator-framework/../operator-registry",
		"quay.io/operator-framework/.",
	} {
		if _, err := registryManifestURL(bad, tag); err == nil {
			t.Errorf("registryManifestURL(%q) succeeded, want a refusal", bad)
		}
	}
}
