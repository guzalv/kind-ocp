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

	"github.com/guzalv/kind-ocp/internal/layers/openshiftapicrds"
)

// The openshift/api source: the Cincinnati update graph's stable-4.X
// channel names the newest stable payload, and the payload image
// itself records every component's source commit in its
// release-manifests/image-references (the same record `oc adm release
// info` reads). The checker resolves that chain — graph, payload
// manifest, image-references — to the openshift/api commit the newest
// stable payload ships, then compares the 18 consumed CRD manifests'
// content between the pinned module and that commit. Bare commit
// movement is noise: only a manifest whose bytes differ is drift.
//
// Channel discipline (the reviewed source policy): only a stable-4.X
// channel is ever consulted. Candidate and fast channels preview
// unreleased content, EUS channels reorder the same payloads, and
// release-4.X branch heads are not stable releases at all — a branch
// head moves with every merge. The channel is a constant below, and
// the URL builder refuses any channel that is not stable-<minor>, so
// the discipline holds even if the constant is edited carelessly: the
// refusal is structural, and no request is issued for a refused
// channel.
const (
	// cincinnatiGraphURL is the Cincinnati update graph endpoint.
	cincinnatiGraphURL = "https://api.openshift.com/api/upgrades_info/v1/graph"

	// trackedStableChannel is the stable channel the openshift/api pin
	// is compared against: the minor whose payload content the pinned
	// module belongs to (the pin is a master-commit snapshot from that
	// release cycle). When a bump moves the module to a newer cycle,
	// move this constant with it — the report names the channel it
	// consulted, so a stale constant is visible in every weekly run.
	trackedStableChannel = "stable-4.22"

	// payloadRefPrefix and the digest pattern validate what the graph
	// hands back: the payload must be the public OCP release image by
	// digest, or the checker is not looking at the reviewed source.
	payloadRefPrefix = "quay.io/openshift-release-dev/ocp-release@"

	// payloadRegistry is the public registry API the payload image is
	// read through (anonymous reads; blob requests redirect to the
	// registry's CDN hosts under *.quay.io, which the client's
	// allowlist covers).
	payloadRegistry = "https://quay.io/v2/openshift-release-dev/ocp-release"

	// manifestAccept names the manifest schemas the checker parses;
	// the registry is asked never to pick a schema on the caller's
	// behalf.
	manifestAccept = "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json"

	// imageReferencesPath is the payload image file carrying the
	// component source commits.
	imageReferencesPath = "release-manifests/image-references"

	// openShiftAPISourceLocation is the source-location annotation
	// identifying the openshift/api component in image-references. The
	// tag name that carries it today is "cluster-config-api", but the
	// annotation is the identifier: the tag is looked up by what it
	// builds, not by its name.
	openShiftAPISourceLocation = "https://github.com/openshift/api"

	// commitIDAnnotation and sourceLocationAnnotation are the
	// image-references annotations the component lookup reads.
	commitIDAnnotation       = "io.openshift.build.commit.id"
	sourceLocationAnnotation = "io.openshift.build.source-location"

	// maxImageReferencesBytes caps the image-references read out of a
	// payload layer. The file is ~150 KB for 189 components today;
	// 8 MiB is generous headroom while staying bounded.

	// maxLayerDecodedBytes bounds the decoded content scanned while
	// walking one payload layer's archive: the response carrying it is
	// already size-capped, but a gzip stream can expand far past its
	// compressed size, so the decoded scan gets its own bound. The
	// release-manifests layer decodes to well under this today.
	maxImageReferencesBytes = 8 << 20
	maxLayerDecodedBytes    = 64 << 20
)

// fullHex matches a full 40-hex-character commit SHA or a sha256
// digest's hex part — the only upstream identifiers the checker
// interpolates into URLs and report text.
var fullHex = regexp.MustCompile(`^[0-9a-f]{40}$`)

// digestHex matches a full 64-hex-character digest value.
var digestHex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// stableChannel matches a stable-4.X channel name and nothing else —
// the discipline the URL builder enforces.
var stableChannel = regexp.MustCompile(`^stable-[0-9]+\.[0-9]+$`)

