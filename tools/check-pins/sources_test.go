package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/examples/stackrox/chartpins"
	"github.com/guzalv/kind-ocp/examples/strimzi/strimizipins"
	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
	"github.com/guzalv/kind-ocp/internal/layers/olm"
	"github.com/guzalv/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/guzalv/kind-ocp/internal/layers/platformobjects"
	"github.com/guzalv/kind-ocp/internal/payload"
	"github.com/guzalv/kind-ocp/internal/verify/compliance"
	stackroxFamily "github.com/guzalv/kind-ocp/internal/verify/stackrox"
)

// Shared fixtures for the source-checker tests: canned upstream
// responses, network-free, served through the fake transport under the
// checkers' production host allowlists. The platform-objects and CRD
// content comes from the repository's own recorded fixtures and module
// cache, so the checks classify against the real pinned bytes. The
// registry-facing fixtures are digest-self-consistent by construction:
// every manifest and blob body hashes to the digest it is addressed
// by, so the canned flows exercise the verification instead of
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

// kindTestClient builds the kind checker's client the same way,
// returning its recorded sleeper for the outage tests.
func kindTestClient(tr *fakeTransport) (*boundedClient, *recordedSleeper) {
	c := newBoundedClient(tr, kindHosts...)
	sleeper := &recordedSleeper{}
	c.sleep = sleeper.sleep
	return c, sleeper
}

// olmTestClient builds the OLM checker's client the same way.
func olmTestClient(tr *fakeTransport) (*boundedClient, *recordedSleeper) {
	c := newBoundedClient(tr, olmHosts...)
	sleeper := &recordedSleeper{}
	c.sleep = sleeper.sleep
	return c, sleeper
}

// chartsTestClient builds the charts checker's client the same way,
// with the recorded sleeper installed so retry paths never wait in
// real time.
func chartsTestClient(tr *fakeTransport) *boundedClient {
	c := newBoundedClient(tr, chartsHosts...)
	c.sleep = (&recordedSleeper{}).sleep
	return c
}

// quayPinsTestClient builds the Quay :master checker's client the
// same way.
func quayPinsTestClient(tr *fakeTransport) *boundedClient {
	c := newBoundedClient(tr, quayPinsHosts...)
	c.sleep = (&recordedSleeper{}).sleep
	return c
}

// craneTestClient builds the crane checker's client the same way.
func craneTestClient(tr *fakeTransport) *boundedClient {
	c := newBoundedClient(tr, craneHosts...)
	c.sleep = (&recordedSleeper{}).sleep
	return c
}

// strimziTestClient builds the Strimzi release checker's client the
// same way.
func strimziTestClient(tr *fakeTransport) *boundedClient {
	c := newBoundedClient(tr, strimziHosts...)
	c.sleep = (&recordedSleeper{}).sleep
	return c
}

// trackedPayloadTestClient builds the tracked-payload checker's
// client the same way, over the OKD-stream hosts its graph and
// registry reads run under.
func trackedPayloadTestClient(tr *fakeTransport) *boundedClient {
	c := newBoundedClient(tr, payloadHosts...)
	c.sleep = (&recordedSleeper{}).sleep
	return c
}

// bindingTestClient builds the binding checker's client the same
// way, over the OKD-stream hosts its graph and registry reads run
// under.
func bindingTestClient(tr *fakeTransport) *boundedClient {
	c := newBoundedClient(tr, bindingHosts...)
	c.sleep = (&recordedSleeper{}).sleep
	return c
}

// existenceTestClient builds the existence gate's client the same
// way, over the three registries' hosts.
func existenceTestClient(tr *fakeTransport) (*boundedClient, *recordedSleeper) {
	c := newBoundedClient(tr, existenceHosts...)
	sleeper := &recordedSleeper{}
	c.sleep = sleeper.sleep
	return c, sleeper
}

// strimziOPMTestClient builds the Strimzi catalog-server image
// checker's client the same way, over the quay.io allowlist its
// registry read (and any token handshake) runs under.
func strimziOPMTestClient(tr *fakeTransport) *boundedClient {
	c := newBoundedClient(tr, quayPinsHosts...)
	c.sleep = (&recordedSleeper{}).sleep
	return c
}

// doubled repeats every queue's responses once, so two checks can
// consult the same fixture flow: the two OKD-stream entries — the
// tracked-payload provenance walk and the deployed-image binding —
// fetch the same graph, payload manifest, and layer.
func doubled(queues map[string][]fakeResponse) map[string][]fakeResponse {
	out := make(map[string][]fakeResponse, len(queues))
	for u, responses := range queues {
		out[u] = append(append([]fakeResponse{}, responses...), responses...)
	}
	return out
}

