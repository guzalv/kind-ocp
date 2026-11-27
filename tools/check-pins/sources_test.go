package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/guzalv/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/guzalv/kind-ocp/internal/layers/platformobjects"
)

// Shared fixtures for the source-checker tests and the run-level
// tests: canned upstream responses, network-free, served through the
// fake transport under the checkers' production host allowlists. The
// platform-objects and CRD content comes from the repository's own
// recorded fixtures and module cache, so the canned bytes are the real
// pinned bytes and the checks classify against the real committed
// assets. The registry-facing fixtures are digest-self-consistent by
// construction: every manifest and blob body hashes to the digest it
// is addressed by, exactly what the checker verifies of the real
// registry — so the canned flows exercise the verification instead of
// tripping it.
var (
	// testOlderPayloadHex stands in for the older node's payload in
	// canned graphs; that node is never the newest, so it is never
	// fetched.
	testOlderPayloadHex = strings.Repeat("c", 64)

	// testMovedCommitHex stands in for a payload's openshift/api
	// commit different from the pinned module's.
	testMovedCommitHex = strings.Repeat("e", 40)
)

// sha256Hex renders the hex sha256 of s.
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// manifestURL and layerBlobURL build the registry URLs the payload
// read requests.
func manifestURL(digest string) string  { return payloadRegistry + "/manifests/sha256:" + digest }
func layerBlobURL(digest string) string { return payloadRegistry + "/blobs/sha256:" + digest }

// apiTestClient builds the openshift/api checker's client over the
// fake transport with its production allowlist and bounds, replacing
// only the sleeper and clock so retry paths don't wait in real time.
func apiTestClient(tr *fakeTransport) (*boundedClient, *recordedSleeper) {
	c := newBoundedClient(tr, openshiftAPIHosts...)
	sleeper := &recordedSleeper{}
	c.sleep = sleeper.sleep
	c.now = (&pinnedClock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}).now
	return c, sleeper
}

// platformTestClient builds the platform-objects checker's client the
// same way.
func platformTestClient(tr *fakeTransport) *boundedClient {
	c := newBoundedClient(tr, platformObjectsHosts...)
	c.sleep = (&recordedSleeper{}).sleep
	return c
}

// graphFor renders a stable-channel graph whose newest node is the
// fixture payload version, addressed by the given payload digest; the
// older node's payload is never fetched.
func graphFor(payloadDigest string) string {
	return fmt.Sprintf(`{"version":1,"nodes":[{"version":"4.21.0","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"},{"version":%q,"payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"}],"edges":[[0,1]]}`,
		testOlderPayloadHex, testFixturePayloadVersion, payloadDigest)
}

// baseLayerBody stands in for the payload image's base layer. Only
// the last layer is ever read, so its content is arbitrary; a real
// digest keeps the fixture honest anyway.
const baseLayerBody = "base image content, never read by the checker"

// manifestWithLayers renders a single-arch registry manifest over the
// given layer bodies, each addressed by its real digest and size.
func manifestWithLayers(layers ...string) string {
	var b strings.Builder
	b.WriteString(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"digest":"sha256:`)
	b.WriteString(strings.Repeat("d", 64))
	b.WriteString(`"},"layers":[`)
	for i, body := range layers {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:%s","size":%d}`,
			sha256Hex(body), len(body))
	}
	b.WriteString("]}")
	return b.String()
}

// gzippedTar renders one gzipped tar layer carrying the given files,
// in sorted name order so the bytes are deterministic.
func gzippedTar(files map[string]string) string {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		body := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			panic(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			panic(err)
		}
	}
	if err := tw.Close(); err != nil {
		panic(err)
	}
	if err := gz.Close(); err != nil {
		panic(err)
	}
	return buf.String()
}

// apiComponentTag renders one image-references tag built from
// openshift/api; an empty commit renders the tag without its commit
// annotation (the shape a malformed component carries).
func apiComponentTag(commit string) string {
	commitID := ""
	if commit != "" {
		commitID = fmt.Sprintf(`,"io.openshift.build.commit.id":%q`, commit)
	}
	return fmt.Sprintf(`{"name":"cluster-config-api","annotations":{"io.openshift.build.source-location":"https://github.com/openshift/api"%s}}`, commitID)
}

