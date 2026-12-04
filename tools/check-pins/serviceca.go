package main

// The service-ca layer's source: the 13 committed operator manifests
// compared against the pinned service-ca-operator commit (integrity:
// the pin table must describe the commit it names) and against the
// pinned release branch (staleness: a pin bump inside the release
// cycle would pick up changed bytes), plus the image digest pair
// re-read from the 4.22 tag on quay.io (same-tag digest change). The
// committed bytes' binding to the pin table and the render's
// reproducibility are hermetic build-time tests (render_test); what
// only the weekly check can see is the upstream side.
//
// Every manifest fetch goes to GitHub's raw-content host at a full
// commit SHA or the release branch; the image read goes to quay.io's
// registry API through the same manifest machinery the other quay
// checkers use. A fetch failure is an unknown result naming the
// outage — never drift, because it is not a completed comparison.
// Drift is reported only when bytes actually differ: a branch that
// moved without changing the consumed manifests is noise, exactly
// like the openshift/api checker's bare commit movement.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/guzalv/kind-ocp/internal/layers/serviceca"
)

// serviceCARawBase prefixes every service-ca-operator manifest fetch.
const serviceCARawBase = "https://raw.githubusercontent.com/openshift/service-ca-operator"

// serviceCAHosts lists exactly the hosts the service-ca check
// consults: GitHub raw content and the quay.io registry API.
var serviceCAHosts = []string{"raw.githubusercontent.com", "quay.io"}

