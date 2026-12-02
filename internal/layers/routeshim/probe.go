package routeshim

// The live self-test probe: the exposure path itself, run once per
// watched namespace at the end of Apply and Verify. A throwaway Route
// over a serving pod; the controller must admit it and program the
// NodePort Service; a client pod fetches the workload's response
// through that NodePort; everything is cleaned up, and the cleanup's
// last step waits for the garbage collector to remove the owned
// Service with the deleted Route — the ownership design's live proof.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// probeLabelKey marks every object the probe creates, for the next
// run's leftover sweep alone: a run interrupted before cleanup leaves
// objects behind, and the next run removes what carries the label at
// the probe's reserved names — never anything else, and only once no
// live run can still own it. The label alone is not ownership — any
// workload may carry it — so the sweep also demands the reserved,
// kind-specific name the label's own token derives (probeName,
// probeClientName). The cleanup itself never reads the label: the
// token that fills it also derives the object names, so the label
// cannot tell two runs that minted the same token apart.
const probeLabelKey = "route-shim.kind-ocp.io/self-test"

// probeName is the reserved name a run's token derives for its
// Service, its Route, and its serving pod; probeClientName the one it
// derives for its fetch client pod — a pod's name alone, which no
// Service or Route ever takes. Both name the probe's objects in
// runSelfTestProbe and bound the leftover sweep's reach in
// cleanProbeLeftovers, which deletes a labeled object only at one of
// them, under the token the object's own label carries. A workload
// that takes one of these names and labels itself with the matching
// token is impersonating the probe, and no check can tell it from a
// leftover.
func probeName(token string) string       { return "route-shim-self-test-" + token }
func probeClientName(token string) string { return "route-shim-self-test-client-" + token }

// probeHost is the throwaway Route's explicit host. Explicit because
// the probe must pass in any profile, including one without
// platform-objects and its IngressController domain (the hostless
// refusal is that case's defined behavior); the domain-derived host is
// the integration suite's proof.
const probeHostSuffix = ".route-shim-self-test.probe"

// runSelfTestProbe proves the exposure path live from one watched
// namespace: it creates a serving pod and a Service, a Route over
// them, waits for the controller to admit the Route and program its
// NodePort Service, fetches the served response through the NodePort
// from a client pod, and removes everything it created. A failure at
// any step still cleans up, and a cleanup failure fails the probe
// alongside the probe's own failure.
// newProbeToken mints one run's token: the label value that marks the
// objects this run owns. A var so the tests can pin a known token and
// plant objects at the probe's names.
var newProbeToken = probeToken

