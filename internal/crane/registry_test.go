package crane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/internal/crane/cranetest"
)

// The registry-read tests are hermetic: the crane runner is a fake or
// an inline closure, and no network is touched. They pin the
// verification chain — the tools' own hash binding every trusted
// manifest to its pin, the never-a-tag rule, the concrete-manifest
// media-type rule, and the manifest-list structure rule.

// runnerServing returns a runner that answers every `manifest` call
// with body and fails on anything else.
func runnerServing(body []byte) Runner {
	return func(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		if len(args) == 2 && args[0] == "manifest" {
			return body, nil
		}
		return nil, fmt.Errorf("unexpected crane call: %q", args)
	}
}

// refusingRunner fails if it is ever called.
func refusingRunner(t *testing.T) Runner {
	return func(context.Context, io.Reader, ...string) ([]byte, error) {
		t.Error("the crane runner was contacted for a reference that must be refused first")
		return nil, errors.New("must not be called")
	}
}

// TestParseManifestList pins the structure rule: a manifest list is an
// OCI image index or a Docker manifest list at schema version 2 whose
// every entry is a well-formed image descriptor — a sha256 digest, a
// positive size, a known media type — carrying a concrete image entry
// for both required platforms. The pass and every refusal path.
func TestParseManifestList(t *testing.T) {
	ref := "quay.io/org/repo@sha256:" + strings.Repeat("a", 64)

	// A proper index: both platforms as concrete children, plus the
	// platform-less attestation entry real indexes carry.
	both := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
		`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":741,"platform":{"os":"linux","architecture":"amd64"}},` +
		`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}},` +
		`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("d", 64) + `","size":743}]}`)
	index, err := parseManifestList(both, ref)
	if err != nil {
		t.Errorf("parseManifestList on a list carrying both platforms: %v", err)
	} else if len(index.Manifests) != 3 {
		t.Errorf("parseManifestList returned %d children, want the 3 the list carries", len(index.Manifests))
	}

	// A Docker manifest list is as proper as an OCI index.
	docker := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.list.v2+json","manifests":[` +
		`{"mediaType":"application/vnd.docker.distribution.manifest.v2+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":741,"platform":{"os":"linux","architecture":"amd64"}},` +
		`{"mediaType":"application/vnd.docker.distribution.manifest.v2+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`)
	if _, err := parseManifestList(docker, ref); err != nil {
		t.Errorf("parseManifestList on a Docker manifest list: %v", err)
	}

	// A nested index stays legal as an extra entry — real multi-arch
	// indexes carry other platforms — as long as the required
	// platforms have concrete children.
	extras := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
		`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":741,"platform":{"os":"linux","architecture":"amd64"}},` +
		`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}},` +
		`{"mediaType":"application/vnd.oci.image.index.v1+json","digest":"sha256:` + strings.Repeat("e", 64) + `","size":742,"platform":{"os":"linux","architecture":"ppc64le"}}]}`)
	if _, err := parseManifestList(extras, ref); err != nil {
		t.Errorf("parseManifestList on a list carrying a nested index as an extra entry: %v", err)
	}

	for _, tc := range []struct {
		name    string
		body    string
		refusal string
	}{
		{
			name:    "a concrete image manifest",
			body:    `{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","layers":[]}`,
			refusal: "not an OCI image index or a Docker manifest list",
		},
		{
			name:    "no top-level media type",
			body:    `{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":741,"platform":{"os":"linux","architecture":"amd64"}},{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "not an OCI image index or a Docker manifest list",
		},
		{
			name: "no schema version",
			body: `{"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":741,"platform":{"os":"linux","architecture":"amd64"}},` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "schemaVersion",
		},
		{
			name: "schema version 1",
			body: `{"schemaVersion":1,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":741,"platform":{"os":"linux","architecture":"amd64"}},` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "schemaVersion",
		},
		{
			name: "platform labels with no image descriptors at all",
			body: `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","platforms":[{"os":"linux","architecture":"amd64"},{"os":"linux","architecture":"arm64"}],"manifests":[` +
				`{"platform":{"os":"linux","architecture":"amd64"}},{"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "image descriptor",
		},
		{
			name:    "an empty descriptor list",
			body:    `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`,
			refusal: "carries no image descriptors",
		},
		{
			name: "a child with a malformed digest",
			body: `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:short","size":741,"platform":{"os":"linux","architecture":"amd64"}},` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "whose digest",
		},
		{
			name: "a child with no digest",
			body: `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","size":741,"platform":{"os":"linux","architecture":"amd64"}},` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "whose digest",
		},
		{
			name: "a child with an unknown media type",
			body: `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
				`{"mediaType":"application/vnd.docker.distribution.manifest.v1+prettyjws","digest":"sha256:` + strings.Repeat("b", 64) + `","size":741,"platform":{"os":"linux","architecture":"amd64"}},` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "media type",
		},
		{
			name: "a child with no size",
			body: `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","platform":{"os":"linux","architecture":"amd64"}},` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "whose size",
		},
		{
			name: "a child with a zero size",
			body: `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":0,"platform":{"os":"linux","architecture":"amd64"}},` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "whose size",
		},
		{
			name: "a child with a negative size",
			body: `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":-1,"platform":{"os":"linux","architecture":"amd64"}},` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("c", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "whose size",
		},
		{
			name: "a missing platform",
			body: `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":741,"platform":{"os":"linux","architecture":"amd64"}}]}`,
			refusal: "linux/arm64",
		},
		{
			name: "a platform covered only by a nested index",
			body: `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` +
				`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("b", 64) + `","size":741,"platform":{"os":"linux","architecture":"amd64"}},` +
				`{"mediaType":"application/vnd.oci.image.index.v1+json","digest":"sha256:` + strings.Repeat("e", 64) + `","size":742,"platform":{"os":"linux","architecture":"arm64"}}]}`,
			refusal: "no concrete image entry",
		},
		{
			name:    "malformed JSON",
			body:    `{not json`,
			refusal: "decoding the manifest",
		},
	} {
		if _, err := parseManifestList([]byte(tc.body), ref); err == nil || !strings.Contains(err.Error(), tc.refusal) {
			t.Errorf("parseManifestList on %s = %v, want the %q refusal", tc.name, err, tc.refusal)
		}
	}
}

// TestMissingPlatforms pins the platform arithmetic: nothing missing
// when both are carried, each absent platform reported by name, and a
// nested index labeled with a platform not counting as its coverage.
func TestMissingPlatforms(t *testing.T) {
	both := []Entry{
		{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: "sha256:" + strings.Repeat("b", 64), Size: 741, Platform: &Platform{OS: "linux", Architecture: "amd64"}},
		{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: "sha256:" + strings.Repeat("c", 64), Size: 742, Platform: &Platform{OS: "linux", Architecture: "arm64"}},
		{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: "sha256:" + strings.Repeat("d", 64), Size: 743},
		{},
	}
	if missing := missingPlatforms(both); len(missing) != 0 {
		t.Errorf("missingPlatforms = %v, want none", missing)
	}
	amdOnly := both[:1]
	missing := missingPlatforms(amdOnly)
	if len(missing) != 1 || missing[0] != "linux/arm64" {
		t.Errorf("missingPlatforms = %v, want [linux/arm64]", missing)
	}
	nestedOnly := []Entry{
		both[0],
		{MediaType: "application/vnd.oci.image.index.v1+json", Digest: "sha256:" + strings.Repeat("e", 64), Size: 742, Platform: &Platform{OS: "linux", Architecture: "arm64"}},
	}
	if missing := missingPlatforms(nestedOnly); len(missing) != 1 || missing[0] != "linux/arm64" {
		t.Errorf("missingPlatforms on a platform carried only by a nested index = %v, want [linux/arm64]", missing)
	}
}

// TestConcreteImageChild pins the child selection: the platform's
// entry is returned as a digest-pinned reference in the index's own
// repository, and a platform served only as a nested index or a
// schema-1 manifest is a refusal.
func TestConcreteImageChild(t *testing.T) {
	ref := "quay.io/org/repo@sha256:" + strings.Repeat("a", 64)
	index := Index{
		MediaType: "application/vnd.oci.image.index.v1+json",
		Manifests: []Entry{
			{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: "sha256:" + strings.Repeat("b", 64), Platform: &Platform{OS: "linux", Architecture: "amd64"}},
			{MediaType: "application/vnd.oci.image.index.v1+json", Digest: "sha256:" + strings.Repeat("e", 64), Platform: &Platform{OS: "linux", Architecture: "arm64"}},
		},
	}
	child, err := ConcreteImageChild(index, ref, "linux", "amd64")
	if err != nil {
		t.Fatalf("ConcreteImageChild on a concrete child: %v", err)
	}
	if child != "quay.io/org/repo@sha256:"+strings.Repeat("b", 64) {
		t.Errorf("ConcreteImageChild = %q, want the index's own repository with the child digest", child)
	}
	if _, err := ConcreteImageChild(index, ref, "linux", "arm64"); err == nil || !strings.Contains(err.Error(), "no concrete image manifest") {
		t.Errorf("ConcreteImageChild on a nested index = %v, want the child-selection refusal", err)
	}
}

// TestVerifyManifestListHashesTheFetchedManifest pins the tools' own
// hash: bytes that do not hash to the reference's digest are refused
// even though the fake served them, and honest bytes pass.
func TestVerifyManifestListHashesTheFetchedManifest(t *testing.T) {
	list := cranetest.ManifestListBody("sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64))
	ref := cranetest.DigestRefFor(list)
	if err := VerifyManifestList(context.Background(), runnerServing(list), ref); err != nil {
		t.Fatalf("VerifyManifestList: %v", err)
	}

	// One byte different under the same reference: the hash no longer
	// binds, and the verification must refuse.
	tampered := append([]byte{}, list...)
	tampered[0] = ' '
	if err := VerifyManifestList(context.Background(), runnerServing(tampered), ref); err == nil || !strings.Contains(err.Error(), "hashes to") {
		t.Errorf("VerifyManifestList on bytes that do not hash to the pin = %v, want the hash refusal", err)
	}
}

// TestVerifyManifestListRefusesNonDigestReferences pins the
// digest-only contract: a tag or malformed digest is refused before
// any registry is contacted.
func TestVerifyManifestListRefusesNonDigestReferences(t *testing.T) {
	for _, ref := range []string{
		"quay.io/org/repo:latest",                            // a floating tag
		"quay.io/org/repo",                                   // no digest at all
		"quay.io/org/repo@sha256:short",                      // a malformed digest
		"quay.io/org/repo@sha256:" + strings.Repeat("g", 64), // not hexadecimal
		"ghcr.io/org/repo@" + strings.Repeat("a", 64),        // no algorithm
		"",
	} {
		if err := VerifyManifestList(context.Background(), refusingRunner(t), ref); err == nil || !strings.Contains(err.Error(), "never resolves a tag") {
			t.Errorf("VerifyManifestList(%q) = %v, want the digest-only refusal", ref, err)
		}
	}
}

// TestVerifyImageManifest pins the single-platform bundle feeds'
// check: a concrete image manifest whose bytes hash to the pin passes,
// and a manifest list, a schema-1 shape, or bytes the pin does not
// vouch for is refused.
func TestVerifyImageManifest(t *testing.T) {
	manifest := cranetest.SingleManifestBody()
	ref := cranetest.DigestRefFor(manifest)
	if err := VerifyImageManifest(context.Background(), runnerServing(manifest), ref); err != nil {
		t.Fatalf("VerifyImageManifest on a concrete manifest: %v", err)
	}

	list := cranetest.ManifestListBody("sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64))
	if err := VerifyImageManifest(context.Background(), runnerServing(list), cranetest.DigestRefFor(list)); err == nil || !strings.Contains(err.Error(), "not a concrete image manifest") {
		t.Errorf("VerifyImageManifest on a manifest list = %v, want the media-type refusal", err)
	}

	schema1 := []byte(`{"schemaVersion":1,"mediaType":"application/vnd.docker.distribution.manifest.v1+prettyjws"}`)
	if err := VerifyImageManifest(context.Background(), runnerServing(schema1), cranetest.DigestRefFor(schema1)); err == nil || !strings.Contains(err.Error(), "not a concrete image manifest") {
		t.Errorf("VerifyImageManifest on a schema-1 manifest = %v, want the media-type refusal", err)
	}

	tampered := append([]byte{}, manifest...)
	tampered[len(tampered)-1] = ' '
	if err := VerifyImageManifest(context.Background(), runnerServing(tampered), ref); err == nil || !strings.Contains(err.Error(), "hashes to") {
		t.Errorf("VerifyImageManifest on bytes that do not hash to the pin = %v, want the hash refusal", err)
	}

	if err := VerifyImageManifest(context.Background(), refusingRunner(t), "quay.io/org/repo:latest"); err == nil || !strings.Contains(err.Error(), "never resolves a tag") {
		t.Errorf("VerifyImageManifest on a tag = %v, want the digest-only refusal", err)
	}
}
