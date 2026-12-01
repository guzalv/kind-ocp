package proof

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/guzalv/kind-ocp/examples/strimzi/olm"
	"github.com/guzalv/kind-ocp/examples/strimzi/workload"
	"github.com/guzalv/kind-ocp/internal/testscratch"
)

// The proof tests sit over one fake apiserver and one fake execer.
// The fake apiserver serves the two reads the proof's cluster
// discovery makes — the node pool the workload layer renders (its
// status carries the selector) and the pod collection that selector
// lists — so the discovery is driven through the real client path.
// The fake execer replaces the SPDY pod exec, which no fake apiserver
// can speak: everything above the exec boundary (the argv each tool
// call passes, the stdin the producer sends, the retry and comparison
// semantics of the consume wait) is proven here, and the exec
// transport itself is proven on the real cluster (PLAN §10). No
// Docker, no network.

// TestMain keeps this suite hermetic against the ambient scratch
// environment (umask 002, a policy-refused TMPDIR chain). See
// internal/testscratch.
func TestMain(m *testing.M) {
	testscratch.Main(m)
}

// testBudgets bounds the proof the way the unit tests need: budgets
// the test can out-live, with the consumer's idle exit short enough
// that the argv it rides in is still the real shape.
func testBudgets() budgets {
	return budgets{exec: 2 * time.Second, consume: 400 * time.Millisecond, call: 150 * time.Millisecond, idleMs: 50}
}

// retryBudgets widens the consume budget past the poll interval, so a
// test can observe a second attempt.
func retryBudgets() budgets {
	b := testBudgets()
	b.consume = 1500 * time.Millisecond
	return b
}

// fakeAPIServer is an in-memory apiserver carrying the two read
// surfaces the proof's cluster discovery touches: the node pool's
// object (its status carries the label selector) and the pod
// collection that selector lists, filtered the way the real apiserver
// filters it.
type fakeAPIServer struct {
	server *httptest.Server

	mu   sync.Mutex
	pool map[string]any // the node pool's fixed GET body; nil serves 404
	pods []corev1.Pod   // the pod collection's items
}

func newFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()
	api := &fakeAPIServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/kafka.strimzi.io/v1/namespaces/"+olm.OperatorNamespace+"/kafkanodepools/kafka", api.servePool)
	mux.HandleFunc("/api/v1/namespaces/"+olm.OperatorNamespace+"/pods", api.servePods)
	api.server = httptest.NewServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

// servePool answers the pool read the broker-pod discovery makes.
func (a *fakeAPIServer) servePool(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pool == nil {
		a.notFound(w, "kafkanodepools/kafka")
		return
	}
	a.write(w, rawJSON(a.pool))
}

// servePods answers the pod-list read, filtering by the label selector
// the request carries — the filtering the real apiserver performs
// server-side, so a selector the pool never reported finds no pod.
func (a *fakeAPIServer) servePods(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	items := []corev1.Pod{}
	for _, pod := range a.pods {
		if selectorMatches(r.URL.Query().Get("labelSelector"), pod.Labels) {
			items = append(items, pod)
		}
	}
	a.write(w, rawJSON(corev1.PodList{
		TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"},
		Items:    items,
	}))
}

// selectorMatches reports whether every key=value pair of a label
// selector matches the labels — the equality-selector shape the
// operator reports in the pool's status.
func selectorMatches(selector string, labels map[string]string) bool {
	for _, pair := range strings.Split(selector, ",") {
		key, value, found := strings.Cut(pair, "=")
		if !found || labels[key] != value {
			return false
		}
	}
	return true
}

