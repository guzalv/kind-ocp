package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/stackrox/kind-ocp/internal/digestcheck"
	"github.com/stackrox/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/stackrox/kind-ocp/internal/payload"
)

// The Cincinnati update graph is the source of several checks, over
// two release streams. The openshift/api check resolves the OCP
// stream's stable-<minor> channel (api.openshift.com) to the newest
// payload, then to the openshift/api commit it ships, and compares
// the consumed CRD manifests' content between the pinned module and
// that commit. Bare commit movement is noise: only a manifest whose
// bytes differ is drift. The tracked-payload checks resolve the OKD
// stream's channel (updates.okd.io) against the identity
// internal/payload records: the provenance entry proves the tracked
// payload is the channel's newest (the bump signal a newer node
// carries), and the binding entry proves the operator layers'
// deployed image digests are the tracked payload's components
// (binding.go) — the source the operator layers' re-pins derive
// from.
//
// Channel discipline: only a stable-<minor> channel is ever consulted —
// candidate and fast channels preview unreleased content, EUS channels
// reorder the same payloads, and release-X.Y branch heads move with
// every merge. The URL builder refuses any channel that is not
// stable-<minor>, so the discipline holds even if a constant is
// edited carelessly.
const (
	// cincinnatiGraphURL is the OCP stream's Cincinnati update graph
	// endpoint.
	cincinnatiGraphURL = "https://api.openshift.com/api/upgrades_info/v1/graph"

	// okdGraphURL is the OKD stream's graph endpoint: a different
	// path, not just a host swap (the OCP-style path 404s there,
	// probed live 2026-12-15).
	okdGraphURL = "https://updates.okd.io/api/updates/graph"

	// trackedStableChannel is the stable channel the openshift/api pin
	// is compared against. When a bump moves the module to a newer
	// cycle, move this constant with it — the report names the channel
	// it consulted, so a stale constant is visible in every weekly run.
	trackedStableChannel = "stable-5.0"

	// payloadRefPrefix validates what the OCP graph hands back: the
	// payload must be the public OCP release image by digest.
	payloadRefPrefix = "quay.io/openshift-release-dev/ocp-release@"

	// payloadRegistry is the public registry API the OCP payload image
	// is read through (blob requests redirect to CDN hosts under
	// *.quay.io, which the allowlist below covers).
	payloadRegistry = "https://quay.io/v2/openshift-release-dev/ocp-release"

	// okdPayloadRefPrefix validates what the OKD graph hands back: the
	// payload must be the OKD release image by digest.
	okdPayloadRefPrefix = "quay.io/okd/scos-release@"

	// okdPayloadRegistry is the public registry API the OKD payload
	// image is read through (blob requests redirect to CDN hosts under
	// *.quay.io, which the allowlist below covers).
	okdPayloadRegistry = "https://quay.io/v2/okd/scos-release"

	// manifestAccept names the manifest schemas the checker parses, so
	// the registry cannot pick a schema on the caller's behalf. The
	// digest resolution's own list (internal/digestcheck), aliased so
	// every registry read in this tool sends the same Accept.
	manifestAccept = digestcheck.ManifestAccept

	// imageReferencesPath is the payload image file carrying the
	// component source commits.
	imageReferencesPath = "release-manifests/image-references"

	// openShiftAPISourceLocation is the source-location annotation
	// identifying the openshift/api component: the tag is looked up by
	// what it builds, not by its name.
	openShiftAPISourceLocation = "https://github.com/openshift/api"

	// commitIDAnnotation and sourceLocationAnnotation are the
	// image-references annotations the component lookup reads.
	commitIDAnnotation       = "io.openshift.build.commit.id"
	sourceLocationAnnotation = "io.openshift.build.source-location"

	// maxImageReferencesBytes caps the image-references read out of a
	// payload layer (~150 KB today; generous headroom, still bounded).
	// maxLayerDecodedBytes bounds the decoded content scanned while
	// walking one payload layer's archive: the response is already
	// size-capped, but a gzip stream can expand far past its
	// compressed size, so the decoded scan gets its own bound.
	maxImageReferencesBytes = 8 << 20
	maxLayerDecodedBytes    = 64 << 20
)