// existenceCannedFiles serves every real pinned image digest's
// manifest read for the run-level report. quay.io and docker.io
// targets are served directly (their public repositories' behavior);
// the two that challenge anonymous reads — ghcr.io, and quay.io's
// redhat-user-workloads namespace — exercise the full
// 401 → anonymous token → authorized-retry handshake, so the
// run-level report proves the machinery end to end. It returns the
// handshake queues (first read refused, retry served) and the files
// everything else reads through.
func existenceCannedFiles(t *testing.T) (queues map[string][]fakeResponse, files map[string]fakeResponse) {
	t.Helper()
	queues = map[string][]fakeResponse{}
	files = map[string]fakeResponse{}
	body := manifestWithLayers("canned existence fixture body")
	for _, target := range existenceTargets() {
		manifestURL, repo, reg, err := pinnedDigestURL(target.ref)
		if err != nil {
			t.Fatalf("the real pin %q does not parse: %v", target.ref, err)
		}
		githubChallenges := reg.auth.service == "ghcr.io"
		redhatChallenges := reg.auth.service == quayAuthService && strings.HasPrefix(repo, "redhat-user-workloads/")
		if !githubChallenges && !redhatChallenges {
			files[manifestURL] = fakeResponse{status: 200, body: body}
			continue
		}
		queues[manifestURL] = []fakeResponse{{status: 401}, {status: 200, body: body}}
		files[anonymousTokenURL(reg.auth, repo)] = fakeResponse{status: 200, body: quayTokenJSON("fixture-anonymous-token")}
	}
	return queues, files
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

// configBlobBody is the synthetic image config the fixture manifests
// describe. No checker fetches it (only the last layer is read), but
// a real body keeps the config descriptor's digest and size honest to
// the fixture doctrine.
const configBlobBody = `{"architecture":"amd64","os":"linux"}`

// manifestWithLayers renders a single-arch registry manifest over the
// given layer bodies, each addressed by its real digest and size, and
// a config descriptor carrying every field the shape validation
// requires.
func manifestWithLayers(layers ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":"sha256:%s","size":%d},"layers":[`,
		sha256Hex(configBlobBody), len(configBlobBody))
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

// The tracked-payload fixture components: fabricated commits and
// digests in the shapes the live imageReferences carry (full 40-hex
// commits, bare 64-hex digests), one per tracked source location.
var (
	fixtureServiceCACommit = strings.Repeat("1", 40)
	fixtureMCOCommit       = strings.Repeat("2", 40)
	fixtureKRPCommit       = strings.Repeat("3", 40)
	fixtureServiceCADigest = strings.Repeat("4", 64)
	fixtureMCODigest       = strings.Repeat("5", 64)
	fixtureKRPDigest       = strings.Repeat("6", 64)
)

// operatorComponentTag renders one image-references tag built from
// one of the tracked operator source locations, with its commit
// annotation and digest-addressed from reference. The from-refs carry
// the OKD stream's scos-content repository, the shape the tracked
// payload's image-references serves (probed live 2026-12-15).
func operatorComponentTag(name, sourceLocation, commit, digest string) string {
	return fmt.Sprintf(`{"name":%q,"from":{"kind":"DockerImage","name":"quay.io/okd/scos-content@sha256:%s"},"annotations":{"io.openshift.build.source-location":%q,"io.openshift.build.commit.id":%q}}`,
		name, digest, sourceLocation, commit)
}

// trackedPayloadComponents is the fixture component set, aligned by
// index with trackedPayloadSourceLocations.
func trackedPayloadComponents() []struct{ name, commit, digest string } {
	return []struct{ name, commit, digest string }{
		{"service-ca-operator", fixtureServiceCACommit, fixtureServiceCADigest},
		{"machine-config-operator", fixtureMCOCommit, fixtureMCODigest},
		{"kube-rbac-proxy", fixtureKRPCommit, fixtureKRPDigest},
	}
}

// trackedPayloadLayer renders the gzipped release-manifests layer both
// Cincinnati streams' fixtures read: the openshift/api component at
// the pinned module's commit plus the three tracked operator
// components. The fixture mirrors the trackedPayloadSourceLocations
// table by index, so a location added without a fixture component
// fails loudly as a missing component.
func trackedPayloadLayer() string {
	tags := []string{apiComponentTag(openshiftapicrds.ModuleCommit), otherComponentTag()}
	comps := trackedPayloadComponents()
	for i, comp := range comps {
		tags = append(tags, operatorComponentTag(comp.name, trackedPayloadSourceLocations[i], comp.commit, comp.digest))
	}
	return layerWithTags(tags...)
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

// recordedOKDGraph reads the recorded live stable-5.0 graph from
// testdata (fetched from updates.okd.io 2026-12-15 — the real version
// set, node payloads, and metadata, not a hand-invented graph) and
// re-addresses the tracked version's node to the given fixture
// payload digest: the one substitution a digest-self-consistent
// fixture needs, since no fixture body can hash to a real payload
// digest. Every other node keeps its recorded payload; none of them
// is ever fetched. The endpoint randomizes the edge list's order and
// direction per response (verified by re-fetching), and the checker
// reads only nodes — so a re-recording after a bump will show
// different edges than this file without anything being wrong. A
// recorded graph that does not carry exactly one node for the
// tracked version fails the fixture build — the signal to re-record
// the testdata after a bump moves the tracked identity.
func recordedOKDGraph(t *testing.T, payloadDigest string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", "okd-stable-5.0-graph.json"))
	if err != nil {
		t.Fatalf("reading the recorded OKD stable-5.0 graph: %v", err)
	}
	var graph map[string]any
	if err := json.Unmarshal(body, &graph); err != nil {
		t.Fatalf("the recorded OKD graph does not parse: %v", err)
	}
	nodes, ok := graph["nodes"].([]any)
	if !ok {
		t.Fatal("the recorded OKD graph carries no node list")
	}
	replaced := 0
	for _, n := range nodes {
		node, ok := n.(map[string]any)
		if !ok {
			t.Fatal("the recorded OKD graph carries a non-object node")
		}
		if node["version"] != payload.TrackedVersion {
			continue
		}
		node["payload"] = okdPayloadRefPrefix + "sha256:" + payloadDigest
		replaced++
	}
	if replaced != 1 {
		t.Fatalf("the recorded OKD graph carries %d nodes for version %s, want exactly 1", replaced, payload.TrackedVersion)
	}
	out, err := json.Marshal(graph)
	if err != nil {
		t.Fatalf("re-rendering the recorded OKD graph: %v", err)
	}
	return out
}

// okdManifestURL and okdLayerBlobURL build the registry URLs the OKD
// payload read requests.
func okdManifestURL(digest string) string { return okdPayloadRegistry + "/manifests/sha256:" + digest }
func okdLayerBlobURL(digest string) string {
	return okdPayloadRegistry + "/blobs/sha256:" + digest
}

// okdFixture is one complete canned graph→payload→layer flow over
// the OKD stream: the recorded stable-5.0 graph with the tracked
// version's node re-addressed to the fixture's self-consistent
// payload digest.
type okdFixture struct {
	payloadDigest string // sha256 of manifestBody
	layerDigest   string // sha256 of refsLayer
	manifestBody  string
	refsLayer     string
	graphBody     []byte
}

// newOKDFixture builds the OKD walk's flow whose payload image's last
// layer carries the given release-manifests layer, with the tracked
// version's node in the recorded graph addressing the fixture
// payload.
func newOKDFixture(t *testing.T, refsLayer string) okdFixture {
	t.Helper()
	f := okdFixture{
		refsLayer:   refsLayer,
		layerDigest: sha256Hex(refsLayer),
	}
	f.manifestBody = manifestWithLayers(baseLayerBody, refsLayer)
	f.payloadDigest = sha256Hex(f.manifestBody)
	f.graphBody = recordedOKDGraph(t, f.payloadDigest)
	return f
}

// queues serves the whole flow under the tracked channel's OKD graph
// URL and the fixture's registry paths.
func (f okdFixture) queues() map[string][]fakeResponse {
	return map[string][]fakeResponse{
		okdGraphURL + "?channel=" + payload.TrackedChannel: {{status: 200, body: string(f.graphBody)}},
		okdManifestURL(f.payloadDigest):                    {{status: 200, body: f.manifestBody}},
		okdLayerBlobURL(f.layerDigest):                     {{status: 200, body: f.refsLayer}},
	}
}

// payloadRef is the fixture's tracked payload identity — the
// scos-release reference the recorded graph's tracked-version node
// carries — for the binding tests' recorded-identity cross-check.
func (f okdFixture) payloadRef() string {
	return okdPayloadRefPrefix + "sha256:" + f.payloadDigest
}

// moduleCRDFiles serves every consumed CRD manifest's real pinned
// bytes (from the module cache — the same source the pin file's
// digests were generated from) at the given commit, keyed by the
// exact fetch URL the comparison uses.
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
// fixtures (the pinned commits' real bytes) at the pinned commits and
// at HEAD, keyed by exact URL. A mutation function sees every served
// file with its path and whether it is the HEAD copy.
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
		serve(platformobjects.KubeAPIServerOperatorRepo, platformobjects.KubeAPIServerOperatorCommit, sccPath(name), fixture("scc-"+name+".yaml"))
		serve(platformobjects.KubeAPIServerOperatorRepo, upstreamHeadRef, sccPath(name), fixture("scc-"+name+".yaml"))
	}
	return files
}

