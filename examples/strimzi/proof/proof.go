// Package proof runs the Strimzi example's readiness gate — the
// recipe's proof layer over the workload layer: a run-unique topic
// and a bounded set of run-unique messages produced on cluster 1's
// source Kafka, and a consumer on every target cluster reading
// exactly this run's messages from that cluster's own Kafka within a
// bounded wait — the end-to-end cross-cluster proof that
// MirrorMaker 2 replicates over the shared kind network.
//
// The proof drives the same Kafka the workloads serve, with the
// Kafka CLI tools the broker image carries, run in the broker pod
// itself through the Kubernetes exec subresource: no proof pods, no
// new objects, nothing to clean up — a converging re-run leaves only
// its own run-unique topic behind, exactly like the first run. The
// tools' arguments pass directly as an argv (no shell), each call is
// bounded by its own deadline, and every message is synthetic bytes
// this run minted — the listeners are PLAINTEXT by design, so nothing
// real may ever ride them (the workload layer's trust boundary).
//
// Auto-creation is off on every broker this example renders (the
// KRaft wedge the workload layer records), so the gate creates its
// run-unique topic explicitly before producing to it. The consumer
// reads the topic under the name MirrorMaker 2 replicates it under —
// "<source alias>.<topic>" — from the target's own bootstrap service,
// from the beginning, and the proof compares the read against
// exactly this run's message set: every message present, nothing
// foreign. A fresh consumer exec reads the topic from the beginning
// again, so the bounded wait's retries are idempotent full reads.
// Failures exit non-zero naming the phase and the cause, and leave
// the clusters in place for debugging (kind-ocp delete cleans up).
package proof

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stackrox/kind-ocp/examples/strimzi/olm"
	"github.com/stackrox/kind-ocp/examples/strimzi/workload"
	"github.com/stackrox/kind-ocp/internal/kube"
)

// The Kafka CLI tools the broker image carries, by absolute path —
// the broker pod's PATH is not this package's to assume. The image is
// the one the committed CSV pins (the brokers run it; the proof runs
// in the brokers), so the tools and the broker speak the same Kafka
// version the pins record.
const (
	topicsBin   = "/opt/kafka/bin/kafka-topics.sh"
	producerBin = "/opt/kafka/bin/kafka-console-producer.sh"
	consumerBin = "/opt/kafka/bin/kafka-console-consumer.sh"
)

// messageCount is the bounded message set one run produces. Fixed,
// not an option: the proof needs enough messages that a partial read
// cannot fake a pass, and few enough that every retry re-reads them
// all in one bounded call.
const messageCount = 5

// Wait budgets. Fixed constants, not options: bounded waits, the
// recipe's convention. The unit tests drive the proof through
// parameters instead.
const (
	// discoveryTimeout bounds the broker-pod discovery — two API
	// reads against a local API server. A stalled server is refused
	// at the bound, in seconds, not at a wait's timeout.
	discoveryTimeout = 30 * time.Second

	// execTimeout bounds each produce-side tool call. The tools run
	// in an already-running broker pod, so the budget covers the JVM
	// boot and the metadata round trips with ample headroom.
	execTimeout = 2 * time.Minute

	// consumeTimeout bounds the whole per-target consume wait: the
	// MirrorMaker 2's topic discovery (its refresh is 10 s) plus the
	// replication and the consumer's own boot.
	consumeTimeout = 5 * time.Minute

	// consumeCallTimeout bounds one consume attempt from the outside.
	// The consumer exits by itself after consumerIdleMs without a
	// message; this bound catches an exec that hangs past it.
	consumeCallTimeout = time.Minute

	// consumerIdleMs is the consumer's own idle exit, passed as
	// --timeout-ms: an attempt on a topic with nothing new to read
	// ends at the tool's own bound, not the wait's.
	consumerIdleMs = 10000
)

// consumeBudgets carries the consume wait's bounds, so the unit tests
// can drive the wait against budgets the test can out-live: wait
// bounds the whole per-target wait, call bounds one consumer attempt,
// and idleMs is the consumer's own idle exit in milliseconds.
type consumeBudgets struct {
	wait   time.Duration
	call   time.Duration
	idleMs int
}

// Options configures one proof run on one cluster.
type Options struct {
	// KubeconfigPath is the cluster-admin kubeconfig of the cluster
	// to prove. Required.
	KubeconfigPath string

	// Log receives the proof's progress lines. Nil means slog.Default.
	Log *slog.Logger
}

// Result is what one run's proof produced: the run-unique topic on
// the source Kafka and the bounded message set this run wrote to it.
// The run's consumers read exactly this set.
type Result struct {
	Topic    string
	Messages []string
}

