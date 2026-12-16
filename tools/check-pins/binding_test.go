package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/internal/payload"
)

// The deployed-image binding, current path: the tracked version's
// node in the recorded OKD graph addresses the fixture payload, the
// payload's image-references map the components, and both layers'
// deployed pins equal their components — current, naming the tracked
// version, the payload digest, both layers, and the unbound
// kube-rbac-proxy evidence. Exactly the three protocol requests run:
// the OKD graph, the scos-release payload manifest, the
// image-references layer.
func TestCheckDeployedPayloadBindingCurrent(t *testing.T) {
	fixture := newOKDFixture(t, trackedPayloadLayer())
	deployedSCA := fixtureDeployedPin(fixtureServiceCADigest)
	deployedMCO := fixtureDeployedPin(fixtureMCODigest)
	tr := &fakeTransport{queues: fixture.queues()}
	c := bindingTestClient(tr)
	res, err := checkDeployedPayloadBindingAgainst(context.Background(), c, payload.TrackedChannel, payload.TrackedVersion, fixture.payloadRef(), deployedSCA, deployedMCO)
	if err != nil {
		t.Fatalf("checkDeployedPayloadBindingAgainst: %v", err)
	}
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current; reason %q, details %+v", res.state, res.reason, res.details)
	}
	if got := tr.requestCount(); got != 3 {
		t.Errorf("the check made %d requests, want 3 (graph, manifest, layer)", got)
	}
	for _, want := range []string{
		payload.TrackedVersion,
		"scos-release@sha256:" + abbrev(fixture.payloadDigest),
		"service-ca-operator to image sha256:" + abbrev(fixtureServiceCADigest) + " — the image the service-ca layer deploys",
		"machine-config-operator to image sha256:" + abbrev(fixtureMCODigest) + " — the image the machine-config layer deploys",
		"kube-rbac-proxy maps to image sha256:" + abbrev(fixtureKRPDigest),
		"the recorded sidecar decision's evidence, deliberately unbound",
	} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
}

// The re-pin-pending state: the layers deploy pins the tracked
// payload does not carry (the fixture plays the origin-CI shape), so
// the entry drifts advisively with one detail per layer naming both
// digests. This is today's live state — origin CI 5.2 pins against
// the OKD payload's components — and the drift must name each layer
// separately so the coupled re-pin's review can see exactly which
// layer is unbound.
func TestCheckDeployedPayloadBindingDriftsWhileTheLayersDeployOtherPins(t *testing.T) {
	fixture := newOKDFixture(t, trackedPayloadLayer())
	deployedSCA := fixtureDeployedPin(strings.Repeat("c", 64))
	deployedMCO := fixtureDeployedPin(strings.Repeat("d", 64))
	tr := &fakeTransport{queues: fixture.queues()}
	c := bindingTestClient(tr)
	res, err := checkDeployedPayloadBindingAgainst(context.Background(), c, payload.TrackedChannel, payload.TrackedVersion, fixture.payloadRef(), deployedSCA, deployedMCO)
	if err != nil {
		t.Fatalf("checkDeployedPayloadBindingAgainst: %v", err)
	}
	if res.state != stateDrifted {
		t.Fatalf("state = %v, want drifted; details %+v", res.state, res.details)
	}
	if len(res.details) != 2 {
		t.Fatalf("details = %+v, want one per unbound layer", res.details)
	}
	for _, d := range res.details {
		if d.kind != driftUnboundImage {
			t.Errorf("detail kind = %q, want %q", d.kind, driftUnboundImage)
		}
	}
	layerDetail := func(substr string) string {
		t.Helper()
		for _, d := range res.details {
			if strings.Contains(d.text, substr) {
				return d.text
			}
		}
		t.Fatalf("no drift detail names %q: %+v", substr, res.details)
		return ""
	}
	sca := layerDetail("the service-ca layer deploys")
	for _, want := range []string{
		"sha256:" + abbrev(strings.Repeat("c", 64)),
		"the tracked payload's service-ca-operator component (image sha256:" + abbrev(fixtureServiceCADigest) + ")",
		"the §17 procedure (docs/PLAN.md)",
	} {
		if !strings.Contains(sca, want) {
			t.Errorf("the service-ca drift detail does not name %q: %s", want, sca)
		}
	}
	mco := layerDetail("the machine-config layer deploys")
	for _, want := range []string{
		"sha256:" + abbrev(strings.Repeat("d", 64)),
		"the tracked payload's machine-config-operator component (image sha256:" + abbrev(fixtureMCODigest) + ")",
	} {
		if !strings.Contains(mco, want) {
			t.Errorf("the machine-config drift detail does not name %q: %s", want, mco)
		}
	}
}