func runSelfTestProbe(ctx context.Context, client *kube.Client, imageRef, namespace string, budget time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	token := newProbeToken()
	name := probeName(token)
	clientName := probeClientName(token)
	host := "self-test-" + token + probeHostSuffix

	// Leftovers from an interrupted probe run carry the probe label;
	// they go before anything is created, so a crashed probe cannot
	// wedge the next one or leak an exposure — but only the ones no
	// live run can still own: a concurrent probe's objects are fresh,
	// and deleting them out of a running probe is what this sweep must
	// never do.
	if err := cleanProbeLeftovers(ctx, client, namespace, budget); err != nil {
		return fmt.Errorf("probing namespace %q: %w", namespace, err)
	}

	// The UIDs the creates return are the cleanup's whole authority:
	// each delete goes out under the create-returned UID as a
	// precondition, and a name whose create failed (an AlreadyExists
	// names the collision) or was never attempted is not deleted at
	// all — the token derives the names as well as the labels, so a
	// read cannot tell another run's object under the same token from
	// this run's.
	var servingUID, serviceUID, routeUID, clientUID, ownedServiceUID types.UID

	runAsNonRoot := true
	runAsUser := int64(65534)
	automount := false
	probePodMeta := metav1.ObjectMeta{
		Name:      name,
		Namespace: namespace,
		Labels:    map[string]string{probeLabelKey: token},
	}
	serving := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: probePodMeta,
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &automount,
			RestartPolicy:                corev1.RestartPolicyNever,
			SecurityContext:              &corev1.PodSecurityContext{RunAsNonRoot: &runAsNonRoot, RunAsUser: &runAsUser},
			Containers: []corev1.Container{{
				Name:            "serve",
				Image:           imageRef,
				ImagePullPolicy: corev1.PullNever,
				Args:            []string{"serve"},
				Ports:           []corev1.ContainerPort{{Name: "http", ContainerPort: servePort}},
			}},
		},
	}
	probeService := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{probeLabelKey: token}},
		Spec: corev1.ServiceSpec{
			// The token-valued selector picks exactly this run's
			// serving pod.
			Selector: map[string]string{probeLabelKey: token},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 80, TargetPort: intstr.FromInt32(servePort)}},
		},
	}
	probeRoute := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "route.openshift.io/v1",
		"kind":       "Route",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
			"labels":    map[string]any{probeLabelKey: token},
		},
		"spec": map[string]any{
			"host": host,
			"to":   map[string]any{"kind": "Service", "name": name},
			"port": map[string]any{"targetPort": "http"},
		},
	}}

	probeErr := func() error {
		createdServing, err := client.Clientset.CoreV1().Pods(namespace).Create(ctx, serving, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("creating the probe's serving pod: %w", err)
		}
		servingUID = createdServing.UID
		if err := kube.WaitForPodRunning(ctx, client.Clientset, namespace, name, budget); err != nil {
			return err
		}
		createdService, err := client.Clientset.CoreV1().Services(namespace).Create(ctx, probeService, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("creating the probe's Service: %w", err)
		}
		serviceUID = createdService.UID
		createdRoute, err := client.Dynamic.Resource(routeGVR).Namespace(namespace).Create(ctx, probeRoute, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("creating the probe's Route: %w", err)
		}
		routeUID = createdRoute.GetUID()
		nodePort, ownedUID, err := waitForRouteServed(ctx, client, namespace, name, host, budget)
		if err != nil {
			return err
		}
		ownedServiceUID = ownedUID
		nodeIP, err := oneNodeIP(ctx, client)
		if err != nil {
			return err
		}
		fetchURL := fmt.Sprintf("http://%s:%d/", nodeIP, nodePort)
		fetchPod := &corev1.Pod{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
			ObjectMeta: metav1.ObjectMeta{Name: clientName, Namespace: namespace, Labels: map[string]string{probeLabelKey: token}},
			Spec: corev1.PodSpec{
				AutomountServiceAccountToken: &automount,
				RestartPolicy:                corev1.RestartPolicyNever,
				SecurityContext:              &corev1.PodSecurityContext{RunAsNonRoot: &runAsNonRoot, RunAsUser: &runAsUser},
				Containers: []corev1.Container{{
					Name:            "fetch",
					Image:           imageRef,
					ImagePullPolicy: corev1.PullNever,
					Args:            []string{"fetch", fetchURL},
				}},
			},
		}
		createdClient, err := client.Clientset.CoreV1().Pods(namespace).Create(ctx, fetchPod, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("creating the probe's client pod: %w", err)
		}
		clientUID = createdClient.UID
		if err := waitForPodSucceeded(ctx, client.Clientset, namespace, clientName, budget); err != nil {
			return err
		}
		logs, err := readPodLog(ctx, client.Clientset, namespace, clientName)
		if err != nil {
			return err
		}
		if strings.TrimSpace(logs) != strings.TrimSpace(probeResponseBody) {
			return fmt.Errorf("the response fetched through the NodePort was %q, want the served %q: the exposure path carried something other than the workload's answer", logs, probeResponseBody)
		}
		return nil
	}()

	cleanupErr := cleanupProbe(ctx, client, namespace, name, clientName, probeUIDs{
		serving: servingUID, service: serviceUID, route: routeUID, client: clientUID, ownedService: ownedServiceUID,
	})
	if probeErr != nil || cleanupErr != nil {
		return fmt.Errorf("probing namespace %q: %w", namespace, errors.Join(probeErr, cleanupErr))
	}
	return nil
}

