package workload

import (
	"fmt"
	"net/netip"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/examples/strimzi/olm"
	"github.com/stackrox/kind-ocp/examples/strimzi/strimizipins"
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

	// MirrorSourceAlias is the alias the MirrorMaker 2 renders for the
	// source cluster. MM2's default replication policy names every
	// replicated topic on a target "<source alias>.<topic>", so the
	// readiness proof reads its run-unique topic on every target
	// cluster under this alias.
	MirrorSourceAlias = "source"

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
// entityOperator: the example deploys none, and the rendering tests
// pin the stanza's absence (§10).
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
// for a topic the connector can discover in seconds. The offset-syncs
// topic is pinned to the target: Kafka's default writes it on the
// source cluster named for the target alias, so at N>2 every target's
// connector would share one mapping topic on cluster 1 even though
// their target offsets are independent; on its own target each
// connector keeps its own.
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
				"bootstrapServers":   TargetBootstrapService(),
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
					"alias":            MirrorSourceAlias,
					"bootstrapServers": sourceBootstrap,
				},
				"sourceConnector": map[string]any{
					"tasksMax": 1,
					"config": map[string]any{
						"replication.factor":                    1,
						"offset-syncs.topic.replication.factor": 1,
						"offset-syncs.topic.location":           "target",
						"refresh.topics.interval.seconds":       10,
					},
				},
			}},
		},
	}}
}

// maxDecompressedMessageBytes bounds the decompressed record size a
// broker will allocate memory for. Kafka 4.3.2 validates a record's
// declared decompressed body size against this limit before allocating
// (CVE-2026-114349), but the limit's default is effectively unlimited
// — about 2 GiB, retained for backward compatibility — so Apache's
// guidance is to set it: upgrading alone does not protect a broker.
// 10 MiB is far above anything this demo's single-line synthetic
// messages produce and far below the broker's 512 MiB heap. The
// bound is defense in depth beside the documented PLAINTEXT trust
// boundary (the example README): the listeners accept unauthenticated
// traffic from the shared kind network by design, and this keeps a
// producer there from OOM-killing the broker with one compressed
// batch.
const maxDecompressedMessageBytes = 10 * 1024 * 1024

// singleBrokerConfig is the broker config every cluster of this
// example runs: a single-broker cluster cannot satisfy Kafka's
// defaults (replication factor 3), so every replicated thing is
// pinned to one. Topic auto-creation is off because the broker's
// auto-created default — cleanup.policy=delete — is exactly the
// shape Kafka Connect refuses to boot against: an ephemeral-storage
// broker restart wipes the MM2 internal topics, and a running
// worker's client would auto-recreate them with the broker default
// before Connect's own TopicAdmin can create them compact, bricking
// every later boot (observed live). With auto-creation off the
// topics are simply missing after a wipe, and the worker's next boot
// creates them correctly.
func singleBrokerConfig() map[string]any {
	return map[string]any{
		"offsets.topic.replication.factor":         1,
		"transaction.state.log.replication.factor": 1,
		"transaction.state.log.min.isr":            1,
		"default.replication.factor":               1,
		"min.insync.replicas":                      1,
		"auto.create.topics.enable":                false,
		"max.decompressed.message.bytes":           maxDecompressedMessageBytes,
	}
}

// SourceBootstrapService is the source Kafka's internal bootstrap
// service — the cluster-DNS name Strimzi derives from the Kafka CR's
// name, on the internal listener's port. The readiness proof produces
// through it, the same listener every on-cluster client dials.
func SourceBootstrapService() string {
	return fmt.Sprintf("%s-kafka-bootstrap.%s.svc:%d", SourceName, olm.OperatorNamespace, internalListenerPort)
}

// TargetBootstrapService is the target Kafka's internal bootstrap
// service — the cluster-DNS name Strimzi derives from the Kafka CR's
// name, on the internal listener's port. Exported for the readiness
// proof, whose consumers read from the same address the MirrorMaker 2
// produces to.
func TargetBootstrapService() string {
	return fmt.Sprintf("%s-kafka-bootstrap.%s.svc:%d", TargetName, olm.OperatorNamespace, internalListenerPort)
}
