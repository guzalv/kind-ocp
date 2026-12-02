package main

// The loop: poll the watched namespaces, reconcile every Route. One
// pass lists Routes, and one reconcile re-reads the Route's own inputs
// (target Service, domain source), so a change anywhere converges
// within one interval. Errors are logged and retried by the next pass
// — a running controller heals, it never gives up.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

// runLoop polls until the context ends. The health endpoint answers
// ready only after one full pass over every watched namespace
// succeeded: a controller that cannot list is not ready to serve.
func runLoop(ctx context.Context, client *apiClient, namespaces []string, interval time.Duration, healthAddr string) error {
	shim := &shim{client: client}
	ready := make(chan struct{})
	var readyOnce sync.Once
	markReady := func() { readyOnce.Do(func() { close(ready) }) }
	go serveHealth(healthAddr, ready)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		ok := true
		for _, ns := range namespaces {
			routes, err := shim.listRoutes(ctx, ns)
			if err != nil {
				ok = false
				log.Printf("listing Routes in %s: %v", ns, err)
				continue
			}
			for _, r := range routes {
				if err := shim.reconcileRoute(ctx, r); err != nil {
					log.Printf("reconciling Route %s/%s: %v", r.Metadata.Namespace, r.Metadata.Name, err)
				}
			}
		}
		if ok {
			markReady()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// serveHealth answers /healthz with 200 once the first full pass
// succeeded (the ready channel is closed exactly then), 503 before
// that.
func serveHealth(addr string, ready <-chan struct{}) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-ready:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready"))
		}
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("the health endpoint on %s stopped: %v", addr, err)
	}
}

// The API paths the shim walks. Fixed constants, not discovery: the
// layer that installs this controller owns the CRDs that define them.
const (
	routeListPath         = "/apis/route.openshift.io/v1/namespaces/%s/routes"
	routeStatusPath       = "/apis/route.openshift.io/v1/namespaces/%s/routes/%s/status"
	servicePath           = "/api/v1/namespaces/%s/services/%s"
	serviceCollectionPath = "/api/v1/namespaces/%s/services"
	ingressControllerPath = "/apis/operator.openshift.io/v1/namespaces/openshift-ingress-operator/ingresscontrollers/default"
)

// timeNow is the clock seam the tests pin.
var timeNow = time.Now

// shim reconciles Routes through one client.
type shim struct {
	client *apiClient
}

// listRoutes returns every Route in one namespace.
func (s *shim) listRoutes(ctx context.Context, namespace string) ([]route, error) {
	body, err := s.client.do(ctx, http.MethodGet, fmt.Sprintf(routeListPath, namespace), nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []route `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("parsing the Route list: %w", err)
	}
	return list.Items, nil
}

// domain reads the IngressController default's spec.domain — this
// layer's one dependency on the platform-objects layer. A missing
// object or an empty domain returns "": the caller refuses hostless
// Routes with the reason that names this source.
func (s *shim) domain(ctx context.Context) (domain, error) {
	body, err := s.client.do(ctx, http.MethodGet, ingressControllerPath, nil)
	if err != nil {
		if isNotFound(err) {
			return "", nil
		}
		return "", err
	}
	var ic struct {
		Spec struct {
			Domain string `json:"domain"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(body, &ic); err != nil {
		return "", fmt.Errorf("parsing the IngressController default: %w", err)
	}
	return domain(ic.Spec.Domain), nil
}

// resolveFailedDomainRead settles a hostless Route whose domain read
// failed after its face and its backend settled nothing. One read of
// the derived Service drives the whole resolution: a NodePort this
// Route's UID owns that still serves the resolved backend (the same
// serviceMatches the admit path converges through) is legitimate and
// left standing — the failed read blocks the replacement's admission,
// it does not revoke what still serves the backend the Route selects
// — while one that no longer serves it is drift this pass revokes
// through the shared deletion on the inspected object. A foreign or
// stale object under the derived name is never drift this path may
// revoke: it is decide's to refuse once the read succeeds. Once no
// owned exposure stands, a stored Admitted=True is a claim this shim
// no longer backs — most narrowly the pass whose status write lost a
// conflict after the removal — so the refusal is re-derived from that
// current state on every later pass until the write lands; the
// conflict is never deferred to a removal that already happened.
// Nothing is admitted in its place, because the replacement's host is
// the value the failed read owed; the read's own failure propagates
// for the next pass to retry exactly when there is nothing left to
// settle.
func (s *shim) resolveFailedDomainRead(ctx context.Context, r route, b backend, readErr error) error {
	stored, err := s.getService(ctx, r.Metadata.Namespace, shimServiceName(r.Metadata.Name))
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("reading the owned Service %s/%s: %w", r.Metadata.Namespace, shimServiceName(r.Metadata.Name), err)
	}
	revoked := false
	if err == nil && ownershipOf(stored, r) == ownedByThisRoute {
		if stored.serviceMatches(b) {
			return fmt.Errorf("reading the domain source (the IngressController default in openshift-ingress-operator): %w", readErr)
		}
		if err := s.deleteOwnedService(ctx, r, stored); err != nil {
			return err
		}
		revoked = true
	}
	if revoked || statusReportsAdmission(r) {
		return s.writeStatus(ctx, r, refuse(reasonDomainReadFailed, fmt.Sprintf(
			"reading the domain source (the IngressController default in openshift-ingress-operator) failed: %v — this Route owns no NodePort that serves the backend it selects, and nothing is admitted in its place until the read succeeds", readErr)))
	}
	return fmt.Errorf("reading the domain source (the IngressController default in openshift-ingress-operator): %w", readErr)
}