// pinnedSCCFixtures reads the recorded upstream SCC fixtures — the
// pinned commit's real bytes — keyed by SCC name, the shape
// sccsIntegrityDetail compares.
func pinnedSCCFixtures(t *testing.T) map[string][]byte {
	t.Helper()
	fixtures := make(map[string][]byte, len(managedSCCNames))
	for _, name := range managedSCCNames {
		b, err := os.ReadFile(filepath.Join("..", "regenerate", "testdata", "scc-"+name+".yaml"))
		if err != nil {
			t.Fatalf("reading the recorded upstream fixture scc-%s.yaml: %v", name, err)
		}
		fixtures[name] = b
	}
	return fixtures
}

// githubReleaseJSON renders one GitHub releases-API payload with the
// given tag and notes body — the subset the checkers read, marshalled
// through the same struct they unmarshal with.
func githubReleaseJSON(tag, body string) string {
	b, err := json.Marshal(githubRelease{TagName: tag, Body: body})
	if err != nil {
		panic(err) // cannot happen: the struct is plain strings and bools
	}
	return string(b)
}

// boolPtr boxes b, so a marshalled listing entry carries its flags —
// the newest-release determination requires every entry to.
func boolPtr(b bool) *bool { return &b }

// stableRelease, prereleaseTag, and draftRelease build release-listing
// entries: a draft or a prerelease decoy carries a plain vX.Y.Z tag,
// so only its flag can keep it out of the newest-stable-release
// determination — the filtering the fixtures exist to exercise.
func stableRelease(tag string) githubRelease {
	return githubRelease{TagName: tag, Draft: boolPtr(false), Prerelease: boolPtr(false)}
}

