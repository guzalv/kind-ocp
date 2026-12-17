package kind

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stackrox/kind-ocp/internal/fscheck"
	"github.com/stackrox/kind-ocp/provider"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
	"sigs.k8s.io/kind/pkg/cluster"
	kindlog "sigs.k8s.io/kind/pkg/log"
)

// User-facing progress (level 0 and below) must be visible, while
// kind's verbose detail (V(1)+, including the raw kubeadm config with
// the bootstrap token at V(2)) must never reach the log.
func TestKindLoggerVerbosityBoundary(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	adapter := kindLogger{log: logger}

	if !adapter.V(kindLevelInfo).Enabled() {
		t.Error("V(info) must be enabled: kind's ordinary progress is user-facing")
	}
	adapter.V(kindLevelInfo).Info("creating cluster")
	adapter.V(kindLevelInfo).Infof("node %s ready", "cp")
	if !strings.Contains(buf.String(), "creating cluster") || !strings.Contains(buf.String(), "node cp ready") {
		t.Errorf("progress output missing from the log: %q", buf.String())
	}

	adapter.Warn("a warning")
	adapter.Errorf("an error %d", 42)
	if !strings.Contains(buf.String(), "a warning") || !strings.Contains(buf.String(), "an error 42") {
		t.Errorf("warn/error output missing from the log: %q", buf.String())
	}

	for _, level := range []kindlog.Level{1, 2, 3, 7} {
		if adapter.V(level).Enabled() {
			t.Errorf("V(%d) must be disabled: verbose kind output can contain credential material", level)
		}
	}
	buf.Reset()
	adapter.V(2).Infof("kubeadm config %s", "with-bootstrap-token")
	adapter.V(3).Info("kubeadm init output")
	if buf.Len() != 0 {
		t.Errorf("verbose output leaked into the log: %q", buf.String())
	}
}

// privateDir returns a 0700 directory, the shape of a cluster state
// directory: t.TempDir() is 0755 on some platforms, fine for ancestors
// but not for a credential's containing directory.
func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// verifyKubeconfig must verify what kind actually wrote (kind merges
// into an existing destination and would create a missing directory
// 0755) and never repair: a corrective chmod is itself a write to an
// unverified file.
func TestVerifyKubeconfig(t *testing.T) {
	t.Run("refuses a permissive file instead of repairing it", func(t *testing.T) {
		dir := privateDir(t)
		path := filepath.Join(dir, "kubeconfig")
		if err := os.WriteFile(path, []byte("cfg"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		err := verifyKubeconfig(path)
		if err == nil || !strings.Contains(err.Error(), "mode") {
			t.Fatalf("verifyKubeconfig(0644 in a 0700 dir) = %v, want a mode rejection", err)
		}
		// Repair would be a write to an unverified destination.
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if perm := info.Mode().Perm(); perm != 0o644 {
			t.Errorf("kubeconfig perms = %o, want 0644 unchanged (no repair)", perm)
		}
	})

	t.Run("rejects a permissive containing directory", func(t *testing.T) {
		// A non-private directory around a credential is refused,
		// whatever wrote the file.
		dir := t.TempDir()
		shared := filepath.Join(dir, "shared")
		if err := os.Mkdir(shared, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(shared, "kubeconfig")
		if err := os.WriteFile(path, []byte("cfg"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := verifyKubeconfig(path)
		if err == nil || !strings.Contains(err.Error(), "kubeconfig directory") {
			t.Fatalf("verifyKubeconfig(0600 in a 0755 dir) = %v, want a directory rejection", err)
		}
	})

	t.Run("rejects a symlinked kubeconfig without touching the target", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("cfg"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "kubeconfig")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		err := verifyKubeconfig(link)
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("verifyKubeconfig(symlink) = %v, want a symlink rejection", err)
		}
		// The refusal must not touch the target (an earlier revision
		// chmod'ed the destination before rejecting it).
		info, statErr := os.Stat(target)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("target perms = %o, want 0600 unchanged (no external mutation)", perm)
		}
		if b, rerr := os.ReadFile(target); rerr != nil || string(b) != "cfg" {
			t.Errorf("target content = (%q, %v), want it preserved", b, rerr)
		}
	})

	t.Run("rejects a missing file", func(t *testing.T) {
		err := verifyKubeconfig(filepath.Join(t.TempDir(), "absent"))
		if err == nil {
			t.Fatal("verifyKubeconfig(absent) must fail")
		}
	})

	t.Run("empty path is a no-op", func(t *testing.T) {
		if err := verifyKubeconfig(""); err != nil {
			t.Errorf("verifyKubeconfig(\"\") = %v, want nil", err)
		}
	})

	t.Run("private file in a private directory passes", func(t *testing.T) {
		path := filepath.Join(privateDir(t), "kubeconfig")
		if err := os.WriteFile(path, []byte("cfg"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := verifyKubeconfig(path); err != nil {
			t.Errorf("verifyKubeconfig(0600 in 0700) = %v, want nil", err)
		}
	})
}

// dockerRecorder stands in for the Docker CLI: it records every
// invocation and answers from an injected responder, so the
// regressions assert the exact argv without a daemon.
type dockerRecorder struct {
	mu      sync.Mutex
	calls   [][]string
	respond func(ctx context.Context, args []string) ([]byte, error)
}

func (r *dockerRecorder) run(ctx context.Context, args ...string) ([]byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), args...))
	respond := r.respond
	r.mu.Unlock()
	if respond != nil {
		return respond(ctx, append([]string(nil), args...))
	}
	return nil, nil
}

func (r *dockerRecorder) recorded() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.calls...)
}

// testContextName is the context name the verified-delete subtests'
// recorders resolve for the pin, standing in for the CLI's own
// resolution of the active context.
const testContextName = "kindocp-test-ctx"

// pinnedSubcommand returns the docker subcommand of an invocation
// pinned to the test context, or "" when the call is not pinned to
// it — an unpinned call, or one pinned any other way, then lands in
// the responder's unexpected-call error, argv and all, so the pin is
// asserted on every call by construction.
func pinnedSubcommand(args []string) string {
	if len(args) < 3 || args[0] != "--context" || args[1] != testContextName {
		return ""
	}
	return args[2]
}

// resolvingRecorder answers the pin resolution (docker context
// inspect) with the test context and hands every other call to
// respond, so a subtest scripts only the pinned selection, removal,
// and confirmation. A resolution that never runs, or a call the pin
// did not reach, lands in respond's unexpected-call error, argv and
// all — the pin is asserted on every call by construction.
func resolvingRecorder(respond func(ctx context.Context, args []string) ([]byte, error)) *dockerRecorder {
	return &dockerRecorder{respond: func(ctx context.Context, args []string) ([]byte, error) {
		if reflect.DeepEqual(args, []string{"context", "inspect", "--format", "{{.Name}}"}) {
			return []byte(testContextName + "\n"), nil
		}
		return respond(ctx, args)
	}}
}

// TestProbeTCPFromNodePassesEndpointAsArgv: the endpoint is the one
// thing here an untrusted cluster controls, so no byte of it may be
// parsed as shell language — the script is a constant and the address
// and port arrive as bash's quoted positional parameters.
func TestProbeTCPFromNodePassesEndpointAsArgv(t *testing.T) {
	rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
		switch args[0] {
		case "ps":
			return []byte(verifiedControlPlaneID + "\n"), nil
		case "exec":
			return []byte("connected\n"), nil
		}
		return nil, fmt.Errorf("unexpected docker call %v", args)
	}}
	p := &Provisioner{log: slog.Default(), docker: rec.run}
	addr := netip.MustParseAddr("10.42.0.7")
	if err := p.ProbeTCPFromNode(context.Background(), "c1", addr, 31005); err != nil {
		t.Fatalf("ProbeTCPFromNode = %v, want success", err)
	}
	calls := rec.recorded()
	if len(calls) != 2 {
		t.Fatalf("docker calls = %v, want exactly the lookup and the exec", calls)
	}

	// The lookup: one docker ps, by kind's cluster and role labels.
	wantPS := []string{
		"ps",
		"--no-trunc",
		"--filter", "label=io.x-k8s.kind.cluster=c1",
		"--filter", "label=io.x-k8s.kind.role=control-plane",
		"--format", "{{.ID}}",
	}
	if !reflect.DeepEqual(calls[0], wantPS) {
		t.Errorf("lookup argv = %v, want %v", calls[0], wantPS)
	}

	// Non-privileged, against the looked-up container.
	exec := calls[1]
	if exec[0] != "exec" || exec[1] != verifiedControlPlaneID {
		t.Errorf("exec argv = %v, want it against the looked-up container ID", exec)
	}
	for _, arg := range exec {
		if arg == "--privileged" {
			t.Errorf("exec argv %v requests --privileged; a TCP connect needs no privileges", exec)
		}
	}
	scriptAt := -1
	for i, arg := range exec {
		if arg == connectScript {
			scriptAt = i
			break
		}
	}
	if scriptAt < 0 {
		t.Fatalf("exec argv = %v, want the static script verbatim", exec)
	}
	wantTail := []string{"connect", "10.42.0.7", "31005"}
	if tail := exec[scriptAt+1:]; !reflect.DeepEqual(tail, wantTail) {
		t.Errorf("argv after the script = %v, want the endpoint as separate elements %v", tail, wantTail)
	}

	// The script reaches the endpoint only through quoted positional
	// parameters.
	if strings.Contains(connectScript, "10.42.0.7") || strings.Contains(connectScript, "31005") {
		t.Errorf("the script text interpolates the endpoint: %q", connectScript)
	}
	for _, quoted := range []string{`"$1"`, `"$2"`} {
		if !strings.Contains(connectScript, quoted) {
			t.Errorf("the script must reach the endpoint through %s: %q", quoted, connectScript)
		}
	}
	// Each attempt is its own bash, so the bound reaches the connect.
	if !strings.Contains(connectScript, "timeout 2 bash -c") {
		t.Errorf("the script must bound each attempt: %q", connectScript)
	}
}

