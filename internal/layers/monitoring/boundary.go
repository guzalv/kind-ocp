package monitoring

// The live ingress-boundary proof, run at the end of Apply and again
// in Verify: the boundary is a NetworkPolicy, and a policy object is
// not a verdict — only a connection attempt from a workload the
// boundary must refuse proves the listener is closed. The probe is
// one throwaway pod in the workload namespace (outside the bounded
// one), running the layer's own exporter image in its dial mode
// against two targets: the exporter's own Service, which must connect
// (the instrument check — a probe that cannot connect anywhere
// certifies nothing), and the governing Service's web port, which the
// boundary must refuse. The dial mode prints one classified line per
// dial, resolution failures distinguished from TCP outcomes, so the
// verdict is read from the protocol, never from raw error text: a
// "timeout" or "refused" class is a policy verdict, a "connected"
// class is the security finding itself, and anything else — a target
// that never resolved, a missing line, a crashed dial — is a broken
// probe. The pod's name is generated, so it collides with nothing
// another run or workload holds, and the probe never deletes anything
// it did not create: the created pod's UID is the whole authority for
// its removal, which is UID-preconditioned and confirmed by read.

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

const (
	// boundaryProbeGenerateName is the probe pod's name prefix: the
	// apiserver completes it, so no run can collide with a pod
	// another run or workload holds — which is why the probe needs no
	// pre-deletion and never touches a pod it did not create. A run
	// interrupted between create and cleanup leaves one finished,
	// inert pod behind; nothing deletes it.
	boundaryProbeGenerateName = "monitoring-boundary-"
	boundaryProbeContainer    = "dial"

	// boundaryProbeCleanupTimeout bounds the probe pod's removal.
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
// workload. The pod runs the exporter image the cluster already
// carries (pull policy Never); each failure path still cleans up what
// was created, with the cleanup's failure failing the probe alongside
// the probe's own. The waits carry the budget; the probe's own
// context keeps one cleanup window of headroom beyond it, so a wait
// that exhausts its budget reports its own deadline instead of racing
// the context's cancellation.
func runBoundaryProbe(ctx context.Context, cs kubernetes.Interface, image string, budget time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, budget+boundaryProbeCleanupTimeout)
	defer cancel()

	var pod *createdProbePod
	probeErr := func() error {
		created, err := createBoundaryProbePod(ctx, cs, image)
		if err != nil {
			return err
		}
		pod = created
		log, err := waitForProbeLog(ctx, cs, created.name, created.uid, budget)
		if err != nil {
			return err
		}
		return boundaryVerdict(log)
	}()

	cleanupErr := cleanupBoundaryProbe(ctx, cs, pod)
	return errors.Join(probeErr, cleanupErr)
}

// createdProbePod is the probe's own pod — the only object its
// cleanup may touch.
type createdProbePod struct {
	name string
	uid  types.UID
}

// createBoundaryProbePod creates the probe's one pod, returning its
// generated name and UID.
func createBoundaryProbePod(ctx context.Context, cs kubernetes.Interface, image string) (*createdProbePod, error) {
	runAsNonRoot := true
	runAsUser := int64(65534) // nobody: the dialer needs no privileges
	noToken := false
	allowEscalation := false
	readOnlyRoot := true
	pod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: boundaryProbeGenerateName,
			Namespace:    exporterNamespace,
			Labels:       map[string]string{proofPartOfLabelKey: proofPartOfLabelVal},
		},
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
				Args:            []string{"dial", boundaryControlAddr(), boundaryDenyAddr()},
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
		return nil, fmt.Errorf("creating the boundary probe pod in %s: %w", exporterNamespace, err)
	}
	return &createdProbePod{name: created.Name, uid: created.UID}, nil
}

