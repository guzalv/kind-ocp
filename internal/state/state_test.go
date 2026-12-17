package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stackrox/kind-ocp/internal/fscheck"
)

func TestOpenIsLazyAndEnsureCreatesPerms(t *testing.T) {
	root := filepath.Join(t.TempDir(), "nested", "state")
	store := Open(root)
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("Open created %s; it must be lazy", root)
	}
	if _, err := store.ensureClusterDir("p-1"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("state dir perms = %o, want 0700", perm)
	}
	cluster, err := os.Stat(store.clusterDir("p-1"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := cluster.Mode().Perm(); perm != 0o700 {
		t.Errorf("cluster dir perms = %o, want 0700", perm)
	}
}

func TestRecordRoundtrip(t *testing.T) {
	store := Open(filepath.Join(t.TempDir(), "state"))
	rec := Record{
		Name:                    "kind-ocp-1",
		Context:                 "kind-kind-ocp-1",
		Profile:                 "full",
		Layers:                  []string{"olm"},
		KindNodeImage:           "kindest/node:v1.36.4@sha256:abc",
		Status:                  StatusComplete,
		CreatedAt:               time.Now().UTC().Truncate(time.Second),
		InstanceID:              "instance-42",
		ControlPlaneContainerID: "container-42",
		CreatorVersion:          "v0.4.2",
	}
	if err := store.WriteRecord(rec); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(store.recordPath(rec.Name))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("record perms = %o, want 0600", perm)
	}

	got, found, err := store.Record(rec.Name)
	if err != nil || !found {
		t.Fatalf("Record() = (%v, %v, %v), want (rec, true, nil)", got, found, err)
	}
	if got.Name != rec.Name || got.Context != rec.Context || got.Profile != rec.Profile ||
		len(got.Layers) != 1 || got.Layers[0] != "olm" || got.Status != rec.Status ||
		got.CreatedAt != rec.CreatedAt || got.InstanceID != "instance-42" ||
		got.ControlPlaneContainerID != "container-42" || got.CreatorVersion != "v0.4.2" {
		t.Errorf("round-trip mismatch: %+v", got)
	}

	_, found, err = store.Record("nope")
	if err != nil || found {
		t.Errorf("Record(nope) = (%v, %v), want (false, nil)", found, err)
	}
}

// The expected-cluster count round-trips through the sidecar beside the
// marker; a tree that never carried one reports absence, not an error —
// verify degrades to a SKIP, never a false FAIL.
func TestExpectedClustersRoundTrip(t *testing.T) {
	store := Open(filepath.Join(t.TempDir(), "state"))
	if _, err := store.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.ExpectedClusters(); err != nil || found {
		t.Fatalf("ExpectedClusters on a fresh root = (%v, %v), want (false, nil)", found, err)
	}
	if err := store.SetExpectedClusters(2); err != nil {
		t.Fatal(err)
	}
	got, found, err := store.ExpectedClusters()
	if err != nil || !found || got != 2 {
		t.Fatalf("ExpectedClusters after SetExpectedClusters(2) = (%d, %v, %v), want (2, true, nil)", got, found, err)
	}
	other := Open(filepath.Join(t.TempDir(), "gone"))
	if _, found, err := other.ExpectedClusters(); err != nil || found {
		t.Fatalf("ExpectedClusters on an absent tree = (%v, %v), want (false, nil)", found, err)
	}
}