func prereleaseTag(tag string) githubRelease {
	return githubRelease{TagName: tag, Draft: boolPtr(false), Prerelease: boolPtr(true)}
}

func draftRelease(tag string) githubRelease {
	return githubRelease{TagName: tag, Draft: boolPtr(true), Prerelease: boolPtr(false)}
}

// releaseListingJSON renders one releases-API listing page over the
// given releases.
func releaseListingJSON(releases ...githubRelease) string {
	b, err := json.Marshal(releases)
	if err != nil {
		panic(err) // cannot happen: a slice of plain structs
	}
	return string(b)
}

// kindNotes renders kind release notes whose pre-built list carries
// the given image references, in the shape the real notes use: a
// "default node image" line and one bullet per Kubernetes version,
// each naming the digest-pinned image ref in backticks.
func kindNotes(images ...string) string {
	var b strings.Builder
	b.WriteString("This release contains bug fixes and defaults to Kubernetes 1.36.4.\n\n")
	if len(images) > 0 {
		b.WriteString("The default node image is now `" + images[0] + "`.\n\n")
	}
	b.WriteString("Images pre-built for this release:\n\n")
	for _, image := range images {
		tag, _, _ := strings.Cut(strings.TrimPrefix(image, "kindest/node:"), "@")
		fmt.Fprintf(&b, "* %s: `%s`\n", tag, image)
	}
	return b.String()
}

// kindFiles serves the kind checker's sources: the given notes as the
// library release's payload, and the given release-listing pages (a
// full page must be followed by the next page's files, exactly as
// the walk requests them).
func kindFiles(notes, library string, pages ...[]githubRelease) map[string]fakeResponse {
	files := map[string]fakeResponse{
		kindReleasesAPI + "/tags/" + library: {status: 200, body: githubReleaseJSON(library, notes)},
	}
	for i, page := range pages {
		files[releasesListingURL(kindReleasesAPI, i+1)] = fakeResponse{status: 200, body: releaseListingJSON(page...)}
	}
	return files
}

// kindCurrentListing is the canned release listing behind the kind
// current path: the pin is the newest stable release, with a draft
// and a prerelease above it filtered by their flags and an older late
// published patch not reading as newer — every decoy derived from the
// pin, so the proof survives a pin bump.
func kindCurrentListing(pin string) []githubRelease {
	v, ok := releaseTagVersion(pin)
	if !ok {
		panic("test bug: kindCurrentListing needs a plain release tag, got " + pin)
	}
	return []githubRelease{
		draftRelease(fmt.Sprintf("v%d.%d.%d", v[0], v[1]+2, v[2])),
		prereleaseTag(fmt.Sprintf("v%d.%d.%d", v[0], v[1]+1, v[2])),
		stableRelease(fmt.Sprintf("v%d.%d.%d", v[0], v[1]-1, v[2]+9)), // a late-published patch of the previous line
		stableRelease(pin),
		stableRelease(fmt.Sprintf("v%d.%d.%d", v[0], v[1]-2, v[2])),
	}
}

// kindCurrentNotes lists the real pinned node image (read from its
// enforcing location) twice — the two places the real notes name an
// image — alongside a fabricated other-version image, so the parser
// must find the pinned line among others and agree with its second
// mention.
func kindCurrentNotes() string {
	decoy := "kindest/node:v0.0.1-decoy@sha256:" + strings.Repeat("a", 64)
	return kindNotes(config.DefaultKindNodeImage, decoy, config.DefaultKindNodeImage)
}

// realKindLibrary reads the real go.mod's sigs.k8s.io/kind
// requirement — the library version the run-level inventory binds and
// the canned kind sources must serve the release for.
func realKindLibrary(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatalf("reading the real go.mod: %v", err)
	}
	library, err := kindLibraryVersion(string(b))
	if err != nil {
		t.Fatalf("reading the kind library pin from the real go.mod: %v", err)
	}
	return library
}

