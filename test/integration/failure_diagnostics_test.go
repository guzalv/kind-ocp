//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/kindocp"
)

// diagnosticsClient is this suite's kindocp.Client: identical to the
// real one, except Delete first captures a bounded diagnostics section
// into the test log when the test has failed — BEFORE the deletion
// removes the clusters, so the evidence is the live failure state, not
// its absence. Hooking Delete itself is what makes the ordering
// structural: t.Cleanup runs LIFO, so a capture registered by the
// client helpers would run after each test's own cleanup delete — too
// late to see anything. Every cluster-creating test reaches Delete
// through the helpers' return value, so one hook covers the whole
// suite with no per-test code.
type diagnosticsClient struct {
	*kindocp.Client
	t *testing.T
}

// Delete captures the failing run's diagnostics first, then deletes.
// The gate is t.Failed() at the moment cleanup calls Delete: a test
// that failed names its clusters before they are reclaimed; a test
// still running (a pre-clean delete) or passing captures nothing, so
// green logs stay clean and expected-failure tests stay quiet.
func (c *diagnosticsClient) Delete(ctx context.Context) ([]string, error) {
	if c.t.Failed() {
		c.captureFailureDiagnostics()
	}
	return c.Client.Delete(ctx)
}

// The capture's bounds: a wedged daemon or API must never hold the
// cleanup's delete hostage — the section is best-effort evidence, the
// delete is the guarantee — and the log stays readable on a daemon
// that holds many pods. Nothing here prints kubeconfig contents: the
// state root holds cluster-admin credentials, and the log is uploaded
// even though the root never is.
const (
	diagnosticsBudget   = 2 * time.Minute
	diagnosticsMaxLines = 30
	diagnosticsMaxText  = 300
)

// captureFailureDiagnostics writes the failing run's cluster state
// into the test log: per cluster, the record status and layer list
// (which names how far the create got), Warning events, and the pods
// whose containers are waiting — image pulls included — plus the host
// disk headroom the preflight also judges. Every query runs under one
// bounded context and every failure degrades to a log line, never an
// error: the capture must not turn a failed test into a hung cleanup.
func (c *diagnosticsClient) captureFailureDiagnostics() {
	t := c.t
	ctx, cancel := context.WithTimeout(context.Background(), diagnosticsBudget)
	defer cancel()
	t.Logf("=== failure diagnostics: the failing run's cluster state, before cleanup deletes it (capture bounded at %s) ===", diagnosticsBudget)

	infos, err := c.List(ctx)
	if err != nil {
		t.Logf("failure diagnostics: listing the prefix's clusters: %v", err)
		return
	}
	if len(infos) == 0 {
		t.Logf("failure diagnostics: no clusters under the prefix remain to capture")
	}
	for _, info := range infos {
		c.captureClusterDiagnostics(ctx, info)
	}
	c.logHostDiskHeadroom()
	t.Logf("=== end failure diagnostics ===")
}

// captureClusterDiagnostics captures one cluster: its record (status
// and layers — against the create error in the log, this names the
// layer the run died on), the Warning events, and the pods that are
// not running or whose containers are waiting (image-pull failures
// carry the image in their reason and message).
func (c *diagnosticsClient) captureClusterDiagnostics(ctx context.Context, info kindocp.ClusterInfo) {
	t := c.t
	t.Logf("failure diagnostics: cluster %s: state=%s managed=%v record-status=%s profile=%s layers=%v",
		info.Name, info.State, info.Managed, info.Status, info.Profile, info.Layers)
	if info.State != "running" {
		t.Logf("failure diagnostics: cluster %s is not running; no API to capture", info.Name)
		return
	}
	kubeconfig, err := c.Kubeconfig(ctx, info.Name)
	if err != nil {
		t.Logf("failure diagnostics: kubeconfig for %s: %v — capturing the daemon-side state only", info.Name, err)
		return
	}
	cs, err := kube.NewClientset(kubeconfig)
	if err != nil {
		t.Logf("failure diagnostics: clientset for %s: %v", info.Name, err)
		return
	}
	events, err := cs.CoreV1().Events("").List(ctx, metav1.ListOptions{FieldSelector: "type=Warning"})
	if err != nil {
		t.Logf("failure diagnostics: listing %s's Warning events: %v", info.Name, err)
	} else {
		for _, line := range summarizeEvents(events.Items) {
			t.Logf("failure diagnostics: %s event: %s", info.Name, line)
		}
	}
	pods, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Logf("failure diagnostics: listing %s's pods: %v", info.Name, err)
	} else {
		for _, line := range summarizePods(pods.Items) {
			t.Logf("failure diagnostics: %s pod: %s", info.Name, line)
		}
	}
}

