package serviceca

// The precondition objects' shapes, pinned: the FeatureGate status
// entry the operator's startup blocks on must register exactly the
// gates the pinned commit's code queries — library-go's
// featureGate.Enabled panics on an unregistered name, so a gate
// missing here crashes the operator at its first sync instead of
// defaulting it — and the ClusterVersion status must pair the same
// version with the pinned image.

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/guzalv/kind-ocp/internal/payload"
)

// The gates the pinned commit queries, each disabled — its
// Default-featureSet state. ShortCertRotation and ConfigurablePKI
// are queried by the starter (pkg/operator/starter.go at the pinned
// commit); TLSGroupPreferences by the config observer the 5.2 line
// added (pkg/operator/configobservation), which is why it joined this
//
//	list with the 65de774e repin.
var queriedGates = []string{"ShortCertRotation", "ConfigurablePKI", "TLSGroupPreferences"}

// TestFeatureGateStatusRegistersEveryQueriedGate pins this layer's
// half of the payload-wide contract: every gate the pinned commit
// queries is registered in the one shared entry (internal/payload's
// builder — the machine-config layer's test pins its own operator's
// fourteen gates against the same entry).
func TestFeatureGateStatusRegistersEveryQueriedGate(t *testing.T) {
	obj := payload.FeatureGateStatus()
	entries, found, err := unstructured.NestedSlice(obj.Object, "status", "featureGates")
	if err != nil || !found || len(entries) != 1 {
		t.Fatalf("the FeatureGate status carries %d featureGates entries, want exactly 1 (err %v)", len(entries), err)
	}
	entry, ok := entries[0].(map[string]any)
	if !ok {
		t.Fatal("the featureGates entry is not an object")
	}
	version, _, _ := unstructured.NestedString(entry, "version")
	if version != PayloadVersion {
		t.Errorf("the entry's version = %q, want the payload version %q — the accessor matches on this pair", version, PayloadVersion)
	}
	seen := map[string]int{}
	for _, list := range []string{"enabled", "disabled"} {
		items, _, _ := unstructured.NestedSlice(entry, list)
		for _, e := range items {
			name, _, _ := unstructured.NestedString(e.(map[string]any), "name")
			seen[name]++
		}
	}
	for _, gate := range queriedGates {
		if seen[gate] != 1 {
			t.Errorf("the entry registers %s %d times, want exactly once — the pinned commit's operator queries it, and library-go's Enabled panics on an unregistered name", gate, seen[gate])
		}
	}
	// The entry is the payload-wide union, not this operator's three
	// gates alone: the machine-config layer's operator queries
	// fourteen more (two of them overlapping this operator's three),
	// both layers write the same union, and the machine-config
	// layer's test pins the two entries equal.
	if total := len(seen); total != 15 {
		t.Errorf("the entry registers %d gates, want the payload-wide 15 (this operator's three, two overlapping, plus the machine-config layer's fourteen)", total)
	}
}

func TestClusterVersionStatusPairsTheVersionWithThePinnedImage(t *testing.T) {
	obj := clusterVersionStatus(7)
	version, _, _ := unstructured.NestedString(obj.Object, "status", "desired", "version")
	if version != PayloadVersion {
		t.Errorf("the desired version = %q, want %q — the FeatureGate entry matches on it", version, PayloadVersion)
	}
	image, _, _ := unstructured.NestedString(obj.Object, "status", "desired", "image")
	if image != OperatorImage {
		t.Errorf("the desired image = %q, want the pinned %q", image, OperatorImage)
	}
	hash, _, _ := unstructured.NestedString(obj.Object, "status", "versionHash")
	if hash != OperatorImage {
		t.Errorf("the versionHash = %q, want the pinned image — the payload fingerprint this substrate can honestly state", hash)
	}
	updates, _, _ := unstructured.NestedSlice(obj.Object, "status", "availableUpdates")
	if len(updates) != 0 {
		t.Errorf("availableUpdates = %v, want the empty list the CRD requires once a status exists", updates)
	}
	generation, _, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	if generation != 7 {
		t.Errorf("observedGeneration = %d, want the passed-through 7", generation)
	}
}