// olmAssetURL builds the release-asset download URL for one file of
// an OLM release — the same URL the olm layer fetches.
func olmAssetURL(version, file string) string {
	return olmAssetBase + "/" + version + "/" + file
}

// olmAssetCDNURL is the signed CDN location a GitHub release-asset
// download redirects to. The signed marker value doubles as a leak
// probe: nothing in any diagnostic may name it.
func olmAssetCDNURL(file string) string {
	return "https://release-assets.githubusercontent.com/github-production-release-asset/fixture/" + file + "?sig=SIGNED-QUERY-VALUE"
}

// olmAssetFiles serves one release asset the way GitHub does: a 302
// from the release URL to the asset CDN (signed query values in the
// Location), then the bytes from the CDN.
func olmAssetFiles(version, file, body string) map[string]fakeResponse {
	cdn := olmAssetCDNURL(file)
	return map[string]fakeResponse{
		olmAssetURL(version, file): {status: 302, header: http.Header{"Location": {cdn}}},
		cdn:                        {status: 200, body: body},
	}
}

// testOLMCrdsBody and testOLMOlmBody are synthetic release-asset
// bodies: single-document Kubernetes manifests, so they decode as the
// release's manifest — the asset comparison runs against the digest
// table the test builds, and a mismatching body must stay
// recognizable for the drift path to remain a completed comparison.
const (
	testOLMCrdsBody = "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n"
	testOLMOlmBody  = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: olm\n"
)

// olmReleaseGoMod renders a minimal go.mod naming the given
// operator-registry version — the configmap registry version signal's
// upstream side.
func olmReleaseGoMod(registryVersion string) string {
	return fmt.Sprintf("module github.com/operator-framework/operator-lifecycle-manager\n\ngo 1.26.3\n\nrequire (\n\t%s %s\n)\n", olmOperatorRegistryModule, registryVersion)
}

// pinnedConfigmapRegistry splits olm.DefaultConfigmapRegistryImage,
// failing the test on a malformed pin.
func pinnedConfigmapRegistry(t *testing.T) (name, tag, digest string) {
	t.Helper()
	name, tag, digest, err := splitPinnedImage(olm.DefaultConfigmapRegistryImage)
	if err != nil {
		t.Fatalf("the pinned configmap registry image does not parse: %v", err)
	}
	return name, tag, digest
}

// recordedConfigmapRegistryManifest reads the manifest quay.io serves
// for the pinned configmap registry image's tag — recorded from the
// live registry as testdata/configmap-registry-manifest.json
// (re-record together with a pin bump). Its bytes hash to the pinned
// digest, which the loader asserts.
func recordedConfigmapRegistryManifest(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "configmap-registry-manifest.json"))
	if err != nil {
		t.Fatalf("reading the recorded configmap registry manifest: %v", err)
	}
	_, tag, digest := pinnedConfigmapRegistry(t)
	if got := sha256Hex(string(b)); got != digest {
		t.Fatalf("the recorded manifest for tag %s hashes to sha256:%s, not the pinned sha256:%s — re-record the fixture together with the pin bump", tag, got, digest)
	}
	return string(b)
}

// olmCurrentListing is the OLM canned release listing: the pinned
// release is the newest stable one, with a draft and a prerelease
// above it that only their flags can keep out of the
// newest-stable-release determination.
func olmCurrentListing() []githubRelease {
	return []githubRelease{
		draftRelease("v0.48.0"),
		prereleaseTag("v0.47.0"),
		stableRelease(olm.DefaultVersion),
		stableRelease("v0.45.0"),
	}
}

// olmCurrentFiles serves every source the OLM check consults, with
// every pin-side value read from the enforcing constants: the two
// release assets (synthetic bodies), the release listing, the
// release's go.mod, and the recorded quay.io manifest. A mutation
// function sees every served file's URL.
func olmCurrentFiles(t *testing.T, mutate func(url string, resp fakeResponse) fakeResponse) map[string]fakeResponse {
	t.Helper()
	files := map[string]fakeResponse{}
	for file, body := range map[string]string{olmCrdsFile: testOLMCrdsBody, olmOlmFile: testOLMOlmBody} {
		for u, resp := range olmAssetFiles(olm.DefaultVersion, file, body) {
			files[u] = resp
		}
	}
	name, tag, _ := pinnedConfigmapRegistry(t)
	manifestURL, err := registryManifestURL(name, tag)
	if err != nil {
		t.Fatalf("building the pinned configmap registry manifest URL: %v", err)
	}
	files[releasesListingURL(olmReleasesAPI, 1)] = fakeResponse{status: 200, body: releaseListingJSON(olmCurrentListing()...)}
	files[olmRawBase+"/"+olm.DefaultVersion+"/go.mod"] = fakeResponse{status: 200, body: olmReleaseGoMod(tag)}
	files[manifestURL] = fakeResponse{status: 200, body: recordedConfigmapRegistryManifest(t)}
	if mutate != nil {
		for u, resp := range files {
			files[u] = mutate(u, resp)
		}
	}
	return files
}

