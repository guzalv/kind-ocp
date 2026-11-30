package workload

import (
	"fmt"
	"net/netip"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/guzalv/kind-ocp/examples/strimzi/catalog"
	"github.com/guzalv/kind-ocp/examples/strimzi/olm"
	"github.com/guzalv/kind-ocp/examples/strimzi/strimizipins"
)

// The names of everything the workload layer owns. Fixed, not options:
// they are the workload's identity inside one cluster, and the names
// the summary prints.
const (
	// SourceName names the source Kafka cluster on cluster 1. The
	// cross-cluster listener and its pinned NodePorts belong to it.
	SourceName = "source"

	// TargetName names the target Kafka cluster on every cluster 2..N.
	// Internal listener only.
	TargetName = "target"

	// MirrorName names the MirrorMaker 2 on every cluster 2..N; its
	// Connect group and internal topics derive from it.
	MirrorName = "mirror"

	// nodePoolName names every Kafka cluster's single node pool.
	nodePoolName = "kafka"
)

// The source's pinned NodePorts. Fixed, not allocated: the rendering
// stays a pure function of the node address, the targets' MirrorMaker
// 2 dials the bootstrap port, and a re-run applies the same bytes.
// Both sit inside the default NodePort range (30000-32767); a
// collision with a dynamically allocated port fails the Service
// apply loudly instead of drifting.
const (
	bootstrapNodePort = 32100
	brokerNodePort    = 32101
)

// The listener ports: the internal listener every on-cluster client
// dials (the readiness proof's producer and consumers), and the
// source's cross-cluster listener the targets' MirrorMaker 2 dials
// through the shared kind network.
const (
	internalListenerPort = 9092
	crossListenerPort    = 9094
)

// clusterLabel binds a KafkaNodePool to the Kafka cluster it serves —
// Strimzi's own convention.
const clusterLabel = "strimzi.io/cluster"

// topicOperatorImageEnv is the env whose literal digest pin the CSV
// must carry before a Kafka CR this example renders may enable the
// entity operator: Strimzi's EntityTopicOperator falls back to the
// floating quay.io/strimzi/operator:latest when the operator
// deployment carries no pin there (PLAN §10).
const topicOperatorImageEnv = "STRIMZI_DEFAULT_TOPIC_OPERATOR_IMAGE"

// sourceObjects renders the source cluster's workload: the Kafka CR
// and its node pool. The node address is the one run-time input —
// everything else is fixed content.
func sourceObjects(addr netip.Addr) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		sourceKafka(listenerHost(addr)),
		nodePool(SourceName),
	}
}

// targetObjects renders one target cluster's Kafka workload: the
// target Kafka CR and its node pool.
func targetObjects() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		targetKafka(),
		nodePool(TargetName),
	}
}

// sourceKafka renders the source Kafka cluster: KRaft (the 1.x API
// carries no ZooKeeper at all), one internal PLAINTEXT listener and
// one nodeport-type PLAINTEXT listener whose single broker advertises
// the cluster-1 control-plane node's address on the shared kind
// network, with the NodePorts pinned — so broker advertisement never
// depends on the operator's own node-address selection (§10) and every
// target's MirrorMaker 2 dials the address the broker advertises. No
// entityOperator: the renderer refuses one unless the CSV pins the
// topic-operator image (refuseEntityOperator).
func sourceKafka(host string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": strimziAPIVersion,
		"kind":       "Kafka",
		"metadata":   map[string]any{"name": SourceName, "namespace": olm.OperatorNamespace},
		"spec": map[string]any{
			"kafka": map[string]any{
				"version": strimizipins.KafkaVersion,
				"listeners": []any{
					map[string]any{
						"name": "plain", "port": internalListenerPort, "type": "internal", "tls": false,
					},
					map[string]any{
						"name": "cross", "port": crossListenerPort, "type": "nodeport", "tls": false,
						"configuration": map[string]any{
							"bootstrap": map[string]any{"nodePort": bootstrapNodePort},
							"brokers": []any{map[string]any{
								"broker":         0,
								"advertisedHost": host,
								"advertisedPort": brokerNodePort,
								"nodePort":       brokerNodePort,
							}},
						},
					},
				},
				"config": singleBrokerConfig(),
			},
		},
	}}
}

// targetKafka renders the target Kafka cluster: the source's shape
// with the internal listener only — nothing outside its own cluster
// dials it (its MirrorMaker 2 produces to it through the bootstrap
// service, and the readiness proof's consumers read the same way).
func targetKafka() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": strimziAPIVersion,
		"kind":       "Kafka",
		"metadata":   map[string]any{"name": TargetName, "namespace": olm.OperatorNamespace},
		"spec": map[string]any{
			"kafka": map[string]any{
				"version": strimizipins.KafkaVersion,
				"listeners": []any{
					map[string]any{
						"name": "plain", "port": internalListenerPort, "type": "internal", "tls": false,
					},
				},
				"config": singleBrokerConfig(),
			},
		},
	}}
}

