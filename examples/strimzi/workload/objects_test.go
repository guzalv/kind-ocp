package workload

import (
	"net/netip"
	"strings"
	"testing"

	utiljson "k8s.io/apimachinery/pkg/util/json"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/examples/strimzi/olm"
	"github.com/stackrox/kind-ocp/examples/strimzi/strimizipins"
)

// The rendering tests pin the workload layer's object contract: the
// source's cross-cluster listener (PLAINTEXT nodeport advertising the
// cluster-1 node's address), the targets' internal-only listeners, the
// kind-scale node pools, MirrorMaker 2's single-replication shape, the
// exposure invariants (no route, ingress, or loadbalancer listener and
// no Route objects anywhere — the Route API is absent by design), and
// the render invariant of the refused-spec-field table: no rendered
// object carries a path the table refuses (§10). No cluster is
// touched.

// wireForm re-reads one rendered object through its JSON wire form,
// decoded the way the dynamic client decodes the bytes the API server
// returns (apimachinery's JSON: integral numbers arrive as int64, not
// encoding/json's float64) — so every number read below asserts
// against the shape the waits actually observe.
func wireForm(t *testing.T, obj *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	wire, err := obj.MarshalJSON()
	if err != nil {
		t.Fatalf("encoding the rendered %s: %v", obj.GetKind(), err)
	}
	var out unstructured.Unstructured
	if err := utiljson.Unmarshal(wire, &out.Object); err != nil {
		t.Fatalf("decoding the rendered %s: %v", obj.GetKind(), err)
	}
	return &out
}

// sourceFixture is the source cluster's rendered workload in wire form.
func sourceFixture(t *testing.T) (kafka, pool *unstructured.Unstructured) {
	t.Helper()
	objs := sourceObjects(netip.MustParseAddr("172.18.0.2"))
	if len(objs) != 2 {
		t.Fatalf("sourceObjects rendered %d objects, want 2 (Kafka, KafkaNodePool)", len(objs))
	}
	return wireForm(t, objs[0]), wireForm(t, objs[1])
}

// targetFixture is one target cluster's Kafka workload in wire form.
func targetFixture(t *testing.T) (kafka, pool *unstructured.Unstructured) {
	t.Helper()
	objs := targetObjects()
	if len(objs) != 2 {
		t.Fatalf("targetObjects rendered %d objects, want 2 (Kafka, KafkaNodePool)", len(objs))
	}
	return wireForm(t, objs[0]), wireForm(t, objs[1])
}

// listener is one rendered Kafka listener in wire form.
type listener map[string]any

// renderedListeners reads a Kafka CR's listeners in wire form.
func renderedListeners(t *testing.T, kafka *unstructured.Unstructured) []listener {
	t.Helper()
	raw, _, err := unstructured.NestedSlice(kafka.Object, "spec", "kafka", "listeners")
	if err != nil {
		t.Fatalf("reading the %s Kafka CR's listeners: %v", kafka.GetName(), err)
	}
	if len(raw) == 0 {
		t.Fatalf("the %s Kafka CR carries no listeners", kafka.GetName())
	}
	out := make([]listener, 0, len(raw))
	for _, l := range raw {
		m, ok := l.(map[string]any)
		if !ok {
			t.Fatalf("the %s Kafka CR carries a listener of %T, want an object", kafka.GetName(), l)
		}
		out = append(out, m)
	}
	return out
}

