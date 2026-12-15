// Package payload holds the one origin-release fact every layer
// pinned to the same release shares: the release's version, and the
// FeatureGate status entry written under it. On a real cluster the
// CVO writes both, once per payload; the CVO-less layers must write
// the entry themselves, and a server-side apply of the
// status.featureGates list is all-or-nothing — the last writer takes
// the whole list — so every layer pinned to the same release must
// write the identical entry or whichever applies last crashes the
// other's operator on its next gate query (observed live before the
// entry became shared: the service-ca operator exit 1, "graceful
// termination failed, controllers terminated prematurely", after the
// machine-config layer's 14-gate entry replaced its 3-gate entry).
// One builder, one version constant, one gate table: the layers apply
// the entry under their own field managers and cannot drift apart.
//
// The tracked payload below is a different fact from Version: the
// tracked payload is the released OKD/SCOS payload the operator
// layers' provenance derives from (the source the re-pin reads its
// component commits and digests from), while Version is the emulated
// release the layers still deploy. They disagree today by design: the
// layers pin origin CI builds of the unreleased 5.2 stream, and the
// tracked payload is the OKD stable stream's newest release —
// 5.0.0-okd-scos.10, branch (d) of the 2026-12-15 decision
// (docs/PLAN.md §17) — whose scos-content components the layers
// re-pin onto in one coupled increment, moving Version to the
// tracked version with them.
package payload

import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

// FeatureGateName is the config.openshift.io singleton the entry is
// written into — the object every version-matched operator reads.
const FeatureGateName = "cluster"

// Version is the origin release every layer that writes the
// FeatureGate entry is pinned from — today 5.2.0, the release both
// the service-ca and machine-config layers pin. It is the key the
// entry lives under and the version the layers' own version-matched
// surfaces carry (the service-ca layer's ClusterVersion status, the
// machine-config layer's --payload-version render): one constant, so
// a release bump moves them together. It moves only with the coupled
// layer re-pin onto the tracked payload, never ahead of it: the
// version-keyed surfaces must match the operators the layers
// actually deploy.
const Version = "5.2.0"

// TrackedChannel is the Cincinnati stable-<minor> channel whose
// newest payload is the provenance source: the channel the
// payload-provenance check resolves (tools/check-pins), and the
// channel a bump's newer-payload detector watches. Both Cincinnati
// endpoints carry this name — api.openshift.com for the OCP stream
// the openshift/api CRD check consults, updates.okd.io for the OKD
// stream the tracked payload lives on. When a bump moves the layers
// to a newer release cycle, move this constant with them; the
// check-pins report names the channel it consulted, so a stale
// constant is visible in every run.
const TrackedChannel = "stable-5.0"

// TrackedVersion is the version of the tracked payload — the OKD
// stable stream's release name the provenance check reports, selects
// out of the channel graph, and keys the deployed-pin binding's node
// lookup with. The coupled re-pin moves the layers' emulated release
// (Version) onto this exact string: the deployed SCOS operators carry
// it, and their version-matched surfaces (the MCO's images.json and
// os-image ConfigMap, the service-ca FeatureGate entry) compare by
// string equality.
const TrackedVersion = "5.0.0-okd-scos.10"

// TrackedPayload is the digest-pinned OKD release payload the
// provenance check compares the channel's newest payload against: a
// released scos-release image, immutable by digest, whose
// imageReferences map every component to its public source commit and
// its built image digest. Verified live 2026-12-15: it maps
// service-ca-operator ed872ba1 to quay.io/okd/scos-content@
// sha256:e830d67b…, machine-config-operator aa5d2b3b to
// sha256:8726f93d…, and kube-rbac-proxy 14b6905a to
// sha256:31494a07… — the same source commits as the OCP 5.0.4
// payload, on images that serve anonymous pulls (the property the
// OCP payload's ocp-v5.0-art-dev components lack, and the reason
// branch (d) exists; docs/PLAN.md §17).
const TrackedPayload = "quay.io/okd/scos-release@sha256:5832475ad52f70942c95a0cca021b9d86847fd9a6c95f3aa75a47bee7ae50aaf"

// FeatureGate builds the FeatureGate singleton's main-resource
// apply: the Default feature set (""), what a real cluster carries
// unless an admin opts into a preview set. Every layer that writes
// the status entry applies the same object; server-side apply under
// several managers converges the same fields.
func FeatureGate() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "FeatureGate",
		"metadata":   map[string]any{"name": FeatureGateName},
		"spec":       map[string]any{"featureSet": ""},
	}}
}

// FeatureGateStatus builds the FeatureGate status-only apply: one
// featureGates entry for Version registering the payload-wide gate
// set — every gate any 5.2.0 operator in the profile queries — at
// its Default-feature-set state. The registration is load-bearing,
// not documentation: library-go's featureGate.Enabled panics on a
// name the entry does not carry, and an entry missing one would
// crash the operator at its first query instead of defaulting it.
// Each layer's test pins the gates its own pinned operator queries
// against this one entry.
//
// Two of the eleven disabled gates deviate from a real 5.2
// SelfManaged cluster and are recorded in docs/PLAN.md §15: OSStreams
// (Default-enabled upstream; disabled here because its only readers
// are the operator's osimagestreams informers, which stay gated off,
// no consumer of this repo takes the OS-stream path, and the
// openshift-api-crds layer accordingly installs no osimagestreams
// CRD for them to list) and
// UnifiedClusterManagedDNSAndLB (enabled upstream through the
// SelfManaged cluster profile; its only effect gates SNO CoreDNS
// rendering, which platform-None and HighlyAvailable never take).
// The entry is keyed by Version and is the only entry.
func FeatureGateStatus() *unstructured.Unstructured {
	gate := func(name string) map[string]any { return map[string]any{"name": name} }
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "config.openshift.io/v1",
		"kind":       "FeatureGate",
		"metadata":   map[string]any{"name": FeatureGateName},
		"status": map[string]any{
			"featureGates": []any{map[string]any{
				"version": Version,
				"enabled": []any{
					gate("AdditionalStorageConfig"),
					gate("CRIOCredentialProviderConfig"),
					gate("IrreconcilableMachineConfig"),
					gate("ManagedBootImagesCPMS"),
				},
				"disabled": []any{
					gate("BGPBasedVIPManagement"),
					gate("ClusterAPIMachineManagement"),
					gate("ConfigurablePKI"),
					gate("GomaxprocsInjection"),
					gate("ImageModeStatusReporting"),
					gate("MachineAPIMigration"),
					gate("ManagedBootImagesAWSCAPI"),
					gate("OSStreams"),
					gate("ShortCertRotation"),
					gate("TLSGroupPreferences"),
					gate("UnifiedClusterManagedDNSAndLB"),
				},
			}},
		},
	}}
}
