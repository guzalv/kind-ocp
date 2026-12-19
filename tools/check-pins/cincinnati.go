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

// Two streams feed the Cincinnati checks. OCP (api.openshift.com): the
// newest stable payload's openshift/api commit is compared against the
// pinned module — bare commit movement is noise, only a changed CRD
// manifest is drift. OKD (updates.okd.io): the channel's newest payload
// is compared against internal/payload's tracked identity (the bump
// signal) and its components against the operator layers' binding.
// Only stable-<minor> channels are consulted: candidate/fast preview
// unreleased content, EUS channels reorder the same payloads. The URL
// builder enforces this so a carelessly edited constant still holds.
const (
	cincinnatiGraphURL = "https://api.openshift.com/api/upgrades_info/v1/graph"

	// Different path, not just a host swap: the OCP-style path 404s here.
	okdGraphURL = "https://updates.okd.io/api/updates/graph"

	// Move this with the module's cycle on a bump; the report names the
	// channel it consulted, so a stale constant is visible every week.
	trackedStableChannel = "stable-5.0"

	payloadRefPrefix    = "quay.io/openshift-release-dev/ocp-release@"
	okdPayloadRefPrefix = "quay.io/okd/scos-release@"
	payloadRegistry     = "https://quay.io/v2/openshift-release-dev/ocp-release"
	okdPayloadRegistry  = "https://quay.io/v2/okd/scos-release"

	// Aliased from internal/digestcheck so every registry read sends
	// the same Accept and the registry cannot pick a schema.
	manifestAccept = digestcheck.ManifestAccept

	imageReferencesPath = "release-manifests/image-references"

	// The component tag is looked up by what it builds, not by name.
	openShiftAPISourceLocation = "https://github.com/openshift/api"

	commitIDAnnotation       = "io.openshift.build.commit.id"
	sourceLocationAnnotation = "io.openshift.build.source-location"

	// The decoded scan gets its own bound: the response is size-capped,
	// but a gzip stream can expand far past its compressed size.
	maxImageReferencesBytes = 8 << 20
	maxLayerDecodedBytes    = 64 << 20
)

// The only upstream identifiers the checker interpolates into URLs and
// report text.
var fullHex = regexp.MustCompile(`^[0-9a-f]{40}$`)

var digestHex = regexp.MustCompile(`^[0-9a-f]{64}$`)

var stableChannel = regexp.MustCompile(`^stable-[0-9]+\.[0-9]+$`)

// Plain X.Y.Z only: pre-release and build suffixes live in candidate
// channels.
var releaseVersion = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)$`)

// X.Y.Z-okd-scos.N is the only shape OKD stable channels carry. The
// suffix orders numerically: string order would rank .9 above .10.
var okdStableVersion = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)-okd-scos\.([0-9]+)$`)

// Blob requests redirect to CDN hosts under *.quay.io.
var openshiftAPIHosts = []string{
	"api.openshift.com",
	"quay.io", "*.quay.io",
	"raw.githubusercontent.com",
}

// Error return means a broken tool constant; every upstream problem is
// an unknown result.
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

// Blob requests redirect to CDN hosts under *.quay.io.
var payloadHosts = []string{
	"updates.okd.io",
	"quay.io", "*.quay.io",
}

// Shared by the image-references walk and the binding entry's lookups:
// the binding reads each component by its literal source-location
// string, never by table position, so the shared constant keeps the
// table and the lookups from drifting apart. kube-rbac-proxy is here
// because the machine-config layer's sidecar pin is re-decided against
// what the payload's MCO renders, and the payload's own kube-rbac-proxy
// component is that decision's alternative.
const (
	serviceCASourceLocation     = "https://github.com/openshift/service-ca-operator"
	machineConfigSourceLocation = "https://github.com/openshift/machine-config-operator"
	kubeRbacProxySourceLocation = "https://github.com/openshift/kube-rbac-proxy"
)

// In the order the provenance entry's report names the components.
var trackedPayloadSourceLocations = []string{
	serviceCASourceLocation,
	machineConfigSourceLocation,
	kubeRbacProxySourceLocation,
}

// digest is bare hex, without the sha256: prefix.
type payloadComponent struct {
	name   string
	commit string
	digest string
}