// TestSourceKafkaPinsTheCrossClusterListener pins the source's shape:
// the pinned Kafka version, the internal PLAINTEXT listener every
// on-cluster client dials, and the nodeport-type PLAINTEXT listener
// whose single broker advertises the cluster-1 control-plane node's
// address with pinned NodePorts — the address every target's
// MirrorMaker 2 dials, so broker advertisement never depends on the
// operator's own node-address selection (§10). The single-broker
// config pins every replication factor to one and topic
// auto-creation off, and no entity-operator stanza is rendered.
func TestSourceKafkaPinsTheCrossClusterListener(t *testing.T) {
	kafka, _ := sourceFixture(t)
	if kafka.GetKind() != "Kafka" || kafka.GetName() != SourceName || kafka.GetNamespace() != olm.OperatorNamespace {
		t.Fatalf("the source Kafka is %s %s/%s, want Kafka %s/%s", kafka.GetKind(), kafka.GetNamespace(), kafka.GetName(), olm.OperatorNamespace, SourceName)
	}
	if version, _, _ := unstructured.NestedString(kafka.Object, "spec", "kafka", "version"); version != strimizipins.KafkaVersion {
		t.Errorf("the source Kafka's version = %q, want the pins package's %q (the brokers' image comes from the CSV's pinned version map)", version, strimizipins.KafkaVersion)
	}

	listeners := renderedListeners(t, kafka)
	if len(listeners) != 2 {
		t.Fatalf("the source Kafka carries %d listeners, want 2 (internal + nodeport)", len(listeners))
	}
	byName := map[string]listener{}
	for _, l := range listeners {
		byName[l["name"].(string)] = l
	}
	internal, cross := byName["plain"], byName["cross"]
	if internal == nil || cross == nil {
		t.Fatalf("the source Kafka's listeners are %v, want plain + cross", listeners)
	}
	if internal["type"] != "internal" || internal["port"] != int64(internalListenerPort) || internal["tls"] != false {
		t.Errorf("the internal listener = %v, want internal/%d PLAINTEXT", internal, internalListenerPort)
	}
	if cross["type"] != "nodeport" || cross["port"] != int64(crossListenerPort) || cross["tls"] != false {
		t.Errorf("the cross-cluster listener = %v, want nodeport/%d PLAINTEXT (the shared kind network is the transport; the Route API is absent by design)", cross, crossListenerPort)
	}
	brokers, _, _ := unstructured.NestedSlice(cross, "configuration", "brokers")
	if len(brokers) != 1 {
		t.Fatalf("the cross-cluster listener configures %d brokers, want exactly the one broker the pool runs", len(brokers))
	}
	broker, ok := brokers[0].(map[string]any)
	if !ok {
		t.Fatalf("the broker configuration is %T, want an object", brokers[0])
	}
	want := map[string]any{
		"broker":         int64(0),
		"advertisedHost": "172.18.0.2",
		"advertisedPort": int64(brokerNodePort),
		"nodePort":       int64(brokerNodePort),
	}
	for key, value := range want {
		if broker[key] != value {
			t.Errorf("the broker's %s = %v, want %v — the broker must advertise the node address and the pinned per-broker NodePort", key, broker[key], value)
		}
	}
	if port, _, _ := unstructured.NestedInt64(cross, "configuration", "bootstrap", "nodePort"); port != bootstrapNodePort {
		t.Errorf("the bootstrap NodePort = %d, want the pinned %d", port, bootstrapNodePort)
	}

	config, _, _ := unstructured.NestedMap(kafka.Object, "spec", "kafka", "config")
	for _, key := range []string{
		"offsets.topic.replication.factor",
		"transaction.state.log.replication.factor",
		"transaction.state.log.min.isr",
		"default.replication.factor",
		"min.insync.replicas",
	} {
		if config[key] != int64(1) {
			t.Errorf("the source's %s = %v, want 1 (a single-broker cluster cannot satisfy Kafka's defaults)", key, config[key])
		}
	}
	autoCreate, found, _ := unstructured.NestedBool(kafka.Object, "spec", "kafka", "config", "auto.create.topics.enable")
	if !found || autoCreate {
		t.Error("the source's auto.create.topics.enable is not pinned false — an auto-created topic carries the broker's cleanup.policy=delete, which Kafka Connect refuses to boot its internal topics against")
	}
	if bound, _, _ := unstructured.NestedInt64(kafka.Object, "spec", "kafka", "config", "max.decompressed.message.bytes"); bound != int64(maxDecompressedMessageBytes) {
		t.Errorf("the source's max.decompressed.message.bytes = %d, want the bounded %d — the limit's Kafka default is effectively unlimited (~2 GiB), which leaves the broker exposed to CVE-2026-114349's unbounded decompression even on 4.3.2", bound, maxDecompressedMessageBytes)
	}
	if _, found, _ := unstructured.NestedMap(kafka.Object, "spec", "entityOperator"); found {
		t.Error("the source Kafka carries an entityOperator stanza — the example deploys no entity operator (§10)")
	}
}