// fullHex matches a full 40-hex commit SHA — the only upstream
// identifiers the checker interpolates into URLs and report text.
var fullHex = regexp.MustCompile(`^[0-9a-f]{40}$`)

// digestHex matches a full 64-hex-character digest value.
var digestHex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// stableChannel matches a stable-X.Y channel name and nothing else —
// the discipline the URL builder enforces.
var stableChannel = regexp.MustCompile(`^stable-[0-9]+\.[0-9]+$`)

// releaseVersion matches a stable-channel GA release version:
// plain X.Y.Z, no pre-release or build suffix (those live in candidate
// channels).
var releaseVersion = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)$`)

// okdStableVersion matches a stable OKD release version:
// X.Y.Z-okd-scos.N, the only shape the OKD stream's stable-<minor>
// channels carry (early-candidate `.ec.` shapes and everything else
// are skipped). The suffix N orders numerically: both .9 and .10
// exist in the live stable-5.0 graph, and string order would rank
// .9 newer.
var okdStableVersion = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)-okd-scos\.([0-9]+)$`)

// openshiftAPIHosts lists exactly the hosts the openshift/api check
// consults: the Cincinnati graph, the payload registry (whose blob
// requests redirect to CDN hosts under *.quay.io), and GitHub's
// raw-content host for the CRD comparison.
var openshiftAPIHosts = []string{
	"api.openshift.com",
	"quay.io", "*.quay.io",
	"raw.githubusercontent.com",
}

// checkOpenShiftAPI runs the openshift/api source check. It returns
// an error only for a broken tool constant (the channel discipline);
// every upstream problem is an unknown result. Current results carry
// a reason naming the channel and version consulted, so a stale
// trackedStableChannel is visible in every weekly run.
func checkOpenShiftAPI(ctx context.Context, c *boundedClient) (result, error) {
	graphURL, err := stableChannelGraphURL(cincinnatiGraphURL, trackedStableChannel)
	if err != nil {
		return result{}, err
	}
	graphBody, err := c.get(ctx, graphURL)
	if err != nil {
		return unknownResult("the Cincinnati graph fetch failed: %v", err), nil
	}
	version, payloadRef, err := newestStablePayload(graphBody)
	if err != nil {
		return unknownResult("%v", err), nil
	}
	payloadCommit, err := payloadOpenShiftAPICommit(ctx, c, payloadRef)
	if err != nil {
		return unknownResult("%v", err), nil
	}
	if payloadCommit == openshiftapicrds.ModuleCommit {
		return result{
			state:  stateCurrent,
			reason: fmt.Sprintf("the newest stable payload in %s is %s, and it ships the pinned module's openshift/api commit %s", trackedStableChannel, version, abbrev(payloadCommit)),
		}, nil
	}
	changed, err := changedCRDs(ctx, c, payloadCommit)
	if err != nil {
		return unknownResult("%v", err), nil
	}
	if len(changed) == 0 {
		// Movement without change is not drift.
		return result{
			state: stateCurrent,
			reason: fmt.Sprintf("the newest stable payload in %s is %s; its openshift/api commit %s differs from the pinned module's %s, but all %d consumed CRD manifests are byte-identical",
				trackedStableChannel, version, abbrev(payloadCommit), abbrev(openshiftapicrds.ModuleCommit), len(openshiftapicrds.CRDSources)),
		}, nil
	}
	return result{
		state: stateDrifted,
		details: []driftDetail{{
			kind: driftContent,
			text: fmt.Sprintf("the newest stable payload in %s is %s; its openshift/api commit %s differs from the pinned module's %s, and %d of the %d consumed CRD manifests changed: %s",
				trackedStableChannel, version, abbrev(payloadCommit), abbrev(openshiftapicrds.ModuleCommit),
				len(changed), len(openshiftapicrds.CRDSources), strings.Join(changed, ", ")),
		}},
	}, nil
}

