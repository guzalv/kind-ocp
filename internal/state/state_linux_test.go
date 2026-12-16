//go:build linux

package state

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"syscall"
	"testing"
)

// The probe's guard: only the subprocess re-exec runs the real body.
const midWriteFailureProbeEnv = "KINDOCP_STATE_MID_WRITE_FAILURE_PROBE"

// The write half of the atomic replace, probed past the staging file's
// creation: the record's bytes fail against the process's lowered
// file-size limit while the staging file exists, so only the deferred
// remove can clean it up. The previous record must survive intact and
// readable, and no staging file may remain. Linux-only: the probe
// lowers RLIMIT_FSIZE, whose set/restore semantics differ elsewhere.
//
// The probe runs in a subprocess because the lowered limit is
// process-wide: under plain `go test` the testing framework writes a
// per-open/getenv log (testlog) in this process, and any such write
// over the 8-byte limit fails the whole package with "testing: can't
// write ... testlog.txt: file too large" even though every test
// passed (nightly 49682070538). The child re-execs this binary
// without the framework's testlog flag, so the limit poisons nothing
// but the child. `-count=1` masks the failure the same way, which is
// why local runs never caught it.
func TestWriteRecordMidWriteFailureLeavesNoStagingFile(t *testing.T) {
	if os.Getenv(midWriteFailureProbeEnv) == "1" {
		writeRecordMidWriteFailureLeavesNoStagingFile(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWriteRecordMidWriteFailureLeavesNoStagingFile$", "-test.timeout=60s")
	cmd.Env = append(os.Environ(), midWriteFailureProbeEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the subprocess probe failed: %v\n%s", err, out)
	}
}

func writeRecordMidWriteFailureLeavesNoStagingFile(t *testing.T) {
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