// TestNodePoolsRunKindScaleKRaftNodes pins the node pools' shape: KRaft
// combined mode (one node holding both roles), ephemeral storage, one
// replica, and the kind-scale requests and JVM heap — the pod-shaping
// the 1.x API moved onto the pool. The strimzi.io/cluster label binds
// each pool to its Kafka cluster.
func TestNodePoolsRunKindScaleKRaftNodes(t *testing.T) {
	for _, tc := range []struct {
		cluster string
		pool    *unstructured.Unstructured
	}{
		{cluster: SourceName, pool: func() *unstructured.Unstructured { _, p := sourceFixture(t); return p }()},
		{cluster: TargetName, pool: func() *unstructured.Unstructured { _, p := targetFixture(t); return p }()},
	} {
		if tc.pool.GetKind() != "KafkaNodePool" || tc.pool.GetName() != nodePoolName || tc.pool.GetNamespace() != olm.OperatorNamespace {
			t.Errorf("the %s pool is %s %s/%s, want KafkaNodePool %s/%s", tc.cluster, tc.pool.GetKind(), tc.pool.GetNamespace(), tc.pool.GetName(), olm.OperatorNamespace, nodePoolName)
		}
		if label := tc.pool.GetLabels()[clusterLabel]; label != tc.cluster {
			t.Errorf("the %s pool's %s label = %q, want %q (the label binds the pool to its Kafka cluster)", tc.cluster, clusterLabel, label, tc.cluster)
		}
		if replicas, _, _ := unstructured.NestedInt64(tc.pool.Object, "spec", "replicas"); replicas != 1 {
			t.Errorf("the %s pool runs %d replicas, want 1 (kind scale)", tc.cluster, replicas)
		}
		roles, _, _ := unstructured.NestedStringSlice(tc.pool.Object, "spec", "roles")
		if strings.Join(roles, ",") != "controller,broker" {
			t.Errorf("the %s pool's roles = %v, want [controller broker] (KRaft combined mode, the smallest cluster the operator reconciles)", tc.cluster, roles)
		}
		if storage, _, _ := unstructured.NestedString(tc.pool.Object, "spec", "storage", "type"); storage != "ephemeral" {
			t.Errorf("the %s pool's storage type = %q, want ephemeral (the demo is disposable)", tc.cluster, storage)
		}
		requests, _, _ := unstructured.NestedMap(tc.pool.Object, "spec", "resources", "requests")
		if requests["cpu"] != "250m" || requests["memory"] != "1Gi" {
			t.Errorf("the %s pool's requests = %v, want the kind-scale 250m/1Gi", tc.cluster, requests)
		}
		heap, _, _ := unstructured.NestedString(tc.pool.Object, "spec", "jvmOptions", "-Xmx")
		if heap != "512m" {
			t.Errorf("the %s pool's -Xmx = %q, want the kind-scale 512m", tc.cluster, heap)
		}
	}
}

// TestTargetKafkaIsInternalOnly pins the target's shape: the source's
// Kafka with exactly one listener, internal and PLAINTEXT — nothing
// outside its own cluster dials it, so nothing of it is published —
// and the shared single-broker config, whose disabled topic
// auto-creation is what keeps a wiped target recoverable for
// MirrorMaker 2's internal topics.
func TestTargetKafkaIsInternalOnly(t *testing.T) {
	kafka, _ := targetFixture(t)
	if kafka.GetName() != TargetName {
		t.Fatalf("the target Kafka is named %q, want %q", kafka.GetName(), TargetName)
	}
	listeners := renderedListeners(t, kafka)
	if len(listeners) != 1 {
		t.Fatalf("the target Kafka carries %d listeners, want exactly 1 (internal only)", len(listeners))
	}
	if listeners[0]["type"] != "internal" || listeners[0]["tls"] != false {
		t.Errorf("the target's only listener = %v, want an internal PLAINTEXT listener", listeners[0])
	}
	autoCreate, found, _ := unstructured.NestedBool(kafka.Object, "spec", "kafka", "config", "auto.create.topics.enable")
	if !found || autoCreate {
		t.Error("the target's auto.create.topics.enable is not pinned false — an auto-created topic carries the broker's cleanup.policy=delete, which Kafka Connect refuses to boot its internal topics against")
	}
	if bound, _, _ := unstructured.NestedInt64(kafka.Object, "spec", "kafka", "config", "max.decompressed.message.bytes"); bound != int64(maxDecompressedMessageBytes) {
		t.Errorf("the target's max.decompressed.message.bytes = %d, want the bounded %d (the shared single-broker config)", bound, maxDecompressedMessageBytes)
	}
	if _, found, _ := unstructured.NestedMap(kafka.Object, "spec", "entityOperator"); found {
		t.Error("the target Kafka carries an entityOperator stanza — the example deploys no entity operator (§10)")
	}
}