// cannedSourcesTransport serves canned sources under which every
// landed check completes a real comparison against the real pins:
// nine checkers classify current; OLM, the Quay :master pins, the
// tracked payload (the canned graph's newest payload is the fixture,
// not the real tracked digest — the bytes the real one addresses
// cannot be embedded), the deployed-image binding (the deployed
// origin-CI pins cannot equal the fixture payload's components), the
// Strimzi catalog server image, and the monitoring catalog server
// and Prometheus operand images classify drifted (synthetic bodies
// cannot hash to the production reviewed digests), pinning the
// contract that a drifted entry still completes the report, exit 0 —
// as long as every pinned digest resolves, which the existence
// gate's canned responses are all served to do. The monitoring opm
// pin holds the same value as the Strimzi example's, so its manifest
// URL is already served; the monitoring crane pin holds the same
// module and version as the CO proof's, so the one crane listing
// serves all three entries.
func cannedSourcesTransport(t *testing.T) *fakeTransport {
	t.Helper()
	queues := newCincinnatiFixture(trackedPayloadLayer()).queues()
	for u, responses := range doubled(newOKDFixture(t, trackedPayloadLayer()).queues()) {
		if _, clash := queues[u]; clash {
			panic("canned fixture serves two queues for " + u)
		}
		queues[u] = responses
	}
	existenceQueues, existenceFiles := existenceCannedFiles(t)
	for u, responses := range existenceQueues {
		if _, clash := queues[u]; clash {
			panic("canned fixture serves two queues for " + u)
		}
		queues[u] = responses
	}
	return &fakeTransport{
		queues: queues,
		files: mergeFiles(
			platformUpstreamFiles(t, nil),
			serviceCACannedFiles(t, nil),
			machineConfigCannedFiles(t, nil),
			kindFiles(kindCurrentNotes(), realKindLibrary(t), kindCurrentListing(realKindLibrary(t))),
			olmCurrentFiles(t, nil),
			chartsFiles(t, chartsCurrentEntries(), nil),
			quayPinsCannedFiles(t),
			stackroxFamilyCannedFiles(t),
			craneCannedFiles(),
			strimziReleaseFiles(strimziCurrentListing()),
			strimziOPMCannedFiles(t),
			monitoringPrometheusCannedFiles(t),
			existenceFiles,
		),
	}
}

// monitoringPrometheusCannedFiles serves one synthetic manifest at
// the pinned Prometheus operand tag's manifest URL — a valid
// registry manifest whose bytes cannot hash to the production
// digest, so the canned source classifies the entry drifted (the
// same contract the Strimzi opm and Quay :master fixtures pin).
func monitoringPrometheusCannedFiles(t *testing.T) map[string]fakeResponse {
	t.Helper()
	name, _, found := strings.Cut(monitoringpins.PrometheusImage, "@")
	if !found {
		t.Fatalf("the pinned Prometheus image %q carries no @sha256 digest", monitoringpins.PrometheusImage)
	}
	url, err := registryManifestURL(name, monitoringpins.PrometheusImageTag)
	if err != nil {
		t.Fatalf("building the pinned Prometheus manifest URL: %v", err)
	}
	return map[string]fakeResponse{
		url: {status: 200, body: manifestWithLayers("canned monitoring prometheus fixture body")},
	}
}

// strimziOPMCannedFiles serves one synthetic manifest at the pinned
// opm tag's manifest URL — a valid registry manifest whose bytes
// cannot hash to the production digest, so the canned source
// classifies the entry drifted (the same contract the Quay :master
// fixtures pin).
func strimziOPMCannedFiles(t *testing.T) map[string]fakeResponse {
	t.Helper()
	return map[string]fakeResponse{
		strimziOPMManifestURL(t, strimizipins.CatalogServerImage): {status: 200, body: manifestWithLayers("canned strimzi opm fixture body")},
	}
}

// chartIndexEntry is one synthetic index entry: the three fields the
// checker reads, with the noDigest and noAppVersion flags rendering
// the entry without that field (the shapes the refusal paths need).
type chartIndexEntry struct {
	version      string
	digest       string
	appVersion   string
	noDigest     bool
	noAppVersion bool
}

// chartsFixtureAppVersion is the synthetic appVersion the canned
// entries share — a fixture value, deliberately not any live chart's
// appVersion: the pair signals compare equality only, and no live
// probe data is embedded in tests.
const chartsFixtureAppVersion = "9.9.9-fixture"