// serveWorld stages one cluster's world: a node pool whose status
// reports the selector the operator derives from the Kafka cluster's
// name, and the broker pod that selector lists.
func (a *fakeAPIServer) serveWorld(kafka, podName string) {
	selector := fmt.Sprintf("strimzi.io/cluster=%s,strimzi.io/name=%s-kafka,strimzi.io/kind=Kafka,strimzi.io/pool-name=kafka", kafka, kafka)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pool = map[string]any{
		"apiVersion": "kafka.strimzi.io/v1",
		"kind":       "KafkaNodePool",
		"metadata":   map[string]any{"name": "kafka", "namespace": olm.OperatorNamespace},
		"status":     map[string]any{"labelSelector": selector},
	}
	a.pods = []corev1.Pod{{
		TypeMeta: metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: olm.OperatorNamespace, Labels: map[string]string{
			"strimzi.io/cluster":   kafka,
			"strimzi.io/name":      kafka + "-kafka",
			"strimzi.io/kind":      "Kafka",
			"strimzi.io/pool-name": "kafka",
		}},
	}}
}

// serveNoPods stages a pool whose selector lists nothing.
func (a *fakeAPIServer) serveNoPods() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pool = map[string]any{
		"apiVersion": "kafka.strimzi.io/v1",
		"kind":       "KafkaNodePool",
		"metadata":   map[string]any{"name": "kafka", "namespace": olm.OperatorNamespace},
		"status":     map[string]any{"labelSelector": "strimzi.io/cluster=absent"},
	}
	a.pods = nil
}

func (a *fakeAPIServer) notFound(w http.ResponseWriter, key string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404,"message":%q}`, key+" not found")
}

func (a *fakeAPIServer) write(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

func rawJSON(obj any) string {
	b, err := json.Marshal(obj)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// writeKubeconfig writes a kubeconfig pointing at serverURL, the same
// shape the state store exports.
func writeKubeconfig(t *testing.T, serverURL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: %s
contexts:
- name: fake
  context:
    cluster: fake
    user: fake
current-context: fake
users:
- name: fake
  user: {}
`, serverURL)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// execCall is one recorded exec: the pod it ran in, the argv it
// passed, and the stdin it sent.
type execCall struct {
	pod   string
	argv  []string
	stdin string
}

// fakeExecer replaces the SPDY pod exec, recording every call and
// answering through respond: the context the proof bounded the call
// with, the number of the call (from zero), the call itself, and the
// writers the proof passed. A respond of nil answers every call with
// success and no output.
type fakeExecer struct {
	mu      sync.Mutex
	calls   []execCall
	respond func(ctx context.Context, n int, call execCall, stdout, stderr io.Writer) error
}

func (f *fakeExecer) exec(ctx context.Context, pod string, argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	var stdinBytes []byte
	if stdin != nil {
		stdinBytes, _ = io.ReadAll(stdin)
	}
	f.mu.Lock()
	call := execCall{pod: pod, argv: append([]string(nil), argv...), stdin: string(stdinBytes)}
	f.calls = append(f.calls, call)
	respond := f.respond
	n := len(f.calls) - 1
	f.mu.Unlock()
	if respond == nil {
		return nil
	}
	return respond(ctx, n, call, stdout, stderr)
}

func (f *fakeExecer) recorded() []execCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]execCall(nil), f.calls...)
}

// openFakeCluster opens the proof's cluster face against the fake
// apiserver and swaps in the fake execer — the discovery runs through
// the real client path, everything above the exec boundary through
// the fake.
func openFakeCluster(t *testing.T, api *fakeAPIServer, fake *fakeExecer) *cluster {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := openCluster(ctx, writeKubeconfig(t, api.server.URL))
	if err != nil {
		t.Fatalf("openCluster against the fake apiserver: %v", err)
	}
	c.exec = fake.exec
	return c
}

