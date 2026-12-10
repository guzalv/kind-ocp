//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guzalv/kind-ocp/config"
)

// daemonFullBytes is the reclaimable-bytes ceiling the heavyweight
// integration suite runs under. Calibration: the 2026-12-10 suite ran
// with 64.34 GB of reclaimable Docker artifacts and a 1-second image
// build stretched to 10m04s — every late failure that day traced to
// that thrashing. Raise it only with a recorded run above it.
const daemonFullBytes = 16 << 30

// daemonQueryTimeout bounds every preflight exchange with the Docker
// CLI, requireDocker's `docker info` included: this gate runs once,
// before hours of work, and each query on even a busy daemon answers
// in about a second — only a wedged one crosses the bound, and it
// fails the gate closed instead of hanging the first gated test.
const daemonQueryTimeout = 30 * time.Second

// integrationPrefixTag is the container-name family randomPrefix draws
// from: any container carrying it outlived the integration run that
// created it. config.DefaultPrefix is the other family checked; any
// other prefix a consumer chose is out of scope by design.
const integrationPrefixTag = "kindocp-it"

var (
	daemonPreflightOnce sync.Once
	daemonPreflightErr  error
)

// requireCleanDaemon is the heavyweight gates' preflight. It runs
// once per test binary — the first cluster-creating test to reach it
// pays at most two cheap docker CLI queries, and every later caller
// shares the verdict: a cached failure refails each one with the same
// message instead of re-querying a daemon that first failure already
// rejected. It fails, never mutates: both daemon problems it detects
// carry a named remedy, and a query that cannot answer — error, or
// wedged past daemonQueryTimeout — fails closed rather than guess.
// requireDocker keeps the local no-Docker skip; this gate then
// refuses to start hours of cluster work beside a leftover it
// already knows will starve it — the 2026-12-09 run's next suite
// lost its peak-memory tests to exactly that.
func requireCleanDaemon(t *testing.T) {
	t.Helper()
	daemonPreflightOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), daemonQueryTimeout)
		defer cancel()
		daemonPreflightErr = runDaemonPreflight(ctx)
	})
	if daemonPreflightErr != nil {
		t.Fatal(daemonPreflightErr)
	}
}

// runDaemonPreflight is the once-per-binary verdict's body: the
// orphan check first, the store check only on a clean container list.
// An orphan is decisive on its own — it names its remedy, and the
// suite would refuse even on an empty store — so the preflight never
// waits on `docker system df` (seconds on a stalled daemon, unbounded
// on a wedged one) to report it.
func runDaemonPreflight(ctx context.Context) error {
	if err := checkOrphanedClusters(ctx); err != nil {
		return err
	}
	return checkDaemonHeadroom(ctx)
}

// checkOrphanedClusters fails when the daemon holds any container —
// stopped or running — under kind-ocp's own name families: the CLI's
// default prefix and this suite's random one. The orphan's cost is
// live evidence, not theory: on 2026-12-09 four orphans from a
// pin-death run held ~6-7 of the 7.65 GiB daemon.
func checkOrphanedClusters(ctx context.Context) error {
	out, err := dockerOutput(ctx, "ps", "-a", "--format", "{{.Names}}")
	if err != nil {
		return fmt.Errorf("listing the daemon's containers (docker ps -a): %w — the preflight fails closed rather than guess; fix the daemon and re-run", err)
	}
	suiteFamily := integrationPrefixTag + "-"
	defaultFamily := config.DefaultPrefix + "-"
	var orphans, remedies []string
	for _, name := range strings.Fields(out) {
		var prefix string
		switch {
		case strings.HasPrefix(name, suiteFamily):
			orphans = append(orphans, name)
			// randomPrefix is integrationPrefixTag-<8 hex>, so the
			// run's full kind-ocp prefix is the first three name
			// segments of any container it left behind.
			if segs := strings.Split(name, "-"); len(segs) >= 4 {
				prefix = strings.Join(segs[:3], "-")
			} else {
				prefix = name
			}
		case strings.HasPrefix(name, defaultFamily):
			orphans = append(orphans, name)
			prefix = config.DefaultPrefix
		default:
			continue
		}
		remedy := fmt.Sprintf("kind-ocp delete --config '' --prefix %s", prefix)
		if !slices.Contains(remedies, remedy) {
			remedies = append(remedies, remedy)
		}
	}
	if len(orphans) == 0 {
		return nil
	}
	return fmt.Errorf(
		"the Docker daemon holds leftover kind-ocp containers: %s\n"+
			"  a concurrently running kind-ocp suite or example may own them — check before deleting\n"+
			"  reclaim them first: %s\n"+
			"  (the 2026-12-09 recorded cost: four orphans held ~6-7 of the 7.65 GiB daemon and starved the next suite's peak-memory tests)",
		strings.Join(orphans, ", "), strings.Join(remedies, "; "))
}

