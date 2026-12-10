//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

// daemonPipeGrace is the query bound's grace for a stdout pipe one
// of the docker CLI's descendants inherited: CommandContext's kill
// reaches the CLI process alone, and a pipe it left in a backgrounded
// child would hold Output at EOF until that child itself exits —
// hours past the bound. The grace (exec.Cmd's WaitDelay) closes the
// pipe shortly after the kill instead, so a wedged query's effective
// bound is its deadline plus this grace; a well-behaved query never
// consumes it, because the countdown only starts at the exit or the
// deadline.
const daemonPipeGrace = 500 * time.Millisecond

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
// pin-death run held ~6-7 of the 7.65 GiB daemon. The remedy is
// owner-verified guidance, never a paste-ready command and never a
// prefix inference: a name matching a family does not prove the
// creating run's prefix — a kind-ocp-dev run leaves containers that
// match the default kind-ocp family — and an unpinned delete
// resolves its prefix from KIND_OCP_PREFIX, a config file, then the
// default, so a wrong-shell run selects another live prefix. The
// message therefore requires the creating run's Docker context and
// an explicit, verified prefix and state root, has the operator
// confirm the prefix-wide scope disposable, and offers a dedicated
// daemon whenever ownership or scope cannot be verified.
func checkOrphanedClusters(ctx context.Context) error {
	out, err := dockerOutput(ctx, "ps", "-a", "--format", "{{.Names}}")
	if err != nil {
		return fmt.Errorf("listing the daemon's containers (docker ps -a): %w — the preflight fails closed rather than guess; fix the daemon and re-run", err)
	}
	suiteFamily := integrationPrefixTag + "-"
	defaultFamily := config.DefaultPrefix + "-"
	var orphans []string
	for _, name := range strings.Fields(out) {
		if strings.HasPrefix(name, suiteFamily) || strings.HasPrefix(name, defaultFamily) {
			orphans = append(orphans, name)
		}
	}
	if len(orphans) == 0 {
		return nil
	}
	return fmt.Errorf(
		"the Docker daemon holds leftover kind-ocp containers: %s\n"+
			"  they may belong to a concurrently running kind-ocp suite or example — verify you own them before removing anything\n"+
			"  the names show only the family they matched, never the creating run's prefix — a kind-ocp-dev run leaves containers that match the default kind-ocp family too\n"+
			"  cleanup is prefix-wide: kind-ocp delete removes every generated cluster in the prefix on the daemon its shell targets, and the prefix's whole state directory (kubeconfigs and records) under the state root it resolves\n"+
			"  unpinned, the delete resolves its prefix from KIND_OCP_PREFIX, a config file, then the default — a wrong-shell run selects another live prefix and clears that prefix's clusters and state instead\n"+
			"  the default state root is keyed by prefix, not by Docker context — a delete run in the wrong shell clears this prefix's state for a different daemon\n"+
			"  to reclaim: identify the creating run, and run kind-ocp delete in that run's own Docker context, passing an explicit --prefix and an explicit --state-root you have verified are that run's (its <prefix>/clusters/ names the run's clusters) — confirm the whole prefix-wide scope is disposable first\n"+
			"  cannot verify the run's prefix, the orphans' ownership, or the state root? remove nothing — run the heavy suite on a dedicated daemon instead\n"+
			"  (the 2026-12-09 recorded cost: four orphans held ~6-7 of the 7.65 GiB daemon and starved the next suite's peak-memory tests)",
		strings.Join(orphans, ", "))
}

