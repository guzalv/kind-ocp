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
package main

import (
	"log"
	"net/http"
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
