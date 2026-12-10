//go:build integration

package integration

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/guzalv/kind-ocp/config"
)

// daemonFullBytes is the reclaimable-bytes ceiling the heavyweight
// integration suite runs under. Calibration: the 2026-12-10 suite ran
// with 64.34 GB of reclaimable Docker artifacts and a 1-second image
// build stretched to 10m04s — every late failure that day traced to
// that thrashing. Raise it only with a recorded run above it.
const daemonFullBytes = 16 << 30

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
// pays two cheap docker CLI queries, and every later caller shares
// the verdict: a cached failure refails each one with the same
// message instead of re-querying a daemon that first failure already
// rejected. It fails, never mutates: both daemon problems it detects
// carry a named remedy, and a query that cannot answer fails closed
// rather than guess. requireDocker keeps the local no-Docker skip;
// this gate then refuses to start hours of cluster work beside a
// leftover it already knows will starve it — the 2026-12-09 run's
// next suite lost its peak-memory tests to exactly that.
func requireCleanDaemon(t *testing.T) {
	t.Helper()
	daemonPreflightOnce.Do(func() {
		daemonPreflightErr = errors.Join(checkOrphanedClusters(), checkDaemonHeadroom())
	})
	if daemonPreflightErr != nil {
		t.Fatal(daemonPreflightErr)
	}
}

// checkOrphanedClusters fails when the daemon holds any container —
// stopped or running — under kind-ocp's own name families: the CLI's
// default prefix and this suite's random one. The orphan's cost is
// live evidence, not theory: on 2026-12-09 four orphans from a
// pin-death run held ~6-7 of the 7.65 GiB daemon.
func checkOrphanedClusters() error {
	out, err := dockerOutput("ps", "-a", "--format", "{{.Names}}")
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
// df` type — volumes included, so the remedy names volume pruning
// too: `docker system prune -a` does not touch them.
func checkDaemonHeadroom() error {
	out, err := dockerOutput("system", "df", "--format", "{{.Type}}\t{{.Reclaimable}}")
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
			"  reclaim it first: docker system prune -a; docker volume prune; docker builder prune\n"+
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

// dockerOutput runs one docker CLI query and returns its stdout. The
// error carries stderr when docker printed any.
func dockerOutput(args ...string) (string, error) {
	out, err := exec.Command("docker", args...).Output()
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