// chartIndexYAML renders one synthetic Helm repository index over the
// given charts' entry lists, with every scalar quoted so arbitrary
// test values cannot re-shape the document, and one unrelated chart
// alongside the pinned ones.
func chartIndexYAML(charts map[string][]chartIndexEntry) string {
	var b strings.Builder
	b.WriteString("apiVersion: v1\nentries:\n")
	for _, name := range slices.Sorted(maps.Keys(charts)) {
		fmt.Fprintf(&b, "  %s:\n", name)
		for _, e := range charts[name] {
			fmt.Fprintf(&b, "    - version: %q\n", e.version)
			if !e.noDigest {
				fmt.Fprintf(&b, "      digest: %q\n", e.digest)
			}
			if !e.noAppVersion {
				fmt.Fprintf(&b, "      appVersion: %q\n", e.appVersion)
			}
		}
	}
	b.WriteString("generated: \"2026-11-27T00:00:00Z\"\n")
	return b.String()
}

// olderChartVersion renders a plain X.Y.Z version semantically below
// the given pinned triple — the older published entry the canned
// index lists below the pin, derived from the pin so a bump
// re-derives it.
func olderChartVersion(pinned string) string {
	v, ok := parseReleaseVersion(pinned)
	if !ok {
		panic("test bug: olderChartVersion needs a plain X.Y.Z pin, got " + pinned)
	}
	switch {
	case v[2] > 0:
		return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]-1)
	case v[1] > 0:
		return fmt.Sprintf("%d.%d.%d", v[0], v[1]-1, 99)
	default:
		return fmt.Sprintf("%d.%d.%d", v[0]-1, 99, 99)
	}
}

// chartsCurrentEntries builds the two pinned charts' entry lists from
// the enforcing constants: the pinned version carrying its recorded
// digest, a pre-release above the pin the newest determination must
// skip (listed first, like the real date-descended index), and an
// older version below the pin — every value derived from the
// chartpins constants, so a pin bump re-derives the fixture.
func chartsCurrentEntries() map[string][]chartIndexEntry {
	entry := func(version, digest string) chartIndexEntry {
		return chartIndexEntry{version: version, digest: digest, appVersion: chartsFixtureAppVersion}
	}
	return map[string][]chartIndexEntry{
		centralChartName: {
			entry(chartpins.CentralChartVersion+"-rc.1", strings.Repeat("a", 64)),
			entry(chartpins.CentralChartVersion, chartpins.CentralChartSHA256),
			entry(olderChartVersion(chartpins.CentralChartVersion), strings.Repeat("b", 64)),
		},
		securedChartName: {
			entry(chartpins.SecuredChartVersion+"-rc.1", strings.Repeat("c", 64)),
			entry(chartpins.SecuredChartVersion, chartpins.SecuredChartSHA256),
			entry(olderChartVersion(chartpins.SecuredChartVersion), strings.Repeat("d", 64)),
		},
		"unrelated-chart": {
			entry("1.0.0", strings.Repeat("e", 64)),
		},
	}
}

// chartsFiles serves one synthetic index at the real index URL (built
// from the enforcing repository constant), with a mutation function
// over the served response.
func chartsFiles(t *testing.T, charts map[string][]chartIndexEntry, mutate func(url string, resp fakeResponse) fakeResponse) map[string]fakeResponse {
	t.Helper()
	indexURL, err := chartsIndexURL(chartpins.Repository)
	if err != nil {
		t.Fatalf("building the chart repository index URL: %v", err)
	}
	files := map[string]fakeResponse{
		indexURL: {status: 200, body: chartIndexYAML(charts)},
	}
	if mutate != nil {
		for u, resp := range files {
			files[u] = mutate(u, resp)
		}
	}
	return files
}

// chartsCurrentFiles serves the current index, with a mutation
// function over the served response.
func chartsCurrentFiles(t *testing.T, mutate func(url string, resp fakeResponse) fakeResponse) map[string]fakeResponse {
	t.Helper()
	return chartsFiles(t, chartsCurrentEntries(), mutate)
}

// testQuayManifests are synthetic manifest bodies for the
// caller-built pin tables: single-arch image manifests and one
// manifest index, each well-formed under the registry shape
// validation.
var testQuayManifests = []string{
	manifestWithLayers(baseLayerBody),
	manifestWithLayers(baseLayerBody, "a second layer"),
	`{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + strings.Repeat("f", 64) + `","size":123}]}`,
	manifestWithLayers("a fourth fixture body"),
}

// testQuayPins builds one caller-built pin per synthetic manifest,
// each pin's digest the real sha256 of its manifest — the current
// path classifies against synthetic bytes without embedding any live
// registry manifest.
func testQuayPins() []compliance.ImagePin {
	pins := make([]compliance.ImagePin, len(testQuayManifests))
	for i, body := range testQuayManifests {
		pins[i] = compliance.ImagePin{
			Floating: fmt.Sprintf("quay.io/ocp-isc-tenant/fixture-%d:master", i),
			Digest:   "sha256:" + sha256Hex(body),
		}
	}
	return pins
}