// releaseVersion matches a stable-channel GA release version:
// plain X.Y.Z, no pre-release or build suffix (those live in candidate
// channels; a stable channel carries only GA releases).
var releaseVersion = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)$`)

// openshiftAPIHosts lists exactly the hosts the openshift/api check
// consults: the Cincinnati graph, the payload registry (whose blob
// requests redirect to CDN hosts under *.quay.io), and GitHub's
// raw-content host for the CRD comparison. The driver builds the
// checker's bounded client over this allowlist.
var openshiftAPIHosts = []string{
	"api.openshift.com",
	"quay.io", "*.quay.io",
	"raw.githubusercontent.com",
}

// checkOpenShiftAPI runs the openshift/api source check. It returns
// an error only for a broken tool constant (the channel discipline);
// every upstream problem — outage, unparseable payload, missing
// component — is an unknown result, never drift and never a failed
// run. Current results carry a reason naming the channel and version
// consulted, so a stale trackedStableChannel is visible in every
// weekly run, not only in the drifted ones.
func checkOpenShiftAPI(ctx context.Context, c *boundedClient) (result, error) {
	graphURL, err := stableChannelGraphURL(trackedStableChannel)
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
		// The payload ships a different openshift/api commit whose 18
		// consumed manifests are byte-identical to the pinned module's
		// — movement without change is not drift.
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

// stableChannelGraphURL builds the graph URL for one channel,
// enforcing the channel discipline: only stable-<major>.<minor> is
// consulted. Candidate and fast channels, EUS channels, plain
// versions, and release-4.X branch names are refused before any
// request exists to issue.
func stableChannelGraphURL(channel string) (string, error) {
	if !stableChannel.MatchString(channel) {
		return "", fmt.Errorf("channel %q is not a stable-<minor> Cincinnati channel: the source policy consults stable channels only (never candidate or fast channels, never release-4.X branch heads)", channel)
	}
	return cincinnatiGraphURL + "?channel=" + channel, nil
}

// cincinnatiGraph is the subset of a channel graph the checker reads:
// the nodes (version, payload); edges and metadata describe upgrade
// paths the checker does not follow.
type cincinnatiGraph struct {
	Nodes []struct {
		Version string `json:"version"`
		Payload string `json:"payload"`
	} `json:"nodes"`
}

// newestStablePayload reduces the tracked channel's graph to its
// newest release: the node with the highest X.Y.Z version. Nodes with
// other version shapes are skipped — they are not stable-channel GA
// releases — and a graph with no GA node, or a newest node whose
// payload is not the public OCP release image by digest, is an unknown
// result (the checker names what it saw).
func newestStablePayload(graphBody []byte) (version, payloadRef string, err error) {
	channel := trackedStableChannel
	var graph cincinnatiGraph
	if err := json.Unmarshal(graphBody, &graph); err != nil {
		return "", "", fmt.Errorf("the %s graph does not parse as JSON: %v", channel, err)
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
		return "", "", fmt.Errorf("the %s graph carries no plain X.Y.Z release node", channel)
	}
	digest := strings.TrimPrefix(payloadRef, payloadRefPrefix+"sha256:")
	if !strings.HasPrefix(payloadRef, payloadRefPrefix+"sha256:") || !digestHex.MatchString(digest) {
		return "", "", fmt.Errorf("the %s graph's newest release %s carries payload %q, want %ssha256:<digest>: not the reviewed payload source",
			channel, version, payloadRef, payloadRefPrefix)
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
// the component lookup reads: the tags with their build annotations.
type imageReferences struct {
	Spec struct {
		Tags []struct {
			Name        string            `json:"name"`
			Annotations map[string]string `json:"annotations"`
		} `json:"tags"`
	} `json:"spec"`
}

// payloadOpenShiftAPICommit resolves one payload reference to the
// openshift/api commit it ships: fetch the payload image's manifest
// from the public registry, verify it hashes to the digest the graph
// addressed it by, read the image's last layer (where the current
// upstream build appends release-manifests/image-references), verify
// it hashes to the digest the manifest addressed it by, and read the
// openshift/api component's commit annotation out of it. Exactly one
// component must claim the openshift/api source location — zero or
// several is an unknown result, never a guess. A last layer that is
// oversized, not the manifests layer, or not hash-consistent is an
// unknown result too: the checker reads the one layout the current
// upstream build produces and does not guess from older layers or
// other shapes.
func payloadOpenShiftAPICommit(ctx context.Context, c *boundedClient, payloadRef string) (string, error) {
	digest := strings.TrimPrefix(payloadRef, payloadRefPrefix)
	manifestBody, err := c.getWith(ctx, payloadRegistry+"/manifests/"+digest, manifestAccept)
	if err != nil {
		return "", fmt.Errorf("reading the payload image's manifest: %v", err)
	}
	if err := verifyDigest(manifestBody, digest); err != nil {
		return "", fmt.Errorf("the payload image's manifest: %v", err)
	}
	var manifest registryManifest
	if err := json.Unmarshal(manifestBody, &manifest); err != nil {
		return "", fmt.Errorf("the payload image's manifest does not parse: %v", err)
	}
	if len(manifest.Manifests) > 0 {
		return "", fmt.Errorf("the payload digest resolved to a multi-arch manifest index, not a single-arch manifest: a shape the checker does not follow")
	}
	if len(manifest.Layers) == 0 {
		return "", fmt.Errorf("the payload image's manifest carries no layers")
	}
	layer := manifest.Layers[len(manifest.Layers)-1]
	if !strings.HasPrefix(layer.Digest, "sha256:") || !digestHex.MatchString(strings.TrimPrefix(layer.Digest, "sha256:")) {
		return "", fmt.Errorf("the payload image's manifest carries an invalid layer digest %q", layer.Digest)
	}
	if layer.Size > c.maxBody {
		return "", fmt.Errorf("the payload image's last layer is %d bytes, past the %d-byte body cap: not the ~2 MB release-manifests layer the current upstream build appends",
			layer.Size, c.maxBody)
	}
	blob, err := c.get(ctx, payloadRegistry+"/blobs/"+layer.Digest)
	if err != nil {
		return "", fmt.Errorf("reading the payload image's layer %s: %v", abbrev(layer.Digest), err)
	}
	if err := verifyDigest(blob, layer.Digest); err != nil {
		return "", fmt.Errorf("the payload image's layer %s: %v", abbrev(layer.Digest), err)
	}
	refsBody, found, err := imageReferencesFromLayer(blob)
	if err != nil {
		return "", fmt.Errorf("reading %s out of the payload image's last layer: %v", imageReferencesPath, err)
	}
	if !found {
		return "", fmt.Errorf("the payload image's last layer does not carry %s: an older or restructured build is a layout the checker does not guess from", imageReferencesPath)
	}
	return openShiftAPICommitFromReferences(refsBody)
}

// verifyDigest proves that body is the content its digest addresses:
// content-addressed storage serves exactly this guarantee, and the
// checker holds the registry to it, so a manifest or blob that does
// not hash to the digest it was requested by is an integrity failure,
// never a payload to interpret.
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
// The decoded archive scan is bounded: the response is already
// size-capped, but gzip can expand far past its compressed size.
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
			// A clean end within the budget: the layer does not carry
			// the file.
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
// excess as io.EOF, which tar surfaces as a truncation error — or, cut
// exactly at a block boundary, as the scan loop's clean end — so the
// reader's remaining count, not the returned error, tells a bounded
// scan from a broken one: exhaustion names the bound, never a missing
// file.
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
// still the ambiguity it is, not a first-writer-wins coincidence.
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

// changedCRDs compares the 18 consumed CRD manifests between the
// pinned module and the given openshift/api commit, returning the
// names of those whose bytes differ, in table order. The pinned side
// is ModuleDigests — the digests generated from the pinned module,
// which are also what the layer verifies every runtime fetch against —
// so the pin is read from its enforcing location, not re-fetched. A
// manifest the payload's commit no longer serves (404) counts as
// changed: the upstream layout moved, which is the strongest form of
// content drift — but only once another manifest from the same commit
// was served, because an all-404 batch is indistinguishable from an
// unreadable commit and is conservatively unknown. Any other fetch
// failure is an error: an incomplete comparison must not classify as
// current or drifted.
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
			var status *fetchStatusError
			if errors.As(err, &status) && status.status == 404 {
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
