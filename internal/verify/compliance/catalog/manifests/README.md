# The proof's Compliance Operator catalog

These manifests are the catalog the CO fitness proof installs from.
They are not hand-authored and must not be edited by hand: they are
the `/manifests` content of a digest-pinned upstream bundle image,
with every image reference rewritten to an immutable digest, generated
by `make pin-compliance-catalog` (`tools/pin-compliance-catalog`).

The upstream catalog resolves its bundle through a floating `:latest`
tag and its CSV pins no images. OLM here resolves against exactly
these bytes: the proof embeds them in a file-based catalog served on
the pinned catalog image's `opm`; only CSV-named workload images are
pulled, each by digest.

Regeneration is platform-independent (manifests byte-identical across
`linux/amd64` and `linux/arm64`). The pin tool verifies every digest
itself, fetches through a pinned crane in an isolated credential
environment, and refuses to write on any mismatch — see
`tools/pin-compliance-catalog`.

Current pins (recorded in `internal/verify/compliance/pins.go`,
except the catalog server image in
`internal/verify/compliance/compliance.go`; the pin tool verifies
each before writing anything):

| What | Reference |
|---|---|
| Bundle (manifest source) | `ghcr.io/complianceascode/compliance-operator-bundle@sha256:7dcfa003c4a47886a24e46234fd4c4598100de769e61e6d949cbff3af230e78d` |
| Operator | `quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-dev@sha256:28fe3dde52e0bb827a68ea64630200fa54dc6d4113df776d1703c84465be6d1d` |
| OpenSCAP scanner | `quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-openscap-dev@sha256:3392d8001a4c100b888cb381bbc92442f5e0e44f1939273e92e9ba0d6f7db1e3` |
| Profile content | `quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-content-dev@sha256:0f284805ded014b7ad84b2774dce9ac823983787b95f22a159d8308aa2c33f52` |
| Must-gather (annotation only) | `quay.io/redhat-user-workloads/ocp-isc-tenant/compliance-operator-must-gather-dev@sha256:32ee7fd9c5aeaba83d4bd81f51806bb6a9779cc30f1c0bfd384898d495f9db90` |
| Catalog server (`opm` binary) | `ghcr.io/complianceascode/compliance-operator-catalog@sha256:b5ad7b09f3fa12d99821b7768d6af54eba02e9328feb71c5aee7624401d5a3e8` (in `internal/verify/compliance/compliance.go`) |

To bump the Compliance Operator: resolve the new bundle digest and the
digests the CSV's floating references point at, edit the pins in
`internal/verify/compliance/pins.go`, run `make pin-compliance-catalog`, commit the regenerated
manifests together with the pin change, and re-run the live proof (the
tagged integration test) on both default clusters.
