// Package stackrox is the Machine Config Operator roadmap item's
// consumer proof: StackRox Sensor's compliance node-role discovery
// (ROX-34167), run against the real MachineConfigPools the
// machine-config layer serves, on the deployment shape the example
// under examples/stackrox builds. It is a deployment proof, not a
// verify check: it is never reachable from the create path, and its
// one consumer is the tagged integration test.
//
// The proof assumes the example has already run to success — Central
// deployed and serving, the Sensor cluster registered and HEALTHY —
// and proves the consumer contract on top of that substrate: the
// Sensor pod runs the proof's pinned master-build image with the
// discovery gate on; the Compliance Operator is installed through the
// compliance proof package (never the example), its integration with
// Central active; a scan configuration created through Central's live
// API makes the Sensor write a stackrox-labeled ScanSetting in the
// operator's namespace, whose roles are exactly the roles the
// cluster's pools select; and a probe-owned custom pool driven
// through add, role-key change, and remove on the dual-labeled worker
// node moves those roles with it. The expected role set is always
// computed from the live pools (see expectedNodeRoles), so the
// assertion binds the third-party consumer to the real operator's
// real state, never to a hand-written expectation.
package stackrox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/stackrox/kind-ocp/internal/centralapi"
	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/internal/verify/compliance"
)

