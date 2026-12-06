package main

// The machine-config layer's source: the 8 committed operator
// manifests compared against the pinned machine-config-operator
// commit (integrity: the pin table must describe the commit it
// names) and against the pinned release branch (staleness: a pin
// bump inside the release cycle would pick up changed bytes), plus
// two image digest pairs re-read from the pinned tags on quay.io —
// the operator image from quay.io/openshift and the kube-rbac-proxy
// sidecar from quay.io/brancz, a second registry (same-tag digest
// change). The committed bytes' binding to the pin table and the
// render's reproducibility are hermetic build-time tests
// (render_test); what only the weekly check can see is the upstream
// side.
//
// Every manifest fetch goes to GitHub's raw-content host at a full
// commit SHA or the release branch; the image reads go to quay.io's
// registry API through the same manifest machinery the other quay
// checkers use. A fetch failure is an unknown result naming the
// outage — never drift, because it is not a completed comparison.
// Drift is reported only when bytes actually differ.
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
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/guzalv/kind-ocp/internal/layers/machineconfig"
)

// machineConfigRawBase prefixes every machine-config-operator
// manifest fetch.
const machineConfigRawBase = "https://raw.githubusercontent.com/openshift/machine-config-operator"

// machineConfigHosts lists exactly the hosts the machine-config
// check consults: GitHub raw content and the quay.io registry API
// (both the openshift and brancz repositories live there).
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
		pinned, err := c.get(ctx, machineConfigManifestURL(machineconfig.OperatorCommit, name))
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
		branch, err := c.get(ctx, machineConfigManifestURL(machineconfig.OperatorBranch, name))
		if err != nil {
			return unknownResult("fetching the %s manifest at the %s branch: %v", name, machineconfig.OperatorBranch, err), nil
		}
		if string(pinned) != string(branch) {
			details = append(details, driftDetail{
				kind: driftContent,
				text: fmt.Sprintf("the %s branch moved: its %s differs from the pinned %s — a pin bump inside the release cycle would pick it up", machineconfig.OperatorBranch, name, abbrev(machineconfig.OperatorCommit)),
			})
		}
	}

	// The images: both pinned tags re-read from quay.io, both
	// recorded digests compared — the list digest for provenance and
	// the linux/amd64 platform manifest digest the layer actually
	// deploys. The sidecar lives in a second registry (quay.io/brancz);
	// its executable is re-scanned on every repin per the §14
	// procedure, and this check is the pair's same-tag drift gate.
	for _, pin := range []quayImagePin{
		{
			repo:        "openshift/origin-machine-config-operator",
			tag:         machineconfig.OperatorImageTag,
			list:        machineconfig.OperatorImageListDigest,
			platform:    machineconfig.OperatorImage,
			what:        "operator image",
			commitBound: true,
		},
		{
			repo:     "brancz/kube-rbac-proxy",
			tag:      machineconfig.KubeRbacProxyImageTag,
			list:     machineconfig.KubeRbacProxyImageListDigest,
			platform: machineconfig.KubeRbacProxyImage,
			what:     "kube-rbac-proxy sidecar image",
		},
	} {
		imageDetail, err := checkQuayImagePin(ctx, c, pin)
		if err != nil {
			return unknownResult("%v", err), nil
		}
		if imageDetail != nil {
			details = append(details, *imageDetail)
		}
	}

	if len(details) == 0 {
		return result{
			state: stateCurrent,
			reason: fmt.Sprintf("the pinned commit's %d manifests all hash to the pin table, the %s branch serves byte-identical manifests, and both pinned tags on quay.io (%s and %s) still resolve to both pinned digests",
				len(names), machineconfig.OperatorBranch, machineconfig.OperatorImageTag, machineconfig.KubeRbacProxyImageTag),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// machineConfigManifestURL builds the raw-content URL for one source
// manifest at the pinned commit or the release branch. The names come
// from the layer's own pin table, and the path segments are plain
// file names joined into the fixed prefix and path shape.
func machineConfigManifestURL(ref, name string) string {
	return machineConfigRawBase + "/" + ref + "/install/" + name
}

// quayImagePin is one digest-pinned image tag the weekly check
// re-reads on quay.io.
type quayImagePin struct {
	// repo is the registry repository (for example
	// "openshift/origin-machine-config-operator").
	repo string
	// tag is the pinned tag the digests were read from.
	tag string
	// list is the tag's recorded manifest-list digest (provenance).
	list string
	// platform is the pinned linux/amd64 platform-manifest digest the
	// layer deploys.
	platform string
	// what names the image in drift messages.
	what string
	// commitBound marks the pair whose tag is bound to the operator
	// commit's release line (origin CI tags are not commit-mapped, so
	// a re-publish means re-probe and re-pin together); the sidecar's
	// tag is an upstream release tag, re-pinned on its own cadence.
	commitBound bool
}

// quayImageManifestList is the subset of a tag's manifest list the
// image check reads: the per-platform entries.
type quayImageManifestList struct {
	Manifests []struct {
		Digest   string `json:"digest"`
		Platform struct {
			Architecture string `json:"architecture"`
			OS           string `json:"os"`
		} `json:"platform"`
	} `json:"manifests"`
}

// checkQuayImagePin re-reads one pinned image tag on quay.io and
// compares both recorded digests: the manifest list's own digest and
// the linux/amd64 platform manifest's digest — the one the layer
// deploys, because the images are amd64-only and a manifest-list
// digest whose platforms do not include the node's is refused at pull
// time.
func checkQuayImagePin(ctx context.Context, c *boundedClient, pin quayImagePin) (*driftDetail, error) {
	manifestURL := "https://quay.io/v2/" + pin.repo + "/manifests/" + pin.tag
	body, err := fetchQuayManifest(ctx, c, manifestURL, pin.repo)
	if err != nil {
		return nil, fmt.Errorf("reading the pinned %s tag of the %s on the registry: %v", pin.tag, pin.what, err)
	}
	if err := validateRegistryManifest(body); err != nil {
		return nil, fmt.Errorf("the pinned %s tag's registry record (%s): %v", pin.tag, pin.what, err)
	}
	var problems []string
	if got := "sha256:" + sha256HexOf(body); got != pin.list {
		problems = append(problems, fmt.Sprintf("the tag's manifest list now hashes to %s, not the pinned %s", abbrev(got), abbrev(pin.list)))
	}
	var list quayImageManifestList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("the pinned %s tag's manifest list (%s) does not parse: %v", pin.tag, pin.what, err)
	}
	wantPlatform := strings.TrimPrefix(pin.platform, "quay.io/"+pin.repo+"@")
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
	fix := "re-pin the sidecar from the upstream release line and re-scan its executable per the §14 procedure"
	if pin.commitBound {
		fix = "the tag is not commit-mapped (origin CI tags), so re-probe both digests and re-pin together with the operator commit"
	}
	return &driftDetail{
		kind: driftSameTagDigest,
		text: fmt.Sprintf("the %s's pinned tag %s was re-published: %s — %s", pin.what, pin.tag, strings.Join(problems, "; "), fix),
	}, nil
}