// quietLog drops the proof's progress lines.
func quietLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// boundedCtx bounds a proof drive so a broken fixture fails the test
// at the bound instead of holding it for a wait's five-minute budget.
func boundedCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// TestNewRunMintsRunUniqueWellFormedIdentity pins the proof's
// identity: every run's topic and messages are unique to it, the
// message set is the bounded count, and every payload is printable
// single-line synthetic bytes — the line framing the producer's stdin
// and the consumer's stdout share depends on it.
func TestNewRunMintsRunUniqueWellFormedIdentity(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 8; i++ {
		run, err := newRun()
		if err != nil {
			t.Fatalf("newRun: %v", err)
		}
		if !strings.HasPrefix(run.Topic, "gate-") || len(run.Topic) != len("gate-")+len("1799999999-")+16 {
			t.Errorf("topic %q is not the run-unique shape", run.Topic)
		}
		if seen[run.Topic] {
			t.Errorf("topic %q was minted twice", run.Topic)
		}
		seen[run.Topic] = true
		if len(run.Messages) != messageCount {
			t.Fatalf("message count = %d, want %d", len(run.Messages), messageCount)
		}
		payloads := map[string]bool{}
		for _, message := range run.Messages {
			switch {
			case message == "":
				t.Error("an empty message payload")
			case strings.ContainsAny(message, "\n\r"):
				t.Errorf("message payload %q is not single-line", message)
			case !strings.HasPrefix(message, run.Topic):
				t.Errorf("message payload %q does not derive from the run's topic %q", message, run.Topic)
			case payloads[message]:
				t.Errorf("message payload %q appears twice in one run", message)
			}
			payloads[message] = true
		}
	}
}

// TestProduceCreatesTopicExplicitlyThenProduces pins the source half
// of the gate: the run-unique topic is created explicitly (with
// auto-creation off, a producer alone cannot bring a topic into
// being), then the bounded message set is produced through the
// source's internal listener, both in the discovered broker pod, both
// as a direct argv with the messages on stdin — no shell anywhere.
func TestProduceCreatesTopicExplicitlyThenProduces(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveWorld(workload.SourceName, "source-kafka-0")
	fake := &fakeExecer{}
	c := openFakeCluster(t, api, fake)
	if c.pod != "source-kafka-0" {
		t.Fatalf("discovered broker pod = %q, want the pool's selector to list source-kafka-0", c.pod)
	}

	run, err := produce(boundedCtx(t), c, quietLog(), testBudgets())
	if err != nil {
		t.Fatalf("produce: %v", err)
	}
	calls := fake.recorded()
	if len(calls) != 2 {
		t.Fatalf("produce made %d exec calls, want 2 (topic creation, then producing)", len(calls))
	}
	create, produceCall := calls[0], calls[1]
	wantCreate := []string{
		topicsBin,
		"--bootstrap-server", workload.SourceBootstrapService(),
		"--create", "--if-not-exists",
		"--topic", run.Topic,
		"--partitions", "1",
		"--replication-factor", "1",
	}
	if create.pod != "source-kafka-0" {
		t.Errorf("topic creation ran in pod %q, want source-kafka-0", create.pod)
	}
	if !argvEqual(create.argv, wantCreate) {
		t.Errorf("topic creation argv = %q, want %q", create.argv, wantCreate)
	}
	if create.stdin != "" {
		t.Errorf("topic creation passed stdin %q, want none", create.stdin)
	}
	wantProduce := []string{
		producerBin,
		"--bootstrap-server", workload.SourceBootstrapService(),
		"--topic", run.Topic,
	}
	if !argvEqual(produceCall.argv, wantProduce) {
		t.Errorf("producer argv = %q, want %q", produceCall.argv, wantProduce)
	}
	if wantStdin := strings.Join(run.Messages, "\n") + "\n"; produceCall.stdin != wantStdin {
		t.Errorf("producer stdin = %q, want this run's %d messages %q", produceCall.stdin, len(run.Messages), wantStdin)
	}
}

// argvEqual compares two argv as sets of exact tokens: a shell would
// show up here as a sh -c token or a quoted argument.
func argvEqual(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestProduceFailureCarriesTheToolsOutput pins the produce failure
// path: a tool call that fails names the phase and carries the tool's
// own output, so the error is diagnosable without a re-run.
func TestProduceFailureCarriesTheToolsOutput(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveWorld(workload.SourceName, "source-kafka-0")
	fake := &fakeExecer{respond: func(_ context.Context, _ int, _ execCall, _, stderr io.Writer) error {
		_, _ = io.WriteString(stderr, "Connection to broker timed out")
		return errors.New("command terminated with exit code 1")
	}}
	c := openFakeCluster(t, api, fake)

	_, err := produce(boundedCtx(t), c, quietLog(), testBudgets())
	if err == nil {
		t.Fatal("produce succeeded against a failing tool call")
	}
	for _, want := range []string{"creating this run's topic", "exit code 1", "Connection to broker timed out"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("produce failure %q does not name %q", err, want)
		}
	}
}