// The count write never touches the marker: the marker is the ownership
// proof, and the sidecar it writes is private.
func TestSetExpectedClustersDoesNotTouchTheMarker(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if _, err := store.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, markerName)
	if err := os.WriteFile(path, []byte(`{"tool":"kind-ocp","futureField":"keep me"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetExpectedClusters(3); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Errorf("the marker changed across the count write:\nbefore %s\nafter  %s", before, after)
	}
	if got, found, err := store.ExpectedClusters(); err != nil || !found || got != 3 {
		t.Fatalf("ExpectedClusters after SetExpectedClusters(3) = (%d, %v, %v), want (3, true, nil)", got, found, err)
	}
	if info, err := os.Stat(filepath.Join(root, expectedName)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the expectation file mode = %v err %v, want 0600", info, err)
	}
}

// A tree whose marker does not identify kind-ocp is never written into
// or read from; the marker is left exactly as it was.
func TestSetExpectedClustersRefusesAForeignMarker(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if _, err := store.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, markerName)
	foreign := `{"tool":"other-tool"}`
	if err := os.WriteFile(path, []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.SetExpectedClusters(2); err == nil {
		t.Fatal("SetExpectedClusters on a foreign marker must fail")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != foreign {
		t.Errorf("the foreign marker was rewritten: (%q, %v)", b, err)
	}
	// The same refusal gates the read.
	if _, _, err := store.ExpectedClusters(); err == nil || !strings.Contains(err.Error(), "does not identify kind-ocp state") {
		t.Fatalf("ExpectedClusters on a foreign marker = %v, want the marker's own refusal", err)
	}
}

// A present-but-unreadable expectation is corrupt state, not an unsafe
// tree: ExpectedClusters wraps ErrCorruptCount while the marker and the
// rest of the tree still verify.
func TestExpectedClustersClassifiesCorruptCounts(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"a string", "two\n"},
		{"a fractional number", "2.5\n"},
		{"empty", ""},
		{"two integers", "2 3\n"},
		{"a number that overflows int", "99999999999999999999999999999\n"},
		{"a file longer than any count create writes", strings.Repeat("9", 100) + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "state")
			store := Open(root)
			if _, err := store.EnsureRoot(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, expectedName), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, err := store.ExpectedClusters()
			if err == nil || !errors.Is(err, ErrCorruptCount) {
				t.Fatalf("ExpectedClusters = %v, want an error wrapping ErrCorruptCount", err)
			}
			// The tree is still kind-ocp's: creating walks and removal accept it.
			if _, err := store.KubeconfigPath("c-1"); err != nil {
				t.Errorf("a corrupt count must not fail the tree's walks: %v", err)
			}
			removal, err := store.RemovableRoot()
			if err != nil {
				t.Fatalf("a corrupt count must not block removal: %v", err)
			}
			if err := removal.Remove(); err != nil {
				t.Fatalf("removal = %v", err)
			}
		})
	}
	t.Run("a wrong-typed count field inside the marker is an ignored unknown field", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state")
		store := Open(root)
		if _, err := store.EnsureRoot(); err != nil {
			t.Fatal(err)
		}
		// Ownership must not depend on a foreign count field's shape.
		marker := `{"tool":"kind-ocp","expectedClusters":"two"}`
		if err := os.WriteFile(filepath.Join(root, markerName), []byte(marker), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, found, err := store.ExpectedClusters(); err != nil || found {
			t.Fatalf("ExpectedClusters with a foreign count field in the marker = (%v, %v), want (false, nil)", found, err)
		}
		if _, err := store.KubeconfigPath("c-1"); err != nil {
			t.Errorf("an unknown marker field must not fail the tree's walks: %v", err)
		}
	})
}

// A failed count write preserves the tree exactly: the previous
// expectation stays readable, the marker is untouched, and the tree
// still verifies as removable. The forced failure (a read-only state
// root) fails the staging-file creation.
func TestSetExpectedClustersFailedWritePreservesState(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if _, err := store.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	if err := store.SetExpectedClusters(2); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(root, markerName)
	markerBefore, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	// 0500 carries no group or other bits, so the walk still accepts the
	// root; the staging file cannot be created — the first write step.
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(root, 0o700) }()
	if err := store.SetExpectedClusters(3); err == nil {
		t.Fatal("SetExpectedClusters must fail when its staging file cannot be created")
	}
	if got, found, err := store.ExpectedClusters(); err != nil || !found || got != 2 {
		t.Fatalf("the previous expectation did not survive the failed write: (%d, %v, %v), want (2, true, nil)", got, found, err)
	}
	if b, err := os.ReadFile(markerPath); err != nil || string(b) != string(markerBefore) {
		t.Errorf("the marker changed across the failed write: (%q, %v)", b, err)
	}
	// Restore writability; the tree must still verify as removable.
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	removal, err := store.RemovableRoot()
	if err != nil {
		t.Fatalf("a failed count write must not make the tree unremovable: %v", err)
	}
	if err := removal.Remove(); err != nil {
		t.Fatalf("removal = %v", err)
	}
}

// A successful update replaces the expectation file rather than
// truncating it in place: the file's identity changes and no staging
// file survives.
func TestSetExpectedClustersReplacesTheFileAtomically(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if _, err := store.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	if err := store.SetExpectedClusters(2); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(filepath.Join(root, expectedName))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetExpectedClusters(5); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(filepath.Join(root, expectedName))
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Error("the expectation file kept its identity across the update; it was truncated in place, not replaced")
	}
	if got, found, err := store.ExpectedClusters(); err != nil || !found || got != 5 {
		t.Fatalf("ExpectedClusters after SetExpectedClusters(5) = (%d, %v, %v), want (5, true, nil)", got, found, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	want := []string{expectedName, markerName}
	if !slices.Equal(names, want) {
		t.Errorf("the root holds %q after the update, want exactly %q (no staging file left behind)", names, want)
	}
}

// Overlapping updates publish one writer's complete write: each writer
// stages in its own exclusively created file, so a concurrent reader
// never observes a torn value and no staging file is left behind.
func TestSetExpectedClustersConcurrentUpdates(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if _, err := store.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	const seed = 2
	if err := store.SetExpectedClusters(seed); err != nil {
		t.Fatal(err)
	}
	const writers = 32
	written := make(map[int]bool, writers+1)
	written[seed] = true
	for i := 1; i <= writers; i++ {
		written[i] = true
	}

	// Every value the concurrent reader observes is a complete write.
	readStop := make(chan struct{})
	readErrs := make(chan error, 1)
	go func() {
		for {
			select {
			case <-readStop:
				readErrs <- nil
				return
			default:
			}
			got, found, err := store.ExpectedClusters()
			if err != nil {
				readErrs <- fmt.Errorf("a concurrent reader failed: %w", err)
				return
			}
			if found && !written[got] {
				readErrs <- fmt.Errorf("a concurrent reader observed %d, which no writer wrote", got)
				return
			}
		}
	}()

	start := make(chan struct{})
	var wg sync.WaitGroup
	writeErrs := make(chan error, writers)
	for i := 1; i <= writers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			if err := store.SetExpectedClusters(n); err != nil {
				writeErrs <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(readStop)
	if err := <-readErrs; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-writeErrs:
		t.Fatalf("a concurrent writer failed: %v", err)
	default:
	}

	b, err := os.ReadFile(filepath.Join(root, expectedName))
	if err != nil {
		t.Fatal(err)
	}
	if !singleCountPattern.Match(b) {
		t.Errorf("the published expectation is not one complete write: %q", b)
	}
	got, found, err := store.ExpectedClusters()
	if err != nil || !found || !written[got] {
		t.Fatalf("ExpectedClusters after the concurrent updates = (%d, %v, %v), want one of the written counts", got, found, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != markerName && e.Name() != expectedName {
			t.Errorf("a staging file survived the concurrent updates: %s", e.Name())
		}
	}
}

// singleCountPattern matches the complete shape one writer publishes:
// one decimal integer and one trailing newline.
var singleCountPattern = regexp.MustCompile(`^\d+\n$`)

func TestRecordsSortedAndEmpty(t *testing.T) {
	t.Run("empty store", func(t *testing.T) {
		store := Open(filepath.Join(t.TempDir(), "state"))
		recs, err := store.Records()
		if err != nil || len(recs) != 0 {
			t.Errorf("Records() on empty store = (%v, %v)", recs, err)
		}
	})

	t.Run("sorted by name", func(t *testing.T) {
		store := Open(filepath.Join(t.TempDir(), "state"))
		for _, name := range []string{"p-2", "p-10", "p-1"} {
			if err := store.WriteRecord(Record{Name: name}); err != nil {
				t.Fatal(err)
			}
		}
		recs, err := store.Records()
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"p-1", "p-10", "p-2"}
		if len(recs) != 3 || recs[0].Name != want[0] || recs[1].Name != want[1] || recs[2].Name != want[2] {
			t.Errorf("got %v, want %v", recs, want)
		}
	})
}

func TestRemoveRoot(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "state")
	store := Open(root)
	if err := store.WriteRecord(Record{Name: "p-1"}); err != nil {
		t.Fatal(err)
	}
	removal, err := store.RemovableRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = removal.Close() }()
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if removal.Root() != resolvedRoot {
		t.Errorf("RemovableRoot() = %s, want %s", removal.Root(), resolvedRoot)
	}
	if err := removal.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("state dir still exists after Remove: %v", err)
	}
	again, err := store.RemovableRoot()
	if err != nil || again.Root() != "" {
		t.Errorf("RemovableRoot() after removal = (%q, %v), want (\"\", nil)", again.Root(), err)
	}
	defer func() { _ = again.Close() }()
	if err := again.Remove(); err != nil {
		t.Errorf("Remove with no root = %v, want nil (nothing left)", err)
	}
}

// A root the store creates must carry the state marker: it is what
// later lets Remove prove the tree is kind-ocp's.
func TestEnsureWritesStateMarker(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if _, err := store.ensureClusterDir("p-1"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "kind-ocp-state.json"))
	if err != nil {
		t.Fatalf("state marker missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("state marker perms = %o, want 0600", perm)
	}
	if _, err := store.ensureClusterDir("p-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "kind-ocp-state.json")); err != nil {
		t.Fatalf("state marker vanished: %v", err)
	}
}

// A pre-existing state root with permissive permissions must be
// rejected: MkdirAll's 0700 only applies to directories it creates,
// and a group/other-readable tree is not a safe home for
// cluster-admin kubeconfigs.
func TestEnsureRejectsPermissiveExistingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	store := Open(root)
	_, err := store.ensureClusterDir("p-1")
	if err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("ensureClusterDir() = %v, want a mode rejection (the existing root is world-readable)", err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("the rejected root must stay untouched, got %d entries", len(entries))
	}
}

// An existing unmarked root is adopted only when empty.
func TestEnsureRejectsForeignNonEmptyRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(root, "important.txt")
	if err := os.WriteFile(foreign, []byte("not kind-ocp's"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := Open(root)
	_, err := store.ensureClusterDir("p-1")
	if err == nil || !strings.Contains(err.Error(), "not kind-ocp state") {
		t.Fatalf("ensureClusterDir() = %v, want a foreign-directory rejection", err)
	}
	b, err := os.ReadFile(foreign)
	if err != nil || string(b) != "not kind-ocp's" {
		t.Errorf("foreign file = (%q, %v), want it preserved", b, err)
	}
	if _, err := os.Stat(filepath.Join(root, "kind-ocp-state.json")); !os.IsNotExist(err) {
		t.Error("no state marker may be written into a foreign directory")
	}
}

func TestEnsureAdoptsEmptyExistingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	store := Open(root)
	if err := store.WriteRecord(Record{Name: "p-1"}); err != nil {
		t.Fatalf("WriteRecord into an empty existing root: %v", err)
	}
	if _, found, err := store.Record("p-1"); err != nil || !found {
		t.Errorf("Record after adoption = (%v, %v), want (found, nil)", found, err)
	}
	if _, err := os.Stat(filepath.Join(root, "kind-ocp-state.json")); err != nil {
		t.Errorf("adopted root must carry the state marker: %v", err)
	}
}

// Symlinks inside the managed region are rejected: they would redirect
// kubeconfig writes outside the verified boundary.
func TestEnsureRejectsSymlinksInManagedRegion(t *testing.T) {
	t.Run("store root is a symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(dir, "state")
		if err := os.Symlink(target, root); err != nil {
			t.Fatal(err)
		}
		_, err := Open(root).ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("ensureClusterDir() = %v, want a symlink rejection", err)
		}
	})
	t.Run("clusters directory is a symlink", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(filepath.Join(root, "clusters"), 0o700); err != nil {
			t.Fatal(err)
		}
		// Mark the root so the walk inspects the clusters component.
		markerContent, err := json.Marshal(marker{Tool: "kind-ocp"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, markerName), markerContent, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(root, "clusters")); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(root, "clusters")); err != nil {
			t.Fatal(err)
		}
		store := Open(root)
		_, err = store.ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("ensureClusterDir() = %v, want a symlink rejection", err)
		}
	})
}

// Ancestor symlinks are resolved and their targets checked: macOS $TMPDIR
// lives under the /var symlink, so rejecting ancestor symlinks outright
// would break every temp-dir state root.
func TestAncestorSymlinksAreResolvedAndChecked(t *testing.T) {
	t.Run("symlink to a private directory works", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real-state-home")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "linked-state-home")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		store := Open(filepath.Join(link, "p"))
		if _, err := store.ensureClusterDir("p-1"); err != nil {
			t.Fatalf("ensureClusterDir through a resolved ancestor symlink: %v", err)
		}
		if err := store.WriteRecord(Record{Name: "p-1"}); err != nil {
			t.Fatalf("WriteRecord through a resolved ancestor symlink: %v", err)
		}
	})
	t.Run("symlink to a world-writable directory is rejected", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "shared")
		if err := os.Mkdir(target, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o777); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "linked-shared")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		store := Open(filepath.Join(link, "p"))
		_, err := store.ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("ensureClusterDir() = %v, want a rejection of the world-writable symlink target", err)
		}
	})
}

// A world-writable ancestor without the sticky bit lets another local
// user substitute state entries; with the sticky bit it is tolerated.
func TestAncestorWriteBitsAreRejectedWithoutSticky(t *testing.T) {
	dir := t.TempDir()

	t.Run("group-writable ancestor", func(t *testing.T) {
		// 0775 is the real-world shape: other tooling under umask 002
		// leaves ~/.local 0775, and the default state root lives under
		// it. The refusal must carry both remedies.
		shared := filepath.Join(dir, "groupwritable")
		if err := os.Mkdir(shared, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(shared, 0o775); err != nil {
			t.Fatal(err)
		}
		_, err := Open(filepath.Join(shared, "p")).ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("ensureClusterDir() = %v, want a group-writable ancestor rejection", err)
		}
		// The refusal names the resolved spelling.
		resolved, rerr := filepath.EvalSymlinks(shared)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if !strings.Contains(err.Error(), "chmod g-w "+resolved) {
			t.Errorf("error %q does not carry the chmod g-w remedy for %s", err, resolved)
		}
		if !strings.Contains(err.Error(), "--state-root") || !strings.Contains(err.Error(), "XDG_STATE_HOME") {
			t.Errorf("error %q does not offer pointing --state-root / XDG_STATE_HOME at a private location", err)
		}
	})
	t.Run("world-writable ancestor", func(t *testing.T) {
		shared := filepath.Join(dir, "worldwritable")
		if err := os.Mkdir(shared, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(shared, 0o777); err != nil {
			t.Fatal(err)
		}
		_, err := Open(filepath.Join(shared, "p")).ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("ensureClusterDir() = %v, want a world-writable ancestor rejection", err)
		}
	})
	t.Run("sticky world-writable ancestor is tolerated", func(t *testing.T) {
		shared := filepath.Join(dir, "sticky")
		if err := os.Mkdir(shared, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(shared, 0o777|fs.ModeSticky); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(filepath.Join(shared, "p")).ensureClusterDir("p-1"); err != nil {
			t.Fatalf("ensureClusterDir under a sticky ancestor: %v", err)
		}
	})
}

// Record reads fail closed on a tree that stops being private.
func TestRecordReadsRejectUnsafeTree(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if err := store.WriteRecord(Record{Name: "p-1"}); err != nil {
		t.Fatal(err)
	}
	cluster := store.clusterDir("p-1")
	if err := os.Chmod(cluster, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Record("p-1"); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Errorf("Record() through a non-private cluster dir = %v, want a mode rejection", err)
	}
	if _, err := store.Records(); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Errorf("Records() through a non-private cluster dir = %v, want a mode rejection", err)
	}
	if err := os.Chmod(cluster, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Record("p-1"); err != nil || !found {
		t.Errorf("Record() after fixing permissions = (%v, %v), want (found, nil)", found, err)
	}
}

// CheckKubeconfig guards the cached credential before anything hands it
// to kubectl.
func TestCheckKubeconfig(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if _, err := store.ensureClusterDir("p-1"); err != nil {
		t.Fatal(err)
	}
	kc, err := store.KubeconfigPath("p-1")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("missing file reports not-exist", func(t *testing.T) {
		if _, err := store.CheckKubeconfig("p-1"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("CheckKubeconfig(absent) = %v, want fs.ErrNotExist", err)
		}
	})
	t.Run("private file passes", func(t *testing.T) {
		if err := os.WriteFile(kc, []byte("cfg"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CheckKubeconfig("p-1"); err != nil {
			t.Errorf("CheckKubeconfig(0600) = %v, want nil", err)
		}
	})
	t.Run("exposed file is rejected", func(t *testing.T) {
		if err := os.Chmod(kc, 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := store.CheckKubeconfig("p-1")
		if err == nil || !strings.Contains(err.Error(), "mode") {
			t.Errorf("CheckKubeconfig(0644) = %v, want a mode rejection", err)
		}
	})
	t.Run("symlinked file is rejected", func(t *testing.T) {
		if err := os.Remove(kc); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.WriteFile(target, []byte("cfg"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, kc); err != nil {
			t.Fatal(err)
		}
		_, err := store.CheckKubeconfig("p-1")
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Errorf("CheckKubeconfig(symlink) = %v, want a symlink rejection", err)
		}
	})
}

// KubeconfigNames is the tree-pinned enumeration behind the delete
// proof's empty-candidates probe: it lists exactly the cluster
// directories that hold a kubeconfig, sorted — recorded or not, the
// interrupted first create's leftover included — and refuses a
// replaced root instead of silently reading whatever now sits at the
// pinned path.
func TestRemovalKubeconfigNames(t *testing.T) {
	t.Run("no state holds no kubeconfigs", func(t *testing.T) {
		removal, err := Open(filepath.Join(t.TempDir(), "state")).RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removal.Close() }()
		names, err := removal.KubeconfigNames()
		if err != nil || len(names) != 0 {
			t.Errorf("KubeconfigNames with no state = (%v, %v), want (empty, nil)", names, err)
		}
	})

	t.Run("sorted, caches only", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state")
		store := Open(root)
		// p-1 and p-10 carry a record and a kubeconfig; p-2 carries
		// only the kubeconfig — the interrupted first create's
		// leftover (the publish landed, the record write did not) or
		// the kubeconfig command's export; the probe must see it, or
		// the cleanup would erase an answering cache nothing names.
		// p-3 carries only a record: its kubeconfig is absent, so it
		// is dead by absence and the probe skips it. A plain file
		// beside the cluster directories is not a cluster either.
		for _, name := range []string{"p-1", "p-10"} {
			if err := store.WriteRecord(Record{Name: name}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, clustersDir, name, kubeconfigName), []byte("cfg"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(root, clustersDir, "p-2"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, clustersDir, "p-2", kubeconfigName), []byte("cfg"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteRecord(Record{Name: "p-3"}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, clustersDir, "notes"), []byte("not a cluster"), 0o600); err != nil {
			t.Fatal(err)
		}
		removal, err := store.RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removal.Close() }()
		names, err := removal.KubeconfigNames()
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"p-1", "p-10", "p-2"}; !slices.Equal(names, want) {
			t.Errorf("KubeconfigNames = %v, want %v", names, want)
		}
	})

	t.Run("replaced root is a refusal", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "state")
		store := Open(root)
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		removal, err := store.RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removal.Close() }()
		moved := filepath.Join(dir, "moved")
		if err := os.Rename(removal.Root(), moved); err != nil {
			t.Fatal(err)
		}
		if err := Open(removal.Root()).WriteRecord(Record{Name: "decoy", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		_, err = removal.KubeconfigNames()
		if err == nil || !strings.Contains(err.Error(), "it was replaced") {
			t.Fatalf("KubeconfigNames after replacement = %v, want the replacement refusal", err)
		}
	})

	t.Run("a damaged record still enumerates while Record refuses it", func(t *testing.T) {
		// The enumeration never decodes the record: a truncated
		// record still names a cluster whose kubeconfig the probe
		// must try — parsing it here would strand a genuinely-gone
		// tree behind a JSON error. Candidate ownership keeps the
		// strict read.
		root := filepath.Join(t.TempDir(), "state")
		store := Open(root)
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, clustersDir, "p-1", kubeconfigName), []byte("cfg"), 0o600); err != nil {
			t.Fatal(err)
		}
		path := store.recordPath("p-1")
		if err := os.WriteFile(path, []byte(`{"name": "p-1", `), 0o600); err != nil {
			t.Fatal(err)
		}
		removal, err := store.RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removal.Close() }()

		names, err := removal.KubeconfigNames()
		if err != nil || !slices.Equal(names, []string{"p-1"}) {
			t.Fatalf("KubeconfigNames with a damaged record = (%v, %v), want ([p-1], nil)", names, err)
		}
		if _, _, rerr := removal.Record("p-1"); rerr == nil {
			t.Error("Record over the damaged record succeeded; candidate ownership must keep the strict parse")
		}
	})

	t.Run("an unsafe record file is a refusal", func(t *testing.T) {
		// The enumeration does not decode the record, but the file
		// must still pass the private-file policy: a shared or
		// symlinked record under the tree is a tamper signal, and
		// acting past it could erase records behind a live cluster.
		root := filepath.Join(t.TempDir(), "state")
		store := Open(root)
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(store.recordPath("p-1"), 0o644); err != nil {
			t.Fatal(err)
		}
		removal, err := store.RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removal.Close() }()

		_, err = removal.KubeconfigNames()
		if err == nil || !strings.Contains(err.Error(), "0600") {
			t.Fatalf("KubeconfigNames with a shared record = %v, want the refusal carrying the 0600 remedy", err)
		}
	})
}

// A symlinked ancestor is only as safe as the entire chain below its
// target: a safe leaf below a permissive directory must be rejected
// through a symlink too.
func TestWalkChecksEntireSymlinkTargetChain(t *testing.T) {
	dir := t.TempDir()

	// mid is world-writable without the sticky bit; target inside it is
	// safe on its own.
	mid := filepath.Join(dir, "mid")
	if err := os.Mkdir(mid, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(mid, 0o777); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(mid, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("direct path through the permissive directory is rejected", func(t *testing.T) {
		_, err := Open(filepath.Join(target, "p")).ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("ensureClusterDir() = %v, want a rejection of the world-writable mid directory", err)
		}
	})
	// The aliased path must be refused the same way.
	t.Run("aliased path through a symlink is rejected too", func(t *testing.T) {
		link := filepath.Join(dir, "alias")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		_, err := Open(filepath.Join(link, "p")).ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("ensureClusterDir() through the symlink = %v, want the same rejection of the target's chain", err)
		}
	})
}

// Operations use the fully-resolved verified paths, never the symlinked
// alias: removing the alias instead of the verified tree would leave
// state behind.
func TestOperationsUseTheResolvedVerifiedPath(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	store := Open(filepath.Join(link, "p"))

	kubeconfigPath, err := store.KubeconfigPath("p-1")
	if err != nil {
		t.Fatal(err)
	}
	// t.TempDir paths sit under macOS's /var symlink; compare against
	// the resolved target.
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(kubeconfigPath, resolvedTarget+string(filepath.Separator)) {
		t.Fatalf("kubeconfig path = %s, want it under the resolved target %s (no symlink components)", kubeconfigPath, resolvedTarget)
	}
	if err := store.WriteRecord(Record{Name: "p-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "p", "clusters", "p-1", "record.json")); err != nil {
		t.Fatalf("record must exist at the resolved location: %v", err)
	}

	// Cleanup removes the verified tree; the ancestor's symlink survives.
	removal, err := store.RemovableRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = removal.Close() }()
	if err := removal.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(resolvedTarget, "p")); !os.IsNotExist(err) {
		t.Errorf("the resolved store root must be gone, got %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("the ancestor symlink must survive cleanup: %v", err)
	}
}

// An ancestor symlink is followed only when the entry belongs to the
// current user or root: in a sticky directory, whoever owns an entry
// can replace it at any time. The foreign-owned half needs root and is
// covered in fscheck.
func TestAncestorSymlinkEntryOwnership(t *testing.T) {
	dir := t.TempDir()
	sticky := filepath.Join(dir, "sticky")
	if err := os.Mkdir(sticky, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sticky, 0o777|fs.ModeSticky); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(sticky, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(sticky, "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	store := Open(filepath.Join(link, "p"))
	if _, err := store.ensureClusterDir("p-1"); err != nil {
		t.Fatalf("a caller-owned symlink in a sticky ancestor must work: %v", err)
	}
}

// The recognized marker format is the "tool" field; older markers (with
// a version number) stay valid.
func TestMarkerFormatIsToolFieldOnly(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, markerName), []byte(`{"tool":"kind-ocp","version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	removal, err := Open(root).RemovableRoot()
	if err != nil {
		t.Errorf("an older marker with a version field must stay recognized: %v", err)
	}
	_ = removal.Close()
}

// An alias is only as trustworthy as every entry its resolution depends
// on: a link whose target passes through a permissive directory depends
// on a swappable entry even though the link itself and the final target
// are safe. The walk resolves hop by hop and policy-checks every
// component.
func TestWalkChecksEveryAliasHop(t *testing.T) {
	dir := t.TempDir()
	safe := filepath.Join(dir, "safe")
	if err := os.Mkdir(safe, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("alias through a permissive directory is refused", func(t *testing.T) {
		permissive := filepath.Join(dir, "permissive")
		if err := os.Mkdir(permissive, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(permissive, 0o777); err != nil {
			t.Fatal(err)
		}
		inner := filepath.Join(permissive, "inner")
		if err := os.Symlink(safe, inner); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(dir, "alias")
		if err := os.Symlink(inner, alias); err != nil {
			t.Fatal(err)
		}

		// The alias must not launder the permissive directory.
		_, err := Open(filepath.Join(inner, "p")).ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("direct path through the permissive directory = %v, want a writability rejection", err)
		}
		_, err = Open(filepath.Join(alias, "p")).ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("aliased path through the permissive directory = %v, want the same rejection", err)
		}
		if _, serr := os.Stat(filepath.Join(safe, "p")); !os.IsNotExist(serr) {
			t.Errorf("state must not be created behind a refused alias: %v", serr)
		}
	})

	t.Run("chained aliases through trusted entries are resolved", func(t *testing.T) {
		holder := filepath.Join(dir, "holder")
		if err := os.Mkdir(holder, 0o755); err != nil {
			t.Fatal(err)
		}
		inner := filepath.Join(holder, "inner")
		if err := os.Symlink(safe, inner); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(dir, "alias2")
		if err := os.Symlink(inner, alias); err != nil {
			t.Fatal(err)
		}

		got, err := Open(filepath.Join(alias, "p")).ensureClusterDir("p-1")
		if err != nil {
			t.Fatalf("a chain of caller-owned aliases over safe directories must work: %v", err)
		}
		resolvedSafe, err := filepath.EvalSymlinks(safe)
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(resolvedSafe, "p", "clusters", "p-1"); got != want {
			t.Errorf("resolved dir = %s, want %s", got, want)
		}
	})

	t.Run("relative climbing target is resolved like the kernel", func(t *testing.T) {
		holder := filepath.Join(dir, "climb")
		if err := os.Mkdir(holder, 0o755); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(holder, "up")
		if err := os.Symlink("../safe", alias); err != nil {
			t.Fatal(err)
		}

		got, err := Open(filepath.Join(alias, "p")).ensureClusterDir("p-1")
		if err != nil {
			t.Fatalf("a relative climbing alias must resolve: %v", err)
		}
		resolvedSafe, err := filepath.EvalSymlinks(safe)
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(resolvedSafe, "p", "clusters", "p-1"); got != want {
			t.Errorf("resolved dir = %s, want %s", got, want)
		}
	})

	t.Run("alias loop is refused", func(t *testing.T) {
		a := filepath.Join(dir, "loopA")
		b := filepath.Join(dir, "loopB")
		if err := os.Symlink(b, a); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(a, b); err != nil {
			t.Fatal(err)
		}
		_, err := Open(filepath.Join(a, "p")).ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("looping alias = %v, want a loop refusal", err)
		}
	})

	// The hop budget is one walk's total, not a per-branch depth: an
	// alias traversing many non-nested sibling links must hit the same
	// budget the kernel's ELOOP would.
	t.Run("sibling links share one hop budget", func(t *testing.T) {
		links := func(t *testing.T, prefix string, n int) []string {
			t.Helper()
			names := make([]string, 0, n)
			for i := 0; i < n; i++ {
				name := fmt.Sprintf("%s-s%d", prefix, i)
				if err := os.Symlink(".", filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
				names = append(names, name)
			}
			return names
		}

		over := links(t, "over", fscheck.MaxAliasHops+5)
		alias := filepath.Join(dir, "budget")
		if err := os.Symlink(strings.Join(over, string(filepath.Separator)), alias); err != nil {
			t.Fatal(err)
		}
		_, err := Open(filepath.Join(alias, "p")).ensureClusterDir("p-1")
		if err == nil || !strings.Contains(err.Error(), "symlink hops") {
			t.Fatalf("alias over %d sibling links = %v, want the shared-budget loop refusal", len(over), err)
		}
		// The chain resolves to dir itself, so that is where state
		// would have appeared.
		if _, serr := os.Stat(filepath.Join(dir, "p")); !os.IsNotExist(serr) {
			t.Errorf("state must not be created behind the refused alias: %v", serr)
		}

		// A chain within the budget still resolves.
		within := links(t, "within", 5)
		fine := filepath.Join(dir, "within-alias")
		if err := os.Symlink(strings.Join(within, string(filepath.Separator)), fine); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(filepath.Join(fine, "p")).ensureClusterDir("p-1"); err != nil {
			t.Fatalf("alias over 5 sibling links = %v, want success", err)
		}
	})
}

// Cleanup removes exactly the tree verified when the operation started:
// if the state root resolves elsewhere by removal time, removal is
// refused.
func TestRemoveRefusesWhenResolutionChanges(t *testing.T) {
	// setup builds a store behind an alias, with a decoy tree the alias
	// could be re-pointed at.
	setup := func(t *testing.T) (removal *Removal, real, alias, decoyRoot string) {
		t.Helper()
		dir := t.TempDir()
		real = filepath.Join(dir, "real")
		if err := os.Mkdir(real, 0o700); err != nil {
			t.Fatal(err)
		}
		alias = filepath.Join(dir, "alias")
		if err := os.Symlink(real, alias); err != nil {
			t.Fatal(err)
		}
		store := Open(filepath.Join(alias, "p"))
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		r, err := store.RemovableRoot()
		if err != nil {
			t.Fatalf("RemovableRoot() = %v, want the verified root", err)
		}
		t.Cleanup(func() { _ = r.Close() })
		decoyRoot = filepath.Join(dir, "decoy", "p")
		decoy := Open(filepath.Join(dir, "decoy", "p"))
		if err := decoy.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		return r, real, alias, decoyRoot
	}

	t.Run("re-pointed alias is a refusal", func(t *testing.T) {
		removal, real, alias, decoyRoot := setup(t)
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Dir(decoyRoot), alias); err != nil {
			t.Fatal(err)
		}

		err := removal.Remove()
		if err == nil || !strings.Contains(err.Error(), "will not act on a tree it did not verify") {
			t.Fatalf("Remove after the alias moved = %v, want the root-switch refusal", err)
		}
		if _, serr := os.Stat(filepath.Join(real, "p")); serr != nil {
			t.Errorf("the verified tree must survive the refusal: %v", serr)
		}
		if _, serr := os.Stat(decoyRoot); serr != nil {
			t.Errorf("the decoy tree must survive the refusal: %v", serr)
		}

		// Pointing the alias back lets cleanup finish.
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, alias); err != nil {
			t.Fatal(err)
		}
		if err := removal.Remove(); err != nil {
			t.Fatalf("Remove after pointing the alias back = %v, want nil", err)
		}
		if _, serr := os.Stat(filepath.Join(real, "p")); !os.IsNotExist(serr) {
			t.Errorf("the verified tree must be gone: %v", serr)
		}
		if _, serr := os.Stat(decoyRoot); serr != nil {
			t.Errorf("the decoy tree must never be touched: %v", serr)
		}
	})

	t.Run("removed alias is a refusal, not success", func(t *testing.T) {
		removal, real, _, _ := setup(t)
		// The verified tree survives, so removal must not report success.
		if err := os.Remove(filepath.Join(filepath.Dir(real), "alias")); err != nil {
			t.Fatal(err)
		}

		err := removal.Remove()
		if err == nil || !strings.Contains(err.Error(), "no longer resolves") {
			t.Fatalf("Remove after the alias vanished = %v, want the no-longer-resolves refusal", err)
		}
		if _, serr := os.Stat(filepath.Join(real, "p")); serr != nil {
			t.Errorf("the verified tree must survive the refusal: %v", serr)
		}
	})

	t.Run("verified tree already gone is a no-op", func(t *testing.T) {
		removal, real, _, _ := setup(t)
		if err := os.RemoveAll(real); err != nil {
			t.Fatal(err)
		}
		if err := removal.Remove(); err != nil {
			t.Fatalf("Remove with the verified tree already gone = %v, want nil", err)
		}
	})
}

// A create-or-verify operation (Tree) keeps reading and writing the tree
// it verified when the operation started: a state root re-pointed
// mid-operation never swaps the record under its checks, never carries
// its approved bytes into another tree's cache, and never redirects its
// record writes.
func TestTreeRefusesStateRootMovedMidOperation(t *testing.T) {
	// setup builds a store behind an alias with one recorded cluster and
	// a cached kubeconfig, plus a decoy tree the alias can be re-pointed
	// at mid-operation.
	setup := func(t *testing.T) (tree *Tree, real, alias, decoyRoot, originalCache string) {
		t.Helper()
		dir := t.TempDir()
		real = filepath.Join(dir, "real")
		if err := os.Mkdir(real, 0o700); err != nil {
			t.Fatal(err)
		}
		alias = filepath.Join(dir, "alias")
		if err := os.Symlink(real, alias); err != nil {
			t.Fatal(err)
		}
		store := Open(filepath.Join(alias, "p"))
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete, InstanceID: "uid-x", ControlPlaneContainerID: "container-x"}); err != nil {
			t.Fatal(err)
		}
		cachePath := filepath.Join(real, "p", "clusters", "p-1", "kubeconfig")
		originalCache = "the original cache"
		if err := os.WriteFile(cachePath, []byte(originalCache), 0o600); err != nil {
			t.Fatal(err)
		}
		tr, err := store.OpenTree()
		if err != nil {
			t.Fatalf("OpenTree() = %v, want the pinned tree", err)
		}
		decoyRoot = filepath.Join(dir, "decoy", "p")
		decoy := Open(filepath.Join(dir, "decoy", "p"))
		if err := decoy.WriteRecord(Record{Name: "p-1", Status: StatusComplete, InstanceID: "uid-decoy", ControlPlaneContainerID: "container-decoy"}); err != nil {
			t.Fatal(err)
		}
		decoyCache := "the decoy cache"
		if err := os.WriteFile(filepath.Join(decoyRoot, "clusters", "p-1", "kubeconfig"), []byte(decoyCache), 0o600); err != nil {
			t.Fatal(err)
		}
		return tr, real, alias, decoyRoot, originalCache
	}
	// repoint moves the alias onto the decoy tree, mid-operation.
	repoint := func(t *testing.T, alias, decoyRoot string) {
		t.Helper()
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Dir(decoyRoot), alias); err != nil {
			t.Fatal(err)
		}
	}
	// mustHold fails unless path holds want.
	mustHold := func(t *testing.T, path, want string) {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		if string(b) != want {
			t.Errorf("%s = %q, want %q", path, b, want)
		}
	}

	t.Run("a re-pointed root refuses the publish and touches neither tree", func(t *testing.T) {
		tree, real, alias, decoyRoot, original := setup(t)
		staged := filepath.Join(t.TempDir(), "kubeconfig")
		if err := os.WriteFile(staged, []byte("the staged export"), 0o600); err != nil {
			t.Fatal(err)
		}
		repoint(t, alias, decoyRoot)

		if err := tree.PublishKubeconfig("p-1", staged); err == nil || !strings.Contains(err.Error(), "will not act on a tree it did not verify") {
			t.Fatalf("PublishKubeconfig after the alias moved = %v, want the root-switch refusal", err)
		}
		mustHold(t, filepath.Join(real, "p", "clusters", "p-1", "kubeconfig"), original)
		mustHold(t, filepath.Join(decoyRoot, "clusters", "p-1", "kubeconfig"), "the decoy cache")
		if _, serr := os.Stat(filepath.Join(decoyRoot, "clusters", "p-1", "kubeconfig.tmp-*")); !os.IsNotExist(serr) {
			t.Errorf("the refused publish left staging files behind: %v", serr)
		}
	})

	t.Run("a re-pointed root refuses the record write", func(t *testing.T) {
		tree, real, alias, decoyRoot, _ := setup(t)
		repoint(t, alias, decoyRoot)

		if err := tree.WriteRecord(Record{Name: "p-1", Status: StatusPending}); err == nil || !strings.Contains(err.Error(), "will not act on a tree it did not verify") {
			t.Fatalf("WriteRecord after the alias moved = %v, want the root-switch refusal", err)
		}
		// Neither tree's record changed: the decoy's — the one the
		// configured root now names — is byte-identical, and so is the
		// verified tree's.
		want, err := json.MarshalIndent(Record{Name: "p-1", Status: StatusComplete, InstanceID: "uid-x", ControlPlaneContainerID: "container-x"}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		mustHold(t, filepath.Join(real, "p", "clusters", "p-1", "record.json"), string(want))
		mustHold(t, filepath.Join(decoyRoot, "clusters", "p-1", "record.json"),
			func() string {
				b, err := json.MarshalIndent(Record{Name: "p-1", Status: StatusComplete, InstanceID: "uid-decoy", ControlPlaneContainerID: "container-decoy"}, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}())
	})

	t.Run("a re-pointed root keeps the record read on the verified tree", func(t *testing.T) {
		tree, _, alias, decoyRoot, _ := setup(t)
		repoint(t, alias, decoyRoot)

		rec, found, err := tree.Record("p-1")
		if err != nil || !found {
			t.Fatalf("Record after the alias moved = (%v, %v, %v), want the verified tree's record", rec, found, err)
		}
		if rec.InstanceID != "uid-x" || rec.ControlPlaneContainerID != "container-x" {
			t.Errorf("record = %+v, want the verified tree's bindings — a re-pointed root must not swap the record under a check", rec)
		}
	})

	t.Run("an unmoved root publishes and writes through the pinned tree", func(t *testing.T) {
		tree, _, _, _, _ := setup(t)
		staged := filepath.Join(t.TempDir(), "kubeconfig")
		if err := os.WriteFile(staged, []byte("the fresh export"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := tree.PublishKubeconfig("p-1", staged); err != nil {
			t.Fatalf("PublishKubeconfig = %v, want nil", err)
		}
		mustHold(t, filepath.Join(tree.Root(), "clusters", "p-1", "kubeconfig"), "the fresh export")
		if err := tree.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatalf("WriteRecord = %v, want nil", err)
		}
		rec, found, err := tree.Record("p-1")
		if err != nil || !found || rec.Status != StatusComplete {
			t.Fatalf("Record after the pinned write = (%v, %v, %v), want the written record", rec, found, err)
		}
	})
}

// A removal that holds no root removes nothing: state that appears
// after the removal started is never adopted.
func TestRemovalRemovesNothingWithoutARoot(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "state", "p")
	removal, err := Open(root).RemovableRoot()
	if err != nil || removal.Root() != "" {
		t.Fatalf("RemovableRoot on absent state = (%q, %v), want (\"\", nil)", removal.Root(), err)
	}
	defer func() { _ = removal.Close() }()

	// A marked, legitimate tree appears after the removal started.
	late := Open(root)
	if err := late.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
		t.Fatal(err)
	}

	if err := removal.Remove(); err != nil {
		t.Fatalf("Remove = %v, want nil (this removal holds no root)", err)
	}
	if _, serr := os.Stat(root); serr != nil {
		t.Errorf("the tree that appeared mid-removal must survive: %v", serr)
	}
}

