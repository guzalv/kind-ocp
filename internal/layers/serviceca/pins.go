package serviceca

import "github.com/stackrox/kind-ocp/internal/payload"

// The upstream provenance of the layer's managed content. The
// operator is the real openshift service-ca-operator at a full
// 40-hex commit, and its image is the OKD/SCOS payload's
// service-ca-operator component digest: both derive from the tracked
// release payload's image-references (docs/PLAN.md §17 branch (d)),
// and the pairing is bound by the check-pins deployed-image binding
// entry. Released payload digests are immutable by construction, so
// the same-tag garbage-collection hazard of the origin CI era cannot
// recur; the digest-existence gate still watches resolvability daily.
// To bump, follow the newer-payload detector's drift report: re-derive
// the commit and digest from the new payload's image-references,
// re-fetch the sources, re-render the asset, re-scan the new image's
// executable (docs/maintenance.md), and review the diff like any
// vendored content.
const (
	// OperatorRepo is the repository behind the rendered manifests:
	// openshift's own service-ca-operator (renamed from
	// cluster-service-ca-operator).
	OperatorRepo = "github.com/openshift/service-ca-operator"

	// OperatorCommit pins OperatorRepo at the OKD payload's
	// service-ca-operator component commit. Every source under
	// manifests/sources is this commit's bytes, and every digest in
	// SourceDigests was computed from them.
	OperatorCommit = "ed872ba14b615ca5726ae90e987268877a0b0b20"

	// OperatorImage is the digest-pinned image both the operator and
	// its operand run: the operand is the same image's `controller`
	// subcommand, so one digest pins both. It is the tracked payload's
	// service-ca-operator component — a single-arch linux/amd64
	// manifest in quay.io/okd/scos-content, anonymously pullable
	// (verified 2026-12-15; the OCP payload's own components deny
	// anonymous reads, which is why branch (d) exists). A
	// single-manifest digest pulls on any node: natively on amd64,
	// under binfmt emulation on arm64. The executable's toolchain and
	// module findings are recorded in PLAN §17's re-pin record; every
	// repin re-scans it.
	OperatorImage = "quay.io/okd/scos-content@sha256:e830d67b8e4aaf7192384552afda182f0d427ff124aa956903929146edb2e0e8"

	// UpstreamFloatingImage is the image reference the pinned commit's
	// Deployment carries in both places it appears — the container
	// image and the CONTROLLER_IMAGE env. The render pins exactly
	// these two occurrences and refuses any other count.
	UpstreamFloatingImage = "quay.io/openshift/origin-service-ca-operator:v4.0"

	// PayloadVersion is the version the layer's ClusterVersion status
	// and FeatureGate status entry carry — both written under this one
	// constant so they cannot drift apart, and the same source as the
	// machine-config layer's pin (internal/payload's Version), because
	// both layers write the same version-keyed FeatureGate entry.
	PayloadVersion = payload.Version

	// ServiceCASCRDName is the servicecas CRD the operator's
	// pre-required ServiceCA CR needs; the openshift-api-crds layer
	// owns it, and the layer's preflight refuses to run before it is
	// Established.
	ServiceCASCRDName = "servicecas.operator.openshift.io"
)

// SourceDigests is the SHA-256 of every committed source manifest,
// keyed by its file name under manifests/sources. The render test
// pins the committed bytes against this table, and the weekly
// staleness check re-reads the pinned commit's bytes against it, so
// a pin bumped without re-fetching the sources is reported, not
// silently honored. A bump of OperatorCommit re-fetches the sources
// and rewrites this table.
var SourceDigests = map[string]string{
	"0000_10_openshift_service-ca_00_namespace.yaml":                      "fde3d7949b07d7a15c102231ee0686453097305dd4985c548d87ec9090133daf",
	"0000_10_openshift_service-ca_01_networkpolicy.yaml":                  "52018d93ca77e0f1f30bbe71d8c105f85e280998f8d3e05521e67be16f3e027d",
	"0000_10_openshift_service-ca_02_networkpolicy_default-deny-all.yaml": "09ad7c6ecef2c270cbc5c95b717b57c65b0d5b1c60f7072f508eb0366769f794",
	"00_roles.yaml":     "8755ae4ffd4f97d8a3769374fc6b42c8de33f3c161955518792fb5e5bbabf8ab",
	"01_namespace.yaml": "5e89e1bfbd870aecfed5006423668cf08e04613c44463bfdd74e903371dcf056",
	"01_networkpolicy_00_service-ca-operator.yaml": "3b99f6e1be4526d5941261802c4ec536922dc183f1badded52e5cc73a2330c6a",
	"01_networkpolicy_01_default-deny-all.yaml":    "330faf42debfafd2f30f4a35cdc072945ab655617fbc9a3f8d7119bcbda095db",
	"02_service.yaml":         "6878eff9c491648fa4abd973b9681e55213ea7adde24cf3b0f7d75af265b2e65",
	"03_cm.yaml":              "c646b06a18b940dd70ba2d50a67e928c01fd5e8dd71f565245e5fb774016816d",
	"03_operator.cr.yaml":     "b9e0a732f6f927392615b2870eb281af4c0b5eeb31e011ed9cbdbb028b3f44fe",
	"04_sa.yaml":              "cef6a4bd346af96c7e6258f8d264593473b56a0d987b3ea292cba1580ecc9897",
	"05_deploy.yaml":          "e7728b58f1518ebfd55c5b050726b9615bc3aff3dde7871e1d9fd2eace872ab1",
	"07_clusteroperator.yaml": "931f5641c611c752318973b5d89f1615503031228971b6bf9b870e6f864140a6",
}