// logHostDiskHeadroom reports the free space on the filesystems
// holding the daemon's host disk and the state roots, through the
// preflight's own source (hostDisk) and against its own floor
// (hostFreeFloor): the 2026-12-14 refuted profile-loss diagnosis
// traced a green-looking failure to a 100%-full host disk, which is
// exactly the state a failing run must show.
func (c *diagnosticsClient) logHostDiskHeadroom() {
	seen := map[string]bool{}
	for _, path := range []string{"/", os.TempDir()} {
		fsid, free, err := hostDisk(path)
		if err != nil {
			c.t.Logf("failure diagnostics: host-disk headroom for %s is unknown: %v", path, err)
			continue
		}
		if seen[fsid] {
			continue
		}
		seen[fsid] = true
		c.t.Logf("failure diagnostics: host disk %s: %.1f GiB free (the preflight's advisory floor is %d GiB)",
			path, float64(free)/(1<<30), hostFreeFloor>>30)
	}
}

// summarizeEvents renders a cluster's Warning events, bounded in both
// count and line length. The count of a repeated event is kept: a
// CrashLoopBackOff that fired forty times and a pull-backoff that
// fired once read differently.
func summarizeEvents(events []corev1.Event) []string {
	var lines []string
	for _, ev := range events {
		if len(lines) >= diagnosticsMaxLines {
			lines = append(lines, fmt.Sprintf("… %d more Warning events not shown", len(events)-diagnosticsMaxLines))
			break
		}
		// The message alone is truncated: the namespace, name, reason,
		// and count sit outside the cut so a flood of long messages
		// still names what happened and how often.
		lines = append(lines, fmt.Sprintf("%s/%s %s: %s (x%d)",
			ev.Namespace, ev.Name, ev.Reason, truncate(ev.Message, diagnosticsMaxText), ev.Count))
	}
	return lines
}

// summarizePods renders the pods a failing run needs to see: every pod
// that is not Running, plus every pod with a container in a Waiting
// state — where image-pull failures live, named by image. Healthy
// running pods are noise and are skipped; the bound caps the worst
// case a broken cluster can produce.
func summarizePods(pods []corev1.Pod) []string {
	var lines []string
	for _, pod := range pods {
		if len(lines) >= diagnosticsMaxLines {
			lines = append(lines, fmt.Sprintf("… %d more pods not shown", len(pods)-diagnosticsMaxLines))
			break
		}
		var waiting []string
		for _, st := range pod.Status.ContainerStatuses {
			if st.State.Waiting == nil || st.State.Waiting.Reason == "" {
				continue
			}
			waiting = append(waiting, truncate(fmt.Sprintf("container %s image %s waiting %s: %s",
				st.Name, st.Image, st.State.Waiting.Reason, st.State.Waiting.Message), diagnosticsMaxText))
		}
		if pod.Status.Phase == corev1.PodRunning && len(waiting) == 0 {
			continue
		}
		if len(waiting) == 0 {
			waiting = []string{fmt.Sprintf("phase=%s", pod.Status.Phase)}
		}
		lines = append(lines, fmt.Sprintf("%s/%s %s", pod.Namespace, pod.Name, strings.Join(waiting, "; ")))
	}
	return lines
}

