package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/guzalv/kind-ocp/internal/layers/machineconfig"
	"github.com/guzalv/kind-ocp/internal/layers/serviceca"
	"github.com/guzalv/kind-ocp/internal/payload"
)

// The deployed-image binding (docs/PLAN.md §17's branch (d), the sol
// review's condition 1): the operator layers' deployed OperatorImage
// digests must be the tracked OKD payload's components. The entry
// carries the whole chain in one walk, all anonymously: the OKD
// channel graph names the tracked version's node, the node's payload
// digest resolves at the scos-release registry, that payload's
// image-references name the component digests, and those are compared
// against the layers' deployed pins by digest. While the layers
// deploy pins the payload does not carry — today, origin CI builds of
// the unreleased 5.2 stream — the entry drifts advisively with both
// digests named per layer: the re-pin-pending state. It goes current
// only when both layers deploy the payload's components.
//
// kube-rbac-proxy stays in the image-references read as the sidecar
// re-decision's evidence and is deliberately unbound: the deployed
// sidecar keeps the brancz registry's pin, and moving it onto the
// SCOS component is a separate, evidence-gated decision (§17).
//
// The tracked-payload provenance entry (cincinnati.go) completes the
// chain's first hop from the other side: it proves the tracked
// version's node is the channel's newest. This entry reads only the
// tracked version's own node, so a newer release publishing in the
// channel cannot flip it — provenance drift stays the bump signal,
// binding drift stays re-pin-pending.

// bindingHosts lists exactly the hosts the binding check consults:
// the OKD stream's Cincinnati graph and the scos-release registry
// read (whose blob requests redirect to CDN hosts under *.quay.io).
var bindingHosts = []string{
	"updates.okd.io",
	"quay.io", "*.quay.io",
}

// checkDeployedPayloadBinding runs the deployed-image binding check
// (production: internal/payload's tracked identity and the two
// operator layers' deployed pins). It returns an error only for
// broken repo-side constants — a tracked channel outside the stable
// grammar, a tracked version outside the OKD stable grammar, or a
// deployed pin without a sha256 digest; every upstream problem is an
// unknown result.
func checkDeployedPayloadBinding(ctx context.Context, c *boundedClient) (result, error) {
	return checkDeployedPayloadBindingAgainst(ctx, c, payload.TrackedChannel, payload.TrackedVersion,
		serviceca.OperatorImage, machineconfig.OperatorImage)
}

// checkDeployedPayloadBindingAgainst is checkDeployedPayloadBinding
// with the tracked identity and the deployed pins as parameters, so
// the tests run the binding against fixture identities — the
// production payload addresses bytes the unit suite cannot embed.
// Both deployed pins are parsed before any request is issued, the
// same refusal discipline the existence gate holds: a malformed pin
// fails the run before the network is touched.
func checkDeployedPayloadBindingAgainst(ctx context.Context, c *boundedClient, channel, trackedVersion, deployedServiceCA, deployedMachineConfig string) (result, error) {
	if _, err := parseTrackedOKDVersion(trackedVersion); err != nil {
		return result{}, err
	}
	serviceCADeployed, err := deployedDigest(deployedServiceCA, "the service-ca layer's OperatorImage")
	if err != nil {
		return result{}, err
	}
	machineConfigDeployed, err := deployedDigest(deployedMachineConfig, "the machine-config layer's OperatorImage")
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
	payloadRef, err := trackedNodePayload(graphBody, channel, trackedVersion)
	if err != nil {
		return unknownResult("%v", err), nil
	}
	comps, err := payloadComponents(ctx, c, payloadRef, okdPayloadRefPrefix, okdPayloadRegistry, trackedPayloadSourceLocations)
	if err != nil {
		return unknownResult("%v", err), nil
	}
	serviceCAComp := comps[trackedPayloadSourceLocations[0]]
	machineConfigComp := comps[trackedPayloadSourceLocations[1]]
	kubeRbacProxyComp := comps[trackedPayloadSourceLocations[2]]

	var details []driftDetail
	bind := func(layer, deployed string, comp payloadComponent) {
		if deployed == comp.digest {
			return
		}
		details = append(details, driftDetail{
			kind: driftUnboundImage,
			text: fmt.Sprintf("the %s layer deploys sha256:%s, not the tracked payload's %s component (image sha256:%s) — the re-pin-pending state; the coupled re-pin onto the payload's components is recorded in docs/PLAN.md §17",
				layer, abbrev(deployed), comp.name, abbrev(comp.digest)),
		})
	}
	bind("service-ca", serviceCADeployed, serviceCAComp)
	bind("machine-config", machineConfigDeployed, machineConfigComp)
	if len(details) == 0 {
		return result{
			state: stateCurrent,
			reason: fmt.Sprintf("the tracked payload %s (%s) maps service-ca-operator to image sha256:%s — the image the service-ca layer deploys — and machine-config-operator to image sha256:%s — the image the machine-config layer deploys; kube-rbac-proxy maps to image sha256:%s, the sidecar re-decision's evidence, deliberately unbound (the deployed sidecar keeps its own recorded pin)",
				trackedVersion, payloadDigestTail(payloadRef), abbrev(serviceCAComp.digest), abbrev(machineConfigComp.digest), abbrev(kubeRbacProxyComp.digest)),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// trackedNodePayload reduces one OKD channel's graph to the payload
// its node for the tracked version carries. The lookup is by exact
// version string: the node need not be the channel's newest — a
// newer release may exist, and the provenance entry reports that as
// its own bump signal. Zero matches, or one version string carrying
// two different payloads, is an error: the checker never guesses
// which node is the release.
func trackedNodePayload(graphBody []byte, channel, version string) (string, error) {
	var graph cincinnatiGraph
	if err := json.Unmarshal(graphBody, &graph); err != nil {
		return "", fmt.Errorf("the %s graph does not parse as JSON: %v", channel, err)
	}
	found := ""
	for _, node := range graph.Nodes {
		if node.Version != version {
			continue
		}
		if found == "" {
			found = node.Payload
			continue
		}
		if found != node.Payload {
			return "", fmt.Errorf("the %s graph carries two payloads for version %s (%s and %s); the release is ambiguous",
				channel, version, payloadDigestTail(found), payloadDigestTail(node.Payload))
		}
	}
	if found == "" {
		return "", fmt.Errorf("the %s graph carries no node for version %s: the tracked version's payload cannot be verified against the stream", channel, version)
	}
	digest := strings.TrimPrefix(found, okdPayloadRefPrefix+"sha256:")
	if !strings.HasPrefix(found, okdPayloadRefPrefix+"sha256:") || !digestHex.MatchString(digest) {
		return "", fmt.Errorf("the %s graph's node for %s carries payload %q, want %ssha256:<digest>: not the reviewed payload source",
			channel, version, found, okdPayloadRefPrefix)
	}
	return found, nil
}

// deployedDigest extracts the bare sha256 hex one deployed pin
// carries. A pin without a well-formed digest is a broken repo-side
// constant: the layers' OperatorImage is digest-pinned by
// construction, and a binding comparison against anything else would
// be a guess.
func deployedDigest(ref, what string) (string, error) {
	_, digest, found := strings.Cut(ref, "@sha256:")
	if !found || !digestHex.MatchString(digest) {
		return "", fmt.Errorf("%s (%q) carries no sha256:<64 hex characters> digest: a malformed pin in the binding check", what, ref)
	}
	return digest, nil
}