func checkTrackedPayload(ctx context.Context, c *boundedClient) (result, error) {
	return checkTrackedPayloadAgainst(ctx, c, payload.TrackedChannel, payload.TrackedVersion, payload.TrackedPayload)
}

// checkTrackedPayload with the tracked identity as parameters, so tests
// can run fixture identities — the production digest addresses bytes the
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

// One parsed X.Y.Z-okd-scos.N version: the release triple orders across
// releases, the numeric suffix inside one release.
type okdVersion struct {
	release [3]int
	suffix  int
}

// A tracked version the selector cannot filter or order by breaks the run
// before any request exists to issue — the one error outside the
// unknown-result discipline.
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

// Release triple first, then numeric suffix (.10 is newer than .9;
// string order would say otherwise).
func newerOKDVersion(a, b okdVersion) bool {
	for i := 0; i < 3; i++ {
		if a.release[i] != b.release[i] {
			return a.release[i] > b.release[i]
		}
	}
	return a.suffix > b.suffix
}

// abbrev alone would truncate the whole reference at its eighth byte
// ("quay.io/…"), which names nothing, so keep the repository's last
// path segment.
func payloadDigestTail(ref string) string {
	name, digest, _ := strings.Cut(ref, "@sha256:")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return name + "@sha256:" + abbrev(digest)
}

// Zero or several tags claiming a location, a non-40-hex commit, or a
// non-digest-addressed from reference is an unknown result — the
// checker never guesses which tag is the component.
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

// Enforces the channel discipline before any request exists to issue.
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

// Newest node with the highest plain X.Y.Z version; other shapes are
// skipped. A graph with no GA node, or a newest node whose payload is
// not the public OCP release image by digest, is an unknown result.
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

// Newest node inside the tracked minor only: the live stable-5.0 graph
// mixes a 4.22.0-okd-scos.10 node into the channel, and a
// newest-across-all-minors rule would select it. One version string
// carrying two different payloads is an error, not a choice.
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

// A manifest index (a non-empty manifests list) is refused: the amd64
// graph's payload digests resolve to single-arch manifests, and
// anything else is a shape the checker does not guess at.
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

// The subset of a payload's image-references the component lookup reads.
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

// The layer read is exactly the one the current upstream build produces:
// oversized, not last, not hash-consistent, or missing the file are all
// unknown results — never a guess at a restructured layout.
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

func payloadOpenShiftAPICommit(ctx context.Context, c *boundedClient, payloadRef string) (string, error) {
	refsBody, err := payloadImageReferences(ctx, c, payloadRef, payloadRefPrefix, payloadRegistry)
	if err != nil {
		return "", err
	}
	return openShiftAPICommitFromReferences(refsBody)
}

// Content-addressed storage serves exactly this guarantee: content that
// does not hash to the digest it was requested by is an integrity
// failure, never a payload to interpret.
func verifyDigest(body []byte, digest string) error {
	sum := sha256.Sum256(body)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != digest {
		return fmt.Errorf("the served content hashes to %s, not the %s it was addressed by", abbrev(got), abbrev(digest))
	}
	return nil
}

// found is false when the layer does not carry the file; a layer that is
// not valid gzip is also not the manifests layer.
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

// The bound, not the returned error, tells a bounded scan from a broken
// one: io.LimitedReader reports the excess as io.EOF, which tar
// surfaces as a truncation error or as the loop's clean end.
func scanBound(err error, lr *io.LimitedReader) error {
	if lr.N <= 0 {
		return fmt.Errorf("the decoded content exceeds %d bytes", maxLayerDecodedBytes)
	}
	return err
}

// The match is counted before any commit is read, so one component
// missing its commit annotation plus a second valid one is still the
// ambiguity it is.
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

// A manifest the payload's commit no longer serves (404) counts as
// changed, but only once another manifest from the same commit was
// served: an all-404 batch is indistinguishable from an unreadable
// commit and is conservatively unknown. The pinned side is read from
// ModuleDigests — the enforcing location — not re-fetched.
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

func unknownResult(format string, args ...any) result {
	return result{state: stateUnknown, reason: fmt.Sprintf(format, args...)}
}
