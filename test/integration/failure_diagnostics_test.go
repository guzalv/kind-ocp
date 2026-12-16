//go:build integration

package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stackrox/kind-ocp/config"
	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/state"
	"github.com/stackrox/kind-ocp/kindocp"
	"github.com/stackrox/kind-ocp/provider"
)

// testReport is the slice of *testing.T the capture needs: the failure
// gate and the log. An interface, not the concrete type, so the
// Dockerless regression below can drive the real Delete wrapper with a
// recording stand-in and assert exactly what a red run's log shows —
// without failing the test that reads the log back.
type testReport interface {
	Failed() bool
	Logf(format string, args ...any)
}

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
	t testReport
	// prefix scopes the capture to this run's clusters: the docker CLI
	// lists every kind cluster on the shared daemon, and the capture
	// must not read another run's.
	prefix string
}

// Delete captures the failing run's diagnostics first, then deletes.
// The gate is Failed() at the moment cleanup calls Delete: a test that
// failed names its clusters before they are reclaimed; a test still
// running (a pre-clean delete) or passing captures nothing, so green
// logs stay clean and expected-failure tests stay quiet. Variadic like
// the embedded Client.Delete so must-1's Recover cleanups (and any
// future option) route through the capture, not around it.
func (c *diagnosticsClient) Delete(ctx context.Context, opts ...kindocp.DeleteOptions) ([]string, error) {
	if c.t.Failed() {
		c.captureFailureDiagnostics()
	}
	return c.Client.Delete(ctx, opts...)
}

// The capture's bounds: a wedged daemon or API must never hold the
// cleanup's delete hostage — the section is best-effort evidence, the
// delete is the guarantee — and the log stays readable on a daemon
// that holds many pods. Nothing here prints kubeconfig contents: the
// state root holds cluster-admin credentials, and the log is uploaded
// even though the root never is.
//
// diagnosticsBudget is a var, like hostDisk, so the Dockerless
// regression can shorten it; this package's tests never run in
// parallel, so the swap cannot race another reader.
var diagnosticsBudget = 2 * time.Minute

const (
	diagnosticsMaxLines = 30
	diagnosticsMaxText  = 300
	// diagnosticsMaxPodLine bounds one rendered pod line as a whole:
	// each waiting entry is already truncated to diagnosticsMaxText,
	// but a pod with many waiting containers would join them into one
	// unbounded line.
	diagnosticsMaxPodLine = 1000
)

// captureFailureDiagnostics writes the failing run's cluster state
// into the test log: per cluster, the record status and layer list
// (which names how far the create got), Warning events, and the pods
// whose containers are waiting — image pulls included — plus the host
// disk headroom the preflight also judges.
//
// Every query that can reach a wedged daemon runs under the bounded
// context through a path that honors it: the live inventory goes
// through the preflight's cancellable docker CLI probe (kind's own
// List ignores its context, so the capture must not use it), the API
// queries through the clientset (client-go cancels with the context),
// and the kubeconfig comes from the state cache only — Kubeconfig()
// would re-export through kind's context-free path. Records and disk
// headroom are local reads that need no bound. Every failure degrades
// to a log line, and the disk headroom is reported whatever else
// failed: the capture must not turn a failed test into a hung
// cleanup, and must not lose the one measurement that is always
// available.
func (c *diagnosticsClient) captureFailureDiagnostics() {
	r := c.t
	ctx, cancel := context.WithTimeout(context.Background(), diagnosticsBudget)
	defer cancel()
	r.Logf("=== failure diagnostics: the failing run's cluster state, before cleanup deletes it (capture bounded at %s) ===", diagnosticsBudget)

	recs, recErr := state.Open(c.StateRoot()).Records()
	byName := map[string]state.Record{}
	if recErr != nil {
		r.Logf("failure diagnostics: reading the state records: %v — capturing the daemon-side state only", recErr)
	} else {
		for _, rec := range recs {
			byName[rec.Name] = rec
		}
	}

	live, liveErr := c.liveClusters(ctx)
	if liveErr != nil {
		r.Logf("failure diagnostics: listing the prefix's clusters through the docker CLI: %v", liveErr)
	}

	names := make([]string, 0, len(byName)+len(live))
	for name := range byName {
		names = append(names, name)
	}
	for name := range live {
		if _, ok := byName[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if len(names) == 0 {
		r.Logf("failure diagnostics: no clusters under the prefix remain to capture")
	}
	for _, name := range names {
		c.captureClusterDiagnostics(ctx, name, byName[name], live[name])
	}
	c.logHostDiskHeadroom()
	r.Logf("=== end failure diagnostics ===")
}

// kindClusterLabel is the Docker label kind puts on every node
// container — kind's stable public contract, kept in kind's internal
// packages. internal/provider/kind mirrors the label privately for its
// own docker calls; this harness carries its own copy because the
// capture inventory below queries the docker CLI directly (kind's List
// ignores its context, so a bounded capture cannot use it) and the
// provider's copy is not for export.
const kindClusterLabel = "io.x-k8s.kind.cluster"

// liveClusters returns this prefix's live kind clusters through the
// docker CLI under ctx: the same query kind's own List makes — docker
// ps -a over the kind cluster label — but run through the preflight's
// cancellable probe, because kind's library List ignores its context
// and a wedged daemon would hold the capture past its budget. The
// prefix check keeps other runs' clusters out of the capture.
func (c *diagnosticsClient) liveClusters(ctx context.Context) (map[string]bool, error) {
	out, err := dockerOutput(ctx,
		"ps", "-a",
		"--filter", "label="+kindClusterLabel,
		"--format", fmt.Sprintf(`{{.Label %q}}`, kindClusterLabel))
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name != "" && config.IsGeneratedClusterName(c.prefix, name) {
			live[name] = true
		}
	}
	return live, nil
}

// captureClusterDiagnostics captures one cluster: its record (status
// and layers — against the create error in the log, this names the
// layer the run died on), the Warning events, and the pods that are
// not running or whose containers wait (image-pull failures carry the
// image in their reason and message). The kubeconfig is the state
// cache only: a cluster this run created always has one (create
// exports it before any layer runs), a missing cache degrades to the
// daemon-side state, and Kubeconfig()'s re-export would run through
// kind's context-free path — the one bound this capture exists to
// keep. The docker inventory proves presence, not liveness — a
// stopped container is present, and its API queries then fail with
// connection errors that degrade to log lines — so the state says
// present/missing, never running.
func (c *diagnosticsClient) captureClusterDiagnostics(ctx context.Context, name string, rec state.Record, present bool) {
	r := c.t
	stateStr := "missing"
	if present {
		stateStr = "present"
	}
	if rec.Name != "" {
		r.Logf("failure diagnostics: cluster %s: state=%s managed=true record-status=%s profile=%s layers=%v",
			name, stateStr, rec.Status, rec.Profile, rec.Layers)
	} else {
		r.Logf("failure diagnostics: cluster %s: state=%s managed=false record-status=none profile=none layers=[] (no state record)",
			name, stateStr)
	}
	if !present {
		r.Logf("failure diagnostics: cluster %s is missing; no API to capture", name)
		return
	}
	kcPath, found, err := c.CachedKubeconfig(name)
	if err != nil {
		r.Logf("failure diagnostics: cached kubeconfig for %s: %v — capturing the daemon-side state only", name, err)
		return
	}
	if !found {
		r.Logf("failure diagnostics: no cached kubeconfig for %s — capturing the daemon-side state only", name)
		return
	}
	cs, err := kube.NewClientset(kcPath)
	if err != nil {
		r.Logf("failure diagnostics: clientset for %s: %v", name, err)
		return
	}
	events, err := cs.CoreV1().Events("").List(ctx, metav1.ListOptions{FieldSelector: "type=Warning"})
	if err != nil {
		r.Logf("failure diagnostics: listing %s's Warning events: %v", name, err)
	} else {
		for _, line := range summarizeEvents(events.Items) {
			r.Logf("failure diagnostics: %s event: %s", name, line)
		}
	}
	pods, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		r.Logf("failure diagnostics: listing %s's pods: %v", name, err)
	} else {
		for _, line := range summarizePods(pods.Items) {
			r.Logf("failure diagnostics: %s pod: %s", name, line)
		}
	}
}

