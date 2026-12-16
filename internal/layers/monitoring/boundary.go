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
// boundary must refuse. The verdict is the dial container's
// termination result, read from the same UID-checked pod the wait
// polled: the exporter exits zero only after the control dial
// connected and the verdict dial failed as a dropped or rejected
// connection (runDial, assets/monitoring-exporter/main.go, pinned by
// its tests), so the exit code carries the whole classified verdict.
// The termination message — the kubelet's FallbackToLogsOnError tail
// of the probe's own log — is the diagnostic beside it, naming which
// dial failed and how; the layer surfaces it and re-classifies
// nothing, and the pod's log API is never read: one verdict protocol,
// the exit code. The pod's name is generated, so it collides with
// nothing another run or workload holds, and the probe never deletes
// anything it did not create: the created pod's UID is the whole
// authority for its removal, which is UID-preconditioned and
// confirmed by read.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/stackrox/kind-ocp/internal/kube"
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
// runBoundaryProbe runs the boundary probe once, reporting whether
// the refusal is retryable — an open boundary whose node enforcement
// can still converge — alongside the error.
func runBoundaryProbe(ctx context.Context, cs kubernetes.Interface, image string, budget time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, budget+boundaryProbeCleanupTimeout)
	defer cancel()

	var pod *createdProbePod
	retryable := false
	probeErr := func() error {
		created, err := createBoundaryProbePod(ctx, cs, image)
		if err != nil {
			return err
		}
		pod = created
		result, err := waitForProbeResult(ctx, cs, created.name, created.uid, budget)
		if err != nil {
			return err
		}
		retryable = verdictRetryable(result)
		return boundaryVerdict(result)
	}()

	cleanupErr := cleanupBoundaryProbe(ctx, cs, pod)
	return retryable, errors.Join(probeErr, cleanupErr)
}

// boundaryOpenExitCode is the exporter dial mode's boundary-open
// exit (assets/monitoring-exporter): the control dial connected and
// the verdict dial connected too. Distinct from every
// broken-instrument exit, so the convergence loop can re-probe
// exactly the refusal a policy's node enforcement can still change,
// without reading the classified lines.
const boundaryOpenExitCode = 3

// verdictRetryable reports whether a probe refusal can still
// converge: an open boundary — the rendered-shape gate has already
// refused a missing policy, so the object is in place and only its
// node enforcement can lag. A broken instrument never converges.
func verdictRetryable(t *corev1.ContainerStateTerminated) bool {
	return t.ExitCode == boundaryOpenExitCode
}

// probeOnce is runBoundaryProbe as a var so the convergence loop's
// tests can stage verdict sequences without a cluster.
var probeOnce = runBoundaryProbe

// boundaryReprobePause spaces the convergence loop's re-probes: a
// policy's node enforcement converges on the policy controller's own
// sync period, so a faster re-probe only re-reads the same
// unconverged state. A var so the loop's tests need no real pause.
var boundaryReprobePause = 10 * time.Second

// runBoundaryProbeConverging runs the boundary probe, re-probing an
// open-boundary verdict within the budget: a NetworkPolicy the API
// accepted is not enforced on the node until the policy controller
// converges, so the one verdict that can change on its own — the
// control dial connected, so the instrument works — is re-probed
// before it fails, the convergence tolerance every other Verify read
// already has. Every other refusal fails immediately. The loop's
// context carries the budget plus the probe cleanup timeout — the
// same slack one probe already runs with — so a probe's wait expires
// strictly inside the loop's bound and a never-converging pod fails
// naming the wait's own refusal, never a context error racing the
// deadline; a re-probe's budget shrinks to what still fits, the
// re-probe pause reserved beside it.
func runBoundaryProbeConverging(ctx context.Context, cs kubernetes.Interface, image string, budget time.Duration) error {
	loopCtx, cancel := context.WithTimeout(ctx, budget+boundaryProbeCleanupTimeout)
	defer cancel()

	retryable, err := probeOnce(loopCtx, cs, image, budget)
	for err != nil && retryable {
		select {
		case <-loopCtx.Done():
			return err
		case <-time.After(boundaryReprobePause):
		}
		probeBudget := budget
		if deadline, ok := loopCtx.Deadline(); ok {
			if remaining := time.Until(deadline) - boundaryReprobePause; remaining < probeBudget {
				probeBudget = remaining
			}
		}
		if probeBudget <= 0 {
			return err
		}
		retryable, err = probeOnce(loopCtx, cs, image, probeBudget)
	}
	return err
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
				// FallbackToLogsOnError puts the probe's log tail in
				// the termination message, so a non-zero exit — the
				// refusal — carries the probe's own words for which
				// dial failed and how.
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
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

// boundaryVerdict reads the probe's verdict from its dial container's
// termination result: exit code zero — the exporter exits zero only
// after the control dial connected and the verdict dial failed as a
// dropped or rejected connection — is the pass, and every other exit
// is a refusal. The termination message (FallbackToLogsOnError, the
// probe's own log tail) is the diagnostic the refusal surfaces: the
// exporter's words for which dial failed and how — a message naming
// the verdict dial connected is the boundary open, the security
// finding itself; one naming a resolution failure is a broken probe.
// The layer does not re-classify the message; the exit code decided.
func boundaryVerdict(t *corev1.ContainerStateTerminated) error {
	if t.ExitCode == 0 {
		return nil
	}
	refusal := fmt.Sprintf("the boundary probe's %s container exited %d", boundaryProbeContainer, t.ExitCode)
	if t.Reason != "" {
		refusal += fmt.Sprintf(" (%s)", t.Reason)
	}
	if message := strings.TrimSpace(t.Message); message != "" {
		refusal += ": " + message
	}
	return errors.New(refusal)
}

// waitForProbeResult waits for the probe pod this run created to
// finish and returns its dial container's termination result, read
// from the same UID-checked pod the wait polled: a name whose holder
// was replaced mid-wait is a loud refusal, never a verdict read from
// a foreign pod, and a pod that finished without a termination result
// for the dial container certifies nothing.
func waitForProbeResult(ctx context.Context, cs kubernetes.Interface, name string, uid types.UID, timeout time.Duration) (*corev1.ContainerStateTerminated, error) {
	var termination *corev1.ContainerStateTerminated
	var finished string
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
				// The dial container's termination result arrives with
				// the terminal phase; read it from this same pod.
				termination = probeTermination(pod)
				finished = string(pod.Status.Phase)
				return true, ""
			default:
				return false, fmt.Sprintf("phase %s", pod.Status.Phase)
			}
		})
	if err != nil {
		return nil, err
	}
	if termination == nil {
		return nil, fmt.Errorf("the boundary probe pod %s/%s finished %s with no termination result for its %s container — a pod without its dial's result certifies nothing", exporterNamespace, name, finished, boundaryProbeContainer)
	}
	return termination, nil
}

// probeTermination reads the dial container's termination result from
// a finished pod's status: nil when the status carries none for the
// named container.
func probeTermination(pod *corev1.Pod) *corev1.ContainerStateTerminated {
	for i := range pod.Status.ContainerStatuses {
		if status := pod.Status.ContainerStatuses[i]; status.Name == boundaryProbeContainer {
			return status.State.Terminated
		}
	}
	return nil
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