// boundaryVerdict reads the probe's verdict from its log's protocol
// lines: the control dial must have connected, and the verdict dial
// must have failed as a policy verdict — a dropped or rejected
// connection. A connection where the boundary says nothing may
// connect is the security finding itself; every other shape is a
// broken probe, never a pass.
func boundaryVerdict(log string) error {
	outcomes := parseProbeLog(log)
	control, reported := outcomes["control"]
	switch {
	case !reported:
		return fmt.Errorf("the boundary probe never reported its control dial (pod log: %q) — a crashed dial certifies nothing", strings.TrimSpace(log))
	case control != "connected":
		return fmt.Errorf("the boundary probe's control dial to %s did not connect (%s; pod log: %q) — the probe's own instrument is broken, so no verdict about the boundary can be read from it", boundaryControlAddr(), control, strings.TrimSpace(log))
	}
	verdict, reported := outcomes["verdict"]
	switch {
	case !reported:
		return fmt.Errorf("the boundary probe never reported its verdict dial (pod log: %q) — a crashed dial certifies nothing", strings.TrimSpace(log))
	case verdict == "connected":
		return fmt.Errorf("the ingress boundary is open: an unrelated workload in %s connected to %s (pod log: %q) — the Prometheus web listener is reachable from outside the node, the exact exposure CVE-2026-42154 rates High and the boundary exists to close", exporterNamespace, boundaryDenyAddr(), strings.TrimSpace(log))
	case verdict == "resolve-failed":
		return fmt.Errorf("the boundary probe's verdict dial could not resolve %s (pod log: %q) — a target that does not resolve is a broken probe, not a closed listener", boundaryDenyAddr(), strings.TrimSpace(log))
	case verdict != "timeout" && verdict != "refused":
		return fmt.Errorf("the boundary probe's verdict dial to %s failed in a shape that is not a policy verdict (%s; pod log: %q)", boundaryDenyAddr(), verdict, strings.TrimSpace(log))
	}
	return nil
}

// parseProbeLog reads the probe pod's protocol lines: each is
// "role class ..." with the role one of control or verdict. Anything
// else — the dial mode's stderr, a panic — is not a protocol line and
// is skipped; a log missing a role's line is the caller's refusal.
func parseProbeLog(log string) map[string]string {
	outcomes := map[string]string{}
	for _, line := range strings.Split(log, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "control", "verdict":
			outcomes[fields[0]] = fields[1]
		}
	}
	return outcomes
}

// waitForProbeLog waits for the probe pod this run created to finish
// and returns its log. The UID binds the wait to the created pod: a
// name whose holder was replaced mid-wait is a loud refusal, never a
// verdict read from a foreign pod.
func waitForProbeLog(ctx context.Context, cs kubernetes.Interface, name string, uid types.UID, timeout time.Duration) (string, error) {
	err := kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("the boundary probe pod %s/%s to finish", exporterNamespace, name),
		fmt.Sprintf("the boundary probe pod %s/%s did not finish", exporterNamespace, name),
		func(ctx context.Context) (bool, string) {
			pod, err := cs.CoreV1().Pods(exporterNamespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			if pod.UID != uid {
				return false, "another pod holds the name"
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

// cleanupBoundaryProbe removes the probe's own pod. Its UID is this
// run's whole authority: the delete carries it as a precondition and
// the removal is confirmed by read, so a name reused by anything else
// between create and cleanup is never deleted here. The cleanup runs
// detached from the probe's cancellation — an exhausted or cancelled
// probe still removes what it created.
func cleanupBoundaryProbe(parent context.Context, cs kubernetes.Interface, pod *createdProbePod) error {
	if pod == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), boundaryProbeCleanupTimeout*2)
	defer cancel()
	grace := int64(0)
	opts := metav1.DeleteOptions{
		GracePeriodSeconds: &grace,
		Preconditions:      &metav1.Preconditions{UID: &pod.uid},
	}
	if err := cs.CoreV1().Pods(exporterNamespace).Delete(ctx, pod.name, opts); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("cleaning up the boundary probe pod %s/%s: %w", exporterNamespace, pod.name, err)
	}
	if _, err := kube.WaitForUIDGone(ctx,
		func(ctx context.Context) (metav1.Object, error) {
			return cs.CoreV1().Pods(exporterNamespace).Get(ctx, pod.name, metav1.GetOptions{})
		}, pod.uid, boundaryProbeCleanupTimeout); err != nil {
		return fmt.Errorf("cleaning up the boundary probe pod %s/%s: %w", exporterNamespace, pod.name, err)
	}
	return nil
}