// logHostDiskHeadroom reports the free space on the filesystems
// holding the daemon's host disk and the state roots, through the
// preflight's own source (hostDisk) and against its own floor
// (hostFreeFloor): the 2026-12-14 refuted profile-loss diagnosis
// traced a green-looking failure to a 100%-full host disk, which is
// exactly the state a failing run must show. It runs last and
// unconditionally: it is a local read, so no earlier failure can
// starve it.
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

// pullWaitReasons are the kubelet's waiting-state reasons that name
// an image-pull failure — the one signal a red run must not lose to
// the volume around it, so pods carrying one render ahead of every
// other pod line, before the cap is applied.
var pullWaitReasons = map[string]bool{
	"ErrImagePull":     true,
	"ImagePullBackOff": true,
	"InvalidImageName": true,
}

// summarizePods renders the pods a failing run needs to see: every pod
// that is not Running, plus every pod with a container in a Waiting
// state — init containers included, where an init image's pull failure
// lives even when the pod's Warning event has rotated away — named by
// image. Succeeded pods are skipped: a completed Job is noise that
// cannot explain a red run, and thirty of them will fill the cap
// before the pending pod that can. Pods waiting on an image pull
// render FIRST, ahead of every other pod line and before the cap is
// applied, and the pull wait leads within its own pod's line too: the
// line is bounded as a whole, so ordinary waits joined ahead of it
// could push it past the cut. Within an entry the reason leads the
// image and message: the entry has its own cut, and a long image
// reference could bury the reason past it. Benign volume cannot hide
// the pull status at any level. The overflow line counts the pods
// actually held back, not the skipped ones.
func summarizePods(pods []corev1.Pod) []string {
	var pullFailures, rest []string
	for _, pod := range pods {
		if pod.Status.Phase == corev1.PodSucceeded {
			continue
		}
		var pullWaits, otherWaits []string
		for _, group := range []struct {
			label string
			sts   []corev1.ContainerStatus
		}{
			{"init container", pod.Status.InitContainerStatuses},
			{"container", pod.Status.ContainerStatuses},
		} {
			for _, st := range group.sts {
				if st.State.Waiting == nil || st.State.Waiting.Reason == "" {
					continue
				}
				// The reason leads: the entry's own cut must
				// not fall inside a long image reference and
				// erase the one word that names the failure.
				entry := truncate(fmt.Sprintf("%s %s waiting %s image %s: %s",
					group.label, st.Name, st.State.Waiting.Reason, st.Image, st.State.Waiting.Message), diagnosticsMaxText)
				if pullWaitReasons[st.State.Waiting.Reason] {
					pullWaits = append(pullWaits, entry)
				} else {
					otherWaits = append(otherWaits, entry)
				}
			}
		}
		waiting := append(pullWaits, otherWaits...)
		if pod.Status.Phase == corev1.PodRunning && len(waiting) == 0 {
			continue
		}
		if len(waiting) == 0 {
			waiting = []string{fmt.Sprintf("phase=%s", pod.Status.Phase)}
		}
		line := truncate(fmt.Sprintf("%s/%s %s", pod.Namespace, pod.Name, strings.Join(waiting, "; ")), diagnosticsMaxPodLine)
		if len(pullWaits) > 0 {
			pullFailures = append(pullFailures, line)
		} else {
			rest = append(rest, line)
		}
	}
	lines := append(pullFailures, rest...)
	if len(lines) <= diagnosticsMaxLines {
		return lines
	}
	held := len(lines) - diagnosticsMaxLines
	return append(lines[:diagnosticsMaxLines:diagnosticsMaxLines],
		fmt.Sprintf("… %d more pods not shown", held))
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
// the image and the waiting reason (the image-pull status), a waiting
// init container is rendered as such, a healthy running pod is
// skipped, a not-running pod is rendered even with no waiting
// container, a flood is capped, and no rendered line — not even one
// from a pod with many waiting containers — exceeds the line bound.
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
	initWaitingPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "stackrox", Name: "init-puller"},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name:  "create-certs",
				Image: "quay.io/stackrox/collector@sha256:beef",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason:  "ErrImagePull",
					Message: `manifest unknown`,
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
	manyWaiting := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "flood", Name: "many"},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
	for i := 0; i < 8; i++ {
		manyWaiting.Status.ContainerStatuses = append(manyWaiting.Status.ContainerStatuses, corev1.ContainerStatus{
			Name:  fmt.Sprintf("c%d", i),
			Image: strings.Repeat("i", diagnosticsMaxText),
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason:  "CrashLoopBackOff",
				Message: strings.Repeat("m", diagnosticsMaxText),
			}},
		})
	}
	lines := summarizePods([]corev1.Pod{healthyPod, waitingPod, initWaitingPod, deadPod, manyWaiting})
	if len(lines) != 4 {
		t.Fatalf("summarizePods = %d lines (%v), want 4: the two waiting pods, the failed pod, and the flood", len(lines), lines)
	}
	if !strings.Contains(lines[0], "puller") || !strings.Contains(lines[0], "quay.io/complianceascode/scanner") ||
		!strings.Contains(lines[0], "ImagePullBackOff") {
		t.Errorf("the waiting pod's line does not name the pod, image, and reason: %q", lines[0])
	}
	if !strings.Contains(lines[1], "init-puller") || !strings.Contains(lines[1], "init container") ||
		!strings.Contains(lines[1], "quay.io/stackrox/collector") || !strings.Contains(lines[1], "ErrImagePull") {
		t.Errorf("the waiting init container's line does not name the pod, its init-ness, image, and reason: %q", lines[1])
	}
	if !strings.Contains(lines[2], "gone") || !strings.Contains(lines[2], "phase=Failed") {
		t.Errorf("the failed pod's line does not name the pod and phase: %q", lines[2])
	}
	if len(lines[3]) > diagnosticsMaxPodLine+len("…") {
		t.Errorf("a pod with many waiting containers produced a %d-byte line, over the %d-byte bound plus the cut marker: %q",
			len(lines[3]), diagnosticsMaxPodLine, lines[3])
	}
	if !strings.HasSuffix(lines[3], "…") {
		t.Errorf("the bounded line must mark the cut: %q", lines[3])
	}
}

