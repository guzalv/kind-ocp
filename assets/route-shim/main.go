// Command route-shim-controller is the controller behind kind-ocp's
// route-shim layer: it gives Routes on a plain kind cluster a real
// exposure path — a NodePort Service per Route — where a real
// OpenShift cluster runs openshift/router. It is a shim, not a router:
// it multiplexes nothing by host, terminates no TLS, and enforces no
// host or certificate rules. Reachability through the NodePort is all
// it proves.
//
// The source lives under assets/ because the container image is built
// at create time from these exact bytes: in place a normal, tested
// package of this repo; copied into the build context, a standalone
// stdlib-only module, keeping the image free of third-party code.
//
// Modes: with no argument the controller runs (poll the watched
// namespaces, reconcile every Route). "serve" runs the self-test
// workload: an HTTP responder on :8080, so the layer's probe and the
// integration suite run the exposure path over the image the cluster
// already carries. "fetch URL" is the probe's client pod mode: it
// performs the HTTP GET, prints the body, and exits 0 on a 2xx answer,
// retrying connections the cluster has not finished programming for a
// bounded window — a fresh NodePort refuses the first connections for
// seconds, and that window is expected, not a verdict.
//
// The controller never reads Route TLS key material. It reads
// spec.tls.termination and nothing else under spec.tls, and it logs
// only the termination mode, never the certificate fields a Route can
// carry inline.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// The wiring the layer's Deployment provides; internal/layers/routeshim
// (render.go) pins these names by test.
const (
	// envWatchedNamespaces carries the comma-separated namespace list.
	envWatchedNamespaces = "ROUTE_SHIM_WATCHED_NAMESPACES"
	// serveAddr is the self-test workload's listen address.
	serveAddr = ":8080"
	// healthAddr is the controller's readiness endpoint.
	healthAddr = ":8081"
	// probeBody is the exact response the serve mode returns; the
	// layer's probe asserts it came back through the NodePort.
	probeBody = "route-shim self-test ok\n"
	// pollInterval spaces the reconcile passes over the watched
	// namespaces. A poll, not a watch stream: no resourceVersion
	// bookkeeping, and a dropped connection costs one interval.
	pollInterval = 2 * time.Second
	// requestTimeout bounds one apiserver request.
	requestTimeout = 30 * time.Second
)

func main() {
	log.SetFlags(0) // one line per event; the kubelet stamps log lines itself
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch {
	case len(os.Args) == 1:
		err = runController(ctx)
	case os.Args[1] == "serve":
		err = runServeMode()
	case os.Args[1] == "fetch" && len(os.Args) == 3:
		err = runFetchMode(os.Args[2])
	default:
		err = errors.New("usage: route-shim-controller | route-shim-controller serve | route-shim-controller fetch URL")
	}
	if err != nil {
		log.Fatal(err)
	}
}

// runController wires the in-cluster client and runs the poll loop
// until the process is stopped.
func runController(ctx context.Context) error {
	namespaces, err := watchedNamespacesFromEnv()
	if err != nil {
		return err
	}
	client, err := inClusterClient(requestTimeout)
	if err != nil {
		return err
	}
	log.Printf("route-shim-controller watching namespaces %v (poll %s)", namespaces, pollInterval)
	return runLoop(ctx, client, namespaces, pollInterval, healthAddr)
}

// watchedNamespacesFromEnv reads and validates the wired namespace
// list. An empty or malformed list is fatal: an unscoped controller
// would reconcile Routes in namespaces nobody opted in.
func watchedNamespacesFromEnv() ([]string, error) {
	raw := os.Getenv(envWatchedNamespaces)
	if raw == "" {
		return nil, fmt.Errorf("%s is not set: the deployment must carry the route-shim layer's watchedNamespaces setting", envWatchedNamespaces)
	}
	var namespaces []string
	for _, ns := range splitAndTrim(raw) {
		if ns == "" {
			continue
		}
		if !validDNS1123Label(ns) {
			return nil, fmt.Errorf("%s carries %q, which is not a valid namespace name", envWatchedNamespaces, ns)
		}
		namespaces = append(namespaces, ns)
	}
	if len(namespaces) == 0 {
		return nil, fmt.Errorf("%s carries no namespace", envWatchedNamespaces)
	}
	return namespaces, nil
}

// runServeMode answers HTTP until the process is stopped. The probe
// and the integration suite point a Route at this responder.
func runServeMode() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(probeBody))
	})
	srv := &http.Server{Addr: serveAddr, Handler: mux,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
	log.Printf("route-shim-controller serving the self-test response on %s", serveAddr)
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// runFetchMode performs the client pod's GET: the response body on
// stdout, exit 0 only on a 2xx answer. A connection that was never
// established retries within a bounded window: this mode exists as the
// probe's client, and the first connections through a freshly
// programmed NodePort are routinely refused for seconds while the
// cluster programs it — expected, not a verdict. The window bounds the
// whole mode, the retries and every attempt alike: a final attempt
// that starts just before the deadline cannot spend a request timeout
// beyond it.
func runFetchMode(url string) error {
	ctx, cancel := context.WithTimeout(context.Background(), fetchRetryWindow)
	defer cancel()
	for {
		err := fetchOnce(ctx, url)
		if err == nil {
			return nil
		}
		if !isDialError(err) || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(fetchRetryInterval):
		}
	}
}

// fetchOnce performs one GET under the caller's deadline and prints
// the body on a 2xx answer.
func fetchOnce(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("fetching %s: %w", url, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetching %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBody+1))
	if err != nil {
		return fmt.Errorf("reading the response from %s: %w", url, err)
	}
	if len(body) > maxFetchBody {
		return fmt.Errorf("the response from %s exceeds %d bytes", url, maxFetchBody)
	}
	fmt.Print(string(body))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("fetching %s: status %s", url, resp.Status)
	}
	return nil
}

// isDialError reports whether the failure happened while establishing
// the connection — the request was never sent, so a retry cannot
// repeat a delivered one.
func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// maxFetchBody bounds what the fetch mode reads: the response it
// asserts on is one short line.
const maxFetchBody = 64 * 1024

// fetchRetryWindow bounds how long the fetch mode retries connections
// the cluster has not finished programming. A var, not a const, so the
// tests can shorten it (the timeNow seam's pattern).
var fetchRetryWindow = 30 * time.Second

// fetchRetryInterval spaces the fetch mode's connection retries.
const fetchRetryInterval = 250 * time.Millisecond