// CheckPinned is the read-only check before a destructive handoff: it
// passes while the pinned tree still sits at the configured state
// root, and refuses a replacement, a re-pointed alias, or a gone root
// without reading or creating anything. A removal without a root pins
// nothing.
func TestRemovalCheckPinned(t *testing.T) {
	// setup builds a store behind an alias, with a decoy tree the
	// alias could be re-pointed at.
	setup := func(t *testing.T) (removal *Removal, real, alias, decoyRoot string) {
		t.Helper()
		dir := t.TempDir()
		real = filepath.Join(dir, "real")
		if err := os.Mkdir(real, 0o700); err != nil {
			t.Fatal(err)
		}
		alias = filepath.Join(dir, "alias")
		if err := os.Symlink(real, alias); err != nil {
			t.Fatal(err)
		}
		store := Open(filepath.Join(alias, "p"))
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		r, err := store.RemovableRoot()
		if err != nil {
			t.Fatalf("RemovableRoot() = %v, want the verified root", err)
		}
		t.Cleanup(func() { _ = r.Close() })
		decoyRoot = filepath.Join(dir, "decoy", "p")
		decoy := Open(filepath.Join(dir, "decoy", "p"))
		if err := decoy.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		return r, real, alias, decoyRoot
	}

	t.Run("the intact tree passes", func(t *testing.T) {
		removal, _, _, _ := setup(t)
		if err := removal.CheckPinned(); err != nil {
			t.Fatalf("CheckPinned on the intact tree = %v, want nil", err)
		}
	})

	t.Run("replaced at the same path is a refusal", func(t *testing.T) {
		removal, real, _, _ := setup(t)
		pinnedRoot := removal.Root()
		moved := filepath.Join(filepath.Dir(real), "moved")
		if err := os.Rename(pinnedRoot, moved); err != nil {
			t.Fatal(err)
		}
		if err := Open(pinnedRoot).WriteRecord(Record{Name: "decoy", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}

		err := removal.CheckPinned()
		if err == nil || !strings.Contains(err.Error(), "it was replaced") {
			t.Fatalf("CheckPinned after a replacement = %v, want the replacement refusal", err)
		}
	})

	t.Run("re-pointed alias is a refusal", func(t *testing.T) {
		removal, real, alias, decoyRoot := setup(t)
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Dir(decoyRoot), alias); err != nil {
			t.Fatal(err)
		}

		err := removal.CheckPinned()
		if err == nil || !strings.Contains(err.Error(), "will not act on a tree it did not verify") {
			t.Fatalf("CheckPinned after the alias moved = %v, want the root-switch refusal", err)
		}
		if _, serr := os.Stat(filepath.Join(real, "p")); serr != nil {
			t.Errorf("the verified tree must survive the refusal: %v", serr)
		}
	})

	t.Run("gone root is a refusal", func(t *testing.T) {
		removal, real, _, _ := setup(t)
		if err := os.RemoveAll(filepath.Join(real, "p")); err != nil {
			t.Fatal(err)
		}

		err := removal.CheckPinned()
		if err == nil || !strings.Contains(err.Error(), "is gone") {
			t.Fatalf("CheckPinned with the pinned tree gone = %v, want the gone-root refusal", err)
		}
		if _, serr := os.Stat(filepath.Join(real, "p")); !os.IsNotExist(serr) {
			t.Errorf("CheckPinned must not recreate the tree it is pinned to: %v", serr)
		}
	})

	t.Run("no root pins nothing", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "state", "p")
		removal, err := Open(root).RemovableRoot()
		if err != nil || removal.Root() != "" {
			t.Fatalf("RemovableRoot on absent state = (%q, %v), want (\"\", nil)", removal.Root(), err)
		}
		defer func() { _ = removal.Close() }()

		if err := removal.CheckPinned(); err != nil {
			t.Fatalf("CheckPinned without a root = %v, want nil", err)
		}
	})
}