// TestSummarizePodsCannotHidePullFailures pins the cap's priority. The
// review's probe: a red run's cluster held 30 Succeeded pods followed
// by one pending ImagePullBackOff pod, and the renderer printed only
// the 30 phase=Succeeded lines plus the overflow line — erasing the
// one pull status that explained the failure. Succeeded pods are
// skipped outright now, and a pull failure renders ahead of the cap
// wherever it sits in the list. The review's second probe found the
// same flaw one level down: within one pod, ordinary waits joined
// ahead of the pull entry could push it past the line bound — the
// pull wait leads its own pod's line too. The review's third probe
// found it inside the entry itself: a long image reference pushed the
// waiting reason past the entry's own 300-byte cut — the reason now
// leads the image and message inside the entry.
func TestSummarizePodsCannotHidePullFailures(t *testing.T) {
	pullFail := corev1.Pod{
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

	t.Run("succeeded pods are skipped, never cap filler", func(t *testing.T) {
		var pods []corev1.Pod
		for i := 0; i < diagnosticsMaxLines+5; i++ {
			pods = append(pods, corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: fmt.Sprintf("job-%d", i)},
				Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
			})
		}
		pods = append(pods, pullFail)
		lines := summarizePods(pods)
		if len(lines) != 1 {
			t.Fatalf("summarizePods = %d lines (%v), want exactly the pull failure: Succeeded pods are noise, never cap filler", len(lines), lines)
		}
		if !strings.Contains(lines[0], "ImagePullBackOff") || !strings.Contains(lines[0], "puller") {
			t.Errorf("the single rendered line is not the pull failure: %q", lines[0])
		}
	})

	t.Run("a pull failure renders first even when the cap bites", func(t *testing.T) {
		var pods []corev1.Pod
		for i := 0; i < diagnosticsMaxLines+5; i++ {
			pods = append(pods, corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: fmt.Sprintf("pending-%d", i)},
				Status:     corev1.PodStatus{Phase: corev1.PodPending},
			})
		}
		pods = append(pods, pullFail)
		lines := summarizePods(pods)
		if len(lines) != diagnosticsMaxLines+1 {
			t.Fatalf("summarizePods = %d lines, want %d kept plus the overflow line", len(lines), diagnosticsMaxLines)
		}
		if !strings.Contains(lines[0], "ImagePullBackOff") || !strings.Contains(lines[0], "puller") {
			t.Errorf("the pull failure is not the first line: %q", lines[0])
		}
		held := diagnosticsMaxLines + 5 + 1 - diagnosticsMaxLines
		last := lines[len(lines)-1]
		if !strings.Contains(last, fmt.Sprintf("… %d more pods not shown", held)) {
			t.Errorf("the overflow line does not count the pods actually held back (%d): %q", held, last)
		}
	})

	t.Run("a pull failure leads its own pod line even under the line bound", func(t *testing.T) {
		// The review's same-pod probe: four sidecars waiting in
		// CreateContainerConfigError followed by one app in
		// ImagePullBackOff joined their entries in scan order, and
		// the 1000-byte line bound cut the pull entry — the only
		// wait that explained the failure — while the sidecar noise
		// survived.
		pod := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "stackrox", Name: "admission"},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		}
		for i := 0; i < 4; i++ {
			pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
				Name:  fmt.Sprintf("sidecar-%d", i),
				Image: strings.Repeat("i", diagnosticsMaxText),
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason:  "CreateContainerConfigError",
					Message: strings.Repeat("m", diagnosticsMaxText),
				}},
			})
		}
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
			Name:  "app",
			Image: "example.test/app:v1",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason:  "ImagePullBackOff",
				Message: `Back-off pulling image "example.test/app:v1"`,
			}},
		})
		lines := summarizePods([]corev1.Pod{pod})
		if len(lines) != 1 {
			t.Fatalf("summarizePods = %d lines (%v), want exactly the one pod's line", len(lines), lines)
		}
		line := lines[0]
		pullAt := strings.Index(line, "waiting ImagePullBackOff image example.test/app:v1")
		if pullAt < 0 {
			t.Fatalf("the line omits the pull failure's image and reason: %q", line)
		}
		if otherAt := strings.Index(line, "CreateContainerConfigError"); otherAt >= 0 && otherAt < pullAt {
			t.Errorf("an ordinary wait renders ahead of the pod's pull wait: %q", line)
		}
		if !strings.HasSuffix(line, "…") {
			t.Errorf("the bound was never exercised — the probe needs entries past the cut: %q", line)
		}
		if len(line) > diagnosticsMaxPodLine+len("…") {
			t.Errorf("the line is %d bytes, over the %d-byte bound plus the cut marker", len(line), diagnosticsMaxPodLine)
		}
	})

	t.Run("a pull failure's reason survives a long image reference", func(t *testing.T) {
		// The review's probe: a valid-length 287-byte digest
		// reference put the entry's only waiting reason past the
		// 300-byte entry cut — the rendered line named a clipped
		// digest and no reason at all, erasing the one word that
		// explained the failure.
		longImage := "registry.example.test/stackrox/" +
			strings.Repeat("abcd", 46) + "@sha256:" + strings.Repeat("f", 64)
		pod := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "stackrox", Name: "admission"},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "app",
					Image: longImage,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: "Back-off pulling image " + longImage,
					}},
				}},
			},
		}
		lines := summarizePods([]corev1.Pod{pod})
		if len(lines) != 1 {
			t.Fatalf("summarizePods = %d lines (%v), want exactly the one pod's line", len(lines), lines)
		}
		line := lines[0]
		if !strings.Contains(line, "waiting ImagePullBackOff") {
			t.Errorf("the line omits the waiting reason — the one signal that names the failure: %q", line)
		}
		if !strings.Contains(line, "registry.example.test/stackrox/") {
			t.Errorf("the line omits recognizable image text: %q", line)
		}
		if !strings.HasSuffix(line, "…") {
			t.Errorf("the entry bound was never exercised — the probe needs the entry past its cut: %q", line)
		}
		if len(line) > diagnosticsMaxPodLine+len("…") {
			t.Errorf("the line is %d bytes, over the %d-byte bound plus the cut marker", len(line), diagnosticsMaxPodLine)
		}
	})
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