// TestMirrorMaker2ReplicatesFromTheSource pins MirrorMaker 2's shape:
// single replica, the pinned Kafka Connect version, its internal
// topics on its own target cluster at single replication (one broker),
// and its source connector reading the source's cross-cluster
// bootstrap endpoint with the short topic refresh the readiness proof
// needs (the run-unique topic is created after the workload is Ready)
// and the offset-syncs topic pinned to its own target — never shared
// on the source at N>2.
func TestMirrorMaker2ReplicatesFromTheSource(t *testing.T) {
	const endpoint = "172.18.0.2:32100"
	mirror := wireForm(t, mirrorMaker2(endpoint))
	if mirror.GetKind() != "KafkaMirrorMaker2" || mirror.GetName() != MirrorName || mirror.GetNamespace() != olm.OperatorNamespace {
		t.Fatalf("MirrorMaker 2 is %s %s/%s, want KafkaMirrorMaker2 %s/%s", mirror.GetKind(), mirror.GetNamespace(), mirror.GetName(), olm.OperatorNamespace, MirrorName)
	}
	if replicas, _, _ := unstructured.NestedInt64(mirror.Object, "spec", "replicas"); replicas != 1 {
		t.Errorf("MirrorMaker 2 runs %d replicas, want 1 (kind scale)", replicas)
	}
	if version, _, _ := unstructured.NestedString(mirror.Object, "spec", "version"); version != strimizipins.KafkaVersion {
		t.Errorf("MirrorMaker 2's version = %q, want the pins package's %q (the image comes from the CSV's pinned MM2 version map)", version, strimizipins.KafkaVersion)
	}
	if bootstrap, _, _ := unstructured.NestedString(mirror.Object, "spec", "target", "bootstrapServers"); bootstrap != TargetBootstrapService() {
		t.Errorf("MirrorMaker 2's target bootstrap = %q, want its own cluster's %q", bootstrap, TargetBootstrapService())
	}
	for key := range map[string]struct{}{
		"config.storage.replication.factor": {},
		"offset.storage.replication.factor": {},
		"status.storage.replication.factor": {},
	} {
		if factor, _, _ := unstructured.NestedInt64(mirror.Object, "spec", "target", "config", key); factor != 1 {
			t.Errorf("MirrorMaker 2's %s = %d, want 1 (the internal topics live on the single-broker target)", key, factor)
		}
	}
	mirrors, _, _ := unstructured.NestedSlice(mirror.Object, "spec", "mirrors")
	if len(mirrors) != 1 {
		t.Fatalf("MirrorMaker 2 carries %d mirrors entries, want exactly 1 (its own cluster's replication from the source)", len(mirrors))
	}
	if source, _, _ := unstructured.NestedString(mirrors[0].(map[string]any), "source", "bootstrapServers"); source != endpoint {
		t.Errorf("MirrorMaker 2's source bootstrap = %q, want the passed %q (the source's cross-cluster NodePort)", source, endpoint)
	}
	for key, want := range map[string]int64{
		"replication.factor":                    1,
		"offset-syncs.topic.replication.factor": 1,
		"refresh.topics.interval.seconds":       10,
	} {
		if value, _, _ := unstructured.NestedInt64(mirrors[0].(map[string]any), "sourceConnector", "config", key); value != want {
			t.Errorf("MirrorMaker 2's sourceConnector %s = %d, want %d", key, value, want)
		}
	}
	if location, _, _ := unstructured.NestedString(mirrors[0].(map[string]any), "sourceConnector", "config", "offset-syncs.topic.location"); location != "target" {
		t.Errorf("MirrorMaker 2's sourceConnector offset-syncs.topic.location = %q, want \"target\" — each target's connector keeps its offset-syncs topic on its own target, never one shared mapping topic on the source (N>2)", location)
	}
	if tasks, _, _ := unstructured.NestedInt64(mirrors[0].(map[string]any), "sourceConnector", "tasksMax"); tasks != 1 {
		t.Errorf("MirrorMaker 2's sourceConnector tasksMax = %d, want 1", tasks)
	}
}