// quayManifestURLFor splits one floating reference and builds its
// manifest URL — the tests' one spelling of the URL the checker
// derives from a pin, failing the test on a malformed fixture pin.
func quayManifestURLFor(t *testing.T, floating string) string {
	t.Helper()
	name, tag, err := splitFloatingImage(floating)
	if err != nil {
		t.Fatalf("the fixture pin %q does not parse: %v", floating, err)
	}
	url, err := registryManifestURL(name, tag)
	if err != nil {
		t.Fatalf("building the fixture pin %q manifest URL: %v", floating, err)
	}
	return url
}

// quayPinsFiles serves one manifest body per pin at its real manifest
// URL — direct 200s; the anonymous token handshake is exercised
// separately through queues — with a mutation function over the
// served responses. pins and bodies are index-aligned.
func quayPinsFiles(t *testing.T, pins []compliance.ImagePin, bodies []string, mutate func(url string, resp fakeResponse) fakeResponse) map[string]fakeResponse {
	t.Helper()
	if len(pins) != len(bodies) {
		t.Fatalf("test bug: %d pins but %d bodies", len(pins), len(bodies))
	}
	files := map[string]fakeResponse{}
	for i, pin := range pins {
		files[quayManifestURLFor(t, pin.Floating)] = fakeResponse{status: 200, body: bodies[i]}
	}
	if mutate != nil {
		for u, resp := range files {
			files[u] = mutate(u, resp)
		}
	}
	return files
}

// quayPinsCannedFiles serves the production pins' manifest URLs with
// synthetic manifest bodies: like the OLM release assets, the
// synthetic bytes cannot hash to the production pins' digests, so the
// run-level canned report carries the Quay entry as drifted.
func quayPinsCannedFiles(t *testing.T) map[string]fakeResponse {
	t.Helper()
	files := map[string]fakeResponse{}
	for i, pin := range compliance.ImagePins {
		files[quayManifestURLFor(t, pin.Floating)] = fakeResponse{status: 200, body: manifestWithLayers(fmt.Sprintf("canned fixture body %d", i))}
	}
	return files
}

// stackroxFamilyCannedFiles serves one synthetic manifest at each
// family tag's manifest URL — a valid registry manifest whose bytes
// cannot hash to the production digest, so the canned source
// classifies the entry drifted (the same contract the Quay :master
// fixtures pin).
func stackroxFamilyCannedFiles(t *testing.T) map[string]fakeResponse {
	t.Helper()
	files := map[string]fakeResponse{}
	for i, name := range []string{"quay.io/stackrox-io/main", "quay.io/stackrox-io/central-db"} {
		url, err := registryManifestURL(name, stackroxFamily.FamilyTag)
		if err != nil {
			t.Fatalf("building the %s family manifest URL: %v", name, err)
		}
		files[url] = fakeResponse{status: 200, body: manifestWithLayers(fmt.Sprintf("canned stackrox family fixture body %d", i))}
	}
	return files
}

// craneCurrentListing is the crane canned release listing, derived
// from the crane pin: the pin is the newest stable release, with a
// draft, a prerelease, and a stable non-plain tag above it excluded
// by their own disciplines.
func craneCurrentListing() []githubRelease {
	pin := compliance.CraneVersion
	v, ok := releaseTagVersion(pin)
	if !ok {
		panic("test bug: craneCurrentListing needs a plain release tag, got " + pin)
	}
	return []githubRelease{
		draftRelease(fmt.Sprintf("v%d.%d.%d", v[0], v[1]+1, v[2])),
		prereleaseTag(fmt.Sprintf("v%d.%d.%d", v[0], v[1]+1, v[2])),
		stableRelease(fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]+1)), // no v prefix: not a plain release tag
		stableRelease(fmt.Sprintf("v%d.%d.%d", v[0], v[1]-1, v[2]+9)),
		stableRelease(pin),
		stableRelease(fmt.Sprintf("v%d.%d.%d", v[0], v[1]-2, v[2])),
	}
}

// craneCannedFiles serves the go-containerregistry listing with the
// crane pin as its newest stable release.
func craneCannedFiles() map[string]fakeResponse {
	apiBase, err := craneReleasesAPI(compliance.CraneModule)
	if err != nil {
		panic("test bug: " + err.Error())
	}
	return map[string]fakeResponse{
		releasesListingURL(apiBase, 1): {status: 200, body: releaseListingJSON(craneCurrentListing()...)},
	}
}

// mergeFiles merges response maps for cannedSourcesTransport; a
// repeated URL is a fixture bug and fails loudly.
func mergeFiles(maps ...map[string]fakeResponse) map[string]fakeResponse {
	out := map[string]fakeResponse{}
	for _, m := range maps {
		for u, resp := range m {
			if _, clash := out[u]; clash {
				panic("canned fixture serves two responses for " + u)
			}
			out[u] = resp
		}
	}
	return out
}
