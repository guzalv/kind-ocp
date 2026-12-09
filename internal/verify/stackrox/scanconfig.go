package stackrox

import (
	"context"
	"fmt"
)

// The Central REST calls the proof makes beyond deployment: reading
// the Sensor cluster's registration, waiting for the compliance
// integration to report the cluster's profiles, and creating the one
// scan config whose Sensor-side ScanSetting carries the discovered
// node roles. The shapes are Central's public v1/v2 compliance API
// (the gRPC-gateway JSON encoding of the API protos).

// clusterSummary is one cluster's registration as Central lists it.
type clusterSummary struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"healthStatus"`
}

// clusters lists the clusters Central knows about. The healthStatus
// field is read but not judged here: the example already waited for
// HEALTHY, and the proof's contract is role discovery, not health.
func (a *centralAPI) clusters(ctx context.Context) ([]clusterSummary, error) {
	var resp struct {
		Clusters []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			HealthStatus struct {
				OverallHealthStatus string `json:"overallHealthStatus"`
			} `json:"healthStatus"`
		} `json:"clusters"`
	}
	if err := a.do(ctx, "GET", "/v1/clusters", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]clusterSummary, 0, len(resp.Clusters))
	for _, c := range resp.Clusters {
		out = append(out, clusterSummary{ID: c.ID, Name: c.Name, Status: c.HealthStatus.OverallHealthStatus})
	}
	return out, nil
}

// clusterID returns the Central-side ID of the cluster registered
// under name. The Sensor cluster's name is its kind-ocp cluster name
// (the example registers each Sensor under it).
func (a *centralAPI) clusterID(ctx context.Context, name string) (string, error) {
	clusters, err := a.clusters(ctx)
	if err != nil {
		return "", err
	}
	for _, c := range clusters {
		if c.Name == name {
			return c.ID, nil
		}
	}
	return "", fmt.Errorf("central lists no cluster named %q (known: %v)", name, clusters)
}

// clusterProfiles lists the compliance profiles Central knows for one
// cluster — the compliance integration's report of what the cluster's
// Compliance Operator carries. An empty list means the integration
// has not reported yet.
func (a *centralAPI) clusterProfiles(ctx context.Context, clusterID string) ([]string, error) {
	var resp struct {
		Profiles []struct {
			Name string `json:"name"`
		} `json:"profiles"`
	}
	if err := a.do(ctx, "GET", "/v2/compliance/profiles/cluster?cluster_id="+clusterID, nil, &resp); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(resp.Profiles))
	for _, p := range resp.Profiles {
		names = append(names, p.Name)
	}
	return names, nil
}

// scanConfigRequest is the create body of one compliance scan
// configuration: Central's v2 API shape. The proof sets no explicit
// node roles — the Sensor-side discovery is the contract under test —
// and always carries a valid schedule, because a scan configuration
// without one leaves the Sensor writing a ScanSetting whose suite
// never schedules and silently wedges the connection instead of
// failing loudly.
type scanConfigRequest struct {
	ScanName   string         `json:"scanName"`
	ScanConfig scanConfigBody `json:"scanConfig"`
	Clusters   []string       `json:"clusters"`
}

type scanConfigBody struct {
	OneTimeScan  bool         `json:"oneTimeScan"`
	Profiles     []string     `json:"profiles"`
	ScanSchedule scanSchedule `json:"scanSchedule"`
	Description  string       `json:"description"`
}

// scanSchedule is the daily schedule shape Central's API accepts; the
// cron it derives ("0 2 * * *") is valid, which is the requirement —
// Central validates the derived cron and refuses the create otherwise.
type scanSchedule struct {
	IntervalType string `json:"intervalType"`
	Hour         int    `json:"hour"`
	Minute       int    `json:"minute"`
}

// createScanConfig creates one scan configuration through Central's
// live API and returns the created configuration's ID. Central
// validates that the profiles exist for the target clusters and that
// no other scan configuration or external ScanSettingBinding on the
// cluster already references them, so a conflict is a loud failure,
// never a silent overlap.
func (a *centralAPI) createScanConfig(ctx context.Context, req scanConfigRequest) (string, error) {
	var resp struct {
		ID string `json:"id"`
	}
	if err := a.do(ctx, "POST", "/v2/compliance/scan/configurations", req, &resp); err != nil {
		return "", err
	}
	if resp.ID == "" {
		return "", fmt.Errorf("central created the scan configuration %q but answered with no ID", req.ScanName)
	}
	return resp.ID, nil
}
