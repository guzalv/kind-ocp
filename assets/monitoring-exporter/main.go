// Command monitoring-proof-exporter is the proof workload behind
// kind-ocp's monitoring layer: the tiny metrics endpoint the layer's
// ServiceMonitor selects and Prometheus scrapes, so the scrape
// assertion depends on nothing the layer does not own. It serves one
// gauge on /metrics and nothing else — not a general exporter, not a
// third-party image.
//
// The source lives under assets/ because the container image is built
// at create time from these exact bytes: in place a normal, tested
// package of this repo; copied into the build context, a standalone
// stdlib-only module, keeping the image free of third-party code.
//
// The gauge it serves is the assertion's content check: the layer
// queries the metric through the Prometheus HTTP API, so a scrape
// that delivered no content cannot pass as one that did.
//
// Modes: with no argument the exporter serves. "dial HOST:PORT" is
// the layer's ingress-boundary probe: it attempts one TCP connection
// under a bounded deadline, prints "connected" and exits 0 when the
// connection opens, and exits 1 naming the dial error when it does
// not — the error text is the probe's verdict (a dropped packet
// reads "i/o timeout", a refused one "connection refused", a name
// that does not resolve "no such host").
package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

// listenAddr is the exporter's address; internal/layers/monitoring
// (render.go) pins it by test.
const listenAddr = ":8080"

// metricsBody is the exposition the exporter serves. One gauge,
// value 1, in the Prometheus text format — the whole contract the
// layer's assertion reads.
const metricsBody = `# HELP kind_ocp_monitoring_proof_up Whether the kind-ocp monitoring layer's proof exporter is serving.
# TYPE kind_ocp_monitoring_proof_up gauge
kind_ocp_monitoring_proof_up 1
`

func main() {
	switch {
	case len(os.Args) == 1:
		runServe()
	case os.Args[1] == "dial" && len(os.Args) == 3:
		if err := runDial(os.Args[2]); err != nil {
			log.Fatal(err)
		}
	default:
		log.Fatal("usage: monitoring-proof-exporter | monitoring-proof-exporter dial HOST:PORT")
	}
}

// runServe is the exporter's default mode: the metrics endpoint.
func runServe() {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(metricsBody))
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	log.Printf("monitoring-proof-exporter serving on %s", listenAddr)
	log.Fatal(http.ListenAndServe(listenAddr, mux))
}

// dialTimeout bounds one dial attempt. A refused or unreachable
// address is the probe's expected verdict, so the bound must outlive
// a dropped packet's silence without hanging the probe's pod.
var dialTimeout = 10 * time.Second

// runDial attempts one TCP connection under the bounded deadline. It
// is the boundary probe's whole payload: the connection opening is
// "connected" on stdout and exit 0, and every failure is the error
// text on stderr and exit 1 — the shapes the probe's assertions read.
func runDial(addr string) error {
	conn, err := net.DialTimeout("tcp", addr, dialTimeout)
	if err != nil {
		return fmt.Errorf("dialing %s: %w", addr, err)
	}
	if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("closing the dialed %s: %w", addr, err)
	}
	fmt.Printf("connected %s\n", addr)
	return nil
}