// TestNoExternalExposureAnywhere pins the exposure invariants across
// every object the workload layer renders, for every cluster role: no
// listener of type route, ingress, or loadbalancer (the Route API is
// absent by design on this substrate; a nodeport on the shared kind
// network is the only cross-cluster transport), and no object of a
// kind that exposes externally (Route, Ingress).
func TestNoExternalExposureAnywhere(t *testing.T) {
	source := sourceObjects(netip.MustParseAddr("172.18.0.2"))
	target := targetObjects()
	everything := append(append(source, target...), mirrorMaker2("172.18.0.2:32100"))
	for _, obj := range everything {
		switch obj.GetKind() {
		case "Kafka", "KafkaNodePool", "KafkaMirrorMaker2":
		default:
			t.Errorf("the workload layer renders a %s (%s) — only Kafka, KafkaNodePool, and KafkaMirrorMaker2 belong to it, and no Route or Ingress object may appear anywhere", obj.GetKind(), obj.GetName())
		}
		if obj.GetKind() != "Kafka" {
			continue
		}
		for _, l := range renderedListeners(t, wireForm(t, obj)) {
			switch l["type"] {
			case "internal", "nodeport":
			default:
				t.Errorf("the %s Kafka carries a %q listener — only internal and nodeport listeners are in scope (no Route API, no loadbalancer)", obj.GetName(), l["type"])
			}
		}
	}
}