// payloadHosts lists exactly the hosts the tracked-payload checks
// consult: the OKD stream's Cincinnati graph and the scos-release
// registry read (whose blob requests redirect to CDN hosts under
// *.quay.io).
var payloadHosts = []string{
	"updates.okd.io",
	"quay.io", "*.quay.io",
}

// The payload components the operator layers' re-pins derive from,
// as named constants shared by the image-references walk and the
// binding entry's lookups: the binding reads each component by its
// literal source-location string, never by table position, and the
// shared constant keeps the table and the lookups from drifting
// apart. kube-rbac-proxy is among them because the machine-config
// layer's sidecar pin must be re-decided against what the payload's
// MCO renders, and the payload's own kube-rbac-proxy component is
// that decision's alternative.
const (
	serviceCASourceLocation     = "https://github.com/openshift/service-ca-operator"
	machineConfigSourceLocation = "https://github.com/openshift/machine-config-operator"
	kubeRbacProxySourceLocation = "https://github.com/openshift/kube-rbac-proxy"
)

// trackedPayloadSourceLocations lists them in the order the
// provenance entry's report names the components.
var trackedPayloadSourceLocations = []string{
	serviceCASourceLocation,
	machineConfigSourceLocation,
	kubeRbacProxySourceLocation,
}

// payloadComponent is one component of a payload's image-references:
// the tag name it ships under, the commit its source location built
// from, and the digest of the image the payload carries for it.
type payloadComponent struct {
	name   string
	commit string
	digest string // bare hex, without the sha256: prefix
}

// checkTrackedPayload runs the tracked-payload provenance check
// (production: internal/payload's tracked identity). It returns an
// error only for a broken tool constant — a tracked channel that is
// not a stable-<minor> name, or a tracked version outside the OKD
// stable grammar; every upstream problem is an unknown result.
func checkTrackedPayload(ctx context.Context, c *boundedClient) (result, error) {
	return checkTrackedPayloadAgainst(ctx, c, payload.TrackedChannel, payload.TrackedVersion, payload.TrackedPayload)
}

// checkTrackedPayloadAgainst is checkTrackedPayload with the tracked
// identity as parameters, so the tests run the walk against
// fixture identities — the production digest addresses bytes the
// unit suite cannot embed.
func checkTrackedPayloadAgainst(ctx context.Context, c *boundedClient, channel, trackedVersion, trackedPayload string) (result, error) {
	tracked, err := parseTrackedOKDVersion(trackedVersion)
	if err != nil {
		return result{}, err
	}
	graphURL, err := stableChannelGraphURL(okdGraphURL, channel)
	if err != nil {
		return result{}, err
	}
	graphBody, err := c.get(ctx, graphURL)
	if err != nil {
		return unknownResult("the %s graph fetch failed: %v", channel, err), nil
	}
	version, payloadRef, err := newestOKDStablePayload(graphBody, channel, tracked)
	if err != nil {
		return unknownResult("%v", err), nil
	}
	comps, err := payloadComponents(ctx, c, payloadRef, okdPayloadRefPrefix, okdPayloadRegistry, trackedPayloadSourceLocations)
	if err != nil {
		return unknownResult("%v", err), nil
	}
	describe := func() string {
		parts := make([]string, 0, len(trackedPayloadSourceLocations))
		for _, loc := range trackedPayloadSourceLocations {
			comp := comps[loc]
			parts = append(parts, fmt.Sprintf("%s to commit %s (image sha256:%s)", comp.name, abbrev(comp.commit), abbrev(comp.digest)))
		}
		return strings.Join(parts, ", ")
	}
	if payloadRef == trackedPayload {
		return result{
			state:  stateCurrent,
			reason: fmt.Sprintf("the newest payload in %s on updates.okd.io is %s, the tracked payload %s, and its image-references map %s", channel, version, payloadDigestTail(trackedPayload), describe()),
		}, nil
	}
	return result{
		state: stateDrifted,
		details: []driftDetail{{
			kind: driftNewerRelease,
			text: fmt.Sprintf("the newest payload in %s on updates.okd.io is %s (%s), not the tracked %s: its image-references map %s — the bump signal; a bump is the owner-approved procedure that moves both operator layers and the tracked identity onto the new payload together (docs/PLAN.md §17), never an automatic promotion",
				channel, version, payloadDigestTail(payloadRef), payloadDigestTail(trackedPayload), describe()),
		}},
	}, nil
}