// checkDaemonHeadroom fails when the daemon's reclaimable store is
// over daemonFullBytes: the suite's image builds then thrash the
// disk (the 2026-12-10 evidence: 64.34 GB reclaimable, a 1-second
// build stretched to 10m04s). The sum is over every `docker system
// df` type — volumes included. The remedy must not destroy what
// this suite does not own: a shared daemon also holds unrelated
// artifacts, `docker system prune -a` removes every stopped
// container on the daemon, `docker builder prune` drops cache
// across the whole builder, and a bare `docker volume prune`
// releases only anonymous volumes. So the message leads with
// `docker system df -v` naming each artifact, removes per artifact
// (`docker container rm`, `docker image rm`, `docker volume rm
// <name>`) only what the operator owns and confirms disposable,
// offers a dedicated daemon when ownership cannot be confirmed,
// and confines the daemon-wide prune to a dedicated disposable
// daemon and the builder prune to a dedicated disposable builder,
// each with its blast radius named.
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
			"  reclaim it first: docker system df -v lists each reclaimable artifact by name and size — remove only ones you own and have confirmed disposable (docker container rm, docker image rm, docker volume rm <name>; a bare `docker volume prune` releases only anonymous volumes)\n"+
			"  build cache has no per-artifact removal: docker builder prune drops cache across the whole builder, other workloads' included, so it belongs only on a dedicated disposable builder\n"+
			"  cannot confirm every artifact is yours? run the suite on a dedicated daemon instead of removing anything\n"+
			"  docker system prune -a removes all stopped containers on the daemon — other workloads' included — so it belongs only on a dedicated disposable daemon\n"+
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
// stdout; a wedged daemon is failed closed at the effective bound —
// the context's deadline killing the CLI process, plus
// daemonPipeGrace closing the stdout pipe a descendant inherited and
// holds open past the kill. The error carries stderr when docker
// printed any.
func dockerOutput(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.WaitDelay = daemonPipeGrace
	out, err := cmd.Output()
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := runDaemonPreflight(ctx)
	if err == nil {
		t.Fatal("runDaemonPreflight = nil error, want the orphan failure")
	}
	if !strings.Contains(err.Error(), "kindocp-it-0123abcd-1-control-plane") ||
		!strings.Contains(err.Error(), "never the creating run's prefix") {
		t.Errorf("the orphan failure does not name the leftover and warn that a family match is not the creating run's prefix: %v", err)
	}
	if strings.Contains(err.Error(), "prefixes involved") {
		t.Errorf("the orphan failure reports inferred prefixes as the creating run's: %v", err)
	}
	if strings.Contains(err.Error(), "kind-ocp delete --config '' --prefix") {
		t.Errorf("the orphan failure issues the unscoped paste-ready delete: %v", err)
	}
	if strings.Contains(err.Error(), "effectively full") {
		t.Errorf("the store check ran beside a decisive orphan: %v", err)
	}
	// Seconds, not tighter: endpoint-security exec vetting can add
	// ~1 s to any shim start; the marker absence below is the proof,
	// this cap only guards promptness.
	if elapsed := time.Since(start); elapsed > 7*time.Second {
		t.Errorf("the preflight took %s with a decisive orphan listed; the store query was not short-circuited", elapsed)
	}
	if _, statErr := os.Stat(os.Getenv("DF_MARKER")); !os.IsNotExist(statErr) {
		t.Error("the preflight consulted docker system df despite the decisive orphan")
	}
}

// TestDaemonPreflightBoundedQueryFailsClosed pins the bound's whole
// chain for a query that never answers: the CLI process is killed at
// the bound, and the stdout pipe it leaves in a backgrounded child —
// Output would otherwise wait on EOF until the child itself exited —
// is closed within daemonPipeGrace. The wedge is a 60 s sleep that
// inherits the pipe, exactly the fd-holding descendant the hazard
// shaped itself as; the shim records the child's pid and the probe
// kills it, so the child cannot outlive the test that wedged with
// it. The bound is seconds, not milliseconds, because
// endpoint-security exec vetting (CrowdStrike Falcon on this fleet)
// delays a spawned shim's first command by ~0.5-1 s about a tenth of
// the time — at a 500 ms bound that delay raced the kill, the sleep
// was never forked, and the pidfile was not there to read. At 5 s
// the stall class cannot decide the test.
func TestDaemonPreflightBoundedQueryFailsClosed(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "wedge-child.pid")
	t.Setenv("WEDGE_PIDFILE", pidfile)
	fakeDocker(t, `#!/bin/sh
case "$1" in
  ps)
    /bin/sleep 60 &
    echo $! > "$WEDGE_PIDFILE"
    wait
    ;;
  *)
    exit 0
    ;;
esac`)
	// The production gate's bound is daemonQueryTimeout on the real
	// daemon; 5 s here proves the same chain without the wait.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := runDaemonPreflight(ctx)
	elapsed := time.Since(start)
	raw, readErr := os.ReadFile(pidfile)
	if readErr != nil {
		t.Fatalf("the wedge never recorded its child: %v (the preflight itself: err=%v, elapsed=%s)", readErr, err, elapsed)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if convErr != nil {
		t.Fatalf("the wedge's recorded child %q is not a pid: %v", raw, convErr)
	}
	if aliveErr := syscall.Kill(pid, 0); aliveErr != nil {
		t.Fatalf("the wedge's child %d is gone; without it alive the pipe-hold is not pinned: %v", pid, aliveErr)
	}
	if killErr := syscall.Kill(pid, syscall.SIGKILL); killErr != nil && killErr != syscall.ESRCH {
		t.Fatalf("killing the wedge's child %d: %v", pid, killErr)
	}
	if err == nil {
		t.Fatal("runDaemonPreflight = nil error, want the kill at the bound to fail the gate")
	}
	if !strings.Contains(err.Error(), "listing the daemon's containers") ||
		!strings.Contains(err.Error(), "fails closed") {
		t.Errorf("the killed query did not fail closed: %v", err)
	}
	// 5 s bound + daemonPipeGrace + exec-vetting slack: the wedge
	// child's own 60 s must never become the gate's clock.
	if elapsed > 8*time.Second {
		t.Errorf("a wedged query held the preflight for %s; the 5 s bound plus the %s grace must close it", elapsed, daemonPipeGrace)
	}
}