// A removal pins the directory it verified, not the pathname: a tree
// renamed away and replaced by new, equally marked state at the same
// path is indistinguishable by path, marker, and policies while the
// directory is not the pinned one. Tree reads and cleanup must both
// refuse the replacement.
func TestRemovalRefusesReplacedRoot(t *testing.T) {
	// replace renames the pinned root away and puts new marked state at
	// the same path.
	replace := func(t *testing.T, root string) string {
		t.Helper()
		moved := filepath.Join(filepath.Dir(root), "moved")
		if err := os.Rename(root, moved); err != nil {
			t.Fatal(err)
		}
		if err := Open(root).WriteRecord(Record{Name: "decoy", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		return moved
	}

	t.Run("preverified root", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "state", "p")
		store := Open(root)
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		removal, err := store.RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removal.Close() }()
		moved := replace(t, removal.Root())

		if _, err := removal.KubeconfigNames(); err == nil || !strings.Contains(err.Error(), "it was replaced") {
			t.Fatalf("KubeconfigNames after replacement = %v, want the replacement refusal", err)
		}
		if err := removal.Remove(); err == nil || !strings.Contains(err.Error(), "it was replaced") {
			t.Fatalf("Remove after replacement = %v, want the replacement refusal", err)
		}
		if _, serr := os.Stat(filepath.Join(removal.Root(), clustersDir, "decoy", recordName)); serr != nil {
			t.Errorf("the replacement must survive the refusal: %v", serr)
		}
		if _, serr := os.Stat(filepath.Join(moved, clustersDir, "p-1", recordName)); serr != nil {
			t.Errorf("the renamed original must survive the refusal: %v", serr)
		}
	})

	// A pinned root renamed away with nothing put in its place is not
	// rebuilt: a fresh tree would strand the original, credentials
	// included, wherever it was moved to.
	t.Run("missing pinned root is not recreated", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "state", "p")
		store := Open(root)
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		removal, err := store.RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removal.Close() }()
		moved := filepath.Join(dir, "moved")
		if err := os.Rename(removal.Root(), moved); err != nil {
			t.Fatal(err)
		}

		if _, err := removal.KubeconfigNames(); err == nil || !strings.Contains(err.Error(), "will not recreate") {
			t.Fatalf("KubeconfigNames after the pinned root vanished = %v, want the will-not-recreate refusal", err)
		}
		if _, serr := os.Stat(removal.Root()); !os.IsNotExist(serr) {
			t.Errorf("the pinned root must not be recreated by a read: %v", serr)
		}
		if err := removal.Remove(); err != nil {
			t.Fatalf("Remove with the pinned tree gone = %v, want nil (nothing to remove)", err)
		}
		if _, serr := os.Stat(filepath.Join(moved, clustersDir, "p-1")); serr != nil {
			t.Errorf("the renamed tree must survive untouched: %v", serr)
		}
	})

	// Renames preserve identity, so a tree moved away and restored
	// stays pinned: refusals must target replacements, not restores.
	t.Run("a tree moved away and restored stays pinned", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "state", "p")
		store := Open(root)
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		removal, err := store.RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removal.Close() }()
		moved := filepath.Join(dir, "moved")
		if err := os.Rename(removal.Root(), moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(moved, removal.Root()); err != nil {
			t.Fatal(err)
		}

		if _, err := removal.KubeconfigNames(); err != nil {
			t.Fatalf("KubeconfigNames after the tree was restored = %v, want nil (identity survives renames)", err)
		}
		if err := removal.Remove(); err != nil {
			t.Fatalf("Remove after the tree was restored = %v, want nil", err)
		}
		if _, serr := os.Stat(removal.Root()); !os.IsNotExist(serr) {
			t.Errorf("the restored tree must be removable: %v", serr)
		}
	})
}