// clientsetFor loads the Central cluster's kubeconfig once and builds
// the clientset and REST config the proof's Central-side reads share,
// so every request resolves exactly the cluster that load resolved —
// through kind-ocp's own loader, with its privacy check.
func clientsetFor(kubeconfigPath string) (kubernetes.Interface, *rest.Config, error) {
	cfg, err := kube.RESTConfig(kubeconfigPath)
	if err != nil {
		return nil, nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	return cs, cfg, nil
}

// Wait budgets for the proof's own gates, beyond the budgets the
// pieces it composes carry their own.
const (
	// integrationActiveTimeout bounds the wait for the compliance
	// integration to report the Sensor cluster's profiles to Central:
	// the scan configuration's creation validates them, so the
	// integration must be active first.
	integrationActiveTimeout = 10 * time.Minute

	// baselineScanSettingTimeout bounds the wait for the Sensor to
	// apply the scan configuration and write its ScanSetting at the
	// cluster's standing role set.
	baselineScanSettingTimeout = 5 * time.Minute
)

// scanProfile is the profile the proof's scan configuration selects:
// a node profile (role discovery is about node scans), unique against
// the compliance proof's own ocp4-cis scan-setting binding on the
// same cluster — Central refuses a scan configuration whose profiles
// another scan configuration or a non-ACS-managed binding already
// references there.
const scanProfile = "ocp4-cis-node"

// Options configures one proof run.
type Options struct {
	// CentralKubeconfig is the cluster-admin kubeconfig of the
	// cluster the example deployed Central on. Required.
	CentralKubeconfig string

	// SensorKubeconfig is the cluster-admin kubeconfig of the Sensor
	// cluster. Required.
	SensorKubeconfig string

	// SensorClusterName is the Sensor cluster's registration name —
	// its kind-ocp cluster name, the name the example registered it
	// under in Central. Required.
	SensorClusterName string

	// StateRoot and Prefix locate the example's work directory, from
	// which the proof reads the admin password the example generated
	// (verified private before it is read). Both required.
	StateRoot string
	Prefix    string

	// Log receives the proof's progress lines. Nil means slog.Default.
	Log *slog.Logger
}

// Prove proves the consumer contract on a deployment the example has
// already brought up (the steps are the package doc's, above). It
// mutates the Sensor cluster — the operator install, the scan
// configuration, the probe pool, the worker node's probe-owned labels
// — and cleans up the probe pool and labels on every path; the
// operator, its objects, and the scan configuration stay. The caller
// owns the clusters' lifecycle around it.
func Prove(ctx context.Context, opts Options) error {
	if opts.CentralKubeconfig == "" || opts.SensorKubeconfig == "" || opts.SensorClusterName == "" ||
		opts.StateRoot == "" || opts.Prefix == "" {
		return errors.New("the stackrox proof requires CentralKubeconfig, SensorKubeconfig, SensorClusterName, StateRoot, and Prefix")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	password, err := LoadAdminPassword(opts.StateRoot, opts.Prefix)
	if err != nil {
		return err
	}

	sensor, err := kube.NewClient(opts.SensorKubeconfig)
	if err != nil {
		return fmt.Errorf("building the Sensor cluster's clients: %w", err)
	}

	// The Sensor pod runs the pinned master-build image with the
	// discovery gate on — the two preconditions everything below
	// depends on, read from the pod the chart's Deployment owns.
	if err := checkSensorPod(ctx, sensor); err != nil {
		return err
	}
	log.Info("the Sensor pod runs the pinned image with the discovery gate on")

	// The Compliance Operator, installed through the compliance proof
	// (never the example): operator Running, ProfileBundles valid, and
	// that proof's own scan to results — the compliance increment's
	// contract riding along, not an assertion of this one.
	log.Info("installing the Compliance Operator through the compliance proof")
	if err := compliance.Prove(ctx, compliance.Options{
		KubeconfigPath: opts.SensorKubeconfig,
		Log:            log,
	}); err != nil {
		return fmt.Errorf("the compliance proof on the Sensor cluster: %w", err)
	}

	// Central's live API, over the port-forward, verified against the
	// CA the chart's install hook wrote — the connection the example
	// itself uses (internal/centralapi), one credential-bearing
	// implementation shared by both consumers.
	centralCS, centralRestConfig, err := clientsetFor(opts.CentralKubeconfig)
	if err != nil {
		return err
	}
	caPEM, err := centralapi.CAPEM(ctx, centralCS)
	if err != nil {
		return err
	}
	pf, err := centralapi.StartPortForward(ctx, centralCS, centralRestConfig)
	if err != nil {
		return err
	}
	defer pf.Close()
	apiBase, apiCtx, err := pf.AwaitReady()
	if err != nil {
		return err
	}
	api, err := centralapi.New(apiBase, password, caPEM)
	if err != nil {
		return err
	}

	clusterID, err := clusterID(apiCtx, api, opts.SensorClusterName)
	if err != nil {
		return fmt.Errorf("reading the Sensor cluster's registration from Central: %w", err)
	}
	log.Info("the Sensor cluster is registered in Central", "cluster", opts.SensorClusterName, "id", clusterID)

	// The compliance integration active: Central knows the cluster's
	// profiles, which the scan configuration's creation validates.
	if err := waitProfilesReported(apiCtx, api, clusterID, opts.SensorClusterName, integrationActiveTimeout); err != nil {
		return err
	}
	log.Info("the compliance integration is active", "profile", scanProfile)

	// The scan configuration: created through Central's live API, no
	// explicit roles (the discovery is the contract under test), a
	// unique name, and a valid daily schedule — a configuration
	// without a valid schedule wedges the Sensor's connection instead
	// of failing loudly.
	scanName := probePoolPrefix + probeToken()
	scanID, err := createScanConfig(apiCtx, api, scanConfigRequest{
		ScanName: scanName,
		ScanConfig: scanConfigBody{
			Profiles:     []string{scanProfile},
			ScanSchedule: scanSchedule{IntervalType: "DAILY", Hour: 2, Minute: 0},
			Description:  "kind-ocp consumer proof: Sensor node-role discovery against the real MachineConfigPools",
		},
		Clusters: []string{clusterID},
	})
	if err != nil {
		return fmt.Errorf("creating the scan configuration through Central's API: %w", err)
	}
	log.Info("the scan configuration is created", "name", scanName, "id", scanID)

	// The worker node the lifecycle drives: the cluster's one node
	// carrying the worker role and neither the control-plane nor the
	// master role.
	workerNode, err := findWorkerNode(ctx, sensor)
	if err != nil {
		return err
	}
	log.Info("the worker node", "node", workerNode)

	// The baseline: the sensor-written ScanSetting reports exactly the
	// cluster's standing roles, which on this shape are master and
	// worker — the master pool counting the control-plane node and the
	// worker pool counting the worker node.
	lifecycle := newPoolLifecycle(sensor, workerNode, scanName)
	if err := kube.WaitForCondition(ctx, baselineScanSettingTimeout,
		fmt.Sprintf("the Sensor's %s ScanSetting to report the standing roles", scanName),
		fmt.Sprintf("the Sensor never applied the scan configuration %q — no sensor-written ScanSetting appeared", scanName),
		func(ctx context.Context) (bool, string) {
			expected, err := lifecycle.liveExpectedRoles(ctx)
			if err != nil {
				return false, err.Error()
			}
			if !rolesEqual(expected, []string{"master", "worker"}) {
				return false, fmt.Sprintf("the live pools' expected role set is %v, want [master worker] before any custom pool — the substrate is not in its standing shape", expected)
			}
			roles, err := lifecycle.readScanSetting(ctx)
			if err != nil {
				return false, err.Error()
			}
			if rolesEqual(roles, []string{"master", "worker"}) {
				return true, ""
			}
			return false, fmt.Sprintf("the ScanSetting reports %v, want [master worker]", roles)
		}); err != nil {
		return err
	}
	log.Info("the ScanSetting reports the standing roles", "roles", "master, worker")

	// The custom-pool lifecycle: add, role-key change, remove.
	return lifecycle.run(ctx, log)
}

// waitProfilesReported runs the proof's wait for the compliance
// integration to report the scan profile to Central — the state the
// scan configuration's creation validates against. Central answers
// the profiles call with an empty body until the integration has
// reported; the wait reads that answer (an error wrapping
// centralapi.ErrEmptyAnswer) as a not-yet observation and keeps
// polling inside the same bound, so a deadline that fires names the
// real condition. timeout is a parameter only so the hermetic
// regression can drive the same wait short; Prove always passes
// integrationActiveTimeout.
func waitProfilesReported(ctx context.Context, api *centralapi.API, clusterID, clusterName string, timeout time.Duration) error {
	return kube.WaitForCondition(ctx, timeout,
		fmt.Sprintf("central to know the %s profile for cluster %s", scanProfile, clusterName),
		fmt.Sprintf("the compliance integration never reported the %s profile to Central — the scan configuration cannot be created against it", scanProfile),
		func(ctx context.Context) (bool, string) {
			profiles, err := clusterProfiles(ctx, api, clusterID)
			if err != nil {
				if errors.Is(err, centralapi.ErrEmptyAnswer) {
					return false, "central answered the profiles call with an empty body — the compliance integration has not reported the cluster's profiles yet"
				}
				return false, err.Error()
			}
			for _, profile := range profiles {
				if profile == scanProfile {
					return true, ""
				}
			}
			return false, fmt.Sprintf("central knows %d profiles for the cluster, not %s", len(profiles), scanProfile)
		})
}

// checkSensorPod proves the proof's two preconditions, read from the
// pod the chart's sensor Deployment owns: spec and running status
// carry exactly the pinned master-build reference, and the
// environment carries the discovery gate on.
func checkSensorPod(ctx context.Context, client *kube.Client) error {
	deployment, err := client.Clientset.AppsV1().Deployments(centralapi.Namespace).Get(ctx, sensorDeployment, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading the sensor Deployment: %w", err)
	}
	pods, err := client.Clientset.CoreV1().Pods(centralapi.Namespace).List(ctx, metav1.ListOptions{LabelSelector: centralPodSensorLabel})
	if err != nil {
		return fmt.Errorf("listing the sensor pods: %w", err)
	}
	var owned []*corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.Kind != "ReplicaSet" {
			continue
		}
		rs, err := client.Clientset.AppsV1().ReplicaSets(centralapi.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("resolving the sensor pod's owner %s: %w", owner.Name, err)
		}
		rsOwner := metav1.GetControllerOf(rs)
		if rsOwner == nil || rsOwner.UID != deployment.UID {
			continue
		}
		owned = append(owned, pod)
	}
	if len(owned) != 1 {
		return fmt.Errorf("the sensor Deployment owns %d pods, want exactly 1", len(owned))
	}
	pod := owned[0]

	// The spec: the pinned reference, in the container the chart
	// names. A pod created before a repin keeps the previous
	// reference until the rollout replaces it.
	var specImage, specFlag string
	for _, container := range pod.Spec.Containers {
		if container.Name != sensorContainer {
			continue
		}
		specImage = container.Image
		for _, env := range container.Env {
			if env.Name == discoveryEnvVar {
				specFlag = env.Value
			}
		}
	}
	if specImage != MainImage {
		return fmt.Errorf("the sensor pod %s declares image %q, want exactly the pinned %q", pod.Name, specImage, MainImage)
	}
	if specFlag != "true" {
		return fmt.Errorf("the sensor pod %s carries %s=%q, want the discovery gate on (true)", pod.Name, discoveryEnvVar, specFlag)
	}

	// The running state: the container's own status, Running, at
	// exactly the pinned image ID — the form the substrate's
	// containerd reports the resolved reference in, so the pinned
	// reference in the spec is also the bytes that run.
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != sensorContainer {
			continue
		}
		if status.State.Running == nil {
			return fmt.Errorf("the sensor container on pod %s is not Running (restarts: %d)", pod.Name, status.RestartCount)
		}
		if status.ImageID != MainImage {
			return fmt.Errorf("the sensor container on pod %s runs image ID %q, want exactly the pinned %q — the running container is not the pinned bytes", pod.Name, status.ImageID, MainImage)
		}
		return nil
	}
	return fmt.Errorf("the sensor pod %s reports no container status for the %s container", pod.Name, sensorContainer)
}