// A partially-bound deployment reports only the unbound layer: one
// detail, naming the mismatched layer, never the matching one.
func TestCheckDeployedPayloadBindingNamesOnlyTheUnboundLayer(t *testing.T) {
	fixture := newOKDFixture(t, trackedPayloadLayer())
	tr := &fakeTransport{queues: fixture.queues()}
	c := bindingTestClient(tr)
	res, err := checkDeployedPayloadBindingAgainst(context.Background(), c, payload.TrackedChannel, payload.TrackedVersion, fixture.payloadRef(),
		fixtureDeployedPin(fixtureServiceCADigest), fixtureDeployedPin(strings.Repeat("d", 64)))
	if err != nil {
		t.Fatalf("checkDeployedPayloadBindingAgainst: %v", err)
	}
	if res.state != stateDrifted || len(res.details) != 1 {
		t.Fatalf("state %v, details %+v, want drifted with one detail", res.state, res.details)
	}
	if !strings.Contains(res.details[0].text, "the machine-config layer deploys") {
		t.Errorf("the drift detail does not name the unbound machine-config layer: %s", res.details[0].text)
	}
	if strings.Contains(res.details[0].text, "the service-ca layer deploys") {
		t.Errorf("the drift detail names the bound service-ca layer: %s", res.details[0].text)
	}
}

// TestCheckDeployedPayloadBindingUnknownShapes pins the ambiguity
// discipline: a tracked version absent from the graph, one version
// string carrying two payloads, and a payload missing a component
// are all unknown results naming the broken invariant — never a
// guess, never drift.
func TestCheckDeployedPayloadBindingUnknownShapes(t *testing.T) {
	fixture := newOKDFixture(t, trackedPayloadLayer())
	missingComponent := layerWithTags(
		operatorComponentTag("service-ca-operator", trackedPayloadSourceLocations[0], fixtureServiceCACommit, fixtureServiceCADigest),
		operatorComponentTag("kube-rbac-proxy", trackedPayloadSourceLocations[2], fixtureKRPCommit, fixtureKRPDigest),
	)
	absentVersion := fixture
	absentVersion.graphBody = remapFixtureGraph(t, fixture.graphBody, func(graph map[string]any) {
		for _, n := range graph["nodes"].([]any) {
			node, ok := n.(map[string]any)
			if !ok {
				t.Fatal("the fixture graph carries a non-object node")
			}
			if node["version"] == payload.TrackedVersion {
				node["version"] = payload.TrackedVersion + "-renamed"
			}
		}
	})
	duplicatedNode := fixture
	duplicatedNode.graphBody = remapFixtureGraph(t, fixture.graphBody, func(graph map[string]any) {
		graph["nodes"] = append(graph["nodes"].([]any), map[string]any{
			"version": payload.TrackedVersion,
			"payload": okdPayloadRefPrefix + "sha256:" + strings.Repeat("e", 64),
		})
	})
	cases := []struct {
		name   string
		queues map[string][]fakeResponse
		// trackedPayload is the recorded-identity argument the walk
		// cross-checks the graph's node against; each case carries
		// the identity its graph is consistent with.
		trackedPayload string
		reason         string
	}{
		{
			name:           "the tracked version is absent from the graph",
			queues:         absentVersion.queues(),
			trackedPayload: fixture.payloadRef(),
			reason:         "carries no node for version " + payload.TrackedVersion,
		},
		{
			name:           "one version string carries two payloads",
			queues:         duplicatedNode.queues(),
			trackedPayload: fixture.payloadRef(),
			reason:         "the release is ambiguous",
		},
		{
			name:           "a bound component is missing",
			queues:         newOKDFixture(t, missingComponent).queues(),
			trackedPayload: okdPayloadRefPrefix + "sha256:" + newOKDFixture(t, missingComponent).payloadDigest,
			reason:         "carries no component built from " + trackedPayloadSourceLocations[1],
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &fakeTransport{queues: tc.queues}
			c := bindingTestClient(tr)
			res, err := checkDeployedPayloadBindingAgainst(context.Background(), c, payload.TrackedChannel, payload.TrackedVersion, tc.trackedPayload,
				fixtureDeployedPin(fixtureServiceCADigest), fixtureDeployedPin(fixtureMCODigest))
			if err != nil {
				t.Fatalf("an unexpected shape failed the run: %v", err)
			}
			if res.state != stateUnknown {
				t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
			}
			if !strings.Contains(res.reason, tc.reason) {
				t.Errorf("the unknown reason %q does not name %q", res.reason, tc.reason)
			}
		})
	}
}