// checkDaemonHeadroom fails when the daemon's reclaimable store is
// over daemonFullBytes: the suite's image builds then thrash the
// disk (the 2026-12-10 evidence: 64.34 GB reclaimable, a 1-second
// build stretched to 10m04s). The sum is over every `docker system
// df` type — volumes included. But a bare `docker volume prune`
// releases only anonymous volumes, so when the bulk sits in unused
// named ones the generic prune commands reclaim nothing: the remedy
// then names the targeted path — `docker system df -v` to list
// them, `docker volume rm <name>` for each confirmed disposable —
// never an unconditional named-volume prune on a shared daemon.
func checkDaemonHeadroom(ctx context.Context) error {
	out, err := dockerOutput(ctx, "system", "df", "--format", "{{.Type}}\t{{.Reclaimable}}")
	if err != nil {
		return fmt.Errorf("reading the store's reclaimable sizes (docker system df): %w — the preflight fails closed rather than guess; fix the daemon and re-run", err)
	}
	var rows []string
	total := 0.0
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 2 {
			return fmt.Errorf("unexpected `docker system df --format` row %q in %q — the preflight fails closed on output it cannot parse", line, strings.TrimSpace(out))
		}
		size, err := parseDockerSize(fields[1])
		if err != nil {
			return fmt.Errorf("row %q: %w", line, err)
		}
		total += size
		rows = append(rows, line)
	}
	if len(rows) == 0 {
		return fmt.Errorf("`docker system df --format` returned no rows in %q — the preflight fails closed on output it cannot parse", strings.TrimSpace(out))
	}
	if total <= daemonFullBytes {
		return nil
	}
	return fmt.Errorf(
		"the Docker store is effectively full: %.0f bytes reclaimable, over the %d-byte (%d GiB) ceiling; by type: %s\n"+
			"  reclaim it first: docker system prune -a and docker builder prune\n"+
			"  if unused volumes are the bulk, a bare `docker volume prune` releases only anonymous volumes: docker system df -v names them — remove only confirmed-disposable ones with docker volume rm <name>\n"+
			"  (the 2026-12-10 recorded cost: 64.34 GB reclaimable stretched a 1-second image build to 10m04s)",
		total, daemonFullBytes, daemonFullBytes>>30, strings.Join(rows, "; "))
}

// parseDockerSize parses a `docker system df` size cell into bytes:
// "1.673GB", "688.6MB", "0B" — docker's optional trailing "(NN%)"
// reclaimable share is ignored. Docker renders decimal prefixes
// (B, kB, MB, GB, TB); anything else is an error, never a guess: a
// future format the parser does not know fails the preflight closed
// instead of undercounting the store.
func parseDockerSize(s string) (float64, error) {
	if i := strings.IndexByte(s, '('); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	units := []struct {
		suffix string
		bytes  float64
	}{
		{"kB", 1e3},
		{"KB", 1e3},
		{"MB", 1e6},
		{"GB", 1e9},
		{"TB", 1e12},
		// Checked last so "GB" is not read as "B".
		{"B", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) && len(s) > len(u.suffix) {
			num, err := strconv.ParseFloat(strings.TrimSpace(s[:len(s)-len(u.suffix)]), 64)
			if err != nil {
				return 0, fmt.Errorf("parsing the size %q: %w", s, err)
			}
			if num < 0 {
				return 0, fmt.Errorf("the size %q is negative", s)
			}
			return num * u.bytes, nil
		}
	}
	return 0, fmt.Errorf("no known docker size unit in %q", s)
}

// dockerOutput runs one docker CLI query under ctx and returns its
// stdout; a wedged daemon is killed at the context's bound instead of
// holding the gate open. The error carries stderr when docker printed
// any.
func dockerOutput(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%v (%s)", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return string(out), nil
}