// The chart-mandated names of the sensor workload the proof reads.
const (
	sensorDeployment      = "sensor"
	sensorContainer       = "sensor"
	centralPodSensorLabel = "app=sensor"
)

// findWorkerNode returns the cluster's worker node: worker role label,
// neither control-plane nor master — the node the node-labels layer
// labeled and the worker pool counts. Exactly one exists on the
// proof's --sensor-workers 1 shape.
func findWorkerNode(ctx context.Context, client *kube.Client) (string, error) {
	nodes, err := client.Clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing the nodes: %w", err)
	}
	var workers []string
	for i := range nodes.Items {
		node := &nodes.Items[i]
		_, worker := node.Labels[workerRoleLabel]
		_, controlPlane := node.Labels[controlPlaneRoleLabel]
		_, master := node.Labels[masterRoleLabel]
		switch {
		case worker && !controlPlane && !master:
			workers = append(workers, node.Name)
		case worker && (controlPlane || master):
			// The control-plane node may carry the worker label too
			// (the MCO's own mastersSchedulable handling); it is not
			// the worker node this proof drives.
		}
	}
	if len(workers) != 1 {
		return "", fmt.Errorf("the Sensor cluster carries %d worker nodes (%v), want exactly 1 — the proof runs on the example's --sensor-workers 1 shape", len(workers), workers)
	}
	return workers[0], nil
}

// The node role labels the worker-node discovery reads.
const (
	workerRoleLabel       = "node-role.kubernetes.io/worker"
	controlPlaneRoleLabel = "node-role.kubernetes.io/control-plane"
	masterRoleLabel       = "node-role.kubernetes.io/master"
)