// okdVersion is one parsed X.Y.Z-okd-scos.N release version. The
// release triple orders across releases; the suffix orders inside
// one release, numerically.
type okdVersion struct {
	release [3]int
	suffix  int
}

// parseTrackedOKDVersion parses the tracked version constant and
// returns the broken-tool-constant error outside the check's
// unknown-result discipline: a tracked version the selector cannot
// filter or order by fails the run before any request exists to
// issue.
func parseTrackedOKDVersion(v string) (okdVersion, error) {
	parsed, ok := parseOKDStableVersion(v)
	if !ok {
		return okdVersion{}, fmt.Errorf("the tracked version %q is not a stable OKD release version X.Y.Z-okd-scos.N: the selector cannot derive the tracked minor or the ordering from it", v)
	}
	return parsed, nil
}

// parseOKDStableVersion parses one X.Y.Z-okd-scos.N version into a
// comparable form.
func parseOKDStableVersion(v string) (okdVersion, bool) {
	m := okdStableVersion.FindStringSubmatch(v)
	if m == nil {
		return okdVersion{}, false
	}
	var out okdVersion
	for i := 1; i <= 4; i++ {
		n, err := strconv.Atoi(m[i])
		if err != nil {
			return okdVersion{}, false
		}
		if i < 4 {
			out.release[i-1] = n
		} else {
			out.suffix = n
		}
	}
	return out, true
}

// newerOKDVersion reports whether a is strictly newer than b: the
// release triple first, then the numeric suffix (.10 is newer than
// .9; string order would say otherwise).
func newerOKDVersion(a, b okdVersion) bool {
	for i := 0; i < 3; i++ {
		if a.release[i] != b.release[i] {
			return a.release[i] > b.release[i]
		}
	}
	return a.suffix > b.suffix
}

// payloadDigestTail abbreviates one payload reference's digest for a
// report line: the repository's last path segment plus the digest's
// first bytes — abbrev alone would truncate the whole reference at
// its eighth byte ("quay.io/…"), which names nothing.
func payloadDigestTail(ref string) string {
	name, digest, _ := strings.Cut(ref, "@sha256:")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return name + "@sha256:" + abbrev(digest)
}

// payloadComponents resolves one payload reference to the components
// its image-references map to the given source locations: the shared
// image-references read, plus a per-location exactly-one-match
// lookup. Zero or several tags claiming a location, a commit that is
// not a full 40-hex SHA, or a from reference that is not
// digest-addressed, is an unknown result — the same ambiguity
// discipline the openshift/api lookup holds: the checker never
// guesses which tag is the component.
func payloadComponents(ctx context.Context, c *boundedClient, payloadRef, refPrefix, registryAPI string, locations []string) (map[string]payloadComponent, error) {
	refsBody, err := payloadImageReferences(ctx, c, payloadRef, refPrefix, registryAPI)
	if err != nil {
		return nil, err
	}
	var refs imageReferences
	if err := json.Unmarshal(refsBody, &refs); err != nil {
		return nil, fmt.Errorf("the payload's image-references does not parse: %v", err)
	}
	out := make(map[string]payloadComponent, len(locations))
	for _, loc := range locations {
		matches := 0
		var comp payloadComponent
		for _, tag := range refs.Spec.Tags {
			if tag.Annotations[sourceLocationAnnotation] != loc {
				continue
			}
			matches++
			comp = payloadComponent{name: tag.Name, commit: tag.Annotations[commitIDAnnotation]}
			_, digestPart, found := strings.Cut(tag.From.Name, "@sha256:")
			if !found || !digestHex.MatchString(digestPart) {
				return nil, fmt.Errorf("the payload's %s component carries image %q, not a sha256-digest-addressed reference", loc, tag.From.Name)
			}
			comp.digest = digestPart
		}
		switch {
		case matches == 0:
			return nil, fmt.Errorf("the payload's image-references carries no component built from %s", loc)
		case matches > 1:
			return nil, fmt.Errorf("the payload's image-references carries %d components built from %s; the component is ambiguous", matches, loc)
		}
		if !fullHex.MatchString(comp.commit) {
			return nil, fmt.Errorf("the payload's %s component carries commit %q, not a full 40-hex SHA", loc, comp.commit)
		}
		out[loc] = comp
	}
	return out, nil
}

