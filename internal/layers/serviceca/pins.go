package serviceca

import "github.com/guzalv/kind-ocp/internal/payload"

// The upstream provenance of the layer's managed content. The operator
// is the real origin service-ca-operator at a full 40-hex commit (the
// release-5.2 branch, the branch of the quay tag the image was read
// from), and its image is that tag's linux/amd64 platform-manifest
// digest — the digest containerd will actually pull — with the tag's
// manifest-list digest recorded beside it for provenance, re-probed
// the day the pin was taken. The two pins are not cryptographically
// bound, but the image's own build labels name the commit the
// manifests are pinned at (vcs-ref 2d72dc1b…, the same OperatorCommit
// below) — a pairing the pre-5.2 "same-era tag" convention could not
// make. To bump either, edit it here, re-fetch the sources at the new
// commit, re-render the operator asset, scan the new image's
// executable (docs/maintenance.md's service-ca procedure), and review
// the resulting diff like any vendored content.
const (
	// OperatorRepo is the repository behind the rendered manifests:
	// openshift's own service-ca-operator (renamed from
	// cluster-service-ca-operator).
	OperatorRepo = "github.com/openshift/service-ca-operator"

	// OperatorBranch is the release branch the pin tracks — the branch
	// the daily staleness check compares the pinned commit against
	// (the job moved weekly→daily after the same-tag digest GCs of
	// 2026-12).
	OperatorBranch = "release-5.2"

	// OperatorCommit pins OperatorRepo: release-5.2, probed
	// 2026-12-10. Every source under manifests/sources is this
	// commit's bytes, and every digest in SourceDigests was computed
	// from them. The pinned image's build labels carry the same
	// commit as their vcs-ref.
	OperatorCommit = "b7704309af8f904a85e43a0f68bf480f539f1bb3"

	// OperatorImage is the digest-pinned image both the operator and
	// its operand run: the operand is the same image's `controller`
	// subcommand (the CONTROLLER_IMAGE env the operator's render
	// substitutes), so one digest pins both. Re-probed 2026-12-10.
	// The 2026-12-08 digest was restored to the same tag and
	// garbage-collected — the fifth same-tag GC on the origin CI
	// tags in one week (2026-12-06 and both 2026-12-10 machine-
	// config pins, then this one) — and the tag is not
	// commit-mapped, so the daily same-tag check is the early
	// signal: on 2026-12-10 it flagged the drift hours before the
	// old digest stopped resolving, and the repin resumed from
	// recorded findings. The digest is the linux/amd64 PLATFORM MANIFEST digest inside
	// the 5.2 tag's manifest list — not the list digest recorded in
	// OperatorImageListDigest — because the image is amd64-only and
	// containerd refuses to pull a manifest-list digest whose
	// platforms do not include the node's ("no match for platform in
	// manifest", observed live on the arm64 kind node, 2026-12-04).
	// A single-manifest digest pulls on any node: natively on amd64
	// (CI), under binfmt emulation on arm64 (the dev machine), where
	// the rollout waits must show the pods Ready or fail naming.
	//
	// The image contains go1.26.10 (Red Hat 1.26.10-1.el9_8) — the
	// GO-2026-6090 TLS fix this pin exists for (fixed on this branch
	// in go1.26.6; the previous 4.22-era image carried go1.25.9) —
	// and x/net v0.63.0 (CVE-2026-33814 fixed in v0.53.0). The full
	// scan of the executable is recorded in PLAN §14's security-round
	// record; every repin re-scans it (docs/maintenance.md).
	OperatorImage = "quay.io/openshift/origin-service-ca-operator@sha256:af43e397147b6800011cb765d52d6713926a25f7bb31178ce383eec19d843e76"

	// OperatorImageTag is the quay.io tag the pinned digests were read
	// from — the tag the daily same-tag digest check re-reads.
	OperatorImageTag = "5.2"

	// OperatorImageListDigest is the 5.2 tag's manifest-list digest,
	// recorded for provenance: the list whose only platform manifest
	// is the one OperatorImage pins (both the 5.2 and 5.2.0 tags
	// serve it, re-probed 2026-12-10). Not the digest to deploy —
	// see OperatorImage.
	OperatorImageListDigest = "sha256:f51d584ab728a812c4c7c56d62125785147fc4d26b6b2efb3fd03f6952485de8"

	// UpstreamFloatingImage is the image reference the pinned
	// commit's Deployment carries in both places it appears — the
	// container image and the CONTROLLER_IMAGE env. The render pins
	// exactly these two occurrences to OperatorImage and refuses any
	// other count, so an upstream change to the ref's shape fails
	// the build instead of silently floating.
	UpstreamFloatingImage = "quay.io/openshift/origin-service-ca-operator:v4.0"

	// PayloadVersion is the version the layer's ClusterVersion status
	// and FeatureGate status entry carry. The operator's startup
	// blocks on library-go's FeatureGateAccess until a FeatureGate/
	// cluster status entry matches the version the ClusterVersion
	// status reports — both are written under this one constant so
	// they cannot drift apart. One source with the machine-config
	// layer's pin — internal/payload's Version — because both layers
	// write the same version-keyed FeatureGate entry. 5.2.0 pairs
	// with the pinned release-5.2 commit.
	PayloadVersion = payload.Version

	// ServiceCASCRDName is the servicecas CRD the operator's
	// pre-required ServiceCA CR needs. The openshift-api-crds layer
	// owns the CRD (its CRDSources table, digest-pinned against the
	// same openshift/api commit go.mod pins); the layer's preflight
	// reads it by this name and refuses to run before it is
	// Established, so a missing platform layer fails in seconds with
	// the reason, not at the asset apply.
	ServiceCASCRDName = "servicecas.operator.openshift.io"
)

// SourceDigests is the SHA-256 of every committed source manifest,
// keyed by its file name under manifests/sources. The render test
// pins the committed bytes against this table — a hand-edit or a
// bad re-fetch fails the build, not a create run — and the weekly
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