// TestProbeTCPFromNodeRefusesUnsafeEndpoints: a scoped address (whose
// zone text is arbitrary) and an out-of-range port are refused before
// Docker is invoked at all; the hostile zone here is a live command
// substitution.
func TestProbeTCPFromNodeRefusesUnsafeEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name string
		addr netip.Addr
		port int
	}{
		{"scoped address", netip.MustParseAddr("fe80::1%eth0"), 6443},
		{"hostile zone", netip.MustParseAddr("fe80::1%$(touch /tmp/pwned)"), 6443},
		{"port zero", netip.MustParseAddr("10.42.0.7"), 0},
		{"port above the range", netip.MustParseAddr("10.42.0.7"), 65536},
		{"negative port", netip.MustParseAddr("10.42.0.7"), -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &dockerRecorder{}
			p := &Provisioner{log: slog.Default(), docker: rec.run}
			err := p.ProbeTCPFromNode(context.Background(), "c1", tc.addr, tc.port)
			if err == nil {
				t.Fatalf("ProbeTCPFromNode(%s, %d) = nil, want a refusal", tc.addr, tc.port)
			}
			if calls := rec.recorded(); len(calls) != 0 {
				t.Errorf("docker calls = %v, want none before the endpoint validated", calls)
			}
		})
	}
}

// TestProbeTCPFromNodeCancelledLookupStartsNoExec: a Docker lookup
// that ends cancelled fails the probe without starting the exec; both
// invocations run under the context, so a stalled Docker CLI is killed
// rather than out-waited.
func TestProbeTCPFromNodeCancelledLookupStartsNoExec(t *testing.T) {
	t.Run("cancelled mid-lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rec := &dockerRecorder{respond: func(c context.Context, args []string) ([]byte, error) {
			if args[0] != "ps" {
				t.Errorf("docker %v ran after the lookup was cancelled; the exec must not start", args)
				return nil, nil
			}
			cancel()   // the cancellation lands mid-lookup
			<-c.Done() // the stalled CLI is ended by the context
			return nil, c.Err()
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.ProbeTCPFromNode(ctx, "c1", netip.MustParseAddr("10.42.0.7"), 6443)
		if err == nil || !strings.Contains(err.Error(), "control-plane container") {
			t.Fatalf("ProbeTCPFromNode = %v, want the failed lookup named", err)
		}
		calls := rec.recorded()
		if len(calls) != 1 || calls[0][0] != "ps" {
			t.Errorf("docker calls = %v, want exactly the cancelled lookup", calls)
		}
	})
	t.Run("cancelled at entry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rec := &dockerRecorder{}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		if err := p.ProbeTCPFromNode(ctx, "c1", netip.MustParseAddr("10.42.0.7"), 6443); err == nil {
			t.Fatal("ProbeTCPFromNode with a cancelled context = nil, want the context error")
		}
		if calls := rec.recorded(); len(calls) != 0 {
			t.Errorf("docker calls = %v, want none under a cancelled context", calls)
		}
	})
}

// fullContainerID builds a realistic Docker container ID from a
// 16-character hex block: 64 lowercase hex characters, exactly what
// docker ps --no-trunc reports and what the verified boundary accepts.
func fullContainerID(block string) string {
	return strings.Repeat(block, 4)
}

// The full IDs the argv tests use: one control plane, one worker, and
// a prefix-shaped truncated form of the control plane's.
var (
	verifiedControlPlaneID = fullContainerID("0123456789abcdef")
	verifiedWorkerID       = fullContainerID("fedcba9876543210")
	truncatedControlPlane  = verifiedControlPlaneID[:12]
)

// TestControlPlaneContainerID pins the delete proof's identity lookup:
// one docker ps by kind's labels — stopped containers included, because
// kind lists stopped clusters as candidates and a stopped cluster is
// still deletable — and nothing else. The probe paths keep the
// stricter running-only lookup.
func TestControlPlaneContainerID(t *testing.T) {
	t.Run("the lookup includes stopped containers and reports the full ID", func(t *testing.T) {
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			if args[0] != "ps" {
				return nil, fmt.Errorf("unexpected docker call %v", args)
			}
			return []byte(verifiedControlPlaneID + "\n"), nil
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		id, err := p.ControlPlaneContainerID(context.Background(), "c1")
		if err != nil {
			t.Fatalf("ControlPlaneContainerID = %v, want success", err)
		}
		if id != verifiedControlPlaneID {
			t.Errorf("id = %q, want the full container ID docker reported", id)
		}
		wantPS := []string{
			"ps",
			"-a",
			"--no-trunc",
			"--filter", "label=io.x-k8s.kind.cluster=c1",
			"--filter", "label=io.x-k8s.kind.role=control-plane",
			"--format", "{{.ID}}",
		}
		calls := rec.recorded()
		if len(calls) != 1 || !reflect.DeepEqual(calls[0], wantPS) {
			t.Fatalf("docker calls = %v, want exactly %v", calls, wantPS)
		}
	})
	t.Run("a cluster with no control-plane container fails naming it", func(t *testing.T) {
		rec := &dockerRecorder{respond: func(_ context.Context, _ []string) ([]byte, error) {
			return []byte("\n"), nil
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		_, err := p.ControlPlaneContainerID(context.Background(), "c1")
		if err == nil || !strings.Contains(err.Error(), `kind cluster "c1"`) {
			t.Fatalf("ControlPlaneContainerID over an empty answer = %v, want the cluster named", err)
		}
	})
	t.Run("a cancelled context starts no lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rec := &dockerRecorder{}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		if _, err := p.ControlPlaneContainerID(ctx, "c1"); err == nil {
			t.Fatal("ControlPlaneContainerID with a cancelled context = nil, want the context error")
		}
		if calls := rec.recorded(); len(calls) != 0 {
			t.Errorf("docker calls = %v, want none under a cancelled context", calls)
		}
	})
}