// Produce creates this run's unique topic on the source Kafka and
// produces this run's bounded message set to it through the source's
// internal listener — the source half of the readiness proof. The
// topic is created explicitly (--if-not-exists): auto-creation is off
// on every broker this example renders, so a producer alone cannot
// bring a topic into being.
func Produce(ctx context.Context, opts Options) (Result, error) {
	if opts.KubeconfigPath == "" {
		return Result{}, errors.New("strimzi proof: KubeconfigPath is required")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	c, err := openCluster(ctx, opts.KubeconfigPath, discoveryTimeout)
	if err != nil {
		return Result{}, err
	}
	return produce(ctx, c, log, execTimeout)
}

func produce(ctx context.Context, c *cluster, log *slog.Logger, execBound time.Duration) (Result, error) {
	run, err := newRun()
	if err != nil {
		return Result{}, err
	}

	createCtx, cancel := context.WithTimeout(ctx, execBound)
	defer cancel()
	var out, errOut syncBuffer
	if err := c.exec(createCtx, c.pod, []string{
		topicsBin,
		"--bootstrap-server", workload.SourceBootstrapService(),
		"--create", "--if-not-exists",
		"--topic", run.Topic,
		"--partitions", "1",
		"--replication-factor", "1",
	}, nil, &out, &errOut); err != nil {
		return Result{}, fmt.Errorf("creating this run's topic %s on the source Kafka: %w%s", run.Topic, err, toolOutput(&out, &errOut))
	}
	log.Info("created this run's topic on the source Kafka", "topic", run.Topic, "brokerPod", c.pod)

	out.Reset()
	errOut.Reset()
	produceCtx, cancelProduce := context.WithTimeout(ctx, execBound)
	defer cancelProduce()
	stdin := strings.NewReader(strings.Join(run.Messages, "\n") + "\n")
	if err := c.exec(produceCtx, c.pod, []string{
		producerBin,
		"--bootstrap-server", workload.SourceBootstrapService(),
		"--topic", run.Topic,
	}, stdin, &out, &errOut); err != nil {
		return Result{}, fmt.Errorf("producing this run's %d messages to the source Kafka topic %s: %w%s", len(run.Messages), run.Topic, err, toolOutput(&out, &errOut))
	}
	log.Info("produced this run's messages on the source Kafka", "topic", run.Topic, "messages", len(run.Messages))
	return run, nil
}

// Consume waits, bounded, until this run's messages are consumable
// from one target cluster's own Kafka under the mirrored topic name —
// the target half of the readiness proof. The wait is the proof: a
// target cluster passes it only when a consumer reading that
// cluster's own Kafka, from the beginning, receives exactly this
// run's messages — every one present, nothing foreign — which is
// possible only if MirrorMaker 2 replicated them from the source
// cluster.
func Consume(ctx context.Context, opts Options, run Result) error {
	if run.Topic == "" || len(run.Messages) == 0 {
		return errors.New("strimzi proof: Consume needs this run's Result from Produce")
	}
	if opts.KubeconfigPath == "" {
		return errors.New("strimzi proof: KubeconfigPath is required")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	c, err := openCluster(ctx, opts.KubeconfigPath, discoveryTimeout)
	if err != nil {
		return err
	}
	return consume(ctx, c, run, log, consumeBudgets{wait: consumeTimeout, call: consumeCallTimeout, idleMs: consumerIdleMs})
}

func consume(ctx context.Context, c *cluster, run Result, log *slog.Logger, b consumeBudgets) error {
	mirrored := workload.MirrorSourceAlias + "." + run.Topic
	log.Info("waiting for this run's messages on the target Kafka", "topic", mirrored, "brokerPod", c.pod, "messages", len(run.Messages))
	err := kube.WaitForCondition(ctx, b.wait,
		fmt.Sprintf("this run's %d messages becoming consumable from the Kafka %s/%s under the mirrored name %s", len(run.Messages), olm.OperatorNamespace, workload.TargetName, mirrored),
		fmt.Sprintf("this run's messages did not become consumable from the Kafka %s/%s on this cluster — MirrorMaker 2 replicates them from the source cluster, so read the KafkaMirrorMaker2 %s/%s conditions and its connector's logs; the cluster is left in place for debugging (kind-ocp delete cleans up)",
			olm.OperatorNamespace, workload.TargetName, olm.OperatorNamespace, workload.MirrorName),
		func(ctx context.Context) (bool, string) {
			callCtx, cancel := context.WithTimeout(ctx, b.call)
			defer cancel()
			var stdout, stderr syncBuffer
			execErr := c.exec(callCtx, c.pod, []string{
				consumerBin,
				"--bootstrap-server", workload.TargetBootstrapService(),
				"--topic", mirrored,
				"--from-beginning",
				"--timeout-ms", strconv.Itoa(b.idleMs),
			}, nil, &stdout, &stderr)
			// The consumer's own idle exit ends a completed call with
			// no error, so a completed read is the only read: output
			// from a call that failed or was cut off proves nothing,
			// however much of it arrived. A canceled exec can also
			// return before client-go's copy goroutines stop writing,
			// which is why the capture is synchronized.
			if execErr != nil {
				return false, "the consumer call did not complete: " + execErr.Error()
			}
			// A cut capture is not a read either: the bound below
			// drops bytes, so what the buffer holds cannot prove the
			// topic held exactly this run's messages.
			if stdout.cut() {
				return false, "the consumer's output was cut at the proof's capture bound — more output arrived than the proof captures, and a cut read proves nothing"
			}
			return compareMessages(run.Messages, messageLines(stdout.String()))
		})
	if err != nil {
		return err
	}
	log.Info("consumed this run's messages from the target Kafka", "topic", mirrored)
	return nil
}

// newRun mints one run's proof identity: a run-unique topic name and
// a bounded set of run-unique messages. Every payload is synthetic
// bytes derived from the identity — printable, single-line, and
// unique to this run — so a consumer's comparison needs no filtering
// of prior runs' state, and a re-run proves the gate with its own new
// messages.
func newRun() (Result, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Result{}, fmt.Errorf("drawing this run's random identity: %w", err)
	}
	run := Result{Topic: fmt.Sprintf("gate-%d-%s", time.Now().Unix(), hex.EncodeToString(raw[:]))}
	run.Messages = make([]string, messageCount)
	for i := range run.Messages {
		run.Messages[i] = fmt.Sprintf("%s-msg-%02d", run.Topic, i+1)
	}
	return run, nil
}

// messageLines splits a consumer's stdout into message payloads. The
// console consumer prints one payload per line, so the payloads are
// the lines with the line terminator removed — nothing else: a blank
// line is a blank payload, and any other byte a payload carries is
// payload. This run's payloads are single-line and non-blank by
// construction, so the comparison stays exact: nothing foreign can be
// normalized into matching one of this run's messages, or into
// vanishing.
func messageLines(stdout string) []string {
	stdout = strings.TrimSuffix(stdout, "\n")
	if stdout == "" {
		return nil
	}
	return strings.Split(stdout, "\n")
}

// compareMessages reports whether a consumer's read is exactly this
// run's message set — every message present, nothing foreign — and
// describes the gap when it is not. Duplicates collapse: the proof is
// what was read, not how many times a rebalance re-printed it. The
// gap names this run's own missing messages, which this run minted,
// but foreign messages are counted, never quoted: their contents are
// arbitrary foreign data, not this proof's to report.
func compareMessages(expected, got []string) (bool, string) {
	gotSet := make(map[string]bool, len(got))
	for _, message := range got {
		gotSet[message] = true
	}
	expectedSet := make(map[string]bool, len(expected))
	for _, message := range expected {
		expectedSet[message] = true
	}
	var missing, foreign []string
	for _, message := range expected {
		if !gotSet[message] {
			missing = append(missing, message)
		}
	}
	for _, message := range got {
		if !expectedSet[message] {
			foreign = append(foreign, message)
		}
	}
	switch {
	case len(missing) == 0 && len(foreign) == 0:
		return true, fmt.Sprintf("received all %d of this run's messages", len(expected))
	case len(foreign) > 0:
		return false, fmt.Sprintf("received %d of this run's %d messages, and %d foreign message(s) this run never produced", len(expected)-len(missing), len(expected), len(foreign))
	default:
		return false, fmt.Sprintf("received %d of this run's %d messages (still missing: %s)", len(expected)-len(missing), len(expected), strings.Join(missing, ", "))
	}
}

// captureLimit bounds one captured stream. Every tool call is bounded
// in time; the capture bounds it in memory, so a tool that prints
// without end cannot grow the proof's memory without end either.
const captureLimit = 1 << 20

// syncBuffer is a mutex-guarded capture buffer, bounded at
// captureLimit bytes. A canceled exec can return while client-go's
// copy goroutines still write to the streams — they are joined before
// a successful return only — so a buffer the proof reads after a
// failed call must be safe to read concurrently with those writers.
// Bytes past the limit are dropped and the cut remembered, so a read
// whose capture was cut is refused as incomplete rather than
// mistaken for a complete one.
type syncBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	dropped bool
}