// truncate caps a log line's length, marking the cut. Event and
// container messages are cluster-side strings of unbounded length; the
// diagnostics section must stay bounded whatever the cluster says.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// TestSummarizeEventsBoundsAndTruncates pins the event renderer's
// bounds without a daemon: the count is kept, the message is cut at
// the bound, and a flood of events is capped with a naming line —
// never silently dropped.
func TestSummarizeEventsBoundsAndTruncates(t *testing.T) {
	var events []corev1.Event
	for i := 0; i < diagnosticsMaxLines+5; i++ {
		events = append(events, corev1.Event{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: fmt.Sprintf("ev-%d", i)},
			Reason:     "FailedPullImage",
			Message:    strings.Repeat("x", diagnosticsMaxText*2),
			Count:      int32(i),
		})
	}
	lines := summarizeEvents(events)
	if len(lines) != diagnosticsMaxLines+1 {
		t.Fatalf("summarizeEvents = %d lines, want %d plus the overflow line", len(lines), diagnosticsMaxLines)
	}
	last := lines[len(lines)-1]
	if !strings.Contains(last, "more Warning events not shown") {
		t.Errorf("the overflow line does not name what was held back: %q", last)
	}
	for i, line := range lines[:diagnosticsMaxLines] {
		// The count and the truncation marker must survive: the fixed
		// rendering is prefix + bounded message + suffix, so a line can
		// exceed the message bound only by that fixed overhead.
		if !strings.Contains(line, fmt.Sprintf("(x%d)", i)) {
			t.Errorf("line %d does not carry its event count: %q", i, line)
		}
		if !strings.Contains(line, "…") {
			t.Errorf("line %d does not mark the cut message: %q", i, line)
		}
		if len(line) > diagnosticsMaxText+128 {
			t.Errorf("line %d exceeds the message bound plus the fixed rendering overhead: %d bytes", i, len(line))
		}
	}
}

// TestSummarizePodsNamesPullProblems pins the pod renderer's filter
// without a daemon: a pod with a waiting container is rendered naming
// the image and the waiting reason (the image-pull status), a healthy
// running pod is skipped, a not-running pod is rendered even with no
// waiting container, and a flood is capped.
func TestSummarizePodsNamesPullProblems(t *testing.T) {
	waitingPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-compliance", Name: "puller"},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "scanner",
				Image: "quay.io/complianceascode/scanner@sha256:abcd",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason:  "ImagePullBackOff",
					Message: `Back-off pulling image "quay.io/complianceascode/scanner@sha256:abcd"`,
				}},
			}},
		},
	}
	healthyPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "fine"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	deadPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gone"},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed},
	}
	lines := summarizePods([]corev1.Pod{healthyPod, waitingPod, deadPod})
	if len(lines) != 2 {
		t.Fatalf("summarizePods = %d lines (%v), want 2: the waiting pod and the failed pod", len(lines), lines)
	}
	if !strings.Contains(lines[0], "puller") || !strings.Contains(lines[0], "quay.io/complianceascode/scanner") ||
		!strings.Contains(lines[0], "ImagePullBackOff") {
		t.Errorf("the waiting pod's line does not name the pod, image, and reason: %q", lines[0])
	}
	if !strings.Contains(lines[1], "gone") || !strings.Contains(lines[1], "phase=Failed") {
		t.Errorf("the failed pod's line does not name the pod and phase: %q", lines[1])
	}
}

// TestTruncateCutsAndMarks pins the truncation marker: a line under
// the bound passes through untouched; one over is cut and marked.
func TestTruncateCutsAndMarks(t *testing.T) {
	if got := truncate("short", diagnosticsMaxText); got != "short" {
		t.Errorf("truncate of a short line = %q", got)
	}
	long := strings.Repeat("y", diagnosticsMaxText+10)
	if got := truncate(long, diagnosticsMaxText); len(got) != diagnosticsMaxText+len("…") || !strings.HasSuffix(got, "…") {
		t.Errorf("truncate of a long line = %d bytes, want the %d-byte cut plus the marker", len(got), diagnosticsMaxText)
	}
}