// TestConsumeReadsExactlyThisRunFromTheTargetsOwnKafka pins the
// target half of the gate: the consumer reads the mirrored topic name
// from the target's own bootstrap service, from the beginning, with
// the idle exit the budgets carry, and the proof passes only on
// exactly this run's messages.
func TestConsumeReadsExactlyThisRunFromTheTargetsOwnKafka(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveWorld(workload.TargetName, "target-kafka-0")
	run, err := newRun()
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeExecer{respond: func(_ context.Context, _ int, _ execCall, stdout, _ io.Writer) error {
		_, _ = io.WriteString(stdout, strings.Join(run.Messages, "\n")+"\n")
		return nil
	}}
	c := openFakeCluster(t, api, fake)
	if c.pod != "target-kafka-0" {
		t.Fatalf("discovered broker pod = %q, want target-kafka-0", c.pod)
	}

	if err := consume(boundedCtx(t), c, run, quietLog(), testBudgets()); err != nil {
		t.Fatalf("consume: %v", err)
	}
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("consume made %d exec calls, want 1", len(calls))
	}
	want := []string{
		consumerBin,
		"--bootstrap-server", workload.TargetBootstrapService(),
		"--topic", workload.MirrorSourceAlias + "." + run.Topic,
		"--from-beginning",
		"--timeout-ms", "50",
	}
	if !argvEqual(calls[0].argv, want) {
		t.Errorf("consumer argv = %q, want %q", calls[0].argv, want)
	}
	if calls[0].pod != "target-kafka-0" {
		t.Errorf("consumer ran in pod %q, want target-kafka-0", calls[0].pod)
	}
	if calls[0].stdin != "" {
		t.Errorf("consumer passed stdin %q, want none", calls[0].stdin)
	}
}

// TestConsumeRetriesUntilComplete pins the bounded wait's retry
// shape: a partial read holds the wait and a fresh consumer exec
// re-reads the topic from the beginning, so the attempt that completes
// the set is the one that passes the proof.
func TestConsumeRetriesUntilComplete(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveWorld(workload.TargetName, "target-kafka-0")
	run, err := newRun()
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeExecer{respond: func(_ context.Context, n int, _ execCall, stdout, _ io.Writer) error {
		messages := run.Messages
		if n == 0 {
			messages = run.Messages[:3]
		}
		_, _ = io.WriteString(stdout, strings.Join(messages, "\n")+"\n")
		return nil
	}}
	c := openFakeCluster(t, api, fake)

	if err := consume(boundedCtx(t), c, run, quietLog(), retryBudgets()); err != nil {
		t.Fatalf("consume: %v", err)
	}
	if calls := fake.recorded(); len(calls) < 2 {
		t.Errorf("consume made %d exec calls, want the partial first read retried", len(calls))
	}
}

// TestConsumeToleratesDuplicateLines pins the comparison's duplicate
// rule: a consumer rebalance can re-print a line it already printed,
// and the proof is what was read, not how many times.
func TestConsumeToleratesDuplicateLines(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveWorld(workload.TargetName, "target-kafka-0")
	run, err := newRun()
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeExecer{respond: func(_ context.Context, _ int, _ execCall, stdout, _ io.Writer) error {
		doubled := make([]string, 0, 2*len(run.Messages))
		for _, message := range run.Messages {
			doubled = append(doubled, message, message)
		}
		_, _ = io.WriteString(stdout, strings.Join(doubled, "\n")+"\n")
		return nil
	}}
	c := openFakeCluster(t, api, fake)

	if err := consume(boundedCtx(t), c, run, quietLog(), testBudgets()); err != nil {
		t.Fatalf("consume with duplicated lines: %v", err)
	}
}

