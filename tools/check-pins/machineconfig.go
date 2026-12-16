package main

// The machine-config layer's source: the 8 committed operator
// manifests compared against the pinned machine-config-operator
// commit (integrity: the pin table must describe the commit it
// names), plus the kube-rbac-proxy sidecar's digest pair re-read
// from its pinned tag on quay.io/brancz (same-tag digest change —
// the one tag-based comparison left in the layer's entries, because
// the sidecar is the one pin that still comes from a tag: the
// brancz registry's upstream releases, deliberately not the OKD
// payload's component, per the recorded kbrp decision in
// internal/layers/machineconfig/pins.go). The committed bytes'
// binding to the pin table and the render's reproducibility are
// hermetic build-time tests (render_test).
//
// The origin-CI-era halves retired with the re-pin (docs/PLAN.md
// §17): the operator branch-head staleness comparison and the
// origin operator tag's image re-read described a stream the
// deployed operator pin no longer comes from. The staleness signal
// is the tracked-payload provenance entry's newer-payload detector,
// the operator digest's authority is the deployed-image binding
// entry, and its resolvability the digest-existence gate — which
// also covers the sidecar.
//
// Every manifest fetch goes to GitHub's raw-content host at a full
// commit SHA; the image read goes to quay.io's registry API. A fetch
// failure is an unknown result naming the outage — never drift,
// because it is not a completed comparison. Drift is reported only
// when bytes actually differ.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/stackrox/kind-ocp/internal/layers/machineconfig"
)

// machineConfigRawBase prefixes every machine-config-operator
// manifest fetch.
const machineConfigRawBase = "https://raw.githubusercontent.com/openshift/machine-config-operator"

// machineConfigHosts lists exactly the hosts the machine-config
// check consults: GitHub raw content and the quay.io registry API
// (the brancz sidecar repository lives there).
var machineConfigHosts = []string{"raw.githubusercontent.com", "quay.io"}

// checkMachineConfig runs the machine-config layer's source check. It
// returns an error only for broken repo-side constants; every
// upstream problem is an unknown result.
func checkMachineConfig(ctx context.Context, c *boundedClient) (result, error) {
	names := make([]string, 0, len(machineconfig.SourceDigests))
	for name := range machineconfig.SourceDigests {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return result{}, fmt.Errorf("the SourceDigests table carries no entries — the layer's pin table is empty, and an empty comparison would report a vacuous current")
	}

	var details []driftDetail
	for _, name := range names {
		want, ok := machineconfig.SourceDigests[name]
		if !ok {
			return result{}, fmt.Errorf("no digest recorded for %s — the layer's pin table and its sources have drifted apart", name)
		}
		pinned, err := c.get(ctx, machineConfigManifestURL(name))
		if err != nil {
			return unknownResult("fetching the pinned %s manifest: %v", name, err), nil
		}
		sum := sha256.Sum256(pinned)
		if got := hex.EncodeToString(sum[:]); got != want {
			details = append(details, driftDetail{
				kind: driftContent,
				text: fmt.Sprintf("the pinned commit's %s hashes to sha256:%s, not the sha256:%s the pin table records — the pin was bumped without re-fetching the sources; re-fetch manifests/sources at %s and re-render", name, got, want, abbrev(machineconfig.OperatorCommit)),
			})
		}
	}

	// The sidecar: the pinned tag re-read from the brancz registry,
	// both recorded digests compared — the list digest for
	// provenance and the linux/amd64 platform manifest digest the
	// layer actually deploys. Its executable is re-scanned on every
	// repin per the maintenance procedure, and this check is the
	// pair's same-tag drift gate.
	imageDetail, err := checkQuayImagePin(ctx, c, quayImagePin{
		repo:     "brancz/kube-rbac-proxy",
		tag:      machineconfig.KubeRbacProxyImageTag,
		list:     machineconfig.KubeRbacProxyImageListDigest,
		platform: machineconfig.KubeRbacProxyImage,
		what:     "kube-rbac-proxy sidecar image",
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
			reason: fmt.Sprintf("the pinned commit's %d manifests all hash to the pin table and the %s tag on quay.io still resolves to both pinned sidecar digests; the deployed operator digest's authority is the deployed-payload binding entry and its resolvability the digest-existence gate", len(names), machineconfig.KubeRbacProxyImageTag),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// machineConfigManifestURL builds the raw-content URL for one source
// manifest at the pinned commit. The names come from the layer's own
// pin table, and the path segments are plain file names joined into
// the fixed prefix and path shape.
func machineConfigManifestURL(name string) string {
	return machineConfigRawBase + "/" + machineconfig.OperatorCommit + "/install/" + name
}
