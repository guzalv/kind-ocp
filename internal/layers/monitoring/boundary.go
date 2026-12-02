package monitoring

// The live ingress-boundary proof, run at the end of Apply and again
// in Verify: the boundary is a NetworkPolicy, and a policy object is
// not a verdict — only a connection attempt from a workload the
// boundary must refuse proves the listener is closed. The probe runs
// the layer's own exporter image in its dial mode from the workload
// namespace (outside the bounded one): first a control dial to the
// exporter's own Service — the instrument check, proving the probe
// pod, its DNS, and its dial mode work — then the verdict dial to the
// governing Service's web port, which the boundary must refuse. The
// dial that opens where it must not, or fails in a shape that is not
// a policy verdict (a name that does not resolve), fails the proof;
// the accepted verdicts are exactly the two a dropped or rejected
// connection produces. Everything the probe creates is removed again
// and the removal confirmed, the scc-admission probe-pod precedent.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// The probe's pods: fixed names in the workload namespace, outside
// the bounded one. Fixed, not token-derived, because the probe's
// leftovers are inert — a finished dial pod with no exposure — so an
// interrupted run's leftover is deleted at the next probe's start
// rather than swept by an age gate; a concurrent run whose pod is
// taken from under it fails loudly at its own wait, never with a
// wrong verdict.
const (
	boundaryControlPodName = "monitoring-boundary-control"
	boundaryDenyPodName    = "monitoring-boundary-deny"
	boundaryProbeContainer = "dial"

	// boundaryProbeCleanupTimeout bounds each probe pod's removal.
	boundaryProbeCleanupTimeout = 30 * time.Second
)

// boundaryControlAddr is the dial target that must connect: the
// layer's own exporter Service in the probe pod's namespace. It
// proves the probe's whole instrument — the image, the dial mode,
// cluster DNS, and the pod's networking — so the verdict dial's
// failure is the boundary's, not a broken probe's.
func boundaryControlAddr() string {
	return fmt.Sprintf("%s.%s.svc:%d", exporterName, exporterNamespace, exporterPort)
}

// boundaryDenyAddr is the dial target that must not connect: the
// operator-created governing Service in the bounded namespace, the
// exact name and port a workload in the cluster would reach the
// affected listener through.
func boundaryDenyAddr() string {
	return fmt.Sprintf("%s.%s.svc:%d", prometheusOperatedService, proofNamespace, prometheusOperatedPort)
}

// runBoundaryProbe proves the ingress boundary live from an unrelated
// workload. Both pods run the exporter image the cluster already
// carries (pull policy Never), and each step's failure still cleans
// up what was created, with the cleanup's failure failing the probe
// alongside the probe's own. The waits carry the budget; the probe's
// own context keeps one cleanup window of headroom beyond it, so a
// wait that exhausts its budget reports its own deadline instead of
// racing the context's cancellation.
func runBoundaryProbe(ctx context.Context, cs kubernetes.Interface, image string, budget time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, budget+boundaryProbeCleanupTimeout)
	defer cancel()

	// The instrument check: a dial that must connect.
	controlUID, controlErr := func() (types.UID, error) {
		uid, err := createBoundaryProbePod(ctx, cs, boundaryControlPodName, image, boundaryControlAddr())
		if err != nil {
			return "", err
		}
		log, err := waitForProbeLog(ctx, cs, boundaryControlPodName, budget)
		if err != nil {
			return uid, err
		}
		if !strings.Contains(log, "connected ") {
			return uid, fmt.Errorf("the boundary probe's control dial to %s did not connect (pod log: %q) — the probe's own instrument is broken, so no verdict about the boundary can be read from it", boundaryControlAddr(), strings.TrimSpace(log))
		}
		return uid, nil
	}()

	// The verdict: a dial that must not connect. It runs only when the
	// instrument check passed — a broken probe has no verdict to read.
	var denyUID types.UID
	var denyErr error
	if controlErr == nil {
		denyUID, denyErr = func() (types.UID, error) {
			uid, err := createBoundaryProbePod(ctx, cs, boundaryDenyPodName, image, boundaryDenyAddr())
			if err != nil {
				return "", err
			}
			log, err := waitForProbeLog(ctx, cs, boundaryDenyPodName, budget)
			if err != nil {
				return uid, err
			}
			switch {
			case strings.Contains(log, "i/o timeout"), strings.Contains(log, "connection refused"):
				// The policy's verdict: the packet was dropped or
				// rejected. The address resolved and the connection
				// was attempted — the failure is the boundary, not a
				// broken dial.
				return uid, nil
			case strings.Contains(log, "connected "):
				return uid, fmt.Errorf("the ingress boundary is open: an unrelated workload in %s connected to %s (pod log: %q) — the Prometheus web listener is reachable from outside the node, the exact exposure CVE-2026-42154 rates High and the boundary exists to close", exporterNamespace, boundaryDenyAddr(), strings.TrimSpace(log))
			default:
				return uid, fmt.Errorf("the boundary probe's verdict dial to %s failed in a shape that is not a policy verdict (pod log: %q) — a name that does not resolve or a crashed dial is a broken probe, not a closed listener", boundaryDenyAddr(), strings.TrimSpace(log))
			}
		}()
	}

	cleanupErr := cleanupBoundaryProbe(ctx, cs, map[string]types.UID{
		boundaryControlPodName: controlUID,
		boundaryDenyPodName:    denyUID,
	})
	return errors.Join(controlErr, denyErr, cleanupErr)
}

