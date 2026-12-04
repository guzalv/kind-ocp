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
// Modes: with no argument the exporter serves. "dial CONTROL VERDICT"
// is the layer's ingress-boundary probe: one process, two TCP dials
// under bounded deadlines. Each dial resolves its target first and
// dials the resolved address, then prints one classified line —
// "control connected ADDR" or
// "verdict timeout ADDR: dial tcp ...: i/o timeout". The classes:
// "connected" (the TCP attempt opened), "timeout" and "refused" (the
// packet was dropped or rejected — the two policy verdicts),
// "resolve-failed" (the target's name never resolved, a DNS timeout
// included — a broken probe, not a verdict; resolution runs before
// the dial precisely so a timeout class can only describe a TCP
// attempt), and "error" (anything else). The verdict dial runs only
// after the control dial connected. The exit code is the verdict —
// the one thing the layer reads, from the container's termination
// result: 0, the boundary held (the control connected and the
// verdict was a policy verdict); 3, the boundary is open (both dials
// connected) — the one refusal a just-applied policy's node
// enforcement can still converge out of; 1, a broken instrument. The
// classified lines are the
// diagnostic beside it: the probe container runs with
// FallbackToLogsOnError, so they land in the termination message.
package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"syscall"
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
	case os.Args[1] == "dial" && len(os.Args) == 4:
		if err := runDial(os.Args[2], os.Args[3]); err != nil {
			if errors.Is(err, errBoundaryOpen) {
				log.Print(err)
				os.Exit(boundaryOpenExitCode)
			}
			log.Fatal(err)
		}
	default:
		log.Fatal("usage: monitoring-proof-exporter | monitoring-proof-exporter dial CONTROL VERDICT")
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

// lookupHost resolves a target's name; a var so the tests can stage
// resolution failures without the host's resolver.
var lookupHost = net.LookupHost

// dialTCP dials one resolved address under the deadline; a var so
// the tests can stage dial outcomes — on loopback every port either
// accepts or refuses, so the silence of a dropped packet has no
// local form to dial for real.
var dialTCP = net.DialTimeout

// runDial runs the boundary probe's two dials: the control target
// that must connect and the verdict target the boundary must refuse.
// Each dial prints its own classified protocol line; the verdict dial
// runs only when the control connected — a broken instrument has no
// verdict to read.
func runDial(control, verdict string) error {
	if class := probeOne("control", control); class != "connected" {
		return fmt.Errorf("the control dial to %s %s", control, class)
	}
	switch class := probeOne("verdict", verdict); class {
	case "timeout", "refused":
		return nil
	case "connected":
		return fmt.Errorf("the verdict dial to %s connected: %w", verdict, errBoundaryOpen)
	default:
		return fmt.Errorf("the verdict dial to %s %s", verdict, class)
	}
}

// errBoundaryOpen is the dial mode's boundary-open verdict: the
// control dial connected and the verdict dial connected too. It is
// the one refusal a just-applied policy's node enforcement can still
// converge out of, so it carries its own exit code and the layer can
// re-probe it without reading the classified lines.
var errBoundaryOpen = errors.New("the boundary is open")

// boundaryOpenExitCode is the dial mode's exit for an open boundary;
// 1, log.Fatal's, stays every broken-instrument exit.
const boundaryOpenExitCode = 3

// probeOne resolves and dials one target, printing its classified
// protocol line ("role class addr", the classifying error appended
// when there is one) and returning the class.
func probeOne(role, addr string) string {
	class, err := probeAddr(addr)
	if err != nil {
		fmt.Printf("%s %s %s: %v\n", role, class, addr, err)
		return class
	}
	fmt.Printf("%s %s %s\n", role, class, addr)
	return class
}

// probeAddr resolves host:port and dials the resolved address under
// the deadline, returning the probe protocol's classification and the
// error it classifies. Resolution happens before the dial so the
// "timeout" class can only describe a TCP attempt: a DNS timeout is
// "resolve-failed", never a policy verdict.
func probeAddr(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "error", fmt.Errorf("splitting %q: %w", addr, err)
	}
	ips, err := lookupHost(host)
	if err != nil {
		return "resolve-failed", fmt.Errorf("resolving %s: %w", host, err)
	}
	conn, err := dialTCP("tcp", net.JoinHostPort(ips[0], port), dialTimeout)
	if err != nil {
		return classifyDialError(err), err
	}
	if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return "error", fmt.Errorf("closing the dialed %s: %w", addr, err)
	}
	return "connected", nil
}

// classifyDialError names a failed dial for the probe protocol. The
// DNS check is defense in depth — probeAddr dials a resolved IP, but
// a DNS error here must never classify as a timeout, because a
// lookup that never reached TCP is not a policy verdict.
func classifyDialError(err error) string {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "resolve-failed"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "refused"
	}
	return "error"
}