// otherComponentTag renders one tag built from an unrelated repo.
func otherComponentTag() string {
	return `{"name":"hyperkube","annotations":{"io.openshift.build.commit.id":"1111111111111111111111111111111111111111","io.openshift.build.source-location":"https://github.com/openshift/kubernetes"}}`
}

// layerWithTags renders the gzipped release-manifests layer whose
// image-references carries exactly the given component tags.
func layerWithTags(tags ...string) string {
	body := `{"kind":"ImageStream","spec":{"tags":[` + strings.Join(tags, ",") + `]}}`
	return gzippedTar(map[string]string{imageReferencesPath: body})
}

// imageReferencesLayer renders the gzipped release-manifests layer
// whose image-references carries the given openshift/api commit (and
// one unrelated component). An empty commit renders a layer with no
// openshift/api component at all.
func imageReferencesLayer(apiCommit string) string {
	if apiCommit == "" {
		return layerWithTags(otherComponentTag())
	}
	return layerWithTags(apiComponentTag(apiCommit), otherComponentTag())
}

// testFixturePayloadVersion is the release version the canned graphs
// carry for their newest node.
const testFixturePayloadVersion = "4.22.22"

// cincinnatiFixture is one complete canned graph→payload→layer flow
// with self-consistent digests: the manifest body hashes to the digest
// the graph addresses it by, and the layer blob hashes to the digest
// the manifest addresses it by.
type cincinnatiFixture struct {
	payloadDigest string // sha256 of manifestBody
	layerDigest   string // sha256 of refsLayer
	manifestBody  string
	refsLayer     string
}

// newCincinnatiFixture builds the flow whose payload image's last
// layer carries the given release-manifests layer.
func newCincinnatiFixture(refsLayer string) cincinnatiFixture {
	f := cincinnatiFixture{
		refsLayer:    refsLayer,
		layerDigest:  sha256Hex(refsLayer),
		manifestBody: manifestWithLayers(baseLayerBody, refsLayer),
	}
	f.payloadDigest = sha256Hex(f.manifestBody)
	return f
}

// graphBody renders the channel graph addressing this fixture's
// payload.
func (f cincinnatiFixture) graphBody() string { return graphFor(f.payloadDigest) }

// queues serves the whole flow under the tracked channel's graph URL
// and the fixture's registry paths.
func (f cincinnatiFixture) queues() map[string][]fakeResponse {
	return map[string][]fakeResponse{
		cincinnatiGraphURL + "?channel=" + trackedStableChannel: {
			{status: 200, body: f.graphBody()},
		},
		manifestURL(f.payloadDigest): {
			{status: 200, body: f.manifestBody},
		},
		layerBlobURL(f.layerDigest): {
			{status: 200, body: f.refsLayer},
		},
	}
}

// cincinnatiQueues serves one full graph-payload-component flow whose
// newest payload ships the given openshift/api commit.
func cincinnatiQueues(apiCommit string) map[string][]fakeResponse {
	return newCincinnatiFixture(imageReferencesLayer(apiCommit)).queues()
}

// moduleCRDFiles serves every consumed CRD manifest's real pinned
// bytes (from the module cache — the same source the pin file's
// digests were generated from) at the given commit, keyed by the
// exact fetch URL the comparison uses. A mutation function lets a test
// flip specific manifests' content.
func moduleCRDFiles(t *testing.T, commit string, mutate func(src openshiftapicrds.CRDSource, body []byte) []byte) map[string]fakeResponse {
	t.Helper()
	dir := moduleCacheDir(t)
	files := make(map[string]fakeResponse, len(openshiftapicrds.CRDSources))
	for _, src := range openshiftapicrds.CRDSources {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(src.Path)))
		if err != nil {
			t.Fatalf("reading %s from the pinned module cache: %v (is the module cache warm? it is, if the build ran)", src.Path, err)
		}
		if mutate != nil {
			b = mutate(src, b)
		}
		url, err := openshiftapicrds.ManifestURL(commit, src.Path)
		if err != nil {
			t.Fatalf("building the CRD fetch URL: %v", err)
		}
		files[url] = fakeResponse{status: 200, body: string(b)}
	}
	return files
}