// The pin must survive the pinned tree being removed and new state
// created at the same path — the remove-and-recreate shape of a
// concurrent create. A filesystem that recycles inode numbers
// immediately (ext4) can hand the replacement the freed directory's
// very identity, so a stat-snapshot pin can match it exactly; a pin
// built on an open handle cannot. On non-recycling filesystems (APFS)
// both pins refuse, so the assertions hold everywhere.
func TestRemovalRefusesRecreatedRoot(t *testing.T) {
	// recreate removes the pinned tree and writes fresh marked state at
	// the same path.
	recreate := func(t *testing.T, root string) {
		t.Helper()
		if err := os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
		if err := Open(root).WriteRecord(Record{Name: "fresh", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("preverified root", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "state", "p")
		store := Open(root)
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		removal, err := store.RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removal.Close() }()
		recreate(t, removal.Root())

		if _, err := removal.KubeconfigNames(); err == nil || !strings.Contains(err.Error(), "it was replaced") {
			t.Fatalf("KubeconfigNames after recreation = %v, want the replacement refusal", err)
		}
		if err := removal.Remove(); err == nil || !strings.Contains(err.Error(), "it was replaced") {
			t.Fatalf("Remove after recreation = %v, want the replacement refusal", err)
		}
		if _, serr := os.Stat(filepath.Join(removal.Root(), clustersDir, "fresh", recordName)); serr != nil {
			t.Errorf("the recreated tree must survive the refusal: %v", serr)
		}
	})

}