// TestList pins the preflight's cluster listing: one context-aware
// `docker ps` performing kind's own selection (the cluster label,
// stopped containers included, names read from the label), deduped
// and sorted — never kind's own ListClusters, which ignores its
// context, so a stalled daemon would block every caller indefinitely.
func TestList(t *testing.T) {
	t.Run("one ps by kind's labels, names deduped and sorted verbatim", func(t *testing.T) {
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			if args[0] != "ps" {
				return nil, fmt.Errorf("unexpected docker call %v", args)
			}
			// A label value carrying whitespace is a distinct cluster
			// name to kind's own exists; it must survive verbatim.
			return []byte("c2\nc1\nc2\n\n  c1  \n"), nil
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		names, err := p.List(context.Background())
		if err != nil {
			t.Fatalf("List = %v, want success", err)
		}
		if want := []string{"  c1  ", "c1", "c2"}; !reflect.DeepEqual(names, want) {
			t.Errorf("names = %v, want %v (label values kept verbatim)", names, want)
		}
		wantPS := []string{
			"ps",
			"-a",
			"--filter", "label=io.x-k8s.kind.cluster",
			"--format", `{{.Label "io.x-k8s.kind.cluster"}}`,
		}
		calls := rec.recorded()
		if len(calls) != 1 || !reflect.DeepEqual(calls[0], wantPS) {
			t.Fatalf("docker calls = %v, want exactly %v", calls, wantPS)
		}
	})
	t.Run("a shorter caller deadline cuts the listing", func(t *testing.T) {
		// This exercises the caller's bound flowing through; the
		// listing's own bound is asserted next under a background
		// parent.
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		rec := &dockerRecorder{respond: func(ctx context.Context, _ []string) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		started := time.Now()
		_, err := p.List(ctx)
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("List returned after %v behind a stalled daemon, want the short deadline to cut it", elapsed)
		}
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("List behind a stalled daemon = %v, want the wrapped deadline error", err)
		}
	})
	t.Run("the runner receives the listing's own deadline under a background parent", func(t *testing.T) {
		// A background caller bounds nothing: the listing must hand
		// the runner its own short deadline, or a stalled daemon
		// would hang every caller that has no deadline of its own.
		var deadline time.Time
		var bounded bool
		rec := &dockerRecorder{respond: func(ctx context.Context, _ []string) ([]byte, error) {
			deadline, bounded = ctx.Deadline()
			return []byte("c1\n"), nil
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		if _, err := p.List(context.Background()); err != nil {
			t.Fatalf("List = %v, want success", err)
		}
		if !bounded {
			t.Fatal("the listing runner received no deadline under a background parent")
		}
		if remaining := time.Until(deadline); remaining <= 0 || remaining > listDeadline || remaining < listDeadline-time.Second {
			t.Fatalf("the runner's deadline has %v left, want the listing's own %v bound", remaining, listDeadline)
		}
	})
	t.Run("caller cancellation cuts the listing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		rec := &dockerRecorder{respond: func(ctx context.Context, _ []string) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		started := time.Now()
		_, err := p.List(ctx)
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Fatalf("List returned after %v, want cancellation to cut it promptly", elapsed)
		}
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("List under a cancelled caller = %v, want the wrapped cancellation", err)
		}
	})
	t.Run("a cancelled context starts no listing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rec := &dockerRecorder{}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		if _, err := p.List(ctx); err == nil {
			t.Fatal("List with a cancelled context = nil, want the context error")
		}
		if calls := rec.recorded(); len(calls) != 0 {
			t.Errorf("docker calls = %v, want none under a cancelled context", calls)
		}
	})
}