// TestCheckDeployedPayloadBindingRefusesAnUnrecordedPayload pins the
// recorded-identity cross-check: the graph's node for the tracked
// version carrying any payload other than the recorded identity is
// an unknown result, never a comparison — binding-current must
// provably mean bound to the RECORDED payload, so a stream that
// re-points the node (or a recording that moved without the re-pin)
// refuses rather than guesses.
func TestCheckDeployedPayloadBindingRefusesAnUnrecordedPayload(t *testing.T) {
	fixture := newOKDFixture(t, trackedPayloadLayer())
	repointed := fixture
	repointed.graphBody = remapFixtureGraph(t, fixture.graphBody, func(graph map[string]any) {
		for _, n := range graph["nodes"].([]any) {
			node, ok := n.(map[string]any)
			if !ok {
				t.Fatal("the fixture graph carries a non-object node")
			}
			if node["version"] == payload.TrackedVersion {
				node["payload"] = okdPayloadRefPrefix + "sha256:" + strings.Repeat("e", 64)
			}
		}
	})
	tr := &fakeTransport{queues: repointed.queues()}
	c := bindingTestClient(tr)
	res, err := checkDeployedPayloadBindingAgainst(context.Background(), c, payload.TrackedChannel, payload.TrackedVersion, fixture.payloadRef(),
		fixtureDeployedPin(fixtureServiceCADigest), fixtureDeployedPin(fixtureMCODigest))
	if err != nil {
		t.Fatalf("checkDeployedPayloadBindingAgainst: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown; details %+v", res.state, res.details)
	}
	for _, want := range []string{
		"not the recorded",
		"refusing to compare a deployed pin against an unverified payload",
	} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the unknown reason %q does not name %q", res.reason, want)
		}
	}
	if tr.requestCount() != 1 {
		t.Errorf("the check made %d requests, want 1 (the graph; the walk stops at the cross-check)", tr.requestCount())
	}
}

// TestCheckDeployedPayloadBindingRefusesBrokenConstants pins the
// structural failures: a tracked channel that is not a stable-<minor>
// name, a tracked version outside the OKD stable grammar, or a
// deployed pin without a well-formed sha256 digest fails the run
// before any request is issued — the binding never compares against
// a shape it cannot parse, and never touches the network first.
func TestCheckDeployedPayloadBindingRefusesBrokenConstants(t *testing.T) {
	empty := bindingTestClient(&fakeTransport{})
	if _, err := checkDeployedPayloadBindingAgainst(context.Background(), empty, "fast-5.0", payload.TrackedVersion, okdPayloadRefPrefix+"sha256:"+strings.Repeat("a", 64),
		fixtureDeployedPin(fixtureServiceCADigest), fixtureDeployedPin(fixtureMCODigest)); err == nil || !strings.Contains(err.Error(), "stable channels only") {
		t.Fatalf("a non-stable tracked channel returned %v, want the channel-discipline refusal", err)
	}
	if _, err := checkDeployedPayloadBindingAgainst(context.Background(), empty, payload.TrackedChannel, "5.0.4", okdPayloadRefPrefix+"sha256:"+strings.Repeat("a", 64),
		fixtureDeployedPin(fixtureServiceCADigest), fixtureDeployedPin(fixtureMCODigest)); err == nil || !strings.Contains(err.Error(), "not a stable OKD release version") {
		t.Fatalf("a plain OCP tracked version returned %v, want the OKD-grammar refusal", err)
	}
	if _, err := checkDeployedPayloadBindingAgainst(context.Background(), empty, payload.TrackedChannel, payload.TrackedVersion, okdPayloadRefPrefix+"sha256:"+strings.Repeat("a", 64),
		"quay.io/openshift/origin-service-ca-operator:5.2", fixtureDeployedPin(fixtureMCODigest)); err == nil || !strings.Contains(err.Error(), "the service-ca layer's OperatorImage") {
		t.Fatalf("a floating deployed pin returned %v, want the malformed-pin refusal naming the layer", err)
	}
}

// fixtureDeployedPin renders one deployed operator pin over a bare
// digest — the shape the layers' OperatorImage constants carry.
func fixtureDeployedPin(digest string) string {
	return "quay.io/fixture/operator@sha256:" + digest
}

// remapFixtureGraph re-renders one graph body after a JSON-level
// mutation, so the unknown-shape cases start from the same
// recorded-graph fixture as the current path.
func remapFixtureGraph(t *testing.T, body []byte, fn func(graph map[string]any)) []byte {
	t.Helper()
	var graph map[string]any
	if err := json.Unmarshal(body, &graph); err != nil {
		t.Fatalf("the fixture graph does not parse: %v", err)
	}
	fn(graph)
	out, err := json.Marshal(graph)
	if err != nil {
		t.Fatalf("re-rendering the fixture graph: %v", err)
	}
	return out
}