// waitForRouteServed polls until the controller has admitted the probe
// Route (status.ingress carrying the expected host, the default router
// name, and the Admitted condition True) and programmed its NodePort
// Service, whose allocated nodePort and UID it returns.
func waitForRouteServed(ctx context.Context, client *kube.Client, namespace, routeName, wantHost string, budget time.Duration) (int32, types.UID, error) {
	var nodePort int32
	var ownedUID types.UID
	err := kube.WaitForCondition(ctx, budget,
		fmt.Sprintf("the probe Route %s/%s to be served", namespace, routeName),
		fmt.Sprintf("the probe Route %s/%s was not served", namespace, routeName),
		func(ctx context.Context) (bool, string) {
			route, err := client.Dynamic.Resource(routeGVR).Namespace(namespace).Get(ctx, routeName, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			if admitted, why := routeAdmitted(route, wantHost); !admitted {
				return false, why
			}
			svc, err := client.Clientset.CoreV1().Services(namespace).Get(ctx, routeName+"-route-shim", metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("reading the owned Service: %v", err)
			}
			if len(svc.Spec.Ports) == 0 || svc.Spec.Ports[0].NodePort == 0 {
				return false, "the owned Service carries no allocated nodePort yet"
			}
			nodePort = svc.Spec.Ports[0].NodePort
			ownedUID = svc.UID
			return true, ""
		})
	if err != nil {
		return 0, "", err
	}
	return nodePort, ownedUID, nil
}

// routeAdmitted reads one Route's status the way a consumer would:
// one ingress entry, the expected host, the default router name, and
// the Admitted condition True.
func routeAdmitted(route *unstructured.Unstructured, wantHost string) (bool, string) {
	ingress, found, err := unstructured.NestedSlice(route.Object, "status", "ingress")
	if err != nil {
		return false, fmt.Sprintf("reading status.ingress: %v", err)
	}
	if !found || len(ingress) == 0 {
		return false, "no status.ingress yet: the controller has not reconciled the Route"
	}
	entry, ok := ingress[0].(map[string]any)
	if !ok {
		return false, "status.ingress[0] is not an object"
	}
	host, _, _ := unstructured.NestedString(entry, "host")
	if host != wantHost {
		return false, fmt.Sprintf("status.ingress[0].host is %q, want %q", host, wantHost)
	}
	routerName, _, _ := unstructured.NestedString(entry, "routerName")
	if routerName != "default" {
		return false, fmt.Sprintf("status.ingress[0].routerName is %q, want \"default\"", routerName)
	}
	conditions, _, _ := unstructured.NestedSlice(entry, "conditions")
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok || cond["type"] != "Admitted" {
			continue
		}
		if cond["status"] == "True" {
			return true, ""
		}
		reason, _ := cond["reason"].(string)
		message, _ := cond["message"].(string)
		return false, fmt.Sprintf("the Admitted condition is %v (reason %q: %s)", cond["status"], reason, message)
	}
	return false, "status.ingress[0] carries no Admitted condition"
}

// oneNodeIP returns one node's internal address: a NodePort is served
// on every node, so any one reaches the exposure.
func oneNodeIP(ctx context.Context, client *kube.Client) (string, error) {
	nodes, err := client.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing the nodes for the probe's fetch: %w", err)
	}
	for i := range nodes.Items {
		for _, addr := range nodes.Items[i].Status.Addresses {
			if addr.Type == corev1.NodeInternalIP {
				return addr.Address, nil
			}
		}
	}
	return "", errors.New("no node carries an InternalIP address")
}

// waitForPodSucceeded polls one pod until it has Succeeded — the fetch
// mode's exit code is the assertion, so a Failed pod names why. Failed
// is terminal under the probe's RestartPolicy Never, so the wait stops
// on it instead of polling a verdict that can no longer change until
// the whole budget burns.
func waitForPodSucceeded(ctx context.Context, cs kubernetes.Interface, namespace, name string, timeout time.Duration) error {
	var failed error
	err := kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("pod %s/%s succeeding", namespace, name),
		fmt.Sprintf("pod %s/%s not Succeeded", namespace, name),
		func(ctx context.Context) (bool, string) {
			pod, err := cs.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, err.Error()
			}
			switch pod.Status.Phase {
			case corev1.PodSucceeded:
				return true, ""
			case corev1.PodFailed:
				// Met in the poll's sense — the wait is over — but the
				// terminal failure is the answer, returned below
				// rather than waited out.
				failed = fmt.Errorf("the fetch exited nonzero (%s)", containerFailures(pod))
				return true, ""
			default:
				return false, fmt.Sprintf("phase %s", pod.Status.Phase)
			}
		})
	if failed != nil {
		return failed
	}
	return err
}

