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

// probeLabelKey marks every object the probe creates. The label is the
// probe's ownership proof: a run interrupted before cleanup leaves
// objects behind, and the next run removes what carries the label —
// never anything else, and only once no live run can still own it.
const probeLabelKey = "route-shim.kind-ocp.io/self-test"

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
	name := "route-shim-self-test-" + token
	clientName := "route-shim-self-test-client-" + token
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

	// The UIDs the creates return precondition the cleanup's deletes:
	// a name reused by anything else between create and cleanup is
	// never deleted by this probe.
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

	cleanupErr := cleanupProbe(ctx, client, namespace, name, clientName, token, probeUIDs{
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

// cleanProbeLeftovers removes every object carrying the probe label in
// one namespace that no live probe run can still own, confirmed by
// read, bounded by the caller's budget.
//
// The gate is age. One run's objects live at most its budget (the
// probe's own waits) plus the GC wait (the cleanup that follows even a
// cancelled probe), so an object older than that bound belongs to a
// run that crashed or was interrupted — never to a concurrent one,
// whose objects are fresh. The production budget is the floor: a
// caller driving the probe with a shorter budget (the tests) must not
// shrink the window below what a real concurrent run could still be
// executing. Deletions carry the UID the listing read, so a name
// reused between the list and the delete is never removed here.
func cleanProbeLeftovers(ctx context.Context, client *kube.Client, namespace string, budget time.Duration) error {
	staleBefore := time.Now().Add(-(max(budget, probeTimeout) + gcTimeout))
	pods, err := client.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: probeLabelKey})
	if err != nil {
		return fmt.Errorf("listing the probe's leftover pods: %w", err)
	}
	for i := range pods.Items {
		if !provablyStale(pods.Items[i].CreationTimestamp, staleBefore) {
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
		if !provablyStale(services.Items[i].CreationTimestamp, staleBefore) {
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
	for _, route := range routes.Items {
		if !provablyStale(route.GetCreationTimestamp(), staleBefore) {
			continue
		}
		if err := deleteRoute(ctx, client, namespace, route.GetName(), route.GetUID()); err != nil {
			return err
		}
	}
	return nil
}

// provablyStale reports whether an object created at created cannot
// belong to a probe run that is still executing or still cleaning up
// after itself. A zero or missing creation timestamp is never stale:
// the sweep deletes only what it can prove no run owns.
func provablyStale(created metav1.Time, staleBefore time.Time) bool {
	return !created.IsZero() && created.Time.Before(staleBefore)
}

// probeUIDs carries the UIDs the probe's creates returned; an empty
// UID means the object was never created or its UID was never read,
// and the cleanup then proves ownership by a read (the object carries
// this run's probe token) before deleting anything.
type probeUIDs struct {
	serving      types.UID
	service      types.UID
	route        types.UID
	client       types.UID
	ownedService types.UID
}

// cleanupProbe removes one probe run's objects and then waits for the
// garbage collector to remove the owned NodePort Service with the
// deleted Route. An object whose create returned no UID — the create
// failed, or lost the race that an AlreadyExists names — is deleted
// only when a read proves it is this run's: it carries this run's
// probe token. Anything else under one of the probe's names is
// foreign and is left entirely alone, deletion and wait both. Every
// deletion is preconditioned on a UID this run observed, so a name
// reused by anything else is never deleted here, and every deletion
// is confirmed by read.
func cleanupProbe(parent context.Context, client *kube.Client, namespace, name, clientName, token string, uids probeUIDs) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), gcTimeout)
	defer cancel()
	var errs []error

	// resolveUID gives the UID to delete one object under: the one its
	// create returned, or the one a read observed on an object that
	// carries this run's probe token. ok=false — absent, or foreign
	// under the name — means the delete is skipped.
	resolveUID := func(uid types.UID, objName string, read func(context.Context) (metav1.Object, error)) (types.UID, bool, error) {
		if uid != "" {
			return uid, true, nil
		}
		obj, err := read(ctx)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return "", false, nil
			}
			return "", false, fmt.Errorf("reading the probe object %s/%s to prove this run's ownership: %w", namespace, objName, err)
		}
		if obj.GetLabels()[probeLabelKey] != token {
			return "", false, nil
		}
		return obj.GetUID(), true, nil
	}

	// deleteIfOurs removes one object under a UID precondition, once
	// its ownership is proven.
	deleteIfOurs := func(objName string, uid types.UID,
		read func(context.Context) (metav1.Object, error),
		del func(context.Context, types.UID) error) {
		uid, ours, err := resolveUID(uid, objName, read)
		if err != nil {
			errs = append(errs, err)
			return
		}
		if !ours {
			return
		}
		if err := del(ctx, uid); err != nil {
			errs = append(errs, err)
		}
	}

	deleteIfOurs(clientName, uids.client,
		func(ctx context.Context) (metav1.Object, error) {
			return client.Clientset.CoreV1().Pods(namespace).Get(ctx, clientName, metav1.GetOptions{})
		},
		func(ctx context.Context, uid types.UID) error {
			return deletePod(ctx, client.Clientset, namespace, clientName, uid)
		})

	// The Route's delete decides the owned-Service wait below, so its
	// ownership is resolved here rather than through deleteIfOurs.
	routeUID, routeOurs, err := resolveUID(uids.route, name, func(ctx context.Context) (metav1.Object, error) {
		return client.Dynamic.Resource(routeGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	})
	if err != nil {
		errs = append(errs, err)
		routeOurs = false
	} else if routeOurs {
		if err := deleteRoute(ctx, client, namespace, name, routeUID); err != nil {
			errs = append(errs, err)
		}
	}

	deleteIfOurs(name, uids.service,
		func(ctx context.Context) (metav1.Object, error) {
			return client.Clientset.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
		},
		func(ctx context.Context, uid types.UID) error {
			return deleteService(ctx, client.Clientset, namespace, name, uid)
		})
	deleteIfOurs(name, uids.serving,
		func(ctx context.Context) (metav1.Object, error) {
			return client.Clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		},
		func(ctx context.Context, uid types.UID) error {
			return deletePod(ctx, client.Clientset, namespace, name, uid)
		})

	// The owned Service goes with the Route, by the apiserver's
	// garbage collector — the ownership design's live proof, waited
	// for, not assumed. Waited for only when this run owned the Route
	// it deleted above: a foreign Route's owned Service is not this
	// run's to wait for.
	owned := name + "-route-shim"
	switch {
	case uids.ownedService != "":
		if held, err := kube.WaitForUIDGone(ctx,
			func(ctx context.Context) (metav1.Object, error) {
				return client.Clientset.CoreV1().Services(namespace).Get(ctx, owned, metav1.GetOptions{})
			}, uids.ownedService, gcTimeout); err != nil || held {
			if err != nil {
				errs = append(errs, fmt.Errorf("waiting for the garbage collector to remove the owned Service %s/%s: %w", namespace, owned, err))
			} else {
				errs = append(errs, fmt.Errorf("another object holds the owned Service's name %s/%s after the Route was deleted", namespace, owned))
			}
		}
	case routeOurs:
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

// deletePod removes one pod under its own short deadline, independent
// of the probe's cancellation. Removal is proven, not requested. The
// UID is a delete precondition: the caller resolved it (from the
// create or from an ownership-proving read), so a name reused by
// anything else is never deleted here.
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
func deleteNamed(parent context.Context, namespace, name string, uid types.UID, timeout time.Duration,
	delete func(ctx context.Context) error,
	read func(ctx context.Context) (metav1.Object, error),
) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), timeout)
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
