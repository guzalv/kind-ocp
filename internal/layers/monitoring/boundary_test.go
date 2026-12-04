package monitoring

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

// The boundary probe's retryability: the open-boundary exit code is
// the one refusal the convergence loop re-probes; every other exit —
// a held boundary's 0 included — is final.
func TestVerdictRetryabilitySeparatesTheOpenBoundary(t *testing.T) {
	cases := []struct {
		exitCode int32
		want     bool
	}{
		{boundaryOpenExitCode, true},
		{0, false},
		{1, false},
		{2, false},
	}
	for _, tc := range cases {
		terminated := &corev1.ContainerStateTerminated{ExitCode: tc.exitCode}
		if got := verdictRetryable(terminated); got != tc.want {
			t.Fatalf("exit %d: verdictRetryable = %v, want %v", tc.exitCode, got, tc.want)
		}
	}
}

// The convergence loop: an open boundary is re-probed until it
// holds, a broken instrument fails on its first refusal, and the
// budget ends the re-probes carrying the last open-boundary verdict
// — never a bare context error, which certifies nothing.
func TestBoundaryConvergenceLoop(t *testing.T) {
	oldProbe, oldPause := probeOnce, boundaryReprobePause
	t.Cleanup(func() { probeOnce, boundaryReprobePause = oldProbe, oldPause })
	boundaryReprobePause = time.Millisecond

	t.Run("an open boundary is re-probed until it holds", func(t *testing.T) {
		calls := 0
		probeOnce = func(context.Context, kubernetes.Interface, string, time.Duration) (bool, error) {
			calls++
			if calls >= 3 {
				return false, nil
			}
			return true, errors.New("open")
		}
		if err := runBoundaryProbeConverging(context.Background(), nil, "image", time.Minute); err != nil {
			t.Fatalf("err = %v, want the re-probed boundary to hold", err)
		}
		if calls != 3 {
			t.Fatalf("probe calls = %d, want 3", calls)
		}
	})
	t.Run("a broken instrument fails immediately", func(t *testing.T) {
		calls := 0
		probeOnce = func(context.Context, kubernetes.Interface, string, time.Duration) (bool, error) {
			calls++
			return false, errors.New("broken")
		}
		if err := runBoundaryProbeConverging(context.Background(), nil, "image", time.Minute); err == nil {
			t.Fatal("a broken instrument passed")
		}
		if calls != 1 {
			t.Fatalf("probe calls = %d, want 1", calls)
		}
	})
	t.Run("the ended budget returns the last open-boundary verdict", func(t *testing.T) {
		probeOnce = func(context.Context, kubernetes.Interface, string, time.Duration) (bool, error) {
			return true, errors.New("open")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := runBoundaryProbeConverging(ctx, nil, "image", time.Minute)
		if err == nil || err.Error() != "open" {
			t.Fatalf("err = %v, want the last open-boundary verdict", err)
		}
	})
}
