package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/stackrox/kind-ocp/internal/layers/monitoring/monitoringpins"
)

// The monitoring layer's checkable sources, three signals over the
// layer's own pin package:
//
//   - the catalog server image: the quay.io same-tag rule, the same
//     registry-manifest machinery the Strimzi example's opm entry
//     runs. The two layers pin the same operator-registry release
//     today and carry independent constants, so each entry reads its
//     own pin and bumps alone.
//   - the Prometheus operand image: the same quay.io same-tag rule
//     over the tag the pin records. The signal is same-tag digest
//     change only: the operand version is the operator's
//     compatibility-matrix default at the pinned bundle, so a newer
//     Prometheus release is the bundle bump's signal, not this
//     entry's.
//   - the layer's crane pin: the go-containerregistry listing walk
//     verbatim (checkCraneAgainst), over the layer's own copy of the
//     pin — the three copies bump independently, so each carries its
//     own entry over the same walk.
//
// The layer's remaining pins — the operatorhub.io bundle digest, the
// CSV version, and the CSV image digests the rewrite table closes —
// move as one unit with the bundle and are recorded exclusions in the
// inventory, re-derived by make pin-monitoring-catalog. The builder
// image is a Docker Hub digest pin with no reviewed source policy,
// the scc-admission builder exclusion's shape.

// The monitoring layer's checkable sources, three signals over the
// layer's own pin package:
//
//   - the catalog server image: the quay.io same-tag rule, the same
//     registry-manifest machinery the Strimzi example's opm entry
//     runs. The two layers pin the same operator-registry release
//     today and carry independent constants, so each bumps alone;
//   - the Prometheus operand image: the same quay.io same-tag rule.
//     Same-tag digest change only: the operand version is the
//     operator's compatibility-matrix default at the pinned bundle, so
//     a newer Prometheus release is the bundle bump's signal, not this
//     entry's;
//   - the layer's crane pin: the go-containerregistry listing walk
//     verbatim (checkCraneAgainst), over the layer's own copy — the
//     three copies bump independently.
//
// The layer's remaining pins — the operatorhub.io bundle digest, the
// CSV version, and the CSV image digests the rewrite table closes —
// move as one unit with the bundle and are recorded exclusions in the
// inventory, re-derived by make pin-monitoring-catalog. The builder
// image is a Docker Hub digest pin with no reviewed source policy.

func checkMonitoringOPM(ctx context.Context, c *boundedClient) (result, error) {
	return checkStrimziOPMAgainst(ctx, c, monitoringpins.CatalogServerImage)
}

// The same-tag comparison reads both values the enforcing code holds:
// the digest-pinned image and the floating tag recorded for this check.
func checkMonitoringPrometheus(ctx context.Context, c *boundedClient) (result, error) {
	return checkPrometheusAgainst(ctx, c, monitoringpins.PrometheusImage, monitoringpins.PrometheusImageTag)
}

// checkMonitoringPrometheus with the pinned reference and its tag as
// parameters, so the tests pin the composition's structural refusals
// against broken values.
func checkPrometheusAgainst(ctx context.Context, c *boundedClient, image, tag string) (result, error) {
	name, digest, found := strings.Cut(image, "@")
	if !found {
		return result{}, fmt.Errorf("the pinned Prometheus image %q carries no @sha256 digest", image)
	}
	return checkStrimziOPMAgainst(ctx, c, name+":"+tag+"@"+digest)
}

func checkMonitoringCrane(ctx context.Context, c *boundedClient) (result, error) {
	return checkCraneAgainst(ctx, c, monitoringpins.CraneModule, monitoringpins.CraneVersion)
}