// TestDaemonPreflightWedgedStoreQueryFailsClosed pins the store
// half's fail-closed: a clean container list that reaches a wedged
// `docker system df` fails the gate at the bound with the store
// query's remedy — before, only the ps wedge was pinned. The same
// seconds-scale bound as the ps wedge: endpoint-security exec
// vetting delays shim starts ~0.5-1 s at times, and a sub-second
// bound killed the listing query before the store one was reached.
func TestDaemonPreflightWedgedStoreQueryFailsClosed(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
case "$1" in
  ps)
    ;;
  system)
    while :; do :; done
    ;;
  *)
    exit 0
    ;;
esac`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := runDaemonPreflight(ctx)
	if err == nil {
		t.Fatal("runDaemonPreflight = nil error, want the wedged store query to fail the gate")
	}
	if !strings.Contains(err.Error(), "reading the store's reclaimable sizes") ||
		!strings.Contains(err.Error(), "fails closed") {
		t.Errorf("the wedged store query did not fail closed: %v", err)
	}
	// 5 s bound + daemonPipeGrace + exec-vetting slack.
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Errorf("a wedged store query held the preflight for %s; the bound must close it", elapsed)
	}
}

// TestDaemonPreflightFailedVerdictNeverMutates pins the "fails,
// never mutates" invariant exactly: the shim logs every subcommand
// it is asked for, and a verdict that failed on an orphan issues the
// one read that found it — `ps -a --format {{.Names}}` — and nothing
// else: the orphan is decisive, so not even the store query runs,
// and a state change never appears beside the failure.
func TestDaemonPreflightFailedVerdictNeverMutates(t *testing.T) {
	t.Setenv("CALL_LOG", filepath.Join(t.TempDir(), "calls"))
	fakeDocker(t, `#!/bin/sh
printf '%s\n' "$*" >> "$CALL_LOG"
case "$1" in
  ps)
    printf 'kindocp-it-0123abcd-1-control-plane\n'
    ;;
  *)
    exit 0
    ;;
esac`)
	err := runDaemonPreflight(context.Background())
	if err == nil {
		t.Fatal("runDaemonPreflight = nil error, want the orphan failure")
	}
	raw, readErr := os.ReadFile(os.Getenv("CALL_LOG"))
	if readErr != nil {
		t.Fatalf("the shim was never called: %v", readErr)
	}
	// Exactly the orphan listing — one call, no mutations, no store
	// query: anything else in the log is a state change or an extra
	// query this "fails, never mutates" gate must not make.
	want := "ps -a --format {{.Names}}"
	if calls := strings.TrimSpace(string(raw)); calls != want {
		t.Errorf("the failed preflight issued %q — the orphan path's exact call log must be %q", calls, want)
	}
}

// TestDaemonPreflightIgnoresForeignPrefixes pins the gate's contract
// with other tooling on the shared daemon: a container outside
// kind-ocp's two name families is not an orphan, so the orphan check
// passes it by and the verdict comes from the store check alone.
func TestDaemonPreflightIgnoresForeignPrefixes(t *testing.T) {
	t.Setenv("DF_MARKER", filepath.Join(t.TempDir(), "df-consulted"))
	fakeDocker(t, `#!/bin/sh