// Close is a no-op on a removal that never pinned a directory, safe to
// call again after it ran, and a closed removal refuses further steps
// instead of silently dropping its pin.
func TestRemovalCloseReleasesThePin(t *testing.T) {
	t.Run("rootless removal closes to a no-op", func(t *testing.T) {
		removal, err := Open(filepath.Join(t.TempDir(), "state", "p")).RemovableRoot()
		if err != nil || removal.Root() != "" {
			t.Fatalf("RemovableRoot on absent state = (%q, %v), want (\"\", nil)", removal.Root(), err)
		}
		if err := removal.Close(); err != nil {
			t.Fatalf("Close on a rootless removal = %v, want nil", err)
		}
		if err := removal.Close(); err != nil {
			t.Fatalf("second Close = %v, want nil (idempotent)", err)
		}
		if err := removal.Remove(); err != nil {
			t.Fatalf("Remove after Close = %v, want nil (nothing was pinned)", err)
		}
	})

	t.Run("closed removal refuses further steps instead of dropping the pin", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state", "p")
		store := Open(root)
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		removal, err := store.RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		if err := removal.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := removal.CheckKubeconfig("p-1"); err == nil || !strings.Contains(err.Error(), "handle on the state directory") {
			t.Fatalf("tree read after Close = %v, want the closed-handle refusal", err)
		}
		if _, serr := os.Stat(filepath.Join(root, clustersDir, "p-1", recordName)); serr != nil {
			t.Errorf("the pinned tree must survive the refusal: %v", serr)
		}
	})

	t.Run("retry after a refusal keeps working until Close", func(t *testing.T) {
		// A refused Remove does not end the operation; only Close retires it.
		root := filepath.Join(t.TempDir(), "state", "p")
		store := Open(root)
		if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
			t.Fatal(err)
		}
		removal, err := store.RemovableRoot()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = removal.Close() }()
		if err := removal.Remove(); err != nil {
			t.Fatal(err)
		}
		if _, serr := os.Stat(root); !os.IsNotExist(serr) {
			t.Fatalf("the pinned tree must be gone: %v", serr)
		}
		// A tree read still refuses rather than recreating the tree.
		_, err = removal.KubeconfigNames()
		if err == nil {
			t.Fatal("tree read after a successful Remove succeeded, want a refusal that does not recreate the tree")
		}
		refused := strings.Contains(err.Error(), "will not recreate") || strings.Contains(err.Error(), "no longer resolves")
		if !refused {
			t.Fatalf("tree read after a successful Remove = %v, want a refusal that does not recreate the tree", err)
		}
		if _, serr := os.Stat(root); !os.IsNotExist(serr) {
			t.Errorf("the pinned tree must not be recreated behind the refusal: %v", serr)
		}
	})
}