// TestConsumeRefusesForeignMessages pins the exactness rule's foreign
// half: a message this run never produced, read from the target's own
// Kafka under this run's topic, fails the proof naming the message.
func TestConsumeRefusesForeignMessages(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveWorld(workload.TargetName, "target-kafka-0")
	run, err := newRun()
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeExecer{respond: func(_ context.Context, _ int, _ execCall, stdout, _ io.Writer) error {
		_, _ = io.WriteString(stdout, strings.Join(append(append([]string(nil), run.Messages...), "someone-elses-message"), "\n")+"\n")
		return nil
	}}
	c := openFakeCluster(t, api, fake)

	err = consume(boundedCtx(t), c, run, quietLog(), testBudgets())
	if err == nil {
		t.Fatal("consume accepted a foreign message")
	}
	for _, want := range []string{"someone-elses-message", "foreign"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("consume failure %q does not name %q", err, want)
		}
	}
}

// TestConsumeNamesMissingMessagesAtTimeout pins the exactness rule's
// missing half: a target cluster that never serves this run's
// messages fails the bounded wait naming the messages it is missing.
func TestConsumeNamesMissingMessagesAtTimeout(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveWorld(workload.TargetName, "target-kafka-0")
	run, err := newRun()
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeExecer{}
	c := openFakeCluster(t, api, fake)

	err = consume(boundedCtx(t), c, run, quietLog(), testBudgets())
	if err == nil {
		t.Fatal("consume succeeded with no messages served")
	}
	if !strings.Contains(err.Error(), "still missing") || !strings.Contains(err.Error(), run.Messages[0]) {
		t.Errorf("consume failure %q does not name the missing messages", err)
	}
	if !strings.Contains(err.Error(), "KafkaMirrorMaker2") {
		t.Errorf("consume failure %q does not point at the MirrorMaker 2 the replication rides on", err)
	}
}

// TestConsumeCarriesExecFailureInTheObservation pins the failure
// evidence: a consumer call that fails carries its error into the
// wait's observation, so the timeout names the cause.
func TestConsumeCarriesExecFailureInTheObservation(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveWorld(workload.TargetName, "target-kafka-0")
	run, err := newRun()
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeExecer{respond: func(_ context.Context, _ int, _ execCall, _, _ io.Writer) error {
		return errors.New("the kubelet refused the exec")
	}}
	c := openFakeCluster(t, api, fake)

	err = consume(boundedCtx(t), c, run, quietLog(), testBudgets())
	if err == nil {
		t.Fatal("consume succeeded against a failing consumer call")
	}
	if !strings.Contains(err.Error(), "the kubelet refused the exec") {
		t.Errorf("consume failure %q does not carry the exec failure", err)
	}
}

// TestConsumeBoundsEveryAttempt pins the per-call bound: a consumer
// that never exits on its own is cut at the call budget, and the wait
// still ends at its own.
func TestConsumeBoundsEveryAttempt(t *testing.T) {
	api := newFakeAPIServer(t)
	api.serveWorld(workload.TargetName, "target-kafka-0")
	run, err := newRun()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	blocked := time.Duration(0)
	fake := &fakeExecer{respond: func(ctx context.Context, _ int, _ execCall, _, _ io.Writer) error {
		start := time.Now()
		<-ctx.Done()
		mu.Lock()
		blocked = time.Since(start)
		mu.Unlock()
		return ctx.Err()
	}}
	c := openFakeCluster(t, api, fake)

	budgets := testBudgets()
	budgets.consume = 1500 * time.Millisecond
	budgets.call = 150 * time.Millisecond
	start := time.Now()
	err = consume(boundedCtx(t), c, run, quietLog(), budgets)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("consume succeeded against a never-exiting consumer")
	}
	mu.Lock()
	defer mu.Unlock()
	if blocked > time.Second {
		t.Errorf("a consumer attempt blocked for %s, want the call budget to cut it", blocked)
	}
	if elapsed > 5*time.Second {
		t.Errorf("consume took %s against a blocked consumer, want the wait budget to bound it", elapsed)
	}
}