// TestRefusedSpecPathsCarryThePolicies is the gate's single
// path-policy table, in memory: every field the table refuses is
// refused on an object, with the reason its group carries — an image
// override names the CSV's pinned images as the only ones the
// workloads run, an optional operand names the example as deploying
// none, a pod template names the volumes the operator copies into the
// generated pods, and the entity-operator entry carries §10's policy
// note: the pinned CSV pins STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE at a
// literal digest today, but that env is not a contract — a future
// bundle could drop it, and the topic operator would then run
// Strimzi's floating quay.io/strimzi/operator:latest fallback. The
// adoption gate is the table's one production face, so the paths and
// reasons are proven here once through the same checker it reads
// with; the gate's HTTP framing is proven by the cases in
// gate_test.go.
//
// The same test pins the render invariant directly: the CRs this
// example renders are its own static content and the forbidden
// fields cannot come from CLI input, so a refused path on a render
// can only be a renderer change — one that must first clear the
// policy the table records. No production self-check runs at deploy
// time; this assertion is the armor that keeps a future renderer
// change honest.
func TestRefusedSpecPathsCarryThePolicies(t *testing.T) {
	// The rendered objects carry no refused field: the renders are
	// this package's own content, so this is where the invariant
	// lives, not in the deploy path.
	for _, objs := range [][]*unstructured.Unstructured{
		sourceObjects(netip.MustParseAddr("172.18.0.2")),
		targetObjects(),
		{mirrorMaker2("172.18.0.2:32100")},
	} {
		for _, obj := range objs {
			gated, ok := refusedSpecKinds[obj.GetKind()]
			if !ok {
				continue
			}
			path, _, found, err := findRefusedPath(obj, gated.policies)
			if err != nil {
				t.Fatalf("reading the rendered %s %s: %v", obj.GetKind(), obj.GetName(), err)
			}
			if found {
				t.Errorf("the rendered %s %s carries %s — a renderer change must first clear the policy the refused-spec-field table records (§10)", obj.GetKind(), obj.GetName(), path)
			}
		}
	}

	kafka := func(name string, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": strimziAPIVersion,
			"kind":       "Kafka",
			"metadata":   map[string]any{"name": name, "namespace": olm.OperatorNamespace},
			"spec":       spec,
		}}
	}
	internal := map[string]any{"listeners": []any{map[string]any{"name": "plain", "port": 9092, "type": "internal", "tls": false}}}

	// The stanza's presence is the enabling — an empty map is refused
	// like a filled one — and the live refusal, the table's one
	// production face, carries §10's enabling note beside the remedy.
	enabling := kafka("future", map[string]any{
		"kafka":          internal,
		"entityOperator": map[string]any{},
	})
	path, reason, found, err := findRefusedPath(enabling, refusedSpecKinds["Kafka"].policies)
	if err != nil || !found {
		t.Fatalf("a Kafka CR carrying an empty entityOperator stanza was accepted — the stanza's presence is the enabling (§10): found=%v err=%v", found, err)
	}
	refusal := retainedRefusal(enabling, path, reason)
	for _, want := range []string{"the live Kafka " + olm.OperatorNamespace + "/future carries spec.entityOperator", topicOperatorImageEnv, "literal digest today", "operator:latest", "PLAN §10", "remove it in place"} {
		if !strings.Contains(refusal, want) {
			t.Errorf("the entity-operator refusal does not name %q: %s", want, refusal)
		}
	}

	for _, tc := range []struct {
		name  string
		obj   *unstructured.Unstructured
		field string
		note  string
	}{
		{
			name:  "a Kafka image override",
			obj:   kafka("future-image", map[string]any{"kafka": map[string]any{"image": "quay.io/example/kafka:latest", "listeners": internal}}),
			field: "spec.kafka.image",
			note:  "the committed CSV pins",
		},
		{
			name:  "a Kafka rack init image override",
			obj:   kafka("future-init", map[string]any{"kafka": map[string]any{"brokerRackInitImage": "quay.io/example/init:latest", "listeners": internal}}),
			field: "spec.kafka.brokerRackInitImage",
			note:  "the committed CSV pins",
		},
		{
			name:  "a Cruise Control operand",
			obj:   kafka("future-cc", map[string]any{"kafka": internal, "cruiseControl": map[string]any{}}),
			field: "spec.cruiseControl",
			note:  "an optional operand this example deploys without",
		},
		{
			name:  "a Kafka Exporter operand",
			obj:   kafka("future-exporter", map[string]any{"kafka": internal, "kafkaExporter": map[string]any{}}),
			field: "spec.kafkaExporter",
			note:  "an optional operand this example deploys without",
		},
		{
			name: "a Kafka pod template",
			obj: kafka("future-pod-template", map[string]any{
				"kafka": map[string]any{
					"template":  map[string]any{"pod": map[string]any{}},
					"listeners": internal,
				},
			}),
			field: "spec.kafka.template.pod",
			note:  "a pod template this example never renders",
		},
		{
			name: "a MirrorMaker 2 image override",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": strimziAPIVersion,
				"kind":       "KafkaMirrorMaker2",
				"metadata":   map[string]any{"name": "future-mirror", "namespace": olm.OperatorNamespace},
				"spec":       map[string]any{"image": "quay.io/example/connect:latest"},
			}},
			field: "spec.image",
			note:  "the committed CSV pins",
		},
		{
			name: "a MirrorMaker 2 client rack init image override",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": strimziAPIVersion,
				"kind":       "KafkaMirrorMaker2",
				"metadata":   map[string]any{"name": "future-rack", "namespace": olm.OperatorNamespace},
				"spec":       map[string]any{"clientRackInitImage": "quay.io/example/init:latest"},
			}},
			field: "spec.clientRackInitImage",
			note:  "the committed CSV pins",
		},
		{
			name: "a MirrorMaker 2 pod template",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": strimziAPIVersion,
				"kind":       "KafkaMirrorMaker2",
				"metadata":   map[string]any{"name": "future-mirror-template", "namespace": olm.OperatorNamespace},
				"spec":       map[string]any{"template": map[string]any{"pod": map[string]any{}}},
			}},
			field: "spec.template.pod",
			note:  "a pod template this example never renders",
		},
		{
			name: "a node pool pod template",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": strimziAPIVersion,
				"kind":       "KafkaNodePool",
				"metadata":   map[string]any{"name": "future-pool-template", "namespace": olm.OperatorNamespace},
				"spec":       map[string]any{"template": map[string]any{"pod": map[string]any{}}},
			}},
			field: "spec.template.pod",
			note:  "a pod template this example never renders",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gated := refusedSpecKinds[tc.obj.GetKind()]
			path, reason, found, err := findRefusedPath(tc.obj, gated.policies)
			if err != nil {
				t.Fatalf("findRefusedPath: %v", err)
			}
			if !found {
				t.Fatalf("a %s carrying %s was accepted", tc.obj.GetKind(), tc.field)
			}
			if path != tc.field {
				t.Errorf("the refused path = %q, want %q", path, tc.field)
			}
			if !strings.Contains(reason, tc.note) {
				t.Errorf("the refusal reason %q does not carry %q", reason, tc.note)
			}
		})
	}
}