// createBoundaryProbePod removes whatever holds the probe's reserved
// name and creates the dial pod, returning its UID — the cleanup's
// whole authority over the name.
func createBoundaryProbePod(ctx context.Context, cs kubernetes.Interface, name, image, addr string) (types.UID, error) {
	if err := freeBoundaryProbeName(ctx, cs, name); err != nil {
		return "", err
	}
	runAsNonRoot := true
	runAsUser := int64(65534) // nobody: the dialer needs no privileges
	noToken := false
	allowEscalation := false
	readOnlyRoot := true
	pod := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: exporterNamespace},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &noToken,
			RestartPolicy:                corev1.RestartPolicyNever,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &runAsNonRoot,
				RunAsUser:    &runAsUser,
			},
			Containers: []corev1.Container{{
				Name:            boundaryProbeContainer,
				Image:           image,
				ImagePullPolicy: corev1.PullNever,
				Args:            []string{"dial", addr},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &allowEscalation,
					ReadOnlyRootFilesystem:   &readOnlyRoot,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
		},
	}
	created, err := cs.CoreV1().Pods(exporterNamespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("creating the boundary probe pod %s/%s: %w", exporterNamespace, name, err)
	}
	return created.UID, nil
}

// freeBoundaryProbeName clears one reserved name: a leftover from an
// interrupted run, or a squatter. The delete carries no UID
// precondition — the name's holder is by definition not this run's —
// and its removal is waited for, not requested.
func freeBoundaryProbeName(ctx context.Context, cs kubernetes.Interface, name string) error {
	_, err := cs.CoreV1().Pods(exporterNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the boundary probe pod %s/%s: %w", exporterNamespace, name, err)
	}
	// Nothing the probe runs has anything to drain.
	grace := int64(0)
	if err := cs.CoreV1().Pods(exporterNamespace).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: &grace}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("removing the boundary probe pod %s/%s: %w", exporterNamespace, name, err)
	}
	return kube.WaitForCondition(ctx, boundaryProbeCleanupTimeout,
		fmt.Sprintf("the boundary probe name %s/%s to be free", exporterNamespace, name),
		fmt.Sprintf("the boundary probe name %s/%s is still held", exporterNamespace, name),
		func(ctx context.Context) (bool, string) {
			_, err := cs.CoreV1().Pods(exporterNamespace).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, ""
			}
			if err != nil {
				return false, err.Error()
			}
			return false, "an object holds the name"
		})
}

// waitForProbeLog waits for the probe pod to finish and returns its
// log — the dial mode's exit code is not read directly, so the log is
// the verdict's text: "connected" for an open connection, the dial
// error for a closed one.
func waitForProbeLog(ctx context.Context, cs kubernetes.Interface, name string, timeout time.Duration) (string, error) {
	err := kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the boundary probe pod %s/%s to finish", exporterNamespace, name),
		fmt.Sprintf("the boundary probe pod %s/%s did not finish", exporterNamespace, name),
		func(ctx context.Context) (bool, string) {
			pod, err := cs.CoreV1().Pods(exporterNamespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			switch pod.Status.Phase {
			case corev1.PodSucceeded, corev1.PodFailed:
				// Met in the poll's sense: a terminal pod's log is
				// the answer, returned below.
				return true, ""
			default:
				return false, fmt.Sprintf("phase %s", pod.Status.Phase)
			}
		})
	if err != nil {
		return "", err
	}
	stream, err := cs.CoreV1().Pods(exporterNamespace).GetLogs(name, &corev1.PodLogOptions{Container: boundaryProbeContainer}).Stream(ctx)
	if err != nil {
		return "", fmt.Errorf("reading the boundary probe pod %s/%s log: %w", exporterNamespace, name, err)
	}
	defer func() { _ = stream.Close() }()
	body, err := io.ReadAll(io.LimitReader(stream, 64*1024))
	if err != nil {
		return "", fmt.Errorf("reading the boundary probe pod %s/%s log: %w", exporterNamespace, name, err)
	}
	return string(body), nil
}

// cleanupBoundaryProbe removes the probe's pods. A UID is this run's
// whole authority: the delete carries it as a precondition and the
// removal is confirmed by read, so a name reused by anything else
// between create and cleanup is never deleted here. The cleanup runs
// detached from the probe's cancellation — an exhausted or cancelled
// probe still removes what it created.
func cleanupBoundaryProbe(parent context.Context, cs kubernetes.Interface, uids map[string]types.UID) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), boundaryProbeCleanupTimeout*2)
	defer cancel()
	var errs []error
	for name, uid := range uids {
		if uid == "" {
			continue
		}
		grace := int64(0)
		opts := metav1.DeleteOptions{
			GracePeriodSeconds: &grace,
			Preconditions:      &metav1.Preconditions{UID: &uid},
		}
		if err := cs.CoreV1().Pods(exporterNamespace).Delete(ctx, name, opts); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("cleaning up the boundary probe pod %s/%s: %w", exporterNamespace, name, err))
			continue
		}
		if _, err := kube.WaitForUIDGone(ctx,
			func(ctx context.Context) (metav1.Object, error) {
				return cs.CoreV1().Pods(exporterNamespace).Get(ctx, name, metav1.GetOptions{})
			}, uid, boundaryProbeCleanupTimeout); err != nil {
			errs = append(errs, fmt.Errorf("cleaning up the boundary probe pod %s/%s: %w", exporterNamespace, name, err))
		}
	}
	return errors.Join(errs...)
}