// TestDeleteWithAVerifiedTarget: the verified deletion removes exactly
// the immutable full container IDs one selection reports, validates the
// verified control-plane container in that same selection, and never
// resolves a name — kind's own delete enumerates and removes nodes by
// their mutable container name, so a same-name replacement after the
// caller's verification could otherwise be removed behind the verified
// identity. The removal is then confirmed twice, never trusted on its
// exit status: the rm's stdout must acknowledge every removed ID (the
// CLI prints each container it removes), and one fresh selection must
// report none of them before the deletion reports success.
func TestDeleteWithAVerifiedTarget(t *testing.T) {
	t.Run("removes the selected IDs, confirms them gone, never names", func(t *testing.T) {
		// The rm acknowledges both IDs on its stdout like the real
		// CLI does — it prints each argument only after the daemon
		// removes it — and the confirmation read runs once after it;
		// the daemon that completed the removal reports nothing back.
		psCalls := 0
		rec := resolvingRecorder(func(_ context.Context, args []string) ([]byte, error) {
			switch pinnedSubcommand(args) {
			case "ps":
				psCalls++
				if psCalls == 1 {
					return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
				}
				return []byte("\n"), nil
			case "rm":
				return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		})
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		if err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID); err != nil {
			t.Fatalf("verified Delete = %v, want success", err)
		}
		calls := rec.recorded()
		wantResolve := []string{"context", "inspect", "--format", "{{.Name}}"}
		wantPS := []string{
			"--context", testContextName,
			"ps",
			"-a",
			"--no-trunc",
			"--filter", "label=io.x-k8s.kind.cluster=c1",
			"--format", "{{.ID}}",
		}
		wantRM := []string{"--context", testContextName, "rm", "-f", "-v", verifiedControlPlaneID, verifiedWorkerID}
		if len(calls) != 4 || !reflect.DeepEqual(calls[0], wantResolve) ||
			!reflect.DeepEqual(calls[1], wantPS) || !reflect.DeepEqual(calls[2], wantRM) || !reflect.DeepEqual(calls[3], wantPS) {
			t.Fatalf("docker calls = %v, want the connection resolution %v, then the selection %v, the ID removal %v, then the confirmation selection %v — every call pinned to %s",
				calls, wantResolve, wantPS, wantRM, wantPS, testContextName)
		}
		for _, arg := range calls[2] {
			// The node container names kind's own delete removes: the
			// verified path must never carry them.
			if arg == "c1-control-plane" || arg == "c1-worker" {
				t.Errorf("removal argv %v carries a container name; only the selected IDs are removed", calls[2])
			}
		}
	})

	t.Run("a truncated verified ID refuses and removes nothing", func(t *testing.T) {
		// The docker CLI's default truncated form: the record of an
		// older kind-ocp carries it, and a prefix resolves to whichever
		// container matches — so the removal refuses before it runs
		// rather than remove by prefix, even though the truncated form
		// matches what the (broken, truncating) selection reports.
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			switch args[0] {
			case "ps":
				return []byte(truncatedControlPlane + "\n"), nil
			case "rm":
				return nil, nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", truncatedControlPlane)
		if err == nil || errors.Is(err, provider.ErrTargetReplaced) {
			t.Fatalf("verified Delete over a truncated binding = %v, want the not-a-full-ID refusal", err)
		}
		for _, want := range []string{"not a full container ID", "recovery"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		if calls := rec.recorded(); len(calls) != 0 {
			t.Errorf("docker calls = %v; a malformed verified ID must run no docker call at all", calls)
		}
	})

	t.Run("a truncated ID in the selection refuses and removes nothing", func(t *testing.T) {
		// The selection runs with --no-trunc, so a truncated line means
		// the runtime is not reporting full identities; removing would
		// hand the CLI a prefix, which resolves to whichever container
		// matches. Fail closed instead.
		rec := resolvingRecorder(func(_ context.Context, args []string) ([]byte, error) {
			switch pinnedSubcommand(args) {
			case "ps":
				return []byte(verifiedControlPlaneID + "\n" + truncatedControlPlane + "\n"), nil
			case "rm":
				return nil, nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		})
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID)
		if err == nil || errors.Is(err, provider.ErrTargetReplaced) {
			t.Fatalf("verified Delete over a truncating selection = %v, want the not-a-full-ID refusal", err)
		}
		if !strings.Contains(err.Error(), "not a full container ID") {
			t.Errorf("error %q must name the truncated selection line", err)
		}
		for _, call := range rec.recorded() {
			if pinnedSubcommand(call) == "rm" {
				t.Errorf("docker calls = %v, want no removal behind the refusal", rec.recorded())
			}
		}
	})

	t.Run("a replacement after the verification refuses and removes nothing", func(t *testing.T) {
		// The selection reports the replacement's containers: the
		// verified control-plane container is not among them, so the
		// removal refuses inside the destructive call — no rm runs,
		// and the replacement survives to be re-proven or recovered.
		rec := resolvingRecorder(func(_ context.Context, args []string) ([]byte, error) {
			if pinnedSubcommand(args) != "ps" {
				return nil, fmt.Errorf("unexpected docker call %v", args)
			}
			return []byte(fullContainerID("1111111111111111") + "\n" + fullContainerID("2222222222222222") + "\n"), nil
		})
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID)
		if err == nil || !errors.Is(err, provider.ErrTargetReplaced) {
			t.Fatalf("verified Delete over a replacement = %v, want the ErrTargetReplaced refusal", err)
		}
		for _, call := range rec.recorded() {
			if pinnedSubcommand(call) == "rm" {
				t.Errorf("docker calls = %v, want no removal behind the refusal", rec.recorded())
			}
		}
	})

	t.Run("an empty selection after verification refuses and removes nothing", func(t *testing.T) {
		// The verification found the target on the connection it
		// resolved; the handoff resolves its own connection once, so a
		// selection that then reports nothing means the target was
		// removed mid-run or the handoff bound to a different
		// connection than the verification did — reporting success
		// would let the caller treat a verified cluster as gone
		// while it still answers elsewhere, so the removal refuses
		// and the caller's state survives for a re-run.
		rec := resolvingRecorder(func(_ context.Context, _ []string) ([]byte, error) {
			return []byte("\n"), nil
		})
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID)
		if err == nil || !errors.Is(err, provider.ErrTargetReplaced) {
			t.Fatalf("verified Delete over an empty selection = %v, want the ErrTargetReplaced refusal", err)
		}
		for _, want := range []string{
			"not among the node containers the removal selected",
			"an empty selection is this same refusal",
			"select the DOCKER_HOST or docker context the cluster was created in and re-run",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		calls := rec.recorded()
		if len(calls) != 2 || pinnedSubcommand(calls[1]) != "ps" {
			t.Errorf("docker calls = %v, want only the connection resolution and the pinned selection behind the refusal", calls)
		}
	})

	t.Run("an unconfirmed removal refuses instead of reporting the cluster deleted", func(t *testing.T) {
		// The finding's exact shape: docker rm exits zero — the daemon
		// accepted the removal — and acknowledges both IDs, and the
		// confirmation selection still reports them (a removal in
		// progress, or one that stalled). Trusting the zero exit
		// would let the caller count the cluster deleted and erase
		// its records while the containers live on the daemon, so
		// the refusal keeps the records for a re-run. It is a plain
		// error, never ErrTargetReplaced: the target was proven and
		// the removal accepted, not replaced.
		rec := resolvingRecorder(func(_ context.Context, args []string) ([]byte, error) {
			switch pinnedSubcommand(args) {
			case "ps":
				return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
			case "rm":
				return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		})
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID)
		if err == nil {
			t.Fatal("verified Delete over an unconfirmed removal = nil, want the refusal")
		}
		if errors.Is(err, provider.ErrTargetReplaced) {
			t.Fatalf("the unconfirmed-removal refusal must not wrap ErrTargetReplaced (the target was proven and the removal accepted): %v", err)
		}
		for _, want := range []string{
			"refusing to report cluster c1 deleted",
			"still lists its node containers",
			verifiedControlPlaneID,
			verifiedWorkerID,
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		if !strings.Contains(err.Error(), "re-run delete") || strings.Index(err.Error(), "re-run delete") > strings.Index(err.Error(), "docker ps -a") {
			t.Errorf("error %q must prescribe the delete re-run before the daemon inspection", err)
		}
		calls := rec.recorded()
		wantPS := []string{
			"--context", testContextName,
			"ps",
			"-a",
			"--no-trunc",
			"--filter", "label=io.x-k8s.kind.cluster=c1",
			"--format", "{{.ID}}",
		}
		wantRM := []string{"--context", testContextName, "rm", "-f", "-v", verifiedControlPlaneID, verifiedWorkerID}
		if len(calls) != 4 || !reflect.DeepEqual(calls[1], wantPS) || !reflect.DeepEqual(calls[2], wantRM) || !reflect.DeepEqual(calls[3], wantPS) {
			t.Fatalf("docker calls = %v, want the resolution, the selection %v, the removal %v, then the confirmation selection %v — no second removal",
				calls, wantPS, wantRM, wantPS)
		}
	})

	t.Run("a zero exit that acknowledges no removal refuses, never reports success", func(t *testing.T) {
		// Observed live on Docker 28.1.1: a forced removal of
		// containers the daemon does not know exits zero and prints
		// nothing to stdout (the "No such container" error rides
		// stderr, which a zero exit discards) — the shape of a
		// container removed out of band between the selection and
		// the rm. The empty confirmation list would stand in for
		// positive confirmation and let the caller erase its records
		// while the removal was never the daemon's doing — so the
		// rm's own stdout must acknowledge every requested ID before
		// the deletion reports success.
		psCalls := 0
		rec := resolvingRecorder(func(_ context.Context, args []string) ([]byte, error) {
			switch pinnedSubcommand(args) {
			case "ps":
				psCalls++
				if psCalls == 1 {
					return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
				}
				return []byte("\n"), nil
			case "rm":
				return nil, nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		})
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID)
		if err == nil {
			t.Fatal("verified Delete over an unacknowledged removal = nil, want the refusal")
		}
		if errors.Is(err, provider.ErrTargetReplaced) {
			t.Fatalf("the unacknowledged-removal refusal must not wrap ErrTargetReplaced (the target was proven and the removal command accepted): %v", err)
		}
		for _, want := range []string{
			"refusing to report cluster c1 deleted",
			"did not acknowledge removing its node containers",
			verifiedControlPlaneID,
			verifiedWorkerID,
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		if !strings.Contains(err.Error(), "re-run delete") || strings.Index(err.Error(), "re-run delete") > strings.Index(err.Error(), "docker ps -a") {
			t.Errorf("error %q must prescribe the delete re-run before the daemon inspection", err)
		}
		calls := rec.recorded()
		wantPS := []string{
			"--context", testContextName,
			"ps",
			"-a",
			"--no-trunc",
			"--filter", "label=io.x-k8s.kind.cluster=c1",
			"--format", "{{.ID}}",
		}
		wantRM := []string{"--context", testContextName, "rm", "-f", "-v", verifiedControlPlaneID, verifiedWorkerID}
		if len(calls) != 4 || !reflect.DeepEqual(calls[1], wantPS) || !reflect.DeepEqual(calls[2], wantRM) || !reflect.DeepEqual(calls[3], wantPS) {
			t.Fatalf("docker calls = %v, want the resolution, the selection %v, the removal %v, then the confirmation selection %v — no second removal",
				calls, wantPS, wantRM, wantPS)
		}
	})

	t.Run("a partial acknowledgment refuses naming the unacknowledged ID", func(t *testing.T) {
		// The acknowledgment is per ID: docker rm prints only the
		// containers it removed, so a stdout that names the worker
		// but not the control plane removed only the worker — one
		// acknowledgment is not every acknowledgment, and the
		// refusal must name the ID the daemon never claimed.
		psCalls := 0
		rec := resolvingRecorder(func(_ context.Context, args []string) ([]byte, error) {
			switch pinnedSubcommand(args) {
			case "ps":
				psCalls++
				if psCalls == 1 {
					return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
				}
				return []byte("\n"), nil
			case "rm":
				return []byte(verifiedWorkerID + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		})
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID)
		if err == nil || errors.Is(err, provider.ErrTargetReplaced) {
			t.Fatalf("verified Delete over a partially acknowledged removal = %v, want the plain refusal", err)
		}
		for _, want := range []string{
			"refusing to report cluster c1 deleted",
			"did not acknowledge removing its node containers",
			verifiedControlPlaneID,
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
	})

	t.Run("a truncated line in the confirmation selection refuses", func(t *testing.T) {
		// The confirmation runs with --no-trunc like the pre-rm
		// selection, so a truncated line means the runtime is not
		// reporting full identities — and a prefix can be one of the
		// removed containers, so absence cannot be proven. The
		// removal was acknowledged and accepted; reporting the
		// cluster deleted on that answer would be the zero-exit
		// trust again.
		psCalls := 0
		rec := resolvingRecorder(func(_ context.Context, args []string) ([]byte, error) {
			switch pinnedSubcommand(args) {
			case "ps":
				psCalls++
				if psCalls == 1 {
					return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
				}
				return []byte(truncatedControlPlane + "\n"), nil
			case "rm":
				return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		})
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID)
		if err == nil || errors.Is(err, provider.ErrTargetReplaced) {
			t.Fatalf("verified Delete over a truncated confirmation line = %v, want the not-a-full-ID refusal", err)
		}
		for _, want := range []string{
			"refusing to report cluster c1 deleted",
			"not a full container ID",
			"cannot be confirmed",
			truncatedControlPlane,
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		calls := rec.recorded()
		if len(calls) != 4 {
			t.Fatalf("docker calls = %v, want the resolution, the selection, the removal, then the confirmation selection — no second removal", calls)
		}
	})

	t.Run("a failing confirmation read refuses, never reports success", func(t *testing.T) {
		// Fail-closed: the confirmation selection erroring after an
		// accepted rm surfaces that error, never nil — the removal is
		// unconfirmed, and the caller's records must survive it for a
		// re-run.
		readErr := fmt.Errorf("daemon read failed")
		psCalls := 0
		rec := resolvingRecorder(func(_ context.Context, args []string) ([]byte, error) {
			switch pinnedSubcommand(args) {
			case "ps":
				psCalls++
				if psCalls == 1 {
					return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
				}
				return nil, readErr
			case "rm":
				return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		})
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID)
		if err == nil || !errors.Is(err, readErr) {
			t.Fatalf("verified Delete over a failing confirmation read = %v, want the read error itself, never nil", err)
		}
		if calls := rec.recorded(); len(calls) != 4 {
			t.Fatalf("docker calls = %v, want the resolution, the selection, the removal, then the confirmation selection", calls)
		}
	})

	t.Run("the removal resolves one connection and pins the selection, the rm, and the confirmation to it", func(t *testing.T) {
		// The review gate's finding: the CLI echoes the rm's
		// argument after a successful remove response, and Moby
		// resolves an argument that matches no container ID by
		// name — so an rm that lands on another daemon after a
		// mid-run context change can remove a different object
		// there, echo the requested IDs, and let that daemon's
		// empty confirmation list stand in for the removal while
		// the verified cluster lives on the original one. The
		// verified path therefore resolves the active context's
		// name once and pins every call to it with --context,
		// which overrides the CLI's own resolution (verified
		// live: --context beats a set DOCKER_HOST, DOCKER_CONTEXT,
		// and the store's current context): a context change
		// mid-run can no longer move any of the three calls to
		// another daemon.
		psCalls := 0
		rec := resolvingRecorder(func(_ context.Context, args []string) ([]byte, error) {
			switch pinnedSubcommand(args) {
			case "ps":
				psCalls++
				if psCalls == 1 {
					return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
				}
				return []byte("\n"), nil
			case "rm":
				return []byte(verifiedControlPlaneID + "\n" + verifiedWorkerID + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		})
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		if err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID); err != nil {
			t.Fatalf("verified Delete = %v, want success", err)
		}
		calls := rec.recorded()
		wantResolve := []string{"context", "inspect", "--format", "{{.Name}}"}
		wantPS := []string{
			"--context", testContextName,
			"ps",
			"-a",
			"--no-trunc",
			"--filter", "label=io.x-k8s.kind.cluster=c1",
			"--format", "{{.ID}}",
		}
		wantRM := []string{"--context", testContextName, "rm", "-f", "-v", verifiedControlPlaneID, verifiedWorkerID}
		if len(calls) != 4 || !reflect.DeepEqual(calls[0], wantResolve) ||
			!reflect.DeepEqual(calls[1], wantPS) || !reflect.DeepEqual(calls[2], wantRM) || !reflect.DeepEqual(calls[3], wantPS) {
			t.Fatalf("docker calls = %v, want the connection resolution %v, then the selection, the removal, and the confirmation all pinned to %s",
				calls, wantResolve, testContextName)
		}
	})

	t.Run("a failing connection resolution refuses and removes nothing", func(t *testing.T) {
		// Fail-closed before any selection: a removal that cannot
		// bind itself to a daemon refuses as a plain error — the
		// target was never disproven — and no ps or rm runs.
		resolveErr := fmt.Errorf("context store unreadable")
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			if args[0] == "context" {
				return nil, resolveErr
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID)
		if err == nil || errors.Is(err, provider.ErrTargetReplaced) {
			t.Fatalf("verified Delete over an unresolved connection = %v, want the plain refusal", err)
		}
		if !errors.Is(err, resolveErr) {
			t.Errorf("error %q must carry the resolution failure", err)
		}
		for _, want := range []string{"refusing to delete cluster c1", "cannot resolve the Docker connection"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		if calls := rec.recorded(); len(calls) != 1 {
			t.Errorf("docker calls = %v, want only the connection resolution behind the refusal", calls)
		}
	})

	t.Run("a context that resolves to no name refuses and removes nothing", func(t *testing.T) {
		// --context "" is silently ignored by the CLI (verified
		// live: exit 0 against the daemon the empty pin would
		// leave resolving), so an empty name would un-bind the
		// calls it was meant to bind: the removal refuses
		// instead of pinning nothing.
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			if args[0] == "context" {
				return []byte("\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.Delete(context.Background(), "c1", "", verifiedControlPlaneID)
		if err == nil || errors.Is(err, provider.ErrTargetReplaced) {
			t.Fatalf("verified Delete over a nameless context = %v, want the plain refusal", err)
		}
		for _, want := range []string{"refusing to delete cluster c1", "reports no name"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q must name %q", err, want)
			}
		}
		if calls := rec.recorded(); len(calls) != 1 {
			t.Errorf("docker calls = %v, want only the connection resolution behind the refusal", calls)
		}
	})

	t.Run("a cancelled context runs no docker call", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rec := &dockerRecorder{}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		if err := p.Delete(ctx, "c1", "", verifiedControlPlaneID); err == nil {
			t.Fatal("verified Delete with a cancelled context = nil, want the context error")
		}
		if calls := rec.recorded(); len(calls) != 0 {
			t.Errorf("docker calls = %v, want none under a cancelled context", calls)
		}
	})
}

// TestControlPlaneAPIEndpointsReadsTheNodesEndpoints: the
// corroboration's Docker boundary is the probe's own node lookup plus
// one inspect emitting the create network and the per-network
// attachment map as JSON, so every address is attributable to the
// network it was read from and each endpoint carries kind's internal
// API port.
func TestControlPlaneAPIEndpointsReadsTheNodesEndpoints(t *testing.T) {
	rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
		switch args[0] {
		case "ps":
			return []byte(verifiedControlPlaneID + "\n"), nil
		case "inspect":
			return []byte(`{"mode":"kind","networks":{"kind":{"IPAddress":"172.18.0.2","GlobalIPv6Address":""}}}` + "\n"), nil
		}
		return nil, fmt.Errorf("unexpected docker call %v", args)
	}}
	p := &Provisioner{log: slog.Default(), docker: rec.run}
	endpoints, err := p.ControlPlaneAPIEndpoints(context.Background(), "c1")
	if err != nil {
		t.Fatalf("ControlPlaneAPIEndpoints = %v, want success", err)
	}
	if want := []netip.AddrPort{netip.MustParseAddrPort("172.18.0.2:6443")}; !reflect.DeepEqual(endpoints, want) {
		t.Errorf("endpoints = %v, want %v (the recorded network's address with kind's internal API port)", endpoints, want)
	}
	calls := rec.recorded()
	if len(calls) != 2 {
		t.Fatalf("docker calls = %v, want exactly the lookup and the inspect", calls)
	}
	// Same labels as the probe, so one node serves both.
	wantPS := []string{
		"ps",
		"--no-trunc",
		"--filter", "label=io.x-k8s.kind.cluster=c1",
		"--filter", "label=io.x-k8s.kind.role=control-plane",
		"--format", "{{.ID}}",
	}
	if !reflect.DeepEqual(calls[0], wantPS) {
		t.Errorf("lookup argv = %v, want %v (the probe's own lookup, so one node serves both)", calls[0], wantPS)
	}
	wantInspect := []string{"inspect", "--format", nodeNetworksFormat, verifiedControlPlaneID}
	if !reflect.DeepEqual(calls[1], wantInspect) {
		t.Errorf("inspect argv = %v, want %v", calls[1], wantInspect)
	}
}

// TestControlPlaneAPIEndpointsReadsOnlyTheSharedNetwork: only the
// recorded create network's entry corroborates. When the record names
// a custom network (a create-time KIND_EXPERIMENTAL_DOCKER_NETWORK
// override), the custom network's entry is what counts — not a
// "kind"-named attachment beside it — and an extra attachment's
// addresses never corroborate: the node's identity on a side network
// does not identify it from a peer on the shared network. The
// fixtures carry the fields real docker inspect emits; the ones the
// corroboration does not read are ignored rather than rejected.
func TestControlPlaneAPIEndpointsReadsOnlyTheSharedNetwork(t *testing.T) {
	// withAPIPort builds the expected endpoint set; the AddrPort is
	// built from the parsed address (a joined string would break on an
	// IPv6 literal's colons).
	withAPIPort := func(addrs ...string) []netip.AddrPort {
		eps := make([]netip.AddrPort, 0, len(addrs))
		for _, a := range addrs {
			eps = append(eps, netip.AddrPortFrom(netip.MustParseAddr(a), 6443))
		}
		return eps
	}
	// dualStackExtra is a dual-stack shared network plus an extra
	// attachment: the pair the old comma-joined format merged into the
	// unparseable single field "fd00::2172.18.0.2".
	const dualStackExtra = `{"mode":"kind","networks":{` +
		`"extra":{"IPAddress":"172.19.0.2","GlobalIPv6Address":"fd00::2",` +
		`"NetworkID":"net-extra","Gateway":"172.19.0.1","MacAddress":"02:42:ac:13:00:02"},` +
		`"kind":{"IPAddress":"172.18.0.2","GlobalIPv6Address":"fc00:f853:ccd:e793::2",` +
		`"NetworkID":"net-kind","Gateway":"172.18.0.1","MacAddress":"02:42:ac:12:00:02"}}}`
	for _, tc := range []struct {
		name   string
		output string
		want   []netip.AddrPort
		errSub string
	}{
		{
			name:   "a dual-stack shared network with an extra attachment yields only the shared endpoints",
			output: dualStackExtra,
			want:   withAPIPort("172.18.0.2", "fc00:f853:ccd:e793::2"),
		},
		{
			name:   "a dual-stack shared network alone yields both its endpoints",
			output: `{"mode":"kind","networks":{"kind":{"IPAddress":"172.18.0.2","GlobalIPv6Address":"fc00:f853:ccd:e793::2"}}}`,
			want:   withAPIPort("172.18.0.2", "fc00:f853:ccd:e793::2"),
		},
		{
			name:   "an IPv6-only shared network yields the IPv6 endpoint",
			output: `{"mode":"kind","networks":{"kind":{"IPAddress":"","GlobalIPv6Address":"fc00:f853:ccd:e793::2"}}}`,
			want:   withAPIPort("fc00:f853:ccd:e793::2"),
		},
		{
			name: "a custom recorded network is read even with a kind-named attachment beside it",
			output: `{"mode":"custom","networks":{"custom":{"IPAddress":"10.10.0.2","GlobalIPv6Address":""},` +
				`"kind":{"IPAddress":"172.18.0.2","GlobalIPv6Address":""}}}`,
			want: withAPIPort("10.10.0.2"),
		},
		{
			name:   "the recorded network missing entirely is an error naming it and the attachments",
			output: `{"mode":"kind","networks":{"extra":{"IPAddress":"172.19.0.2","GlobalIPv6Address":""}}}`,
			errSub: `was created on network "kind" but is not attached to it (it is attached to: extra)`,
		},
		{
			name: "a recorded network none of the attachments matches is an error naming it",
			output: `{"mode":"custom","networks":{"extra":{"IPAddress":"172.19.0.2","GlobalIPv6Address":""},` +
				`"kind":{"IPAddress":"172.18.0.2","GlobalIPv6Address":""}}}`,
			errSub: `was created on network "custom" but is not attached to it (it is attached to: extra, kind)`,
		},
		{
			name:   "no recorded network at all is an error naming the attachments",
			output: `{"networks":{"kind":{"IPAddress":"172.18.0.2","GlobalIPv6Address":""}}}`,
			errSub: `docker reports no network it was created on (it is attached to: kind)`,
		},
		{
			name:   "the recorded network attached with empty addresses is an error naming it",
			output: `{"mode":"kind","networks":{"kind":{"IPAddress":"","GlobalIPv6Address":""},"extra":{"IPAddress":"172.19.0.2","GlobalIPv6Address":""}}}`,
			errSub: `reports no address on the network it was created on ("kind")`,
		},
		{
			name:   "an unparseable field on the recorded network is an error naming it",
			output: `{"mode":"kind","networks":{"kind":{"IPAddress":"not-an-ip","GlobalIPv6Address":""}}}`,
			errSub: `"not-an-ip" is not an IP`,
		},
		{
			name:   "output that does not decode is an error",
			output: `172.18.0.2,`,
			errSub: "do not decode",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
				switch args[0] {
				case "ps":
					return []byte("container-id-123\n"), nil
				case "inspect":
					return []byte(tc.output + "\n"), nil
				}
				return nil, fmt.Errorf("unexpected docker call %v", args)
			}}
			p := &Provisioner{log: slog.Default(), docker: rec.run}
			endpoints, err := p.ControlPlaneAPIEndpoints(context.Background(), "c1")
			switch {
			case tc.errSub != "":
				if err == nil || !strings.Contains(err.Error(), tc.errSub) {
					t.Fatalf("ControlPlaneAPIEndpoints(%q) = (%v, %v), want an error naming %q", tc.output, endpoints, err, tc.errSub)
				}
			case err != nil:
				t.Fatalf("ControlPlaneAPIEndpoints(%q) = %v, want success", tc.output, err)
			default:
				if !reflect.DeepEqual(endpoints, tc.want) {
					t.Errorf("endpoints = %v, want %v", endpoints, tc.want)
				}
			}
		})
	}

	// The extra attachment cannot corroborate an endpoint: neither of
	// its addresses is in the returned set.
	t.Run("the extra attachment's addresses are not in the set", func(t *testing.T) {
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			switch args[0] {
			case "ps":
				return []byte("container-id-123\n"), nil
			case "inspect":
				return []byte(dualStackExtra + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		endpoints, err := p.ControlPlaneAPIEndpoints(context.Background(), "c1")
		if err != nil {
			t.Fatalf("ControlPlaneAPIEndpoints = %v, want success", err)
		}
		for _, foreign := range []netip.Addr{
			netip.MustParseAddr("172.19.0.2"),
			netip.MustParseAddr("fd00::2"),
		} {
			if slices.ContainsFunc(endpoints, func(ep netip.AddrPort) bool { return ep.Addr() == foreign }) {
				t.Errorf("the returned set %v contains %s, the extra attachment's address; a side network's address must not corroborate an endpoint", endpoints, foreign)
			}
		}
	})
}

// unsetenv removes name for the duration of the test: t.Setenv can
// only set a value, and the regression below needs the variable
// genuinely absent.
func unsetenv(t *testing.T, name string) {
	t.Helper()
	old, had := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(name, old)
			return
		}
		_ = os.Unsetenv(name)
	})
}

// TestControlPlaneAPIEndpointsUsesTheRecordedNetworkNotTheEnvironment:
// which network the corroboration reads is decided by Docker's
// record, never by this process's environment. Kind reads
// KIND_EXPERIMENTAL_DOCKER_NETWORK at provisioning time only;
// re-deriving it in the verify shell can only guess. Both ways of
// guessing are pinned: the variable naming a network the node is
// merely attached to, and the variable absent (the live failure:
// clusters created with the override, verified from a fresh shell).
func TestControlPlaneAPIEndpointsUsesTheRecordedNetworkNotTheEnvironment(t *testing.T) {
	t.Run("reads the recorded network's entry when the environment names a network the node is merely attached to", func(t *testing.T) {
		t.Setenv("KIND_EXPERIMENTAL_DOCKER_NETWORK", "kind")
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			switch args[0] {
			case "ps":
				return []byte("container-id-123\n"), nil
			case "inspect":
				return []byte(`{"mode":"custom","networks":{"custom":{"IPAddress":"10.10.0.2","GlobalIPv6Address":""},` +
					`"kind":{"IPAddress":"172.18.0.2","GlobalIPv6Address":""}}}` + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		endpoints, err := p.ControlPlaneAPIEndpoints(context.Background(), "c1")
		if err != nil {
			t.Fatalf("ControlPlaneAPIEndpoints = %v, want success", err)
		}
		if want := []netip.AddrPort{netip.MustParseAddrPort("10.10.0.2:6443")}; !reflect.DeepEqual(endpoints, want) {
			t.Errorf("endpoints = %v, want %v (the recorded create network's entry, not the environment's pick)", endpoints, want)
		}
	})

	t.Run("reads the recorded network's entry from a shell without the variable", func(t *testing.T) {
		// A fresh verify shell: the variable kind read at create time
		// is absent here.
		unsetenv(t, "KIND_EXPERIMENTAL_DOCKER_NETWORK")
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			switch args[0] {
			case "ps":
				return []byte("container-id-123\n"), nil
			case "inspect":
				return []byte(`{"mode":"custom","networks":{"custom":{"IPAddress":"10.10.0.2","GlobalIPv6Address":""}}}` + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		endpoints, err := p.ControlPlaneAPIEndpoints(context.Background(), "c1")
		if err != nil {
			t.Fatalf("ControlPlaneAPIEndpoints = %v, want success", err)
		}
		if want := []netip.AddrPort{netip.MustParseAddrPort("10.10.0.2:6443")}; !reflect.DeepEqual(endpoints, want) {
			t.Errorf("endpoints = %v, want %v (the recorded create network's entry, with no environment to consult)", endpoints, want)
		}
	})

	t.Run("a node whose recorded network carries no address fails naming it, whatever the environment says", func(t *testing.T) {
		t.Setenv("KIND_EXPERIMENTAL_DOCKER_NETWORK", "kind")
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			switch args[0] {
			case "ps":
				return []byte("container-id-123\n"), nil
			case "inspect":
				return []byte(`{"mode":"custom","networks":{"custom":{"IPAddress":"","GlobalIPv6Address":""}}}` + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected docker call %v", args)
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		_, err := p.ControlPlaneAPIEndpoints(context.Background(), "c1")
		if err == nil || !strings.Contains(err.Error(), `reports no address on the network it was created on ("custom")`) {
			t.Fatalf("ControlPlaneAPIEndpoints = %v, want a refusal naming the recorded network", err)
		}
	})
}

// TestControlPlaneAPIEndpointsCancelledContextRunsNothing: a run that
// has given up resolves nothing, so no Docker invocation starts.
func TestControlPlaneAPIEndpointsCancelledContextRunsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := &dockerRecorder{}
	p := &Provisioner{log: slog.Default(), docker: rec.run}
	if _, err := p.ControlPlaneAPIEndpoints(ctx, "c1"); err == nil {
		t.Fatal("ControlPlaneAPIEndpoints with a cancelled context = nil, want the context error")
	}
	if calls := rec.recorded(); len(calls) != 0 {
		t.Errorf("docker calls = %v, want none under a cancelled context", calls)
	}
}

// t.TempDir() chains are caller-owned shared directories (0755 here),
// which pass the ancestor policy; the strict 0700 policy applies only
// below the store root.
func TestTempDirChainPassesAncestorChecks(t *testing.T) {
	if err := fscheck.CheckAncestorDir(t.TempDir()); err != nil {
		t.Errorf("t.TempDir() failed the ancestor-dir check: %v", err)
	}
}

// TestRunDockerParsesStdoutOnly: `docker ps` can exit 0 while printing
// a config warning to stderr — under a combined stream that warning
// shared the buffer the container ID was parsed from.
func TestRunDockerParsesStdoutOnly(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho 'warning: a Docker config advice' >&2\necho container-id-123\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	out, err := runDocker(context.Background(), "ps", "--format", "{{.ID}}")
	if err != nil {
		t.Fatalf("runDocker = %v, want success (the stderr warning is not a failure)", err)
	}
	if id := firstLine(out); id != "container-id-123" {
		t.Errorf("parsed ID = %q, want the stdout line alone (container-id-123)", id)
	}
}

// TestRunDockerKeepsStderrForErrorContext: a failed invocation's
// stderr is the cause a human needs, so it rides in the error.
func TestRunDockerKeepsStderrForErrorContext(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho 'cannot connect to the Docker daemon at unix:///var/run/docker.sock' >&2\nexit 1\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	out, err := runDocker(context.Background(), "ps")
	if err == nil || !strings.Contains(err.Error(), "cannot connect to the Docker daemon") {
		t.Fatalf("runDocker error = %v, want the stderr tail carried in it", err)
	}
	if len(out) != 0 {
		t.Errorf("stdout = %q, want none on a failed call", out)
	}
}

// TestBuildImageRunsOneDockerBuild: the image-building capability is
// exactly one docker build — the reference and the context directory
// as separate argv elements, never parsed (the same rule the probe's
// endpoint follows).
func TestBuildImageRunsOneDockerBuild(t *testing.T) {
	rec := &dockerRecorder{}
	p := &Provisioner{log: slog.Default(), docker: rec.run}
	ctx := context.Background()
	if err := p.BuildImage(ctx, "localhost/kind-ocp/test:sha256-abcd", "/tmp/context-dir"); err != nil {
		t.Fatalf("BuildImage = %v, want success", err)
	}
	calls := rec.recorded()
	if len(calls) != 1 {
		t.Fatalf("docker calls = %v, want exactly one build", calls)
	}
	want := []string{"build", "--provenance=false", "-t", "localhost/kind-ocp/test:sha256-abcd", "/tmp/context-dir"}
	if !reflect.DeepEqual(calls[0], want) {
		t.Errorf("build argv = %v, want %v", calls[0], want)
	}
}

// TestBuildImageRefusesMissingInputs: an empty reference or context
// directory is refused before Docker is invoked at all.
func TestBuildImageRefusesMissingInputs(t *testing.T) {
	rec := &dockerRecorder{}
	p := &Provisioner{log: slog.Default(), docker: rec.run}
	for _, tt := range []struct{ name, ref, dir string }{
		{"no reference", "", "/tmp/context-dir"},
		{"no context directory", "localhost/kind-ocp/test:sha256-abcd", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := p.BuildImage(context.Background(), tt.ref, tt.dir); err == nil {
				t.Fatalf("BuildImage(%q, %q) = nil, want the refusal", tt.ref, tt.dir)
			}
		})
	}
	if calls := rec.recorded(); len(calls) != 0 {
		t.Errorf("docker calls = %v, want none for refused inputs", calls)
	}
}

// TestBuildImageHonorsContextCancellation: a cancelled run must not
// invoke Docker at all, and the cancellation surfaces as the error.
func TestBuildImageHonorsContextCancellation(t *testing.T) {
	rec := &dockerRecorder{}
	p := &Provisioner{log: slog.Default(), docker: rec.run}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.BuildImage(ctx, "localhost/kind-ocp/test:sha256-abcd", "/tmp/context-dir"); err == nil {
		t.Fatal("BuildImage on a cancelled context = nil, want the cancellation error")
	}
	if calls := rec.recorded(); len(calls) != 0 {
		t.Errorf("docker calls = %v, want none on a cancelled context", calls)
	}
}

// clusterConfig is the one place kind-ocp shapes a cluster. The
// opt-in worker count must not disturb the default: with Workers 0
// the config is exactly the single control-plane node every earlier
// kind-ocp create produced (the byte-identical regression for
// increment 3a), and with Workers N it is that node plus N
// worker-role nodes on the same pinned image.
func TestClusterConfig(t *testing.T) {
	const image = "kindest/node:v1.36.4@sha256:099e0493"
	base := provider.CreateOptions{
		Name:           "p-1",
		NodeImage:      image,
		KubeconfigPath: "/state/p-1/kubeconfig",
	}

	t.Run("default is exactly the single control-plane node", func(t *testing.T) {
		got := clusterConfig(base)
		want := &v1alpha4.Cluster{
			TypeMeta: v1alpha4.TypeMeta{Kind: "Cluster", APIVersion: "kind.x-k8s.io/v1alpha4"},
			Name:     "p-1",
			Nodes: []v1alpha4.Node{{
				Role:  v1alpha4.ControlPlaneRole,
				Image: image,
			}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("clusterConfig(Workers 0) =\n%#v\nwant the pre-worker shape\n%#v", got, want)
		}
	})

	t.Run("workers add worker-role nodes on the same image", func(t *testing.T) {
		opts := base
		opts.Workers = 3
		got := clusterConfig(opts)
		if len(got.Nodes) != 4 {
			t.Fatalf("nodes = %d, want 4 (one control-plane, three workers)", len(got.Nodes))
		}
		if got.Nodes[0].Role != v1alpha4.ControlPlaneRole || got.Nodes[0].Image != image {
			t.Errorf("node 0 = %s/%s, want the control-plane role on the pinned image", got.Nodes[0].Role, got.Nodes[0].Image)
		}
		for i, node := range got.Nodes[1:] {
			if node.Role != v1alpha4.WorkerRole {
				t.Errorf("node %d role = %q, want %q", i+1, node.Role, v1alpha4.WorkerRole)
			}
			if node.Image != image {
				t.Errorf("node %d image = %q, want the same pinned image as the control-plane node", i+1, node.Image)
			}
		}
	})

	// Worker-bearing clusters suppress kubeadm's control-plane taint
	// (kind removes it only on single-node clusters, and OpenShift's
	// operators tolerate the master-keyed taint, not kind's
	// control-plane-keyed one); the default shape carries no patch,
	// byte-identical to the pre-worker cluster.
	t.Run("the control-plane taint patch rides worker clusters only", func(t *testing.T) {
		if got := clusterConfig(base); len(got.KubeadmConfigPatches) != 0 {
			t.Errorf("Workers 0 kubeadm patches = %q, want none (the default shape is unchanged)", got.KubeadmConfigPatches)
		}
		opts := base
		opts.Workers = 1
		got := clusterConfig(opts)
		if len(got.KubeadmConfigPatches) != 1 || got.KubeadmConfigPatches[0] != controlPlaneTaintPatch {
			t.Errorf("Workers 1 kubeadm patches = %q, want exactly the control-plane taint suppression", got.KubeadmConfigPatches)
		}
	})

	// A negative count cannot reach the provider (config.ValidateCreate
	// refuses it), and the loop must not run for it either: tolerance,
	// never a silent multi-node surprise.
	t.Run("negative workers create none", func(t *testing.T) {
		opts := base
		opts.Workers = -2
		got := clusterConfig(opts)
		if len(got.Nodes) != 1 {
			t.Errorf("nodes = %d, want 1 (the control-plane node only)", len(got.Nodes))
		}
		if len(got.KubeadmConfigPatches) != 0 {
			t.Errorf("kubeadm patches = %q, want none (no workers means the default shape)", got.KubeadmConfigPatches)
		}
	})
}

// PullImage reaches every node container of the cluster through kind's
// labels and hands each one crictl the typed reference as its own argv
// element — never through a shell, and never a host-side pull: the
// point is the node's own containerd store, the one the kubelet pulls
// from.
func TestPullImagePullsOnEveryNodeContainer(t *testing.T) {
	rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
		if args[0] == "ps" {
			return []byte("node-one\nnode-two\n"), nil
		}
		return nil, nil
	}}
	p := &Provisioner{log: slog.Default(), docker: rec.run}
	ref := "quay.example/repo@sha256:" + strings.Repeat("a", 64)
	if err := p.PullImage(context.Background(), "c1", ref); err != nil {
		t.Fatalf("PullImage = %v, want success", err)
	}
	calls := rec.recorded()
	if len(calls) != 3 {
		t.Fatalf("docker calls = %v, want the lookup and one exec per node", calls)
	}
	wantPS := []string{
		"ps",
		"--filter", "label=io.x-k8s.kind.cluster=c1",
		"--format", "{{.ID}}",
	}
	if !reflect.DeepEqual(calls[0], wantPS) {
		t.Errorf("lookup argv = %v, want %v (every node of the cluster, no role filter)", calls[0], wantPS)
	}
	for i, wantID := range []string{"node-one", "node-two"} {
		want := []string{"exec", wantID, "crictl", "pull", ref}
		if !reflect.DeepEqual(calls[i+1], want) {
			t.Errorf("exec argv %d = %v, want %v", i+1, calls[i+1], want)
		}
	}
}

func TestPullImageRefusesBeforeDocker(t *testing.T) {
	rec := &dockerRecorder{}
	p := &Provisioner{log: slog.Default(), docker: rec.run}

	if err := p.PullImage(context.Background(), "c1", ""); err == nil {
		t.Error("PullImage(no reference) = nil, want a refusal")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.PullImage(ctx, "c1", "ref"); err == nil {
		t.Error("PullImage(cancelled) = nil, want the context error")
	}
	if calls := rec.recorded(); len(calls) != 0 {
		t.Errorf("docker calls = %v, want none: both refusals precede Docker", calls)
	}
}

func TestPullImageNamesTheFailure(t *testing.T) {
	t.Run("no node containers", func(t *testing.T) {
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			return []byte("\n"), nil
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.PullImage(context.Background(), "c1", "ref")
		if err == nil || !strings.Contains(err.Error(), "no running node containers") {
			t.Fatalf("PullImage(empty ps) = %v, want a no-nodes refusal naming the cluster", err)
		}
	})
	t.Run("a failed pull names the reference and the cluster", func(t *testing.T) {
		rec := &dockerRecorder{respond: func(_ context.Context, args []string) ([]byte, error) {
			if args[0] == "ps" {
				return []byte("node-one\n"), nil
			}
			return nil, fmt.Errorf("registry unreachable")
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.PullImage(context.Background(), "c1", "quay.example/repo@sha256:aa")
		if err == nil || !strings.Contains(err.Error(), "quay.example/repo@sha256:aa") ||
			!strings.Contains(err.Error(), "c1") || !strings.Contains(err.Error(), "registry unreachable") {
			t.Fatalf("PullImage(failing exec) = %v, want the reference, the cluster, and the cause", err)
		}
	})
}

// TestDockerAvailableNamesTheMissingPiece: the abort says WHICH
// Docker prerequisite is missing and what to do — the CLI (install
// Docker) or the daemon (start it, DOCKER_HOST named) — instead of
// one conflated "CLI or daemon" message, because the fix differs.
func TestDockerAvailableNamesTheMissingPiece(t *testing.T) {
	t.Run("CLI not on PATH", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		err := dockerAvailable()
		if err == nil || !strings.Contains(err.Error(), "docker CLI not on PATH") {
			t.Fatalf("dockerAvailable(no CLI) = %v, want the CLI message", err)
		}
		if err == nil || !strings.Contains(err.Error(), "https://docs.docker.com/get-docker/") {
			t.Errorf("the CLI message must carry the install URL: %v", err)
		}
	})
	t.Run("daemon not reachable, DOCKER_HOST named", func(t *testing.T) {
		dir := t.TempDir()
		stub := filepath.Join(dir, "docker")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		t.Setenv("DOCKER_HOST", "unix:///no/such.sock")
		err := dockerAvailable()
		if err == nil || !strings.Contains(err.Error(), "the Docker daemon is not reachable") {
			t.Fatalf("dockerAvailable(dead daemon) = %v, want the daemon message", err)
		}
		if err == nil || !strings.Contains(err.Error(), "DOCKER_HOST override unix:///no/such.sock") {
			t.Errorf("the daemon message must name the DOCKER_HOST override: %v", err)
		}
	})
	t.Run("a found-but-unusable CLI surfaces the lookup error", func(t *testing.T) {
		// A relative PATH entry: LookPath finds the binary but
		// refuses a relative result, and the fix is the PATH entry,
		// not installing Docker.
		dir := t.TempDir()
		stub := filepath.Join(dir, "docker")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		t.Setenv("PATH", ".")
		err := dockerAvailable()
		if err == nil || !strings.Contains(err.Error(), "locating the docker CLI") {
			t.Fatalf("dockerAvailable(relative PATH) = %v, want the lookup error", err)
		}
		if strings.Contains(err.Error(), "install Docker") {
			t.Errorf("a relative PATH entry must not advise installing Docker: %v", err)
		}
	})
	t.Run("CLI and daemon present", func(t *testing.T) {
		dir := t.TempDir()
		stub := filepath.Join(dir, "docker")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		if err := dockerAvailable(); err != nil {
			t.Fatalf("dockerAvailable(healthy) = %v, want nil", err)
		}
	})
}

// TestCheckBuildPrereqRunsOneProbe: the gate's probe is exactly
// `docker buildx version` — the plugin resolution `docker build`
// itself uses, DOCKER_CONFIG included, no daemon — run once, with a
// failure carrying the cause.
func TestCheckBuildPrereqRunsOneProbe(t *testing.T) {
	t.Run("one probe with the buildx argv", func(t *testing.T) {
		rec := &dockerRecorder{}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		if err := p.CheckBuildPrereq(context.Background()); err != nil {
			t.Fatalf("CheckBuildPrereq = %v, want success", err)
		}
		calls := rec.recorded()
		if len(calls) != 1 {
			t.Fatalf("docker calls = %v, want exactly one probe", calls)
		}
		want := []string{"buildx", "version"}
		if !reflect.DeepEqual(calls[0], want) {
			t.Errorf("probe argv = %v, want %v", calls[0], want)
		}
	})

	t.Run("a failing probe carries the cause", func(t *testing.T) {
		rec := &dockerRecorder{respond: func(context.Context, []string) ([]byte, error) {
			return nil, fmt.Errorf("exit status 1")
		}}
		p := &Provisioner{log: slog.Default(), docker: rec.run}
		err := p.CheckBuildPrereq(context.Background())
		if err == nil || !strings.Contains(err.Error(), "docker buildx version") ||
			!strings.Contains(err.Error(), "exit status 1") {
			t.Fatalf("CheckBuildPrereq(failing) = %v, want the probe name and the cause", err)
		}
	})
}

// TestExportKubeconfigFailureIsAFixedDiagnostic pins the export
// boundary's error shape: kind's exporter parses the node's admin.conf
// with a YAML parser whose diagnostics quote the input — credential
// material the delete proof's restricted reader would refuse once
// loaded, but a forwarded error would surface before any reader runs.
// The returned error is therefore a fixed message carrying the cluster
// name and the operator's next step. The upstream detail is dropped at
// the boundary entirely: nothing is logged on this path (the CLI
// renders the provider's log on the same stderr as its refusals, so a
// logged detail would surface there verbatim), and nothing is written
// to the export path.
func TestExportKubeconfigFailureIsAFixedDiagnostic(t *testing.T) {
	var logs bytes.Buffer
	// The CLI's logger shape: text handler at Info level on the
	// command's error writer.
	p := &Provisioner{
		log:  slog.New(slog.NewTextHandler(&logs, nil)),
		prov: cluster.NewProvider(cluster.ProviderWithDocker()),
	}
	name := "kindocp-export-diagnostic-probe"
	// The real upstream detail, captured through the same seam the
	// wrapper calls — a harmless error for a cluster that does not
	// exist, standing in for the credential-bearing text the boundary
	// must keep out of every channel.
	upstreamErr := p.prov.ExportKubeConfig(name, filepath.Join(t.TempDir(), "upstream"), false)
	if upstreamErr == nil {
		t.Fatal("export of a cluster that does not exist succeeded; want the upstream failure to capture")
	}
	if upstreamErr.Error() == "" {
		t.Fatal("the captured upstream error is empty; the sentinel assertions would be vacuous")
	}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	err := p.ExportKubeconfig(context.Background(), name, path)
	if err == nil {
		t.Fatal("export of a cluster that does not exist succeeded; want the fixed failure")
	}
	want := "exporting kubeconfig for kindocp-export-diagnostic-probe: kind's exporter failed " +
		"(its error text is not forwarded because it can quote the cluster's node configuration) — " +
		"the export was not written; inspect the control-plane container with kind or docker to recover the cause"
	if err.Error() != want {
		t.Errorf("export error = %q,\nwant exactly the fixed diagnostic with no upstream text:\n%q", err.Error(), want)
	}
	if strings.Contains(err.Error(), upstreamErr.Error()) {
		t.Errorf("the returned error carries the upstream detail %q", upstreamErr.Error())
	}
	if got := logs.String(); got != "" {
		t.Errorf("the failure path must log nothing (the CLI renders the provider log on its stderr);\nlog = %q", got)
	}
	if _, serr := os.Stat(path); !os.IsNotExist(serr) {
		t.Errorf("the export path must stay unwritten; stat = %v", serr)
	}
}
