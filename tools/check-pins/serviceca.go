package main

// The service-ca layer's source: the 13 committed operator manifests
// compared against the pinned service-ca-operator commit (integrity:
// the pin table must describe the commit it names) and against the
// pinned release branch (staleness: a pin bump inside the release
// cycle would pick up changed bytes), plus the image digest pair
// re-read from the pinned tag on quay.io (same-tag digest change).
// The committed bytes' binding to the pin table and the render's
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
//
// The comparisons run per manifest in one pass: fetch the pinned
// bytes, hash them against the pin table, fetch the branch bytes,
// compare. Any fetch failure returns the unknown result immediately —
// details already collected are dropped with it, so an incomplete
// comparison never classifies.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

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
		if string(pinned) != string(branch) {
			details = append(details, driftDetail{
				kind: driftContent,
				text: fmt.Sprintf("the %s branch moved: its %s differs from the pinned %s — a pin bump inside the release cycle would pick it up", serviceca.OperatorBranch, name, abbrev(serviceca.OperatorCommit)),
			})
		}
	}

	// The image: the pinned tag's manifest list re-read from quay.io,
	// both recorded digests compared — the list digest for
	// provenance, and the linux/amd64 platform manifest digest the
	// layer actually deploys — through the shared image-pin
	// comparison every layer checker's image half drives.
	imageDetail, err := checkQuayImagePin(ctx, c, quayImagePin{
		repo:        "openshift/origin-service-ca-operator",
		tag:         serviceca.OperatorImageTag,
		list:        serviceca.OperatorImageListDigest,
		platform:    serviceca.OperatorImage,
		what:        "service-ca operator image",
		commitBound: true,
	})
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
// file names joined into the fixed prefix and path shape.
func serviceCAManifestURL(ref, name string) string {
	return serviceCARawBase + "/" + ref + "/manifests/" + name
}
