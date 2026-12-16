package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/stackrox/kind-ocp/examples/strimzi/strimizipins"
)

// The Strimzi example's checkable sources, three signals over the
// example's own pin package:
//
//   - the operator release: the GitHub release listing for
//     strimzi/strimzi-kafka-operator — the same listing walk the kind,
//     OLM, and crane checkers run, except the tag spelling: Strimzi
//     tags its releases with a plain X.Y.Z, no v prefix. The signal is
//     newer release only; the listing is the record, never a
//     latest-release pointer.
//   - the catalog server image: the quay.io registry API, read through
//     the same registry-manifest machinery the OLM and Quay :master
//     checkers already use — the quay.io-only URL builder, the
//     descriptor validation before any digest comparison, the same
//     Accept set, and the anonymous token handshake when the direct
//     read is refused. The signal is same-tag digest change only: the
//     opm image's tags are per-release version tags, and a newer
//     release of the OLM release's go.mod chain is the OLM entry's
//     signal, not this one's.
//   - the example's crane pin: the go-containerregistry listing walk
//     verbatim (checkCraneAgainst), over the example's own copy of the
//     pin — the two copies bump independently, so each carries its own
//     entry over the same walk.
//
// The example's remaining pins — the OperatorHub bundle digest, the
// Kafka version and its CSV image-map digest — are digest-only
// references with no tag to compare, derived from sources the
// regeneration tool reads (the operatorhub.io catalog's channel head
// and the pinned bundle's CSV); they are recorded exclusions in the
// inventory, not checkers.
const (
	// strimziReleasesAPI is the GitHub releases listing for the
	// Strimzi operator. The repository's releases are tagged with the
	// CSV version the example pins.
	strimziReleasesAPI = "https://api.github.com/repos/strimzi/strimzi-kafka-operator/releases"
)

// strimziHosts lists exactly the hosts the Strimzi release check
// consults: GitHub's releases API.
var strimziHosts = []string{"api.github.com"}

// checkStrimzi runs the Strimzi release source check over the pins
// the enforcing code records. It returns an error only for broken
// repo-side pins, which fail the run before any request is issued;
// every upstream problem is an unknown result.
func checkStrimzi(ctx context.Context, c *boundedClient) (result, error) {
	return checkStrimziAgainst(ctx, c, strimizipins.OperatorVersion)
}

// checkStrimziAgainst is checkStrimzi with the version as a
// parameter, so the tests pin the structural refusals against broken
// values.
func checkStrimziAgainst(ctx context.Context, c *boundedClient, version string) (result, error) {
	pinned, ok := parseReleaseVersion(version)
	if !ok {
		return result{}, fmt.Errorf("the pinned Strimzi version %q is not a plain X.Y.Z version: Strimzi tags its releases that way, and the newest-release comparison is semantic", version)
	}

	newest, newestVersion, err := newestStablePlainRelease(ctx, c, strimziReleasesAPI)
	if err != nil {
		return unknownResult("the newest-Strimzi-release determination failed: %v", err), nil
	}
	if newerRelease(newestVersion, pinned) {
		return result{
			state: stateDrifted,
			details: []driftDetail{{
				kind: driftNewerRelease,
				text: fmt.Sprintf("Strimzi %s is the newest stable release; the pin is %s", newest, version),
			}},
		}, nil
	}
	return result{
		state:  stateCurrent,
		reason: fmt.Sprintf("no Strimzi release newer than %s exists (the listing's newest stable release is %s)", version, newest),
	}, nil
}

// checkStrimziOPM runs the Strimzi catalog-server image source check
// over the pin the enforcing code records: the quay.io same-tag rule.
func checkStrimziOPM(ctx context.Context, c *boundedClient) (result, error) {
	return checkStrimziOPMAgainst(ctx, c, strimizipins.CatalogServerImage)
}

// checkStrimziOPMAgainst is checkStrimziOPM with the pinned reference
// as a parameter, so the tests pin the structural refusals against
// broken values.
func checkStrimziOPMAgainst(ctx context.Context, c *boundedClient, pin string) (result, error) {
	name, tag, digest, err := splitPinnedImage(pin)
	if err != nil {
		return result{}, err
	}
	manifestURL, err := registryManifestURL(name, tag)
	if err != nil {
		return result{}, err
	}
	// registryManifestURL has already refused any host but quay.io,
	// so cutting here yields the repository path the token scope
	// names.
	repository := strings.TrimPrefix(name, "quay.io/")

	manifest, err := fetchQuayManifest(ctx, c, manifestURL, repository)
	if err != nil {
		return unknownResult("reading the pinned %s tag on the registry: %v", name+":"+tag, err), nil
	}
	if err := validateRegistryManifest(manifest); err != nil {
		return unknownResult("the pinned %s tag's registry record: %v", name+":"+tag, err), nil
	}
	if got := sha256HexOf(manifest); got != digest {
		return result{
			state: stateDrifted,
			details: []driftDetail{{
				kind: driftSameTagDigest,
				text: fmt.Sprintf("the pinned tag %s:%s now resolves to sha256:%s, not the pinned sha256:%s — the tag was re-published", name, tag, got, digest),
			}},
		}, nil
	}
	return result{
		state:  stateCurrent,
		reason: fmt.Sprintf("the pinned tag %s:%s's manifest on the registry still hashes to the pinned digest", name, tag),
	}, nil
}