// checkServiceCA runs the service-ca layer's source check. It returns
// an error only for broken repo-side constants; every upstream
// problem is an unknown result.
func checkServiceCA(ctx context.Context, c *boundedClient) (result, error) {
	names := make([]string, 0, len(serviceca.SourceDigests))
	for name := range serviceca.SourceDigests {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return result{}, fmt.Errorf("the SourceDigests table carries no entries — the layer's pin table is empty, and an empty comparison would report a vacuous current")
	}

	var details []driftDetail
	// Both sides of every comparison are fetched before any drift is
	// reported: one unreadable file makes the whole entry unknown —
	// an incomplete comparison never classifies.
	pinnedBytes := make(map[string][]byte, len(names))
	branchBytes := make(map[string][]byte, len(names))
	for _, name := range names {
		want, ok := serviceca.SourceDigests[name]
		if !ok {
			return result{}, fmt.Errorf("no digest recorded for %s — the layer's pin table and its sources have drifted apart", name)
		}
		pinned, err := c.get(ctx, serviceCAManifestURL(serviceca.OperatorCommit, name))
		if err != nil {
			return unknownResult("fetching the pinned %s manifest: %v", name, err), nil
		}
		sum := sha256.Sum256(pinned)
		if got := hex.EncodeToString(sum[:]); got != want {
			details = append(details, driftDetail{
				kind: driftContent,
				text: fmt.Sprintf("the pinned commit's %s hashes to sha256:%s, not the sha256:%s the pin table records — the pin was bumped without re-fetching the sources; re-fetch manifests/sources at %s and re-render", name, got, want, abbrev(serviceca.OperatorCommit)),
			})
		}
		branch, err := c.get(ctx, serviceCAManifestURL(serviceca.OperatorBranch, name))
		if err != nil {
			return unknownResult("fetching the %s manifest at the %s branch: %v", name, serviceca.OperatorBranch, err), nil
		}
		pinnedBytes[name], branchBytes[name] = pinned, branch
	}
	for _, name := range names {
		if string(pinnedBytes[name]) != string(branchBytes[name]) {
			details = append(details, driftDetail{
				kind: driftContent,
				text: fmt.Sprintf("the %s branch moved: its %s differs from the pinned %s — a pin bump inside the release cycle would pick it up", serviceca.OperatorBranch, name, abbrev(serviceca.OperatorCommit)),
			})
		}
	}

	// The image: the 4.22 tag's manifest list re-read from quay.io,
	// both recorded digests compared — the list digest for
	// provenance, and the linux/amd64 platform manifest digest the
	// layer actually deploys.
	imageDetail, err := checkServiceCAImage(ctx, c)
	if err != nil {
		return unknownResult("%v", err), nil
	}
	if imageDetail != nil {
		details = append(details, *imageDetail)
	}

	if len(details) == 0 {
		return result{
			state:  stateCurrent,
			reason: fmt.Sprintf("the pinned commit's %d manifests all hash to the pin table, the %s branch serves byte-identical manifests, and the %s tag on quay.io still resolves to both pinned digests", len(names), serviceca.OperatorBranch, serviceca.OperatorImageTag),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// serviceCAManifestURL builds the raw-content URL for one source
// manifest at the pinned commit or the release branch. The names come
// from the layer's own pin table, and the path segments are plain
// file names, but the URL is still built, not interpolated, so a
// malformed table entry is refused rather than fetched.
func serviceCAManifestURL(ref, name string) string {
	return serviceCARawBase + "/" + ref + "/manifests/" + name
}

// serviceCAImageList is the subset of the tag's manifest list the
// image check reads: the per-platform entries.
type serviceCAImageList struct {
	Manifests []struct {
		Digest   string `json:"digest"`
		Platform struct {
			Architecture string `json:"architecture"`
			OS           string `json:"os"`
		} `json:"platform"`
	} `json:"manifests"`
}

// checkServiceCAImage re-reads the pinned image tag on quay.io and
// compares both recorded digests: the manifest list's own digest and
// the linux/amd64 platform manifest's digest — the one the layer
// deploys, because the image is amd64-only and a manifest-list digest
// whose platforms do not include the node's is refused at pull time.
func checkServiceCAImage(ctx context.Context, c *boundedClient) (*driftDetail, error) {
	manifestURL := "https://quay.io/v2/openshift/origin-service-ca-operator/manifests/" + serviceca.OperatorImageTag
	body, err := fetchQuayManifest(ctx, c, manifestURL, "openshift/origin-service-ca-operator")
	if err != nil {
		return nil, fmt.Errorf("reading the pinned %s tag on the registry: %v", serviceca.OperatorImageTag, err)
	}
	if err := validateRegistryManifest(body); err != nil {
		return nil, fmt.Errorf("the pinned %s tag's registry record: %v", serviceca.OperatorImageTag, err)
	}
	var problems []string
	if got := "sha256:" + sha256HexOf(body); got != serviceca.OperatorImageListDigest {
		problems = append(problems, fmt.Sprintf("the tag's manifest list now hashes to %s, not the pinned %s", abbrev(got), abbrev(serviceca.OperatorImageListDigest)))
	}
	var list serviceCAImageList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("the pinned %s tag's manifest list does not parse: %v", serviceca.OperatorImageTag, err)
	}
	wantPlatform := strings.TrimPrefix(serviceca.OperatorImage, "quay.io/openshift/origin-service-ca-operator@")
	found := false
	for _, m := range list.Manifests {
		if m.Platform.OS != "linux" || m.Platform.Architecture != "amd64" {
			continue
		}
		found = true
		if m.Digest != wantPlatform {
			problems = append(problems, fmt.Sprintf("the tag's linux/amd64 platform manifest is now %s, not the pinned %s the layer deploys", abbrev(m.Digest), abbrev(wantPlatform)))
		}
	}
	if !found {
		problems = append(problems, "the tag's manifest list carries no linux/amd64 platform manifest — the pinned platform digest no longer resolves inside it")
	}
	if len(problems) == 0 {
		return nil, nil
	}
	return &driftDetail{
		kind: driftSameTagDigest,
		text: fmt.Sprintf("the pinned image tag %s was re-published: %s — the tag is not commit-mapped (origin CI tags), so re-probe both digests and re-pin together with the operator commit", serviceca.OperatorImageTag, strings.Join(problems, "; ")),
	}, nil
}