// walkResolved re-verifies a resolved root's own chain and refuses to
// follow aliases in it: the chain was symlink-free when it was
// resolved, so a symlink component means an entry was substituted
// since.
func TestWalkResolvedRefusesSubstitutedComponents(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base")
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	store := Open(filepath.Join(base, "state", "p"))
	if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
		t.Fatal(err)
	}
	removal, err := store.RemovableRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = removal.Close() }()
	pinned := removal.Root()

	// The pinned walk must refuse where a configured-root walk would
	// follow the new link.
	moved := filepath.Join(dir, "moved")
	if err := os.Rename(base, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, base); err != nil {
		t.Fatal(err)
	}

	_, err = store.walkResolved(pinned, []string{clustersDir, "p-2"}, false)
	if err == nil || !strings.Contains(err.Error(), "an entry was substituted") {
		t.Fatalf("walkResolved through a substituted component = %v, want the substitution refusal", err)
	}
	if _, serr := os.Stat(filepath.Join(moved, "state", "p", "clusters", "p-2")); !os.IsNotExist(serr) {
		t.Errorf("no cluster dir may be created behind the refusal: %v", serr)
	}
}

// KubeconfigPath is the write preflight: an absent kubeconfig is fine,
// but an existing one that is not a private, caller-owned regular file
// is refused before any provider call — kind merges into an existing
// destination.
func TestKubeconfigPathPreflightsExistingFile(t *testing.T) {
	newStore := func(t *testing.T) (*Store, string) {
		t.Helper()
		store := Open(filepath.Join(t.TempDir(), "state"))
		path, err := store.KubeconfigPath("p-1")
		if err != nil {
			t.Fatalf("KubeconfigPath on a fresh store = %v, want nil (absent is fine)", err)
		}
		return store, path
	}

	t.Run("permissive existing kubeconfig is refused", func(t *testing.T) {
		store, path := newStore(t)
		if err := os.WriteFile(path, []byte("cfg"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := store.KubeconfigPath("p-1")
		if err == nil || !strings.Contains(err.Error(), "mode") {
			t.Fatalf("KubeconfigPath(0644) = %v, want a mode rejection", err)
		}
	})

	t.Run("symlinked existing kubeconfig is refused without touching the target", func(t *testing.T) {
		store, path := newStore(t)
		target := filepath.Join(t.TempDir(), "outside-state")
		if err := os.WriteFile(target, []byte("precious"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		_, err := store.KubeconfigPath("p-1")
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("KubeconfigPath(symlink) = %v, want a symlink rejection", err)
		}
		info, statErr := os.Stat(target)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if perm := info.Mode().Perm(); perm != 0o644 {
			t.Errorf("target perms = %o, want 0644 unchanged", perm)
		}
		if b, rerr := os.ReadFile(target); rerr != nil || string(b) != "precious" {
			t.Errorf("target content = (%q, %v), want it preserved", b, rerr)
		}
	})

	t.Run("private existing kubeconfig passes", func(t *testing.T) {
		store, path := newStore(t)
		if err := os.WriteFile(path, []byte("cfg"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.KubeconfigPath("p-1"); err != nil {
			t.Fatalf("KubeconfigPath(0600) = %v, want nil", err)
		}
	})
}

// record.json must not be followed through a symlink either way: a read
// trusts outside state, a write exports it.
func TestRecordSymlinksAreRefused(t *testing.T) {
	store := Open(filepath.Join(t.TempDir(), "state"))
	if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside-state")
	if err := os.WriteFile(target, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	recPath := store.recordPath("p-1")
	if err := os.Remove(recPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, recPath); err != nil {
		t.Fatal(err)
	}

	if _, found, err := store.Record("p-1"); err == nil || found {
		t.Errorf("Record(symlinked record.json) = (found=%v, err=%v), want a refusal", found, err)
	}
	if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err == nil {
		t.Error("WriteRecord(symlinked record.json) = nil, want a refusal")
	}
	if b, rerr := os.ReadFile(target); rerr != nil || string(b) != "precious" {
		t.Errorf("target content = (%q, %v), want it preserved", b, rerr)
	}
	if err := os.Remove(recPath); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
		t.Fatalf("WriteRecord after replacing the symlink = %v, want nil", err)
	}
	if _, found, err := store.Record("p-1"); err != nil || !found {
		t.Errorf("Record after fixing = (found=%v, err=%v), want (true, nil)", found, err)
	}
}

// A failed record write preserves the tree exactly: the previous record
// stays readable and unchanged, no staging file survives, and the tree
// still verifies as removable. The forced failure (a read-only cluster
// directory) fails the staging-file creation — the first write step,
// after the preflight has passed.
func TestWriteRecordFailedWritePreservesRecord(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete, Context: "kind-p-1"}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(store.recordPath("p-1"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, clustersDir, "p-1")
	// 0500 carries no group or other bits, so the walk still accepts the
	// directory; the staging file cannot be created — the first write step.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()
	if err := store.WriteRecord(Record{Name: "p-1", Status: StatusPending}); err == nil {
		t.Fatal("WriteRecord must fail when its staging file cannot be created")
	}
	rec, found, err := store.Record("p-1")
	if err != nil || !found || rec.Status != StatusComplete {
		t.Fatalf("the previous record did not survive the failed write: (%+v, %v, %v)", rec, found, err)
	}
	if after, rerr := os.ReadFile(store.recordPath("p-1")); rerr != nil || string(after) != string(before) {
		t.Errorf("record.json changed across the failed write: (%q, %v)", after, rerr)
	}
	// Restore writability; the tree must still verify as removable.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if want := []string{recordName}; !slices.Equal(names, want) {
		t.Errorf("the cluster directory holds %q after the failed write, want exactly %q (no staging file left behind)", names, want)
	}
	removal, err := store.RemovableRoot()
	if err != nil {
		t.Fatalf("a failed record write must not make the tree unremovable: %v", err)
	}
	if err := removal.Remove(); err != nil {
		t.Fatalf("removal = %v", err)
	}
}

// A successful rewrite replaces record.json rather than truncating it in
// place: the file's identity changes, the new content is complete, the
// file carries the staging file's 0600 mode, and no staging file
// survives.
func TestWriteRecordReplacesTheRecordAtomically(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if err := store.WriteRecord(Record{Name: "p-1", Status: StatusPending}); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(store.recordPath("p-1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(store.recordPath("p-1"))
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Error("record.json kept its identity across the rewrite; it was truncated in place, not replaced")
	}
	if perm := after.Mode().Perm(); perm != 0o600 {
		t.Errorf("record.json mode = %04o, want 0600 (the staging file's mode)", perm)
	}
	rec, found, err := store.Record("p-1")
	if err != nil || !found || rec.Status != StatusComplete {
		t.Fatalf("Record after the rewrite = (%+v, %v, %v), want (complete, true, nil)", rec, found, err)
	}
	entries, err := os.ReadDir(filepath.Join(root, clustersDir, "p-1"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if want := []string{recordName}; !slices.Equal(names, want) {
		t.Errorf("the cluster directory holds %q after the rewrite, want exactly %q (no staging file left behind)", names, want)
	}
}

// Remove must never remove a directory kind-ocp cannot prove is its own:
// unmarked foreign directories survive, and so does a marked state root
// whose permissions stopped verifying.
func TestRemoveRootRefusesUnprovenTrees(t *testing.T) {
	// remove asserts the two-step flow delete uses.
	remove := func(store *Store) error {
		removal, err := store.RemovableRoot()
		if err != nil {
			return err
		}
		defer func() { _ = removal.Close() }()
		return removal.Remove()
	}
	t.Run("foreign directory survives", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		foreign := filepath.Join(root, "important.txt")
		if err := os.WriteFile(foreign, []byte("keep me"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := Open(root)
		err := remove(store)
		if err == nil || !strings.Contains(err.Error(), "not recognized as kind-ocp state") {
			t.Fatalf("removal = %v, want a refusal naming the missing marker", err)
		}
		if b, rerr := os.ReadFile(foreign); rerr != nil || string(b) != "keep me" {
			t.Errorf("foreign file = (%q, %v), want it preserved", b, rerr)
		}
		if removal, err := store.RemovableRoot(); err == nil || !strings.Contains(err.Error(), "kind-ocp state") {
			_ = removal.Close()
			t.Errorf("RemovableRoot() = %v, want the same refusal", err)
		}
		absent, err := Open(filepath.Join(t.TempDir(), "absent")).RemovableRoot()
		if err != nil || absent.Root() != "" {
			t.Errorf("RemovableRoot(absent) = (%q, %v), want (\"\", nil)", absent.Root(), err)
		}
		_ = absent.Close()
	})
	t.Run("permissive marked state survives", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state")
		store := Open(root)
		if err := store.WriteRecord(Record{Name: "p-1"}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		err := remove(store)
		if err == nil || !strings.Contains(err.Error(), "mode") {
			t.Fatalf("removal = %v, want a mode refusal for the exposed state root", err)
		}
		if _, serr := os.Stat(root); serr != nil {
			t.Errorf("state root must be preserved after the refusal: %v", serr)
		}
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := remove(store); err != nil {
			t.Fatalf("removal after fixing permissions: %v", err)
		}
	})
	t.Run("malformed marker is refused", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, markerName), []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := Open(root)
		if err := remove(store); err == nil {
			t.Fatal("removal must refuse a tree whose marker does not parse")
		}
		if _, serr := os.Stat(root); serr != nil {
			t.Errorf("state root must be preserved after the refusal: %v", serr)
		}
	})
	t.Run("foreign marker is refused", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, markerName), []byte(`{"tool":"other-tool","version":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		store := Open(root)
		if err := remove(store); err == nil || !strings.Contains(err.Error(), "kind-ocp") {
			t.Fatalf("removal = %v, want a refusal for a foreign marker", err)
		}
	})
}

func TestCacheDirFor(t *testing.T) {
	t.Run("creates the layer's cache lazily under a marked root", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state")
		store := Open(root)
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("Open created %s; it must be lazy", root)
		}
		dir, err := store.CacheDirFor("acme-cache")("")
		if err != nil {
			t.Fatal(err)
		}
		// The resolved path differs from the configured string on macOS
		// (/var → /private/var); compare the structure.
		if !strings.HasSuffix(dir, filepath.Join("cache", "acme-cache")) {
			t.Errorf("dir = %q, want it under cache/acme-cache", dir)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Errorf("cache dir perms = %o, want 0700", perm)
		}
		// Creating a layer cache is creating state: the root carries
		// the marker.
		if _, err := readMarker(root); err != nil {
			t.Errorf("state marker: %v", err)
		}
	})

	t.Run("the pin namespaces below the layer, and the empty pin is the layer dir", func(t *testing.T) {
		store := Open(filepath.Join(t.TempDir(), "state"))
		const pin = "54a3998d81eb911e1abb2ffab8b57bfd0571a735"
		dir, err := store.CacheDirFor("acme-cache")(pin)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(dir, filepath.Join("cache", "acme-cache", pin)) {
			t.Errorf("dir = %q, want it under cache/acme-cache/<pin>", dir)
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("keyed cache dir missing: %v", err)
		}
		// The empty pin is the layer dir, not a phantom component.
		dir, err = store.CacheDirFor("acme-cache")("")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(dir, filepath.Join("cache", "acme-cache")) {
			t.Errorf("dir = %q, want the layer dir for the empty pin", dir)
		}
	})

	t.Run("rejects unsafe identifiers without touching disk", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state")
		store := Open(root)
		// macOS resolves case-variant names to one directory and
		// non-ASCII names can merge through Unicode normalization;
		// empty or path-shaped components are not plain names at all.
		// The safe-name rule refuses them before the walk, so a
		// refused identifier must not leave anything on disk either.
		const safe = "acme-cache"
		for _, layer := range []string{
			"ACME-cache",
			"Acme-Cache",
			"acme_cache",
			"acme.cache",
			"acmé",
			"",
			".",
			"..",
			"a/b",
		} {
			_, err := store.CacheDirFor(layer)("")
			if err == nil {
				t.Errorf("CacheDirFor(%q) accepted a name that aliases or escapes", layer)
				continue
			}
			if !strings.Contains(err.Error(), "not a safe state-tree name") {
				t.Errorf("CacheDirFor(%q) = %v, want the safe-name rejection", layer, err)
			}
		}
		for _, pin := range []string{"Pin-Digest", "PIN-DIGEST", "pin_digest", "pin.digest", ".."} {
			_, err := store.CacheDirFor(safe)(pin)
			if err == nil {
				t.Errorf("CacheDirFor(%q)(%q) accepted a pin that aliases or escapes", safe, pin)
				continue
			}
			if !strings.Contains(err.Error(), "not a safe state-tree name") {
				t.Errorf("CacheDirFor(%q)(%q) = %v, want the safe-name rejection", safe, pin, err)
			}
		}
		if _, err := os.Stat(filepath.Join(root, "cache", safe)); !os.IsNotExist(err) {
			t.Fatalf("a refused identifier still created %s: %v", filepath.Join(root, "cache", safe), err)
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("a refused identifier still created the state root %s: %v", root, err)
		}
	})

	t.Run("rejects a symlinked cache directory", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(filepath.Join(root, "cache"), 0o700); err != nil {
			t.Fatal(err)
		}
		markerContent, err := json.Marshal(marker{Tool: "kind-ocp"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, markerName), markerContent, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(root, "cache")); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(root, "cache")); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(root).CacheDirFor("acme-cache")(""); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("CacheDirFor() over a symlinked cache dir = %v, want a symlink refusal", err)
		}
	})
}
