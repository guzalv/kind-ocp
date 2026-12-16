package main

// The service-ca layer's source: the 13 committed operator manifests
// compared against the pinned service-ca-operator commit (integrity:
// the pin table must describe the commit it names). The rendered
// bytes' binding to the pin table and the render's reproducibility
// are hermetic build-time tests (render_test); what only the daily
// check can see is the upstream side — the committed bytes still
// being the pinned commit's bytes.
//
// The origin-CI-era halves retired with the re-pin (docs/PLAN.md
// §17): the branch-head staleness comparison and the same-tag image
// re-read described a stream the deployed pin no longer comes from.
// The staleness signal is the tracked-payload provenance entry's
// newer-payload detector (a newer release is the bump signal), the
// deployed digest's authority is the deployed-image binding entry
// (bound to the payload's component or drifted), and its
// resolvability is the digest-existence gate.
//
// Every manifest fetch goes to GitHub's raw-content host at a full
// commit SHA. A fetch failure is an unknown result naming the
// outage — never drift, because it is not a completed comparison.
// Drift is reported only when bytes actually differ.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/stackrox/kind-ocp/internal/layers/serviceca"
)

// serviceCARawBase prefixes every service-ca-operator manifest fetch.
const serviceCARawBase = "https://raw.githubusercontent.com/openshift/service-ca-operator"

// serviceCAHosts lists exactly the hosts the service-ca check
// consults: GitHub raw content.
var serviceCAHosts = []string{"raw.githubusercontent.com"}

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
		pinned, err := c.get(ctx, serviceCAManifestURL(name))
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
	}

	if len(details) == 0 {
		return result{
			state:  stateCurrent,
			reason: fmt.Sprintf("the pinned commit's %d manifests all hash to the pin table; the deployed image digest's authority is the deployed-payload binding entry and its resolvability the digest-existence gate", len(names)),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// serviceCAManifestURL builds the raw-content URL for one source
// manifest at the pinned commit. The names come from the layer's own
// pin table, and the path segments are plain file names joined into
// the fixed prefix and path shape.
func serviceCAManifestURL(name string) string {
	return serviceCARawBase + "/" + serviceca.OperatorCommit + "/manifests/" + name
}