// reconcileRoute is one Route's whole path to convergence: gather the
// inputs, decide, then make the cluster agree. A refusal removes the
// owned NodePort first and says why in the status — never admitted
// with an exposure standing.
func (s *shim) reconcileRoute(ctx context.Context, r route) error {
	// A refusal the Route's own fields name is resolved before any
	// cluster input is read: neither the backend lookup nor the domain
	// read can change that verdict, so a failure of either (the
	// domain-read Role deleted, an apiserver error) must not leave
	// standing an exposure the Route itself already refuses. The
	// removal and status paths are the same ones every refusal takes.
	if v, refused := routeOnlyRefusal(r); refused {
		if err := s.removeOwnedService(ctx, r); err != nil {
			return err
		}
		return s.writeStatus(ctx, r, v)
	}
	// The backend read runs only under a name that can be a Service
	// name: spec.to.name is the one Route field the CRD leaves
	// unvalidated beyond nonempty, and the GET interpolates it into
	// the request path. routeOnlyRefusal above has already refused
	// every other name; the label check stays as this boundary's own
	// guard, so the decision layer and the request path each carry
	// one and weakening either cannot open the lookup.
	var svc *serviceSummary
	if validDNS1123Label(r.Spec.To.Name) {
		if stored, err := s.getService(ctx, r.Metadata.Namespace, r.Spec.To.Name); err != nil {
			if !isNotFound(err) {
				return fmt.Errorf("reading the target Service %s/%s: %w", r.Metadata.Namespace, r.Spec.To.Name, err)
			}
		} else {
			summary := stored.summary(r.Spec.To.Name)
			svc = summary
		}
	}
	// A refusal the backend's own state settles is resolved before the
	// domain read: no domain value can change it (every refusal's
	// status carries no host), so a domain read that fails for its
	// own reasons — the Role deleted, an apiserver error — must not
	// leave standing an exposure the backend already refuses. The
	// removal and status paths are the same ones every refusal takes.
	v, b, refused := backendRefusal(r, svc)
	if refused {
		if err := s.removeOwnedService(ctx, r); err != nil {
			return err
		}
		return s.writeStatus(ctx, r, v)
	}
	var dom domain
	if r.Spec.Host == "" {
		d, err := s.domain(ctx)
		if err != nil {
			// The read failed, but the resolved backend is already in
			// hand: a standing NodePort it no longer serves is drift
			// this pass can see and revoke, while a matching exposure
			// is legitimate — the failed read blocks the replacement's
			// admission, it does not revoke what still serves the
			// backend the Route selects.
			return s.resolveFailedDomainRead(ctx, r, b, err)
		}
		dom = d
	}
	v = decide(r, svc, dom)

	if !v.admitted {
		if err := s.removeOwnedService(ctx, r); err != nil {
			return err
		}
		return s.writeStatus(ctx, r, v)
	}

	stored, err := s.getService(ctx, r.Metadata.Namespace, shimServiceName(r.Metadata.Name))
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("reading the owned Service %s/%s: %w", r.Metadata.Namespace, shimServiceName(r.Metadata.Name), err)
	}
	if err == nil {
		switch ownershipOf(stored, r) {
		case ownedByStaleRoute:
			// The predecessor's Service: the garbage collector owns
			// its removal, and the shim never deletes what this Route
			// does not own. Refuse and wait.
			v = refuse(reasonStaleOwned,
				fmt.Sprintf("the Service %s/%s is still owned by a previous Route instance of this name: waiting for the apiserver's garbage collector to remove it", r.Metadata.Namespace, shimServiceName(r.Metadata.Name)))
		case foreignService:
			v = refuse(reasonCollision,
				fmt.Sprintf("the Service %s/%s already exists and is not owned by this Route: the shim never modifies a Service it does not own", r.Metadata.Namespace, shimServiceName(r.Metadata.Name)))
		default:
			if !stored.serviceMatches(v.backend) {
				if err := s.updateService(ctx, r, stored, v.backend); err != nil {
					return err
				}
				log.Printf("route %s/%s: updated the NodePort Service", r.Metadata.Namespace, r.Metadata.Name)
			}
		}
	} else if err := s.createService(ctx, r, v.backend); err != nil {
		if isConflict(err) {
			// Created between the read and this write; the next pass
			// converges through the ownership paths above.
			return nil
		}
		return err
	}
	return s.writeStatus(ctx, r, v)
}

