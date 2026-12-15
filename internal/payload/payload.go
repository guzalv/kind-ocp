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
// The tracked payload and Version are one identity since the coupled
// re-pin (docs/PLAN.md §17): the layers deploy the OKD stable
// stream's newest release — 5.0.0-okd-scos.10, branch (d) of the
// 2026-12-15 decision — so the emulated release Version names is the
// tracked payload's own version string, the string the deployed SCOS
// operators carry and their version-matched surfaces compare by
// equality. check-pins' binding entry proves the three agree live:
// the deployed operator images are the tracked payload's components.
package payload

import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

// FeatureGateName is the config.openshift.io singleton the entry is
// written into — the object every version-matched operator reads.
const FeatureGateName = "cluster"

// Version is the release every layer that writes the FeatureGate
// entry is pinned from — 5.0.0-okd-scos.10, the OKD stable stream's
// release the service-ca and machine-config layers deploy (the
// tracked payload's own version string; the operators compare by
// string equality, never by parsing). It is the key the entry lives
// under and the version the layers' own version-matched surfaces
// carry (the service-ca layer's ClusterVersion status, the
// machine-config layer's --payload-version render): one constant, so
// a release bump moves them together. It moves only with a coupled
// layer re-pin onto a newer tracked payload, never ahead of it: the
// version-keyed surfaces must match the operators the layers
// actually deploy.
const Version = "5.0.0-okd-scos.10"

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
// lookup with. It equals Version since the coupled re-pin: the
// deployed SCOS operators carry this exact string, and their
// version-matched surfaces (the MCO's images.json and os-image
// ConfigMap, the service-ca FeatureGate entry) compare by string
// equality. A bump moves both together — never one ahead of the
// other.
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
// set — every gate either deployed operator in the profile queries —
// at its Default-feature-set state. The registration is load-bearing,
// not documentation: library-go's featureGate.Enabled panics on a
// name the entry does not carry, and an entry missing one would
// crash the operator at its first query instead of defaulting it.
// Each layer's test pins the gates its own pinned operator queries
// against this one entry.
//
// The set is the union re-derived at the deployed commits from the
// re-pin (docs/PLAN.md §17): the machine-config operator at
// aa5d2b3b… queries ten gates (every Enabled(features.…) call in its
// pkg/ and cmd/), the service-ca operator at ed872ba1… two
// (ShortCertRotation, ConfigurablePKI — the 5.2 line's
// TLSGroupPreferences observer does not exist at this commit), one
// overlap. Eleven gates, each at the Default-feature-set state its
// vendored openshift/api declares.
//
// One disabled gate deviates from a real 5.0 SelfManaged cluster and
// is recorded in docs/PLAN.md §17: OSStreams (Default-enabled
// upstream; disabled here because its only readers are the
// operator's osimagestream informers, which this very registration
// gates off, no consumer of this repo takes the OS-stream path, and
// the openshift-api-crds layer accordingly installs no
// osimagestreams CRD for them to list). The entry is keyed by
// Version and is the only entry.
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
					gate("BootImageSkewEnforcement"),
					gate("CRIOCredentialProviderConfig"),
					gate("IrreconcilableMachineConfig"),
					gate("ManagedBootImagesCPMS"),
					gate("NoRegistryClusterInstall"),
					gate("SigstoreImageVerification"),
				},
				"disabled": []any{
					gate("ConfigurablePKI"),
					gate("ImageModeStatusReporting"),
					gate("OSStreams"),
					gate("ShortCertRotation"),
				},
			}},
		},
	}}
}
