package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/stackrox/kind-ocp/internal/verify/stackrox"
)

// The StackRox consumer proof's master-build family source: the
// quay.io registry API, read through the same machinery the CO-proof
// checker uses — the quay.io-only URL builder, the anonymous token
// handshake, the descriptor validation, the same Accept set. The
// signal is same-tag digest change only: the family tag is a CI build
// of one commit (the tag names it), so upstream movement mints a new
// tag rather than moving this one — a changed digest under the pinned
// tag means the tag was re-painted, which is exactly what the check
// exists to catch after the 500.0.0 chart's same-tag re-publish.
//
// The tag's byte-identical presence is current; a newer master build
// is not drift (the pin records one commit's bytes deliberately).
func checkStackroxFamily(ctx context.Context, c *boundedClient) (result, error) {
	pins := []struct {
		floating string
		digest   string
	}{
		{floating: "quay.io/stackrox-io/main:" + stackrox.FamilyTag, digest: pinnedDigestOf(stackrox.MainImage)},
		{floating: "quay.io/stackrox-io/central-db:" + stackrox.FamilyTag, digest: pinnedDigestOf(stackrox.CentralDBImage)},
	}
	var details []driftDetail
	for _, pin := range pins {
		name, tag, err := splitFloatingImage(pin.floating)
		if err != nil {
			return result{}, err
		}
		manifestURL, err := registryManifestURL(name, tag)
		if err != nil {
			return result{}, err
		}
		if !validDescriptorDigest("sha256:" + pin.digest) {
			return result{}, fmt.Errorf("the pinned image %q carries digest %q, not sha256:<64 hex characters> — a malformed pin in the stackrox proof's table", name, pin.digest)
		}
		manifest, err := fetchQuayManifest(ctx, c, manifestURL, strings.TrimPrefix(name, "quay.io/"))
		if err != nil {
			return unknownResult("reading the pinned %s tag on the registry: %v", pin.floating, err), nil
		}
		if err := validateRegistryManifest(manifest); err != nil {
			return unknownResult("the pinned %s tag's registry record: %v", pin.floating, err), nil
		}
		if got := sha256HexOf(manifest); got != pin.digest {
			details = append(details, driftDetail{
				kind: driftSameTagDigest,
				text: fmt.Sprintf("the pinned tag %s now resolves to sha256:%s, not the pinned sha256:%s — the tag was re-published", pin.floating, got, pin.digest),
			})
		}
	}
	if len(details) > 0 {
		return result{state: stateDrifted, details: details}, nil
	}
	return result{
		state:  stateCurrent,
		reason: fmt.Sprintf("both family tags still resolve to their pinned digests (the %s master build of %s)", stackrox.FamilyTag, abbrev(stackrox.FamilyCommit)),
	}, nil
}

// pinnedDigestOf strips a digest reference to its bare hex digest.
func pinnedDigestOf(ref string) string {
	_, digest, _ := strings.Cut(ref, "@sha256:")
	return digest
}