// withDiagnosticsBudget shortens the capture's budget for one test and
// restores it after: the production budget is minutes, and the
// regression's stalled probes must cost milliseconds.
func withDiagnosticsBudget(t *testing.T, d time.Duration) {
	t.Helper()
	old := diagnosticsBudget
	diagnosticsBudget = d
	t.Cleanup(func() { diagnosticsBudget = old })
}

// eventLog is the ordered record the Dockerless regression asserts
// over: the capture's log lines (through recordingReport) and the
// delete's provisioner calls (through recProvisioner) land in one
// sequence, so their order proves which ran first. Everything runs on
// the test's goroutine, so no lock is needed.
type eventLog struct {
	events []string
}

func (l *eventLog) add(e string) {
	l.events = append(l.events, e)
}

// firstWith returns the index of the first entry containing needle,
// -1 when none does.
func (l *eventLog) firstWith(needle string) int {
	for i, e := range l.events {
		if strings.Contains(e, needle) {
			return i
		}
	}
	return -1
}

// recordingReport is a testReport the regression controls and reads
// back: Failed() is whatever the case needs — true to prove the
// failing-run capture, false to prove the passing-run silence — and
// Logf records the exact lines a red run's log would carry.
type recordingReport struct {
	events *eventLog
	failed bool
}