// stableChannelGraphURL builds one stream's graph URL for one
// channel, enforcing the channel discipline before any request
// exists to issue. Both streams' endpoints take the same
// ?channel=<name> parameter.
func stableChannelGraphURL(graphEndpoint, channel string) (string, error) {
	if !stableChannel.MatchString(channel) {
		return "", fmt.Errorf("channel %q is not a stable-<minor> Cincinnati channel: the source policy consults stable channels only (never candidate or fast channels, never release-X.Y branch heads)", channel)
	}
	return graphEndpoint + "?channel=" + channel, nil
}

// cincinnatiGraph is the subset of a channel graph the checker reads:
// the nodes (version, payload).
type cincinnatiGraph struct {
	Nodes []struct {
		Version string `json:"version"`
		Payload string `json:"payload"`
	} `json:"nodes"`
}

// newestStablePayload reduces the OCP stream's channel graph to its
// newest release: the node with the highest X.Y.Z version. Nodes with
// other version shapes are skipped; a graph with no GA node, or a
// newest node whose payload is not the public OCP release image by
// digest, is an unknown result.
func newestStablePayload(graphBody []byte) (version, payloadRef string, err error) {
	var graph cincinnatiGraph
	if err := json.Unmarshal(graphBody, &graph); err != nil {
		return "", "", fmt.Errorf("the %s graph does not parse as JSON: %v", trackedStableChannel, err)
	}
	var newest [3]int
	found := false
	for _, node := range graph.Nodes {
		parsed, ok := parseReleaseVersion(node.Version)
		if !ok {
			continue
		}
		if found && !newerRelease(parsed, newest) {
			continue
		}
		newest, found = parsed, true
		version, payloadRef = node.Version, node.Payload
	}
	if !found {
		return "", "", fmt.Errorf("the %s graph carries no plain X.Y.Z release node", trackedStableChannel)
	}
	digest := strings.TrimPrefix(payloadRef, payloadRefPrefix+"sha256:")
	if !strings.HasPrefix(payloadRef, payloadRefPrefix+"sha256:") || !digestHex.MatchString(digest) {
		return "", "", fmt.Errorf("the %s graph's newest release %s carries payload %q, want %ssha256:<digest>: not the reviewed payload source",
			trackedStableChannel, version, payloadRef, payloadRefPrefix)
	}
	return version, payloadRef, nil
}

// parseReleaseVersion parses a plain X.Y.Z version into a comparable
// triple.
func parseReleaseVersion(v string) ([3]int, bool) {
	m := releaseVersion.FindStringSubmatch(v)
	if m == nil {
		return [3]int{}, false
	}
	var out [3]int
	for i := 1; i <= 3; i++ {
		n, err := strconv.Atoi(m[i])
		if err != nil {
			return [3]int{}, false
		}
		out[i-1] = n
	}
	return out, true
}