// getService reads one Service. A NotFound is the caller's to see.
func (s *shim) getService(ctx context.Context, namespace, name string) (serviceObject, error) {
	body, err := s.client.do(ctx, http.MethodGet, fmt.Sprintf(servicePath, namespace, name), nil)
	if err != nil {
		return serviceObject{}, err
	}
	return parseService(body)
}

// createService posts the owned NodePort Service.
func (s *shim) createService(ctx context.Context, r route, b backend) error {
	body, err := desiredServiceJSON(r, b)
	if err != nil {
		return err
	}
	if _, err := s.client.do(ctx, http.MethodPost, fmt.Sprintf(serviceCollectionPath, r.Metadata.Namespace), body); err != nil {
		return fmt.Errorf("creating the owned Service %s/%s: %w", r.Metadata.Namespace, shimServiceName(r.Metadata.Name), err)
	}
	log.Printf("route %s/%s: created the NodePort Service", r.Metadata.Namespace, r.Metadata.Name)
	return nil
}

// updateService converges the owned Service to the resolved backend,
// carrying the apiserver-owned fields (clusterIP, the allocated
// nodePort) from the stored object.
func (s *shim) updateService(ctx context.Context, r route, stored serviceObject, b backend) error {
	body, err := stored.updateServiceJSON(b)
	if err != nil {
		return err
	}
	if _, err := s.client.do(ctx, http.MethodPut, fmt.Sprintf(servicePath, r.Metadata.Namespace, shimServiceName(r.Metadata.Name)), body); err != nil {
		return fmt.Errorf("updating the owned Service %s/%s: %w", r.Metadata.Namespace, shimServiceName(r.Metadata.Name), err)
	}
	return nil
}

// removeOwnedService deletes the NodePort Service this Route owns, so
// a refused Route leaves no exposure. Only a Service owned by this
// Route's UID is deleted, with the delete preconditioned on the
// inspected shape's UID and resourceVersion: a name reused by
// anything else is never removed by the shim. A Service the Route
// does not own is left entirely alone.
func (s *shim) removeOwnedService(ctx context.Context, r route) error {
	stored, err := s.getService(ctx, r.Metadata.Namespace, shimServiceName(r.Metadata.Name))
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("reading the owned Service %s/%s: %w", r.Metadata.Namespace, shimServiceName(r.Metadata.Name), err)
	}
	if ownershipOf(stored, r) != ownedByThisRoute {
		return nil
	}
	return s.deleteOwnedService(ctx, r, stored)
}

// deleteOwnedService deletes the owned Service the caller inspected,
// with the preconditions taken from that inspected shape: the UID is
// the object's identity, the resourceVersion the version the
// inspection saw. A Service rewritten under the read — a concurrent
// repair, a shape re-owned — fails the apiserver's precondition
// instead of being removed on stale knowledge, and the error
// propagates for the next pass to re-decide on the current shape.
func (s *shim) deleteOwnedService(ctx context.Context, r route, stored serviceObject) error {
	metadata, _ := stored.raw["metadata"].(map[string]any)
	uid, _ := metadata["uid"].(string)
	preconditions := map[string]any{"uid": uid}
	if rv, _ := metadata["resourceVersion"].(string); rv != "" {
		preconditions["resourceVersion"] = rv
	}
	opts, err := json.Marshal(map[string]any{
		"apiVersion":    "v1",
		"kind":          "DeleteOptions",
		"preconditions": preconditions,
	})
	if err != nil {
		return err
	}
	if _, err := s.client.do(ctx, http.MethodDelete, fmt.Sprintf(servicePath, r.Metadata.Namespace, shimServiceName(r.Metadata.Name)), opts); err != nil && !isNotFound(err) {
		return fmt.Errorf("deleting the owned Service %s/%s: %w", r.Metadata.Namespace, shimServiceName(r.Metadata.Name), err)
	}
	log.Printf("route %s/%s: removed the NodePort Service (the Route is not admitted)", r.Metadata.Namespace, r.Metadata.Name)
	return nil
}

// writeStatus publishes the verdict through the status subresource,
// skipping the write when the stored status already says it — a
// settled Route costs the poll nothing but reads.
func (s *shim) writeStatus(ctx context.Context, r route, v verdict) error {
	now := timeNow().UTC().Format(time.RFC3339)
	if statusMatches(r, v, now) {
		return nil
	}
	body, err := statusJSON(r, v, now)
	if err != nil {
		return err
	}
	if _, err := s.client.do(ctx, http.MethodPut, fmt.Sprintf(routeStatusPath, r.Metadata.Namespace, r.Metadata.Name), body); err != nil {
		if isConflict(err) {
			// The Route changed under the read; the next pass
			// reconciles the newer object.
			return nil
		}
		return fmt.Errorf("writing the status of Route %s/%s: %w", r.Metadata.Namespace, r.Metadata.Name, err)
	}
	if !v.admitted {
		log.Printf("route %s/%s: not admitted (%s)", r.Metadata.Namespace, r.Metadata.Name, v.reason)
	} else {
		log.Printf("route %s/%s: admitted on host %s", r.Metadata.Namespace, r.Metadata.Name, v.host)
	}
	return nil
}