func (r *recordingReport) Failed() bool { return r.failed }
func (r *recordingReport) Logf(format string, args ...any) {
	r.events.add(fmt.Sprintf(format, args...))
}

// recProvisioner is a provider.Provisioner that records its calls and
// touches nothing: the regression drives the real kindocp.Client
// Delete path with no daemon at all. When serverURL is set,
// ExportKubeconfig writes a kubeconfig pointing at that API server —
// the delete proof reads the cluster identity through the exported
// file, so the subtests that expect a proven delete plant the same
// server the identity query needs.
type recProvisioner struct {
	events     *eventLog
	list       []string
	kubeconfig []byte
}

func (p *recProvisioner) Create(ctx context.Context, opts provider.CreateOptions) (bool, error) {
	p.events.add("provisioner.Create")
	return false, nil
}

func (p *recProvisioner) Delete(ctx context.Context, name string, kubeconfigPath string, expectedContainerID string) error {
	p.events.add("provisioner.Delete " + name + " " + expectedContainerID)
	return nil
}

func (p *recProvisioner) List(ctx context.Context) ([]string, error) {
	p.events.add("provisioner.List")
	return p.list, nil
}

func (p *recProvisioner) ControlPlaneContainerID(ctx context.Context, cluster string) (string, error) {
	p.events.add("provisioner.ControlPlaneContainerID " + cluster)
	return "diag-control-plane", nil
}

func (p *recProvisioner) ExportKubeconfig(ctx context.Context, name string, path string) error {
	p.events.add("provisioner.ExportKubeconfig")
	if p.kubeconfig != nil {
		if err := os.WriteFile(path, p.kubeconfig, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// diagPrefix is the regression's prefix: a generated cluster under it
// is diagPrefix-1, a foreign name the capture must ignore.
const diagPrefix = "kindocp-it-diag"

// diagInstanceUID is the kube-system namespace UID the harness's
// record is bound to — the identity a create records once the cluster
// answers, and what an answering test API must serve for the delete's
// ownership proof to pass (must-1). Subtests that premise an
// unreachable or missing API get the proof's refusal instead.
const diagInstanceUID = "0e556a01-2a04-4d6f-8f68-47cf0d5c7321"

// serveDiagAPI answers the one query the ownership proof makes — the
// kube-system namespace carrying diagInstanceUID. The capture never
// reaches it in the subtests that plant this server (an unknown
// inventory presence skips the API queries), so no event or pod
// handlers are served.
// newDiagTLS serves mux over TLS with a self-signed pair the planted
// kubeconfigs embed — kind's export shape: https server, embedded CA
// data, embedded client cert and key, never a token or the insecure
// flag (the delete proof's restricted reader refuses those).
func newDiagTLS(mux *http.ServeMux) (*httptest.Server, []byte, []byte) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "diag"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		panic(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	return srv, certPEM, keyPEM
}

func serveDiagAPI(t *testing.T) (*httptest.Server, []byte, []byte) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/kube-system", serveKubeSystemUID)
	srv, certPEM, keyPEM := newDiagTLS(mux)
	t.Cleanup(srv.Close)
	return srv, certPEM, keyPEM
}

// serveKubeSystemUID renders the namespace the proof reads: the
// harness record's identity.
func serveKubeSystemUID(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: diagInstanceUID},
	})
}