// newerRelease reports whether a is strictly newer than b.
func newerRelease(a, b [3]int) bool {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// newestOKDStablePayload reduces one OKD channel's graph to its newest
// release inside the tracked minor: only X.Y.Z-okd-scos.N nodes whose
// major.minor equals the tracked version's are admitted — the live
// stable-5.0 graph mixes a 4.22.0-okd-scos.10 node into the channel
// (probed 2026-12-15), and a newest-across-all-minors rule would
// select it. Early-candidate (`.ec.`) and every other shape are
// skipped. The suffix orders numerically. One version string carrying
// two different payloads is an error, not a choice: the checker never
// guesses which node is the release. A newest node whose payload is
// not the OKD release image by digest is an error for the same
// reason.
func newestOKDStablePayload(graphBody []byte, channel string, tracked okdVersion) (version, payloadRef string, err error) {
	var graph cincinnatiGraph
	if err := json.Unmarshal(graphBody, &graph); err != nil {
		return "", "", fmt.Errorf("the %s graph does not parse as JSON: %v", channel, err)
	}
	seen := make(map[string]string, len(graph.Nodes))
	var newest okdVersion
	found := false
	for _, node := range graph.Nodes {
		parsed, ok := parseOKDStableVersion(node.Version)
		if !ok {
			continue
		}
		if parsed.release[0] != tracked.release[0] || parsed.release[1] != tracked.release[1] {
			continue
		}
		if prev, dup := seen[node.Version]; dup {
			if prev != node.Payload {
				return "", "", fmt.Errorf("the %s graph carries two payloads for version %s (%s and %s); the release is ambiguous",
					channel, node.Version, payloadDigestTail(prev), payloadDigestTail(node.Payload))
			}
			continue
		}
		seen[node.Version] = node.Payload
		if found && !newerOKDVersion(parsed, newest) {
			continue
		}
		newest, found = parsed, true
		version, payloadRef = node.Version, node.Payload
	}
	if !found {
		return "", "", fmt.Errorf("the %s graph carries no %d.%d.x-okd-scos release node", channel, tracked.release[0], tracked.release[1])
	}
	digest := strings.TrimPrefix(payloadRef, okdPayloadRefPrefix+"sha256:")
	if !strings.HasPrefix(payloadRef, okdPayloadRefPrefix+"sha256:") || !digestHex.MatchString(digest) {
		return "", "", fmt.Errorf("the %s graph's newest release %s carries payload %q, want %ssha256:<digest>: not the reviewed payload source",
			channel, version, payloadRef, okdPayloadRefPrefix)
	}
	return version, payloadRef, nil
}

// registryManifest is the subset of an OCI or docker image manifest
// the payload read uses: the layer list. A manifest index (a non-empty
// manifests list) is refused — the amd64 graph's payload digests
// resolve to single-arch manifests, and anything else is a shape the
// checker does not guess at.
type registryManifest struct {
	MediaType string `json:"mediaType"`
	Manifests []struct {
		Digest string `json:"digest"`
	} `json:"manifests"`
	Layers []struct {
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	} `json:"layers"`
}

// imageReferences is the subset of a payload's image-references file
// the component lookup reads: the tags with their build annotations
// and their digest-addressed from references.
type imageReferences struct {
	Spec struct {
		Tags []struct {
			Name        string            `json:"name"`
			Annotations map[string]string `json:"annotations"`
			From        struct {
				Name string `json:"name"`
			} `json:"from"`
		} `json:"tags"`
	} `json:"spec"`
}

// payloadImageReferences resolves one payload reference to its
// release-manifests/image-references body: fetch the payload manifest
// and its last layer (both verified against the digests that
// addressed them), and extract the image-references file out of the
// layer. refPrefix and registryAPI are the stream's pair: the prefix
// the graph's payload references carry, and the registry API that
// serves the payload image (blob requests redirect to CDN hosts the
// allowlist covers). The layer is exactly the one the current
// upstream build produces — oversized, not last, not
// hash-consistent, or missing the file are all unknown results: the
// checker reads the one layout there is, never a guess at a
// restructured one.
func payloadImageReferences(ctx context.Context, c *boundedClient, payloadRef, refPrefix, registryAPI string) ([]byte, error) {
	digest, ok := strings.CutPrefix(payloadRef, refPrefix)
	if !ok {
		return nil, fmt.Errorf("the payload reference %q does not carry the %s prefix the checker reads it under", payloadRef, refPrefix)
	}
	manifestBody, err := c.getWith(ctx, registryAPI+"/manifests/"+digest, manifestAccept)
	if err != nil {
		return nil, fmt.Errorf("reading the payload image's manifest: %v", err)
	}
	if err := verifyDigest(manifestBody, digest); err != nil {
		return nil, fmt.Errorf("the payload image's manifest: %v", err)
	}
	var manifest registryManifest
	if err := json.Unmarshal(manifestBody, &manifest); err != nil {
		return nil, fmt.Errorf("the payload image's manifest does not parse: %v", err)
	}
	if len(manifest.Manifests) > 0 {
		return nil, fmt.Errorf("the payload digest resolved to a multi-arch manifest index, not a single-arch manifest: a shape the checker does not follow")
	}
	if len(manifest.Layers) == 0 {
		return nil, fmt.Errorf("the payload image's manifest carries no layers")
	}
	layer := manifest.Layers[len(manifest.Layers)-1]
	if !strings.HasPrefix(layer.Digest, "sha256:") || !digestHex.MatchString(strings.TrimPrefix(layer.Digest, "sha256:")) {
		return nil, fmt.Errorf("the payload image's manifest carries an invalid layer digest %q", layer.Digest)
	}
	if layer.Size > c.maxBody {
		return nil, fmt.Errorf("the payload image's last layer is %d bytes, past the %d-byte body cap: not the ~2 MB release-manifests layer the current upstream build appends",
			layer.Size, c.maxBody)
	}
	blob, err := c.get(ctx, registryAPI+"/blobs/"+layer.Digest)
	if err != nil {
		return nil, fmt.Errorf("reading the payload image's layer %s: %v", abbrev(layer.Digest), err)
	}
	if err := verifyDigest(blob, layer.Digest); err != nil {
		return nil, fmt.Errorf("the payload image's layer %s: %v", abbrev(layer.Digest), err)
	}
	refsBody, found, err := imageReferencesFromLayer(blob)
	if err != nil {
		return nil, fmt.Errorf("reading %s out of the payload image's last layer: %v", imageReferencesPath, err)
	}
	if !found {
		return nil, fmt.Errorf("the payload image's last layer does not carry %s: an older or restructured build is a layout the checker does not guess from", imageReferencesPath)
	}
	return refsBody, nil
}

// payloadOpenShiftAPICommit resolves one payload reference to the
// openshift/api commit it ships: the shared image-references read,
// plus the openshift/api component's exactly-one-match lookup.
func payloadOpenShiftAPICommit(ctx context.Context, c *boundedClient, payloadRef string) (string, error) {
	refsBody, err := payloadImageReferences(ctx, c, payloadRef, payloadRefPrefix, payloadRegistry)
	if err != nil {
		return "", err
	}
	return openShiftAPICommitFromReferences(refsBody)
}

// verifyDigest proves that body is the content its digest addresses:
// content-addressed storage serves exactly this guarantee, so a
// manifest or blob that does not hash to the digest it was requested
// by is an integrity failure, never a payload to interpret.
func verifyDigest(body []byte, digest string) error {
	sum := sha256.Sum256(body)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != digest {
		return fmt.Errorf("the served content hashes to %s, not the %s it was addressed by", abbrev(got), abbrev(digest))
	}
	return nil
}

// imageReferencesFromLayer extracts the image-references file from one
// gzipped image layer. found is false when the layer does not carry
// it; a layer that is not valid gzip is also not the manifests layer.
func imageReferencesFromLayer(blob []byte) (body []byte, found bool, err error) {
	gz, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return nil, false, nil
	}
	defer func() { _ = gz.Close() }()
	lr := &io.LimitedReader{R: gz, N: maxLayerDecodedBytes}
	tr := tar.NewReader(lr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF && lr.N > 0 {
			// A clean end within the budget.
			return nil, false, nil
		}
		if err != nil {
			return nil, false, scanBound(err, lr)
		}
		if hdr.Name != imageReferencesPath {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, maxImageReferencesBytes+1))
		if err != nil {
			return nil, false, scanBound(err, lr)
		}
		if len(b) > maxImageReferencesBytes {
			return nil, false, fmt.Errorf("the file exceeds %d bytes", maxImageReferencesBytes)
		}
		return b, true, nil
	}
}