func containerFailures(pod *corev1.Pod) string {
	var parts []string
	for i := range pod.Status.ContainerStatuses {
		st := pod.Status.ContainerStatuses[i].State
		switch {
		case st.Terminated != nil:
			parts = append(parts, fmt.Sprintf("%s: exit %d", pod.Status.ContainerStatuses[i].Name, st.Terminated.ExitCode))
		case st.Waiting != nil:
			parts = append(parts, fmt.Sprintf("%s: waiting: %s", pod.Status.ContainerStatuses[i].Name, st.Waiting.Reason))
		}
	}
	if len(parts) == 0 {
		return "no container status"
	}
	return strings.Join(parts, "; ")
}

func readPodLog(ctx context.Context, cs kubernetes.Interface, namespace, name string) (string, error) {
	stream, err := cs.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{Container: "fetch"}).Stream(ctx)
	if err != nil {
		return "", fmt.Errorf("reading the client pod's log: %w", err)
	}
	defer func() { _ = stream.Close() }()
	body, err := io.ReadAll(io.LimitReader(stream, 64*1024))
	if err != nil {
		return "", fmt.Errorf("reading the client pod's log: %w", err)
	}
	return string(body), nil
}

// cleanProbeLeftovers removes a crashed run's leftovers in one
// namespace: the probe's own objects, at the probe's reserved names,
// aged past anything a live run can still own. Carrying the probe
// label is not ownership — any workload may carry it — so the sweep
// takes an object only when all of these hold:
//
//   - the object sits at one of the reserved, kind-specific names its
//     own label value derives — probeName(token) for the Service, the
//     Route, and the serving pod; probeClientName(token) for the
//     fetch client pod — under a well-formed token: eight lowercase
//     hex characters, the only shapes probeToken mints.
//   - it is older than one run's whole possible lifetime (below).
//   - its delete carries the UID the listing read, so a name reused
//     between the list and the delete is never removed here.
//
// The gate is age. One run's objects live at most its budget (the
// probe's own waits) plus the GC wait (the cleanup that follows even a
// cancelled probe), so an object older than that bound belongs to a
// run that crashed or was interrupted — never to a concurrent one,
// whose objects are fresh. The production budget is the floor: a
// caller driving the probe with a shorter budget (the tests) must not
// shrink the window below what a real concurrent run could still be
// executing. The sweep is bounded by the caller's budget and stopped
// by its cancellation.
func cleanProbeLeftovers(ctx context.Context, client *kube.Client, namespace string, budget time.Duration) error {
	staleBefore := time.Now().Add(-(max(budget, probeTimeout) + gcTimeout))
	pods, err := client.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: probeLabelKey})
	if err != nil {
		return fmt.Errorf("listing the probe's leftover pods: %w", err)
	}
	for i := range pods.Items {
		if !probeLeftover(&pods.Items[i].ObjectMeta, staleBefore, probeName, probeClientName) {
			continue
		}
		if err := deletePod(ctx, client.Clientset, namespace, pods.Items[i].Name, pods.Items[i].UID); err != nil {
			return err
		}
	}
	services, err := client.Clientset.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{LabelSelector: probeLabelKey})
	if err != nil {
		return fmt.Errorf("listing the probe's leftover Services: %w", err)
	}
	for i := range services.Items {
		if !probeLeftover(&services.Items[i].ObjectMeta, staleBefore, probeName) {
			continue
		}
		if err := deleteService(ctx, client.Clientset, namespace, services.Items[i].Name, services.Items[i].UID); err != nil {
			return err
		}
	}
	routes, err := client.Dynamic.Resource(routeGVR).Namespace(namespace).List(ctx, metav1.ListOptions{LabelSelector: probeLabelKey})
	if err != nil {
		return fmt.Errorf("listing the probe's leftover Routes: %w", err)
	}
	for i := range routes.Items {
		if !probeLeftover(&routes.Items[i], staleBefore, probeName) {
			continue
		}
		if err := deleteRoute(ctx, client, namespace, routes.Items[i].GetName(), routes.Items[i].GetUID()); err != nil {
			return err
		}
	}
	return nil
}