case "$1" in
  ps)
    printf 'someother-tool-1-control-plane\n'
    ;;
  system)
    printf 'consulted\n' >> "$DF_MARKER"
    printf 'Images\t1.00GB (50%%)\nLocal Volumes\t1.00GB (50%%)\n'
    ;;
  *)
    exit 0
    ;;
esac`)
	err := runDaemonPreflight(context.Background())
	if err != nil {
		t.Fatalf("runDaemonPreflight = %v, want the foreign-prefixed container passed by", err)
	}
	if _, statErr := os.Stat(os.Getenv("DF_MARKER")); statErr != nil {
		t.Error("the store check never ran; the foreign-prefixed container did not pass through the orphan check")
	}
}

// TestDaemonPreflightOrphanRemedyRejectsUnscopedDelete pins the
// orphan remedy's safe shape on the default family, fed the name
// that breaks family-based prefix inference:
// kind-ocp-dev-1-control-plane matches the default kind-ocp family,
// while a kind-ocp-dev-prefixed run leaves exactly that name behind.
// A remedy reporting an inferred prefix of kind-ocp would direct a
// delete scoped to kind-ocp: it clears kind-ocp's state — a live
// run's records, if one exists — while the orphan survives, not
// being of kind-ocp's generated shape. The remedy must stay guidance
// with nothing inferred: no config-suppressing or paste-ready
// command, no family match presented as the run's prefix, the
// unpinned KIND_OCP_PREFIX/config/default resolution named as the
// misselection hazard, the creating run's Docker context plus an
// explicit, verified prefix and state root required, the
// prefix-wide blast radius and the confirm-scope requirement named,
// and a dedicated daemon offered whenever ownership or scope is not
// verifiable.
func TestDaemonPreflightOrphanRemedyRejectsUnscopedDelete(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
case "$1" in
  ps)
    printf 'kind-ocp-dev-1-control-plane\n'
    ;;
  *)
    exit 0
    ;;
esac`)
	err := runDaemonPreflight(context.Background())
	if err == nil {
		t.Fatal("runDaemonPreflight = nil error, want the orphan failure")
	}
	msg := err.Error()
	if !strings.Contains(msg, "kind-ocp-dev-1-control-plane") {
		t.Errorf("the orphan failure does not name the leftover: %v", err)
	}
	if strings.Contains(msg, "kind-ocp delete --config '' --prefix") ||
		strings.Contains(msg, "--config ''") {
		t.Errorf("the orphan remedy is paste-ready or suppresses config lookup: %v", err)
	}
	if strings.Contains(msg, "prefixes involved") {
		t.Errorf("the orphan remedy reports inferred prefixes as the creating run's: %v", err)
	}
	if !strings.Contains(msg, "never the creating run's prefix") ||
		!strings.Contains(msg, "a kind-ocp-dev run") {
		t.Errorf("the orphan remedy does not warn that a family match is not the creating run's prefix: %v", err)
	}
	if !strings.Contains(msg, "KIND_OCP_PREFIX") {
		t.Errorf("the orphan remedy does not name the unpinned prefix resolution that lets a wrong-shell delete select another live prefix: %v", err)
	}
	if !strings.Contains(msg, "an explicit --prefix") ||
		!strings.Contains(msg, "an explicit --state-root") ||
		!strings.Contains(msg, "you have verified") {
		t.Errorf("the orphan remedy does not require an explicit, verified prefix and state root from the creating run: %v", err)
	}
	if !strings.Contains(msg, "every generated cluster in the prefix") ||
		!strings.Contains(msg, "whole state directory") {
		t.Errorf("the orphan remedy does not name the prefix-wide blast radius: %v", err)
	}
	if !strings.Contains(msg, "confirm the whole prefix-wide scope is disposable") {
		t.Errorf("the orphan remedy does not require confirming the prefix-wide scope disposable: %v", err)
	}
	if !strings.Contains(msg, "Docker context") {
		t.Errorf("the orphan remedy does not require the creating run's Docker context: %v", err)
	}
	if !strings.Contains(msg, "dedicated daemon") {
		t.Errorf("the orphan remedy does not offer a dedicated daemon when ownership or scope is unverified: %v", err)
	}
}