// nodePool renders one Kafka cluster's node pool: KRaft combined mode,
// a single node holding both the controller and the broker role — the
// smallest cluster the operator reconciles. Ephemeral storage keeps
// the demo disposable (kind-ocp delete removes the cluster and its
// data together); the kind-scale requests and JVM heap keep it inside
// a kind node's budget. The strimzi.io/cluster label binds the pool
// to its Kafka cluster.
func nodePool(cluster string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": strimziAPIVersion,
		"kind":       "KafkaNodePool",
		"metadata": map[string]any{
			"name":      nodePoolName,
			"namespace": olm.OperatorNamespace,
			"labels":    map[string]any{clusterLabel: cluster},
		},
		"spec": map[string]any{
			"replicas": 1,
			"roles":    []any{"controller", "broker"},
			"storage":  map[string]any{"type": "ephemeral"},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "250m", "memory": "1Gi"},
			},
			"jvmOptions": map[string]any{"-Xms": "512m", "-Xmx": "512m"},
		},
	}}
}

// mirrorMaker2 renders one target cluster's MirrorMaker 2: a
// single-replica Kafka-Connect-based replicator whose internal topics
// live on its own target cluster (single replication: one broker) and
// whose source is the source cluster's cross-cluster bootstrap
// endpoint. The version rides the operator's own pinned
// STRIMZI_KAFKA_MIRROR_MAKER_2_IMAGES map — the CSV maps the pins
// package's Kafka version to the same digest the brokers run — so the
// image is exactly the image the committed CSV pins. The source
// connector's topic refresh is short because the readiness proof's
// run-unique topic is created after the workload is Ready: the
// operator's default (600 s) would make the proof wait ten minutes
// for a topic the connector can discover in seconds.
func mirrorMaker2(sourceBootstrap string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": strimziAPIVersion,
		"kind":       "KafkaMirrorMaker2",
		"metadata":   map[string]any{"name": MirrorName, "namespace": olm.OperatorNamespace},
		"spec": map[string]any{
			"replicas": 1,
			"version":  strimizipins.KafkaVersion,
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "250m", "memory": "768Mi"},
			},
			"jvmOptions": map[string]any{"-Xms": "384m", "-Xmx": "384m"},
			"target": map[string]any{
				"alias":              "target",
				"bootstrapServers":   targetBootstrapService(),
				"groupId":            MirrorName + "-mirrormaker2",
				"configStorageTopic": MirrorName + "-mirrormaker2-configs",
				"offsetStorageTopic": MirrorName + "-mirrormaker2-offsets",
				"statusStorageTopic": MirrorName + "-mirrormaker2-status",
				"config": map[string]any{
					"config.storage.replication.factor": 1,
					"offset.storage.replication.factor": 1,
					"status.storage.replication.factor": 1,
				},
			},
			"mirrors": []any{map[string]any{
				"source": map[string]any{
					"alias":            "source",
					"bootstrapServers": sourceBootstrap,
				},
				"sourceConnector": map[string]any{
					"tasksMax": 1,
					"config": map[string]any{
						"replication.factor":                    1,
						"offset-syncs.topic.replication.factor": 1,
						"refresh.topics.interval.seconds":       10,
					},
				},
			}},
		},
	}}
}

// singleBrokerConfig is the broker config every cluster of this
// example runs: a single-broker cluster cannot satisfy Kafka's
// defaults (replication factor 3), so every replicated thing is
// pinned to one.
func singleBrokerConfig() map[string]any {
	return map[string]any{
		"offsets.topic.replication.factor":         1,
		"transaction.state.log.replication.factor": 1,
		"transaction.state.log.min.isr":            1,
		"default.replication.factor":               1,
		"min.insync.replicas":                      1,
	}
}

// targetBootstrapService is the target Kafka's internal bootstrap
// service — the cluster-DNS name Strimzi derives from the Kafka CR's
// name, on the internal listener's port.
func targetBootstrapService() string {
	return fmt.Sprintf("%s-kafka-bootstrap.%s.svc:%d", TargetName, olm.OperatorNamespace, internalListenerPort)
}

// refuseEntityOperator carries §10's pin policy into the renderer: a
// Kafka CR that enables the entity operator is refused unless the
// validated CSV pins the topic-operator image env, because Strimzi's
// EntityTopicOperator falls back to the floating
// quay.io/strimzi/operator:latest when the operator deployment
// carries no pin there. The Kafka CRs this example renders carry no
// entity-operator stanza at all — the refusal is the armor a future
// enabling must pass: land the env's literal digest pin in the CSV
// first, or the render fails before the cluster is touched.
func refuseEntityOperator(objs []*unstructured.Unstructured, csv catalog.Validated) error {
	for _, obj := range objs {
		if obj.GetKind() != "Kafka" {
			continue
		}
		stanza, found, err := unstructured.NestedMap(obj.Object, "spec", "entityOperator")
		if err != nil {
			return fmt.Errorf("reading the %s Kafka CR's entityOperator stanza: %w", obj.GetName(), err)
		}
		if !found || len(stanza) == 0 {
			continue
		}
		if _, pinned := csv.ImageEnvs[topicOperatorImageEnv]; !pinned {
			return fmt.Errorf("the %s Kafka CR enables the entity operator, but the committed CSV pins no %s — the topic operator would run Strimzi's floating quay.io/strimzi/operator:latest fallback; require that env's literal digest pin in the CSV before enabling it (PLAN §10)", obj.GetName(), topicOperatorImageEnv)
		}
	}
	return nil
}