// scanBound re-attributes one archive-scan failure to the decoded-scan
// bound when that bound ended the scan. io.LimitedReader reports the
// excess as io.EOF, which tar surfaces as a truncation error or, cut
// exactly at a block boundary, as the scan loop's clean end — so the
// reader's remaining count, not the returned error, tells a bounded
// scan from a broken one.
func scanBound(err error, lr *io.LimitedReader) error {
	if lr.N <= 0 {
		return fmt.Errorf("the decoded content exceeds %d bytes", maxLayerDecodedBytes)
	}
	return err
}

// openShiftAPICommitFromReferences reads the openshift/api component's
// commit out of one image-references body: exactly one tag must carry
// the openshift/api source location, and its commit must be a full
// 40-hex SHA. The match is counted before any commit is read, so one
// component missing its commit annotation plus a second valid one is
// still the ambiguity it is.
func openShiftAPICommitFromReferences(refsBody []byte) (string, error) {
	var refs imageReferences
	if err := json.Unmarshal(refsBody, &refs); err != nil {
		return "", fmt.Errorf("the payload's image-references does not parse: %v", err)
	}
	matches, commit := 0, ""
	for _, tag := range refs.Spec.Tags {
		if tag.Annotations[sourceLocationAnnotation] != openShiftAPISourceLocation {
			continue
		}
		matches++
		commit = tag.Annotations[commitIDAnnotation]
	}
	switch {
	case matches == 0:
		return "", fmt.Errorf("the payload's image-references carries no component built from %s", openShiftAPISourceLocation)
	case matches > 1:
		return "", fmt.Errorf("the payload's image-references carries %d components built from %s; the openshift/api component is ambiguous", matches, openShiftAPISourceLocation)
	}
	if !fullHex.MatchString(commit) {
		return "", fmt.Errorf("the payload's openshift/api component carries commit %q, not a full 40-hex SHA", commit)
	}
	return commit, nil
}

