//go:build linux

package state

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"syscall"
	"testing"
)

// The write half of the atomic replace, probed past the staging file's
// creation: the record's bytes fail against the process's lowered
// file-size limit while the staging file exists, so only the deferred
// remove can clean it up. The previous record must survive intact and
// readable, and no staging file may remain. Linux-only: the probe
// lowers RLIMIT_FSIZE, whose set/restore semantics differ elsewhere.
func TestWriteRecordMidWriteFailureLeavesNoStagingFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store := Open(root)
	if err := store.WriteRecord(Record{Name: "p-1", Status: StatusComplete}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(store.recordPath("p-1"))
	if err != nil {
		t.Fatal(err)
	}
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Skipf("cannot read the file-size limit: %v", err)
	}
	// Eight bytes: the empty staging file CreateTemp creates passes, and
	// the marshaled record (hundreds of bytes) fails mid-write.
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 8, Max: old.Max}); err != nil {
		t.Skipf("cannot lower the file-size limit: %v", err)
	}
	defer func() { _ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old) }()

	if err := store.WriteRecord(Record{Name: "p-1", Status: StatusPending, Context: "kind-p-1"}); err == nil {
		t.Fatal("WriteRecord succeeded despite the write failing mid-staging")
	}

	rec, found, err := store.Record("p-1")
	if err != nil || !found || rec.Status != StatusComplete {
		t.Fatalf("the previous record did not survive the failed write: (%+v, %v, %v)", rec, found, err)
	}
	if after, rerr := os.ReadFile(store.recordPath("p-1")); rerr != nil || string(after) != string(before) {
		t.Errorf("record.json changed across the failed write: (%q, %v)", after, rerr)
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
		t.Errorf("the cluster directory holds %q after the failed write, want exactly %q (no staging file left behind)", names, want)
	}
}