// Write absorbs p into the capture and always reports all of it
// taken: bytes past the limit are dropped, not errored — the writer
// is a tool's output stream, and the proof reads what arrived rather
// than propagating a failure the tool never made.
func (b *syncBuffer) Write(p []byte) (int, error) {
	taken := len(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := captureLimit - b.buf.Len(); len(p) > room {
		if room > 0 {
			b.buf.Write(p[:room])
		}
		b.dropped = true
	} else {
		b.buf.Write(p)
	}
	return taken, nil
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// cut reports whether bytes were dropped at the capture limit.
func (b *syncBuffer) cut() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped
}

func (b *syncBuffer) WriteString(s string) (int, error) {
	return b.Write([]byte(s))
}

// toolOutput renders a failed tool call's own output for the error
// line, clipped: the console tools' diagnostics can carry a stack
// trace, and an error message is not the place for one. The capture
// is synchronized, so a partial read of a cut-off call is safe to
// include — evidence, never proof.
func toolOutput(out, errOut *syncBuffer) string {
	output := errOut.String()
	if output == "" {
		output = out.String()
	}
	if output == "" {
		return ""
	}
	const clip = 1024
	if len(output) > clip {
		output = "…" + output[len(output)-clip:]
	}
	return "; the tool's output: " + strings.TrimRight(output, "\n")
}