// TestDaemonHeadroomNamesVolumeRemedy pins the rejection for the
// store shape this daemon actually hit — reclaimable bulk sitting
// under Local Volumes: 20 GB there must name the remedies that
// release named volumes, because a bare `docker volume prune` removes
// only anonymous ones and would reclaim nothing. The shared daemon
// also holds artifacts this suite does not own, so the message must
// never lead with a daemon-wide prune: `docker system df -v` comes
// first, removal is scoped to artifacts the operator owns and
// confirms disposable, and the prunes are confined with their blast
// radii named — the daemon-wide prune, which drops every stopped
// container on the daemon, to a dedicated disposable daemon; the
// builder prune, which drops cache across the whole builder, out of
// that ownership-scoped removal list and to a dedicated disposable
// builder.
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
	msg := err.Error()
	if !strings.Contains(msg, "effectively full") ||
		!strings.Contains(msg, "Local Volumes") {
		t.Errorf("the failure does not report the store's state: %v", err)
	}
	if !strings.Contains(msg, "docker system df -v") ||
		!strings.Contains(msg, "docker volume rm") {
		t.Errorf("the remedy does not name the path that releases named volumes: %v", err)
	}
	// `docker system df -v` names each artifact, so it must precede
	// every prune mention: a prune leading the remedy reads as the
	// first resort on a shared daemon.
	dfIndex := strings.Index(msg, "docker system df -v")
	if dfIndex < 0 {
		t.Fatalf("the remedy never names docker system df -v: %v", err)
	}
	for _, prune := range []string{"docker system prune -a", "docker builder prune"} {
		i := strings.Index(msg, prune)
		if i < 0 {
			t.Errorf("the remedy never names %s: %v", prune, err)
			continue
		}
		if i < dfIndex {
			t.Errorf("%s precedes the per-artifact listing: %v", prune, err)
		}
	}
	if !strings.Contains(msg, "you own") || !strings.Contains(msg, "confirmed disposable") {
		t.Errorf("the remedy does not scope removal to artifacts the operator owns and confirms disposable: %v", err)
	}
	if !strings.Contains(msg, "all stopped containers") || !strings.Contains(msg, "dedicated disposable daemon") {
		t.Errorf("the daemon-wide prune is not confined to a dedicated disposable daemon with its blast radius named: %v", err)
	}
	// `docker builder prune` drops cache across the whole builder, so
	// it is not a per-artifact removal: the ownership-scoped removal
	// list must not name it, and its own line must confine it to a
	// dedicated disposable builder with the blast radius named.
	scope := strings.Index(msg, "you own and have confirmed disposable")
	if scope < 0 {
		t.Fatalf("the remedy's ownership-scoping wording is missing, so the removal list cannot be checked: %v", err)
	}
	listEnd := strings.Index(msg[scope:], ")")
	if listEnd < 0 {
		t.Fatalf("the ownership-scoped removal list is unterminated: %v", err)
	}
	if strings.Contains(msg[scope:scope+listEnd], "docker builder prune") {
		t.Errorf("`docker builder prune` is named inside the ownership-scoped removal list, but it removes across the whole builder: %v", err)
	}
	if !strings.Contains(msg, "docker builder prune") ||
		!strings.Contains(msg, "across the whole builder") ||
		!strings.Contains(msg, "dedicated disposable builder") {
		t.Errorf("the builder prune is not confined to a dedicated disposable builder with its blast radius named: %v", err)
	}
	// The confinement must sit on the prune's own line: disconnected
	// substring checks could read a contradictory split — the command
	// on one line, its blast radius on another — as scoped.
	var builderLine string
	for _, line := range strings.Split(msg, "\n") {
		if strings.Contains(line, "docker builder prune") {
			builderLine = line
			break
		}
	}
	if builderLine == "" {
		t.Fatalf("the remedy has no docker builder prune line: %v", err)
	}
	if !strings.Contains(builderLine, "across the whole builder") ||
		!strings.Contains(builderLine, "so it belongs only on a dedicated disposable builder") {
		t.Errorf("the builder prune's confinement is not on the same line as the command: %q", builderLine)
	}
}
