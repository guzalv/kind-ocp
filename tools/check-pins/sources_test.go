package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
// assets.
// The fabricated digests and commit below stand in for the graph's
// newest payload, its release-manifests layer, and a payload's
// openshift/api commit different from the pinned module's — built
// with strings.Repeat so their lengths are right by construction.
var (
	testNewestPayloadHex = strings.Repeat("a", 64)
	testOlderPayloadHex  = strings.Repeat("c", 64)
	testLayerHex         = strings.Repeat("b", 64)
	testMovedCommitHex   = strings.Repeat("e", 40)
)

// apiTestClient builds the openshift/api checker's client over the
// fake transport with its production allowlist and bounds, replacing
// only the sleeper and clock so retry paths don't wait in real time.
func apiTestClient(tr *fakeTransport) (*boundedClient, *recordedSleeper) {
	c := newOpenShiftAPIClient(tr)
	sleeper := &recordedSleeper{}
	c.sleep = sleeper.sleep
	c.now = (&pinnedClock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}).now
	return c, sleeper
}

// platformTestClient builds the platform-objects checker's client the
// same way.
func platformTestClient(tr *fakeTransport) *boundedClient {
	c := newPlatformObjectsClient(tr)
	c.sleep = (&recordedSleeper{}).sleep
	return c
}

// stableGraph renders a stable-channel graph whose newest node is the
// fixture payload version, addressed by the test payload digest.
func stableGraph() string {
	return fmt.Sprintf(`{"version":1,"nodes":[{"version":"4.21.0","payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"},{"version":%q,"payload":"quay.io/openshift-release-dev/ocp-release@sha256:%s"}],"edges":[[0,1]]}`,
		testOlderPayloadHex, testFixturePayloadVersion, testNewestPayloadHex)
}

// payloadManifest renders the payload image's registry manifest: one
// base layer too large to inspect, then the release-manifests layer
// carrying the given image-references content.
func payloadManifest(refsLayer string) string {
	return fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"digest":"sha256:%s"},"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:%s","size":%d},{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:%s","size":%d}]}`,
		strings.Repeat("d", 64),
		strings.Repeat("e", 64), 79262296, // a base layer past the body cap: skipped
		testLayerHex, len(refsLayer))
}

// imageReferencesLayer renders the gzipped release-manifests layer
// whose image-references carries the given openshift/api commit (and
// one unrelated component). An empty commit renders a layer with no
// openshift/api component at all.
func imageReferencesLayer(apiCommit string) string {
	apiTag := ""
	if apiCommit != "" {
		apiTag = fmt.Sprintf(`{"name":"cluster-config-api","annotations":{"io.openshift.build.commit.id":%q,"io.openshift.build.source-location":"https://github.com/openshift/api"}},`, apiCommit)
	}
	body := fmt.Sprintf(`{"kind":"ImageStream","spec":{"tags":[%s{"name":"hyperkube","annotations":{"io.openshift.build.commit.id":"1111111111111111111111111111111111111111","io.openshift.build.source-location":"https://github.com/openshift/kubernetes"}}]}}`,
		apiTag)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: imageReferencesPath, Mode: 0o644, Size: int64(len(body))}); err != nil {
		panic(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		panic(err)
	}
	if err := tw.Close(); err != nil {
		panic(err)
	}
	if err := gz.Close(); err != nil {
		panic(err)
	}
	return buf.String()
}

// testFixturePayloadVersion is the release version the canned graphs
// carry for their newest node.
const testFixturePayloadVersion = "4.22.22"

// cincinnatiQueues serves one full graph-payload-component flow whose
// newest payload ships the given openshift/api commit, under the
// tracked channel's graph URL and the test payload's registry paths.
func cincinnatiQueues(apiCommit string) map[string][]fakeResponse {
	refsLayer := imageReferencesLayer(apiCommit)
	return map[string][]fakeResponse{
		cincinnatiGraphURL + "?channel=" + trackedStableChannel: {
			{status: 200, body: stableGraph()},
		},
		"https://quay.io/v2/openshift-release-dev/ocp-release/manifests/sha256:" + testNewestPayloadHex: {
			{status: 200, body: payloadManifest(refsLayer)},
		},
		"https://quay.io/v2/openshift-release-dev/ocp-release/blobs/sha256:" + testLayerHex: {
			{status: 200, body: refsLayer},
		},
	}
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