// newDiagnosticsHarness builds a real kindocp.Client over the
// recording provisioner, writes one bound pending record for
// diagPrefix-1 (the shape a create interrupted mid-layer leaves once
// the cluster has answered: instance identity recorded, layers not
// yet finished), and returns the wrapped client whose Delete the
// regression drives, logging into report. The state root is ensured
// and marked so the client's own delete path can remove it.
func newDiagnosticsHarness(t *testing.T, prov *recProvisioner, report testReport) *diagnosticsClient {
	t.Helper()
	prefixCopy := diagPrefix
	count := 1
	profile := "minimal"
	cfg, err := config.Resolve(config.Flags{
		Prefix:  &prefixCopy,
		Count:   &count,
		Profile: &profile,
	}, config.Env{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateRoot = filepath.Join(t.TempDir(), "state")
	// The production bound on the identity read is minutes (the node
	// wait); the regression's black-hole API must stay cheap, while a
	// loaded runner still gets loopback answers through in time.
	cfg.Timeouts.NodeReady = 2 * time.Second
	client, err := kindocp.New(kindocp.Options{Config: cfg, Provisioner: prov, Log: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	store := state.Open(client.StateRoot())
	if _, err := store.EnsureRoot(); err != nil {
		t.Fatal(err)
	}
	rec := state.Record{
		Name:       diagPrefix + "-1",
		Context:    "kind-" + diagPrefix + "-1",
		Profile:    "minimal",
		Layers:     []string{"config-openshift", "olm"},
		Status:     "pending",
		InstanceID: diagInstanceUID,
		// Matches the recProvisioner's ControlPlaneContainerID so the
		// delete's ownership proof binds the planted record.
		ControlPlaneContainerID: "diag-control-plane",
	}
	if err := store.WriteRecord(rec); err != nil {
		t.Fatal(err)
	}
	prov.list = []string{diagPrefix + "-1"}
	return &diagnosticsClient{Client: client, t: report, prefix: diagPrefix}
}

// plantKubeconfig writes the cached kubeconfig a real create would
// have exported, pointing at serverURL: the capture reads the API
// through the state cache only, so the regression plants exactly that
// file instead of exporting through the provider. The TLS skip is for
// the black-hole listener, which never completes a handshake; against
// the plain-HTTP test server the flag is inert.
// diagKubeconfig is the kubeconfig the regression plants and the fake
// provisioner exports: one cluster pointed at serverURL, TLS skipped
// (the black-hole listener never handshakes; the flag is inert
// against the plain-HTTP test server).
// diagKubeconfig is kind's export shape: embedded CA data, embedded
// client cert and key, never a token or the insecure flag. The nil-cert
// form (the black-hole cache plant) keeps the capture-only token
// shape the proof never reads.
func diagKubeconfig(serverURL string, certPEM, keyPEM []byte) string {
	cluster := "    server: " + serverURL + "\n    insecure-skip-tls-verify: true"
	user := "    token: probe"
	if certPEM != nil {
		cluster = "    server: " + serverURL + "\n    certificate-authority-data: " + base64.StdEncoding.EncodeToString(certPEM)
		user = "    client-certificate-data: " + base64.StdEncoding.EncodeToString(certPEM) + "\n    client-key-data: " + base64.StdEncoding.EncodeToString(keyPEM)
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
%s
contexts:
- name: c
  context:
    cluster: c
    user: u
current-context: c
users:
- name: u
  user:
%s
`, cluster, user)
}

func plantKubeconfig(t *testing.T, c *diagnosticsClient, serverURL string, certPEM, keyPEM []byte) {
	t.Helper()
	kcPath, err := state.Open(c.StateRoot()).KubeconfigPath(diagPrefix + "-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kcPath, []byte(diagKubeconfig(serverURL, certPEM, keyPEM)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestFailureDiagnosticsBoundsAndOrder proves the capture's bounds and
// ordering Dockerless: the docker CLI is a PATH shim (stalling,
// erroring, or answering), the client's provisioner a recorder, and
// the test report a recorder the assertions read back. No requireDocker
// gate — nothing here needs a daemon.
func TestFailureDiagnosticsBoundsAndOrder(t *testing.T) {
	// The production budget is minutes; the regression's stalled probe
	// must cost milliseconds.
	withDiagnosticsBudget(t, 750*time.Millisecond)

	t.Run("stalled inventory degrades within the budget and the delete still runs", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ps-asked")
		fakeDocker(t, fmt.Sprintf(`#!/bin/sh
case "$1" in
  ps)
    printf asked >> %q
    while :; do :; done
    ;;
  *)
    exit 0
    ;;
esac`, marker))
		events := &eventLog{}
		prov := &recProvisioner{events: events}
		client := newDiagnosticsHarness(t, prov, &recordingReport{events: events, failed: true})
		srv, certPEM, keyPEM := serveDiagAPI(t)
		plantKubeconfig(t, client, srv.URL, certPEM, keyPEM)
		prov.kubeconfig = []byte(diagKubeconfig(srv.URL, certPEM, keyPEM))

		start := time.Now()
		if _, err := client.Delete(context.Background()); err != nil {
			t.Fatalf("delete after a stalled capture: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("the cleanup took %s — a stalled docker query must not hold the delete past the capture's bounded budget", elapsed)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("the capture never asked the docker CLI (the stall was not exercised): %v", err)
		}
		// The record and the disk headroom are local reads: a wedged
		// daemon must not starve them.
		if i := events.firstWith("record-status=pending"); i < 0 {
			t.Errorf("the pending record did not render while the daemon stalled; events: %v", events.events)
		}
		if i := events.firstWith("host disk"); i < 0 {
			t.Errorf("the host-disk headroom did not render while the daemon stalled; events: %v", events.events)
		}
		end := events.firstWith("=== end failure diagnostics ===")
		listAt := events.firstWith("provisioner.List")
		delAt := events.firstWith("provisioner.Delete " + diagPrefix + "-1")
		if end < 0 || listAt < 0 || delAt < 0 {
			t.Fatalf("capture or delete incomplete: end=%d list=%d delete=%d; events: %v", end, listAt, delAt, events.events)
		}
		if !(end < listAt && listAt < delAt) {
			t.Fatalf("the capture must complete before the delete; end=%d list=%d delete=%d", end, listAt, delAt)
		}
	})

	t.Run("inventory error degrades to a log line and the delete still runs", func(t *testing.T) {
		fakeDocker(t, `#!/bin/sh
case "$1" in
  ps)
    echo "docker: boom" >&2
    exit 1
    ;;
  *)
    exit 0
    ;;
esac`)
		events := &eventLog{}
		prov := &recProvisioner{events: events}
		client := newDiagnosticsHarness(t, prov, &recordingReport{events: events, failed: true})
		srv, certPEM, keyPEM := serveDiagAPI(t)
		plantKubeconfig(t, client, srv.URL, certPEM, keyPEM)
		prov.kubeconfig = []byte(diagKubeconfig(srv.URL, certPEM, keyPEM))

		if _, err := client.Delete(context.Background()); err != nil {
			t.Fatalf("delete after a failed capture: %v", err)
		}
		if i := events.firstWith("listing the prefix's clusters"); i < 0 {
			t.Errorf("the inventory error did not degrade to a log line; events: %v", events.events)
		} else if !strings.Contains(events.events[i], "boom") {
			t.Errorf("the degradation line does not carry the docker error; events: %v", events.events)
		}
		for _, want := range []string{"record-status=pending", "host disk", "=== end failure diagnostics ===", "provisioner.List", "provisioner.Delete " + diagPrefix + "-1"} {
			if events.firstWith(want) < 0 {
				t.Errorf("missing %q after an inventory error; events: %v", want, events.events)
			}
		}
	})

	t.Run("working inventory captures the prefix's clusters before the delete refuses", func(t *testing.T) {
		// The shim answers with this run's cluster AND a foreign one:
		// the capture must scope itself to the prefix. No kubeconfig is
		// planted: the capture degrades in place, and the delete's
		// ownership proof (must-1) then refuses — an unprovable cluster
		// is never deleted by a plain delete.
		fakeDocker(t, fmt.Sprintf(`#!/bin/sh
case "$1" in
  ps)
    printf '%%s\n%%s\n' '%s-1' 'someone-else-1'
    ;;
  *)
    exit 0
    ;;