// TestConsumeRequiresThisRunsResult pins the guard: consuming needs
// the Result this run's Produce returned, so one run's proof cannot
// silently wait on another run's topic.
func TestConsumeRequiresThisRunsResult(t *testing.T) {
	if _, err := newRun(); err != nil {
		t.Fatal(err)
	}
	err := Consume(boundedCtx(t), Options{}, Result{})
	if err == nil {
		t.Fatal("Consume accepted an empty Result")
	}
	if !strings.Contains(err.Error(), "Produce") {
		t.Errorf("the refusal %q does not name Produce as the Result's source", err)
	}
}

// TestOpenClusterRefusesClusterWithoutWorkload pins the discovery's
// refusal: a cluster without the workload layer's pool, or a pool that
// reports no broker pods, is refused naming the layer, in seconds —
// not at a wait's timeout.
func TestOpenClusterRefusesClusterWithoutWorkload(t *testing.T) {
	api := newFakeAPIServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := openCluster(ctx, writeKubeconfig(t, api.server.URL))
	if err == nil {
		t.Fatal("openCluster accepted a cluster with no node pool")
	}
	if !strings.Contains(err.Error(), "workload layer") {
		t.Errorf("the refusal %q does not name the workload layer", err)
	}

	api.serveNoPods()
	_, err = openCluster(ctx, writeKubeconfig(t, api.server.URL))
	if err == nil {
		t.Fatal("openCluster accepted a pool with no broker pods")
	}
	if !strings.Contains(err.Error(), "no broker pods") {
		t.Errorf("the refusal %q does not name the missing broker pods", err)
	}
}

// TestCompareMessages pins the comparison the proof's exactness rule
// rests on: met only when every expected message is present and
// nothing foreign arrived, with the gap named otherwise.
func TestCompareMessages(t *testing.T) {
	expected := []string{"m1", "m2", "m3"}
	for _, tc := range []struct {
		name     string
		got      []string
		met      bool
		mentions []string
	}{
		{name: "exactly this run's messages", got: []string{"m1", "m2", "m3"}, met: true},
		{name: "reordered", got: []string{"m3", "m1", "m2"}, met: true},
		{name: "duplicated", got: []string{"m1", "m1", "m2", "m3"}, met: true},
		{name: "nothing read", got: nil, mentions: []string{"m1", "m2", "m3"}},
		{name: "partial", got: []string{"m2"}, mentions: []string{"m1", "m3"}},
		{name: "foreign beside complete", got: []string{"m1", "m2", "m3", "intruder"}, mentions: []string{"intruder"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			met, observation := compareMessages(expected, tc.got)
			if met != tc.met {
				t.Fatalf("compareMessages(%q) met = %v, want %v (observation: %s)", tc.got, met, tc.met, observation)
			}
			for _, want := range tc.mentions {
				if !strings.Contains(observation, want) {
					t.Errorf("observation %q does not mention %q", observation, want)
				}
			}
		})
	}
}

// TestMessageLinesIgnoresEmptyAndCarriageReturns pins the consumer
// stdout framing: every non-empty line is a payload, and a trailing
// newline or carriage returns never fake or lose one.
func TestMessageLinesIgnoresEmptyAndCarriageReturns(t *testing.T) {
	got := messageLines("m1\r\nm2\n\nm3\n")
	want := []string{"m1", "m2", "m3"}
	if len(got) != len(want) {
		t.Fatalf("messageLines = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("messageLines[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestToolOutputClipsAndPrefersStderr pins the failure-output helper:
// stderr is the evidence, stdout stands in when stderr is empty, and
// a long output is clipped to an error message's size.
func TestToolOutputClipsAndPrefersStderr(t *testing.T) {
	if got := toolOutput(bytes.Buffer{}, bytes.Buffer{}); got != "" {
		t.Errorf("toolOutput with no output = %q, want empty", got)
	}
	if got := toolOutput(*bytes.NewBufferString("stdout"), *bytes.NewBufferString("stderr")); !strings.Contains(got, "stderr") {
		t.Errorf("toolOutput = %q, want the stderr preferred", got)
	}
	var long bytes.Buffer
	long.WriteString(strings.Repeat("x", 4096))
	got := toolOutput(bytes.Buffer{}, long)
	if len(got) > 1024+64 {
		t.Errorf("toolOutput clipped to %d bytes, want ~1024", len(got))
	}
}