// changedCRDs compares the consumed CRD manifests between the pinned
// module and the given openshift/api commit, returning the names of
// those whose bytes differ. The pinned side is ModuleDigests — also
// what the layer verifies every runtime fetch against — so the pin is
// read from its enforcing location, not re-fetched. A manifest the
// payload's commit no longer serves (404) counts as changed, but only
// once another manifest from the same commit was served, because an
// all-404 batch is indistinguishable from an unreadable commit and is
// conservatively unknown. Any other fetch failure is an error: an
// incomplete comparison must not classify as current or drifted.
func changedCRDs(ctx context.Context, c *boundedClient, commit string) ([]string, error) {
	changed := make([]string, 0, len(openshiftapicrds.CRDSources))
	served := 0
	for _, src := range openshiftapicrds.CRDSources {
		want, ok := openshiftapicrds.ModuleDigests[src.Name]
		if !ok {
			return nil, fmt.Errorf("the pin file records no expected digest for %s — regenerate it (go generate ./internal/layers/openshiftapicrds)", src.Name)
		}
		url, err := openshiftapicrds.ManifestURL(commit, src.Path)
		if err != nil {
			return nil, err
		}
		body, err := c.get(ctx, url)
		if err != nil {
			var status *digestcheck.StatusError
			if errors.As(err, &status) && status.Status == 404 {
				changed = append(changed, src.Name+" (absent at the payload's commit)")
				continue
			}
			return nil, fmt.Errorf("fetching the CRD comparison for %s at openshift/api %s: %v", src.Name, abbrev(commit), err)
		}
		served++
		sum := sha256.Sum256(body)
		if got := hex.EncodeToString(sum[:]); got != want {
			changed = append(changed, src.Name)
		}
	}
	if served == 0 {
		return nil, fmt.Errorf("every consumed CRD manifest is absent at openshift/api %s — an unreadable commit and a fully removed layout look the same, so the comparison cannot classify as drift", abbrev(commit))
	}
	return changed, nil
}

// unknownResult builds one unknown result with a formatted reason.
func unknownResult(format string, args ...any) result {
	return result{state: stateUnknown, reason: fmt.Sprintf(format, args...)}
}