esac`, diagPrefix))
		events := &eventLog{}
		prov := &recProvisioner{events: events}
		client := newDiagnosticsHarness(t, prov, &recordingReport{events: events, failed: true})

		_, err := client.Delete(context.Background())
		if !errors.Is(err, kindocp.ErrUnproven) {
			t.Fatalf("delete with no cached kubeconfig: want an %s refusal, got %v", kindocp.ErrUnproven, err)
		}
		if !strings.Contains(err.Error(), "--recover") {
			t.Errorf("the refusal does not name the recovery path: %v", err)
		}
		if events.firstWith("provisioner.Delete ") >= 0 {
			t.Errorf("an unproven cluster was deleted; events: %v", events.events)
		}
		clusterAt := events.firstWith("cluster " + diagPrefix + "-1: state=present")
		if clusterAt < 0 {
			t.Fatalf("the present cluster's line did not render; events: %v", events.events)
		}
		if events.firstWith("someone-else") >= 0 {
			t.Errorf("the capture read a foreign cluster; events: %v", events.events)
		}
		if i := events.firstWith("no cached kubeconfig"); i < 0 || i < clusterAt {
			t.Errorf("the missing kubeconfig cache did not degrade in place after the cluster line; events: %v", events.events)
		}
		endAt := events.firstWith("=== end failure diagnostics ===")
		if endAt < 0 {
			endAt = len(events.events)
		}
		if i := events.firstWith("provisioner.ExportKubeconfig"); i >= 0 && i < endAt {
			t.Errorf("the capture re-exported a kubeconfig through the unbounded provider path; events: %v", events.events)
		}
		end := events.firstWith("=== end failure diagnostics ===")
		listAt := events.firstWith("provisioner.List")
		if end < 0 || listAt < 0 || end >= listAt {
			t.Fatalf("the capture must complete before the delete attempt; end=%d list=%d; events: %v", end, listAt, events.events)
		}
	})

	// The kube API queries are the capture's other daemon-reachable
	// path, and they get their own wedged-and-answering pair: the
	// kubeconfig is planted in the state cache (never re-exported
	// through the provider), so the clientset dials exactly what the
	// subtest serves.
	t.Run("black-hole kube API degrades within the budget and the delete refuses", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		// A wedged API server: accept every connection, read nothing
		// off it, answer nothing — the request never completes.
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					buf := make([]byte, 512)
					for {
						if _, err := c.Read(buf); err != nil {
							return
						}
					}
				}(conn)
			}
		}()

		fakeDocker(t, fmt.Sprintf(`#!/bin/sh
case "$1" in
  ps)
    printf '%%s\n' '%s-1'
    ;;
  *)
    exit 0
    ;;
esac`, diagPrefix))
		events := &eventLog{}
		prov := &recProvisioner{events: events}
		client := newDiagnosticsHarness(t, prov, &recordingReport{events: events, failed: true})
		plantKubeconfig(t, client, "https://"+l.Addr().String(), nil, nil)

		start := time.Now()
		_, err = client.Delete(context.Background())
		if !errors.Is(err, kindocp.ErrUnproven) {
			t.Fatalf("delete after a black-hole API capture: want an %s refusal, got %v", kindocp.ErrUnproven, err)
		}
		if !strings.Contains(err.Error(), "--recover") {
			t.Errorf("the refusal does not name the recovery path: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("the cleanup took %s — a stalled kube API query must not hold the delete past the capture's bounded budget", elapsed)
		}
		if events.firstWith("cluster "+diagPrefix+"-1: state=present") < 0 {
			t.Fatalf("the present cluster's line did not render; events: %v", events.events)
		}
		// The degradation must be the context deadline — the
		// empirical proof the bounded context cancelled the
		// client-go request, not a mere connection error.
		for _, q := range []string{"Warning events", "pods"} {
			i := events.firstWith("listing " + diagPrefix + "-1's " + q)
			if i < 0 {
				t.Fatalf("the stalled %s listing did not degrade to a log line; events: %v", q, events.events)
			}
			if !strings.Contains(events.events[i], "context deadline exceeded") {
				t.Errorf("the %s-listing degradation is not the deadline: %q", q, events.events[i])
			}
		}
		for _, want := range []string{"host disk", "=== end failure diagnostics ==="} {
			if events.firstWith(want) < 0 {
				t.Errorf("missing %q after a stalled API; events: %v", want, events.events)
			}
		}
		end := events.firstWith("=== end failure diagnostics ===")
		listAt := events.firstWith("provisioner.List")
		if end < 0 || listAt < 0 || end >= listAt {
			t.Fatalf("the capture must complete before the delete attempt; end=%d list=%d; events: %v", end, listAt, events.events)
		}
		if events.firstWith("provisioner.Delete ") >= 0 {
			t.Errorf("an unproven cluster was deleted; events: %v", events.events)
		}
	})

	t.Run("answering kube API renders the failure state before the delete", func(t *testing.T) {
		mux := http.NewServeMux()
		// The identity the ownership proof reads: without it the
		// delete refuses before reaching the provisioner.
		mux.HandleFunc("/api/v1/namespaces/kube-system", serveKubeSystemUID)
		mux.HandleFunc("/api/v1/events", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(corev1.EventList{
				Items: []corev1.Event{{
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "ev-1"},
					Reason:     "FailedScheduling",
					Message:    "0/1 nodes are available: 1 Insufficient memory.",
					Count:      3,
					Type:       "Warning",
				}},
			})
		})
		mux.HandleFunc("/api/v1/pods", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(corev1.PodList{
				Items: []corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{Namespace: "openshift-compliance", Name: "scanner"},
						Status: corev1.PodStatus{
							Phase: corev1.PodPending,
							ContainerStatuses: []corev1.ContainerStatus{{
								Name:  "scanner",
								Image: "quay.io/probe/scanner@sha256:ffff",
								State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
									Reason:  "ImagePullBackOff",
									Message: `Back-off pulling image "quay.io/probe/scanner@sha256:ffff"`,
								}},
							}},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Namespace: "stackrox", Name: "admission"},
						Status: corev1.PodStatus{
							Phase: corev1.PodPending,
							InitContainerStatuses: []corev1.ContainerStatus{{
								Name:  "create-certs",
								Image: "quay.io/probe/collector@sha256:eeee",
								State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
									Reason:  "ErrImagePull",
									Message: "manifest unknown",
								}},
							}},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "healthy"},
						Status:     corev1.PodStatus{Phase: corev1.PodRunning},
					},
				},
			})
		})
		srv, certPEM, keyPEM := newDiagTLS(mux)
		defer srv.Close()

		fakeDocker(t, fmt.Sprintf(`#!/bin/sh