// probeLeftover reports whether one listed object is the sweep's to
// take: aged past any live run's whole possible lifetime, and sitting
// at one of the reserved names its own label token derives for its
// kind. The label alone decides nothing — any workload may carry it —
// and neither does a probe-shaped name whose label value is not the
// token that derives it.
func probeLeftover(meta metav1.Object, staleBefore time.Time, reservedNames ...func(token string) string) bool {
	if !provablyStale(meta.GetCreationTimestamp(), staleBefore) {
		return false
	}
	token := meta.GetLabels()[probeLabelKey]
	if !validProbeToken(token) {
		return false
	}
	for _, reserved := range reservedNames {
		if meta.GetName() == reserved(token) {
			return true
		}
	}
	return false
}

// validProbeToken reports whether token is a shape probeToken can
// mint: exactly eight lowercase hex characters — four random bytes
// hex-encoded, and the clock fallback prints a masked 32-bit value the
// same way. A label value no run could have minted keeps its object
// out of the sweep even at a reserved name.
func validProbeToken(token string) bool {
	if len(token) != 8 {
		return false
	}
	for i := 0; i < len(token); i++ {
		if c := token[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// provablyStale reports whether an object created at created cannot
// belong to a probe run that is still executing or still cleaning up
// after itself. A zero or missing creation timestamp is never stale:
// the sweep deletes only what it can prove no run owns.
func provablyStale(created metav1.Time, staleBefore time.Time) bool {
	return !created.IsZero() && created.Time.Before(staleBefore)
}

// probeUIDs carries the UIDs the probe's creates returned. An empty
// UID means this run did not authoritatively create the object — the
// create failed (an AlreadyExists names a name collision with another
// run) or this run never attempted it — and the cleanup then leaves
// the name entirely alone: the token derives the object names as well
// as the labels, so a read cannot prove which run owns a shared name.
// A run interrupted before cleanup leaves its objects to the next
// run's age-gated sweep instead.
type probeUIDs struct {
	serving      types.UID
	service      types.UID
	route        types.UID
	client       types.UID
	ownedService types.UID
}

// cleanupProbe removes one probe run's objects and then waits for the
// garbage collector to remove the owned NodePort Service with the
// deleted Route. An object is this run's only when its create returned
// a UID: the delete goes out under that UID as a precondition and its
// removal is confirmed by read, so a name reused by anything else
// between create and cleanup is never deleted here. Anything else
// under one of the probe's names — a create that failed, or one this
// run never attempted — is left entirely alone, deletion and wait
// both, however it is labeled; an interrupted run's leftovers are the
// next run's age-gated sweep's business.
func cleanupProbe(parent context.Context, client *kube.Client, namespace, name, clientName string, uids probeUIDs) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), gcTimeout)
	defer cancel()
	var errs []error

	if uids.client != "" {
		if err := deletePod(ctx, client.Clientset, namespace, clientName, uids.client); err != nil {
			errs = append(errs, err)
		}
	}

	// The Route's delete decides the owned-Service wait below, so its
	// outcome is kept.
	routeDeleted := false
	if uids.route != "" {
		if err := deleteRoute(ctx, client, namespace, name, uids.route); err != nil {
			errs = append(errs, err)
		} else {
			routeDeleted = true
		}
	}

	if uids.service != "" {
		if err := deleteService(ctx, client.Clientset, namespace, name, uids.service); err != nil {
			errs = append(errs, err)
		}
	}
	if uids.serving != "" {
		if err := deletePod(ctx, client.Clientset, namespace, name, uids.serving); err != nil {
			errs = append(errs, err)
		}
	}

	// The owned Service goes with the Route, by the apiserver's
	// garbage collector — the ownership design's live proof, waited
	// for, not assumed — under the UID this run observed serving its
	// Route; or, when the Route was deleted before the owned Service
	// was ever read, by its name becoming free.
	owned := name + "-route-shim"
	switch {
	case uids.ownedService != "":
		held, err := kube.WaitForUIDGone(ctx,
			func(ctx context.Context) (metav1.Object, error) {
				return client.Clientset.CoreV1().Services(namespace).Get(ctx, owned, metav1.GetOptions{})
			}, uids.ownedService, gcTimeout)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("waiting for the garbage collector to remove the owned Service %s/%s: %w", namespace, owned, err))
		case held:
			errs = append(errs, fmt.Errorf("another object holds the owned Service's name %s/%s after the Route was deleted", namespace, owned))
		}
	case routeDeleted:
		if err := kube.WaitForCondition(ctx, gcTimeout,
			fmt.Sprintf("the owned Service name %s/%s to be free", namespace, owned),
			fmt.Sprintf("the owned Service name %s/%s is still held", namespace, owned),
			func(ctx context.Context) (bool, string) {
				_, err := client.Clientset.CoreV1().Services(namespace).Get(ctx, owned, metav1.GetOptions{})
				if apierrors.IsNotFound(err) {
					return true, ""
				}
				if err != nil {
					return false, err.Error()
				}
				return false, "an object holds the name"
			}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// deletePod removes one pod, bounded by its own short deadline under
// its caller's. Removal is proven, not requested. The UID is a delete
// precondition — the create returned it, or the sweep's listing read
// it — so a name reused by anything else is never deleted here.
func deletePod(parent context.Context, cs kubernetes.Interface, namespace, name string, uid types.UID) error {
	return deleteNamed(parent, namespace, name, uid, probeCleanupTimeout,
		func(ctx context.Context) error {
			opts := metav1.DeleteOptions{GracePeriodSeconds: ptrTo(int64(0))} // nothing the probe runs has anything to drain
			if uid != "" {
				opts.Preconditions = &metav1.Preconditions{UID: &uid}
			}
			if err := cs.CoreV1().Pods(namespace).Delete(ctx, name, opts); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			return nil
		},
		func(ctx context.Context) (metav1.Object, error) {
			return cs.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		})
}

// deleteService removes one Service the same way.
func deleteService(parent context.Context, cs kubernetes.Interface, namespace, name string, uid types.UID) error {
	return deleteNamed(parent, namespace, name, uid, probeCleanupTimeout,
		func(ctx context.Context) error {
			opts := metav1.DeleteOptions{}
			if uid != "" {
				opts.Preconditions = &metav1.Preconditions{UID: &uid}
			}
			if err := cs.CoreV1().Services(namespace).Delete(ctx, name, opts); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			return nil
		},
		func(ctx context.Context) (metav1.Object, error) {
			return cs.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
		})
}

// deleteRoute removes one Route the same way, through the dynamic
// client the CRD's kind requires.
func deleteRoute(parent context.Context, client *kube.Client, namespace, name string, uid types.UID) error {
	return deleteNamed(parent, namespace, name, uid, probeCleanupTimeout,
		func(ctx context.Context) error {
			opts := metav1.DeleteOptions{}
			if uid != "" {
				opts.Preconditions = &metav1.Preconditions{UID: &uid}
			}
			if err := client.Dynamic.Resource(routeGVR).Namespace(namespace).Delete(ctx, name, opts); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			return nil
		},
		func(ctx context.Context) (metav1.Object, error) {
			return client.Dynamic.Resource(routeGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		})
}

// deleteNamed deletes one object and proves the deletion by read. uid
// is the delete precondition and the proof's key: the read waits until
// that UID no longer serves under the name, so an object that replaced
// it (or was never this run's) is not mistaken for an undeleted one.
// The sub-deadline sits under the caller's, whose cancellation stops
// it: the sweep runs under the probe's own deadline and stops with its
// cancellation, while the cleanup path detaches from that cancellation
// once, at its entry.
func deleteNamed(parent context.Context, namespace, name string, uid types.UID, timeout time.Duration,
	delete func(ctx context.Context) error,
	read func(ctx context.Context) (metav1.Object, error),
) error {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if err := delete(ctx); err != nil {
		return fmt.Errorf("cleaning up the probe object %s/%s: %w", namespace, name, err)
	}
	_, err := kube.WaitForUIDGone(ctx, read, uid, timeout)
	if err != nil {
		return fmt.Errorf("cleaning up the probe object %s/%s: %w", namespace, name, err)
	}
	return nil
}

func probeToken() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand never fails on the platforms kind-ocp runs on;
		// fall back to the clock.
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b[:])
}

func ptrTo[T any](v T) *T { return &v }