// TestParseDockerSize pins the accepted `docker system df` size
// shapes, live samples included: "1.673GB (100%)" and "10.69GB
// (100%)" are this daemon's actual 2026-12-10 rendering, and
// "64.34GB (66%)" the recorded full-store day's scale.
func TestParseDockerSize(t *testing.T) {
	for _, c := range []struct {
		in   string
		want float64
	}{
		{"0B", 0},
		{"12B", 12},
		{"104.9kB", 104.9 * 1e3},
		{"688.6MB", 688.6 * 1e6},
		{"1.673GB (100%)", 1.673 * 1e9},
		{"10.69GB (100%)", 10.69 * 1e9},
		{"64.34GB (66%)", 64.34 * 1e9},
		{"3TB", 3 * 1e12},
	} {
		got, err := parseDockerSize(c.in)
		if err != nil || got != c.want {
			t.Errorf("parseDockerSize(%q) = (%v, %v), want (%v, nil)", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "GB", "1.5XB", "(100%)", "-2MB"} {
		if got, err := parseDockerSize(bad); err == nil {
			t.Errorf("parseDockerSize(%q) = %v, want an error", bad, got)
		}
	}
}

// fakeDocker installs a PATH shim answering the preflight's docker
// CLI calls per the given script: the preflight exec's the first
// `docker` on PATH, so each test drives deterministic, stallable
// answers with no daemon at all.
func fakeDocker(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// Prepend, never replace: the shim's own `sleep` still resolves
	// on the real PATH.
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestDaemonPreflightShortCircuitsOnOrphan pins the decisive-orphan
// ordering: with a leftover listed, the preflight reports it and its
// remedy without ever consulting the store — the shim's `system df`
// records being asked, then wedges, and neither may happen, or the
// first gated test burns its watchdog on a stalled query after the
// verdict was already decided.
func TestDaemonPreflightShortCircuitsOnOrphan(t *testing.T) {
	t.Setenv("DF_MARKER", filepath.Join(t.TempDir(), "df-consulted"))
	fakeDocker(t, `#!/bin/sh
case "$1" in
  ps)
    printf 'kindocp-it-0123abcd-1-control-plane\n'
    ;;
  system)
    printf 'consulted\n' >> "$DF_MARKER"
    while :; do :; done
    ;;
  *)
    exit 0
    ;;
esac`)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	err := runDaemonPreflight(ctx)
	if err == nil {
		t.Fatal("runDaemonPreflight = nil error, want the orphan failure")
	}
	if !strings.Contains(err.Error(), "kindocp-it-0123abcd-1-control-plane") ||
		!strings.Contains(err.Error(), "kind-ocp delete --config '' --prefix kindocp-it-0123abcd") {
		t.Errorf("the orphan failure does not name the leftover and its remedy: %v", err)
	}
	if strings.Contains(err.Error(), "effectively full") {
		t.Errorf("the store check ran beside a decisive orphan: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Errorf("the preflight took %s with a decisive orphan listed; the store query was not short-circuited", elapsed)
	}
	if _, statErr := os.Stat(os.Getenv("DF_MARKER")); !os.IsNotExist(statErr) {
		t.Error("the preflight consulted docker system df despite the decisive orphan")
	}
}

// TestDaemonPreflightBoundedQueryFailsClosed pins what the
// short-circuit alone cannot give: a CLI query that never answers is
// killed at the bound handed to it and fails the gate closed with its
// remedy, instead of hanging the first gated test. The wedge is the
// shell process itself (a busy loop, not the `sleep` child a killed
// shell would orphan — an orphan keeps Output's pipe open and
// un-determines the measurement).
func TestDaemonPreflightBoundedQueryFailsClosed(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
case "$1" in
  ps)
    while :; do :; done
    ;;
  *)
    exit 0
    ;;
esac`)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := runDaemonPreflight(ctx)
	if err == nil {
		t.Fatal("runDaemonPreflight = nil error, want the kill at the bound to fail the gate")
	}
	if !strings.Contains(err.Error(), "listing the daemon's containers") ||
		!strings.Contains(err.Error(), "fails closed") {
		t.Errorf("the killed query did not fail closed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("a wedged query held the preflight for %s; the bound must kill it inside the gated test's watchdog", elapsed)
	}
}

// TestDaemonHeadroomNamesVolumeRemedy pins the rejection for the
// store shape this daemon actually hit — reclaimable bulk sitting
// under Local Volumes: 20 GB there must name the remedies that
// release named volumes, because a bare `docker volume prune` removes
// only anonymous ones and would reclaim nothing.
func TestDaemonHeadroomNamesVolumeRemedy(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
case "$1" in
  ps)
    ;;
  system)
    printf 'Local Volumes\t20.00GB (100%%)\n'
    ;;
  *)
    exit 0
    ;;
esac`)
	err := runDaemonPreflight(context.Background())
	if err == nil {
		t.Fatal("runDaemonPreflight = nil error, want the headroom failure")
	}
	if !strings.Contains(err.Error(), "effectively full") ||
		!strings.Contains(err.Error(), "Local Volumes") {
		t.Errorf("the failure does not report the store's state: %v", err)
	}
	if !strings.Contains(err.Error(), "docker system df -v") ||
		!strings.Contains(err.Error(), "docker volume rm") {
		t.Errorf("the remedy does not name the path that releases named volumes: %v", err)
	}
}
