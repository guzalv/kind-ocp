package crane

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/internal/crane/cranetest"
)

// The bundle-read tests are hermetic: the crane runner is an inline
// closure, and no network is touched. They pin the strict export
// reading and the pull-then-export sequencing.

// TestReadBundleFiles pins the export reading: only regular files
// under manifests/ are carried, keyed by their stripped path.
func TestReadBundleFiles(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	cranetest.WriteTarDir(t, tw, "manifests")
	cranetest.WriteTarFile(t, tw, "manifests/a.yaml", "a: 1\n")
	cranetest.WriteTarFile(t, tw, "metadata/annotations.yaml", "annotations: {}\n")
	cranetest.WriteTarFile(t, tw, "tests/scorecard/config.yaml", "z: 3")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := readBundleFiles(buf.Bytes())
	if err != nil {
		t.Fatalf("readBundleFiles: %v", err)
	}
	if len(files) != 1 || string(files["a.yaml"]) != "a: 1\n" {
		t.Errorf("files = %v, want only manifests/a.yaml", files)
	}
}

// TestReadBundleFilesRefusesMalformedArchives pins the strict read:
// garbage, a truncated entry, a duplicate entry name, and a missing
// end marker are all refused.
func TestReadBundleFilesRefusesMalformedArchives(t *testing.T) {
	if _, err := readBundleFiles([]byte("this is not a tarball at all")); err == nil {
		t.Error("readBundleFiles accepted garbage, want the refusal")
	}

	// A valid archive cut mid-entry: the header survives, the entry's
	// data does not.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	cranetest.WriteTarFile(t, tw, "manifests/a.yaml", strings.Repeat("a", 2048))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := readBundleFiles(buf.Bytes()[:700]); err == nil {
		t.Error("readBundleFiles accepted a truncated entry, want the refusal")
	}

	// Two entries claiming one name are an ambiguity.
	var dup bytes.Buffer
	tw = tar.NewWriter(&dup)
	cranetest.WriteTarFile(t, tw, "manifests/a.yaml", "first")
	cranetest.WriteTarFile(t, tw, "manifests/a.yaml", "second")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := readBundleFiles(dup.Bytes()); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("readBundleFiles on a duplicate entry = %v, want the twice refusal", err)
	}

	// Go's tar reader accepts an archive cut at a header boundary or
	// after a single zero block as EOF; both must fail here.
	full := cranetest.ExportTarball(t, map[string]string{"manifests/a.yaml": "a: 1"})
	if len(full) != 2048 || !allZeros(full[len(full)-1024:]) {
		t.Fatalf("the fixture is %d bytes and does not end in two zero blocks; fix the fixture", len(full))
	}
	for name, archive := range map[string][]byte{
		"cut at a header boundary": full[:len(full)-1024],
		"one zero block":           full[:len(full)-512],
		"garbage after the marker": append(append([]byte{}, full...), "garbage"...),
	} {
		if _, err := readBundleFiles(archive); err == nil || !strings.Contains(err.Error(), "end marker") {
			t.Errorf("readBundleFiles on %s = %v, want the end-marker refusal", name, err)
		}
	}

	padded := append(append([]byte{}, full...), make([]byte, 512)...)
	if files, err := readBundleFiles(padded); err != nil || len(files) != 1 {
		t.Errorf("readBundleFiles on a zero-padded archive = %v, %v; want it accepted", files, err)
	}
}

// TestPullAndExportBundlePullsBeforeExporting pins the read path:
// pull writes a local archive first, and only then does the export
// unpack exactly that archive from stdin — no registry read between
// the two.
func TestPullAndExportBundlePullsBeforeExporting(t *testing.T) {
	digestRef := "quay.io/org/repo@sha256:" + strings.Repeat("a", 64)
	manifestTar := cranetest.ExportTarball(t, map[string]string{"manifests/a.yaml": "a: 1"})

	var calls []string
	var exportStdin []byte
	var pullPath string
	runner := func(_ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		switch args[0] {
		case "pull":
			if len(args) != 3 || args[1] != digestRef {
				t.Errorf("pull args = %q, want the direct digest reference %q and the archive path", args, digestRef)
			}
			pullPath = args[2]
			return nil, os.WriteFile(pullPath, []byte("pulled archive"), 0o644)
		case "export":
			var err error
			if exportStdin, err = io.ReadAll(stdin); err != nil {
				t.Fatalf("reading the fake export's stdin: %v", err)
			}
			return manifestTar, nil
		}
		return nil, fmt.Errorf("unexpected crane call: %q", args)
	}

	files, err := PullAndExportBundle(context.Background(), runner, digestRef)
	if err != nil {
		t.Fatalf("PullAndExportBundle: %v", err)
	}
	if len(calls) != 2 || !strings.HasPrefix(calls[0], "pull "+digestRef+" ") || calls[1] != "export - -" {
		t.Errorf("crane calls = %q, want the direct pull then `export - -`", calls)
	}
	if string(exportStdin) != "pulled archive" {
		t.Errorf("the export read %q from stdin, want exactly the archive the pull wrote", exportStdin)
	}
	if len(files) != 1 || string(files["a.yaml"]) != "a: 1" {
		t.Errorf("files = %v, want the fake export's manifest set", files)
	}
	if _, err := os.Stat(pullPath); !os.IsNotExist(err) {
		t.Errorf("the pulled archive %s survived the run: %v", pullPath, err)
	}
}

// TestPullAndExportBundleRefusesAFailedPull pins the failure
// sequencing: a failed pull — a blob checksum mismatch inside crane
// surfaces exactly as one — must fail the run before the export is
// ever asked for.
func TestPullAndExportBundleRefusesAFailedPull(t *testing.T) {
	var calls []string
	runner := func(_ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "pull" {
			return nil, errors.New("crane pull quay.io/org/repo@sha256…: exit status 1: error verifying sha256 checksum after reading 2048 bytes")
		}
		return nil, fmt.Errorf("unexpected crane call: %q", args)
	}

	digestRef := "quay.io/org/repo@sha256:" + strings.Repeat("a", 64)
	if _, err := PullAndExportBundle(context.Background(), runner, digestRef); err == nil {
		t.Fatal("PullAndExportBundle accepted a failed pull, want the refusal")
	}
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "pull ") {
		t.Errorf("crane calls = %q, want the failed pull and nothing after it", calls)
	}
}
