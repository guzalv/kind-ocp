package serviceca

// The precondition objects' shapes, pinned: the FeatureGate status
// entry the operator's startup blocks on must register exactly the
// gates the pinned commit's code queries — library-go's
// featureGate.Enabled panics on an unregistered name, so a gate
// missing here crashes the operator at its first sync instead of
// defaulting it — and the ClusterVersion status must pair the same
// version with the effective image.

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/internal/payload"
)

// The gates the pinned commit queries, each at its Default-featureSet
// state — disabled for both. ShortCertRotation and ConfigurablePKI
// are queried by the starter (pkg/operator/starter.go at the pinned
// commit); the 5.2 line's TLSGroupPreferences config observer does
// not exist at this commit, so it left the list with the re-pin.
var queriedGates = []string{"ShortCertRotation", "ConfigurablePKI"}

// TestFeatureGateStatusRegistersEveryQueriedGate pins this layer's
// half of the payload-wide contract: every gate the pinned commit
// queries is registered in the one shared entry (internal/payload's
// builder — the machine-config layer's test pins its own operator's
// ten gates against the same entry).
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
	// The entry is the payload-wide union, not this operator's two
	// gates alone: the machine-config layer's operator queries nine
	// more (one overlapping this operator's two), and both layers
	// write the one shared entry (internal/payload).
	if total := len(seen); total != 11 {
		t.Errorf("the entry registers %d gates, want the payload-wide 11 (this operator's two, one overlapping, plus the machine-config layer's ten)", total)
	}
}

func TestClusterVersionStatusPairsTheVersionWithTheImage(t *testing.T) {
	obj := clusterVersionStatus(7, OperatorImage)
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

	// An override reaches the same two surfaces: the effective image is
	// the one true statement of what this cluster's "payload" is.
	override := "quay.io/example/sco@sha256:" + strings.Repeat("ab", 32)
	obj = clusterVersionStatus(3, override)
	if image, _, _ := unstructured.NestedString(obj.Object, "status", "desired", "image"); image != override {
		t.Errorf("the desired image = %q, want the override %q", image, override)
	}
	if hash, _, _ := unstructured.NestedString(obj.Object, "status", "versionHash"); hash != override {
		t.Errorf("the versionHash = %q, want the override %q", hash, override)
	}
}

// TestOperatorOverrideNote pins the note the failed waits carry under
// an operator override: it names the key and the override reference,
// and stays empty under default settings so the default path's errors
// are byte-identical.
func TestOperatorOverrideNote(t *testing.T) {
	if note := defaultSettings().operatorOverrideNote(); note != "" {
		t.Errorf("default settings note = %q, want empty", note)
	}
	s := defaultSettings()
	s.Images.Operator = "quay.io/example/sco@sha256:" + strings.Repeat("ab", 32)
	note := s.operatorOverrideNote()
	for _, want := range []string{"images.operator", s.Images.Operator} {
		if !strings.Contains(note, want) {
			t.Errorf("override note = %q, want it to name %q", note, want)
		}
	}
}