// moduleCacheDir resolves the pinned openshift/api module's directory
// in the local module cache — the same resolution the pin file's own
// tests use.
func moduleCacheDir(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/openshift/api").CombinedOutput()
	if err != nil {
		t.Fatalf("resolving the openshift/api module directory: %v: %s (is the module cache warm? it is, if the build ran)", err, strings.TrimSpace(string(out)))
	}
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		t.Fatal("go list -m recorded no directory for github.com/openshift/api")
	}
	return dir
}

// platformUpstreamFiles serves the repository's recorded upstream
// fixtures (tools/regenerate/testdata — the pinned commits' real
// bytes) at the pinned commits and at HEAD, keyed by exact URL. A
// mutation function sees every served file with its path and whether
// it is the HEAD copy, so a test can flip exactly one side of one
// file.
func platformUpstreamFiles(t *testing.T, mutate func(path string, atHead bool, body []byte) []byte) map[string]fakeResponse {
	t.Helper()
	fixture := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "regenerate", "testdata", name))
		if err != nil {
			t.Fatalf("reading the recorded upstream fixture %s: %v", name, err)
		}
		return b
	}
	files := map[string]fakeResponse{}
	sccPath := func(name string) string {
		return fmt.Sprintf(platformobjects.UpstreamSCCPathTemplate, name)
	}
	serve := func(repo, ref, path string, body []byte) {
		if mutate != nil {
			body = mutate(path, ref == upstreamHeadRef, body)
		}
		files[rawContentURL(repo, ref, path)] = fakeResponse{status: 200, body: string(body)}
	}
	kasConfig := fixture("kas-defaultconfig.yaml")
	kcmConfig := fixture("kcm-defaultconfig.yaml")
	restricted := fixture("scc-restricted-v2.yaml")
	privileged := fixture("scc-privileged.yaml")
	for repo, config := range map[string][]byte{
		platformobjects.KubeAPIServerOperatorRepo:         kasConfig,
		platformobjects.KubeControllerManagerOperatorRepo: kcmConfig,
	} {
		commit, err := pinnedOperatorCommit(repo)
		if err != nil {
			t.Fatal(err)
		}
		serve(repo, commit, platformobjects.UpstreamDefaultConfigPath, config)
		serve(repo, upstreamHeadRef, platformobjects.UpstreamDefaultConfigPath, config)
	}
	for _, name := range managedSCCNames {
		body := restricted
		if name == "privileged" {
			body = privileged
		}
		serve(platformobjects.KubeAPIServerOperatorRepo, platformobjects.KubeAPIServerOperatorCommit, sccPath(name), body)
		serve(platformobjects.KubeAPIServerOperatorRepo, upstreamHeadRef, sccPath(name), body)
	}
	return files
}

// pinnedSCCFixtures reads the two recorded upstream SCC fixtures —
// the pinned commits' real bytes — keyed by SCC name, the shape
// sccsIntegrityDetail compares.
func pinnedSCCFixtures(t *testing.T) map[string][]byte {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "regenerate", "testdata", name))
		if err != nil {
			t.Fatalf("reading the recorded upstream fixture %s: %v", name, err)
		}
		return b
	}
	return map[string][]byte{
		"restricted-v2": read("scc-restricted-v2.yaml"),
		"privileged":    read("scc-privileged.yaml"),
	}
}

// currentSourcesTransport serves canned sources under which both
// landed checks report current against the real committed assets: the
// tracked channel's newest payload ships the pinned module's
// openshift/api commit, and the platform-objects upstreams serve the
// recorded fixture bytes at both refs.
func currentSourcesTransport(t *testing.T) *fakeTransport {
	return &fakeTransport{
		queues: cincinnatiQueues(openshiftapicrds.ModuleCommit),
		files:  platformUpstreamFiles(t, nil),
	}
}
