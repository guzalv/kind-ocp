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
// a release bump moves them together.
const Version = "5.2.0"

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