case "$1" in
  ps)
    printf '%%s\n' '%s-1'
    ;;
  *)
    exit 0
    ;;
esac`, diagPrefix))
		events := &eventLog{}
		prov := &recProvisioner{events: events}
		client := newDiagnosticsHarness(t, prov, &recordingReport{events: events, failed: true})
		plantKubeconfig(t, client, srv.URL, certPEM, keyPEM)
		prov.kubeconfig = []byte(diagKubeconfig(srv.URL, certPEM, keyPEM))

		if _, err := client.Delete(context.Background()); err != nil {
			t.Fatalf("delete after a working-API capture: %v", err)
		}
		for _, want := range []string{
			"cluster " + diagPrefix + "-1: state=present managed=true record-status=pending",
			"event: ns-a/ev-1 FailedScheduling: 0/1 nodes are available: 1 Insufficient memory. (x3)",
			"pod: openshift-compliance/scanner container scanner waiting ImagePullBackOff image quay.io/probe/scanner@sha256:ffff",
			"pod: stackrox/admission init container create-certs waiting ErrImagePull image quay.io/probe/collector@sha256:eeee",
			"host disk",
			"=== end failure diagnostics ===",
		} {
			if events.firstWith(want) < 0 {
				t.Errorf("the capture did not render %q; events: %v", want, events.events)
			}
		}
		if events.firstWith("kube-system/healthy") >= 0 {
			t.Errorf("the healthy running pod was rendered; events: %v", events.events)
		}
		for _, e := range events.events {
			if strings.Contains(e, "listing ") || strings.Contains(e, "capturing the daemon-side state only") ||
				strings.Contains(e, "no cached kubeconfig") || strings.Contains(e, "is missing; no API to capture") {
				t.Errorf("an unexpected degradation line on the working-API path: %q", e)
			}
		}
		end := events.firstWith("=== end failure diagnostics ===")
		listAt := events.firstWith("provisioner.List")
		delAt := events.firstWith("provisioner.Delete " + diagPrefix + "-1")
		if end < 0 || listAt < 0 || delAt < 0 || !(end < listAt && listAt < delAt) {
			t.Fatalf("the capture must complete before the delete; end=%d list=%d delete=%d; events: %v", end, listAt, delAt, events.events)
		}
	})

	t.Run("a passing test captures nothing", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ps-asked")
		fakeDocker(t, fmt.Sprintf(`#!/bin/sh
case "$1" in
  ps)
    printf asked >> %q
    ;;
  *)
    exit 0
    ;;
esac`, marker))
		events := &eventLog{}
		prov := &recProvisioner{events: events}
		client := newDiagnosticsHarness(t, prov, &recordingReport{events: events, failed: false})
		srv, certPEM, keyPEM := serveDiagAPI(t)
		plantKubeconfig(t, client, srv.URL, certPEM, keyPEM)
		prov.kubeconfig = []byte(diagKubeconfig(srv.URL, certPEM, keyPEM))

		if _, err := client.Delete(context.Background()); err != nil {
			t.Fatalf("delete with no capture: %v", err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Error("a passing run asked the docker CLI — the capture gate does not hold")
		}
		for _, e := range events.events {
			if strings.Contains(e, "failure diagnostics") {
				t.Errorf("a passing run rendered diagnostics: %q", e)
			}
		}
		if events.firstWith("provisioner.List") < 0 || events.firstWith("provisioner.Delete "+diagPrefix+"-1") < 0 {
			t.Errorf("the delete did not run; events: %v", events.events)
		}
	})
}
