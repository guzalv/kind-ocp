package stackrox

import (
	"context"
	"errors"
	"fmt"

	"github.com/stackrox/kind-ocp/internal/centralapi"
)

// The Central REST calls the proof makes beyond deployment: reading
// the Sensor cluster's registration, waiting for the compliance
// integration to report the cluster's profiles, and creating the one
// scan config whose Sensor-side ScanSetting carries the discovered
// node roles. The shapes are Central's public v1/v2 compliance API
// (the gRPC-gateway JSON encoding of the API protos); the connection
// itself is the one the example shares (internal/centralapi).

// clusterSummary is one cluster's registration as Central lists it —
// the identity fields only: the example already waited for the
// cluster's health, and the proof's contract is role discovery, not
// health.
type clusterSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// clusters lists the clusters Central knows about.
func clusters(ctx context.Context, a *centralapi.API) ([]clusterSummary, error) {
	var resp struct {
		Clusters []clusterSummary `json:"clusters"`
	}
	if err := a.Do(ctx, "GET", "/v1/clusters", nil, &resp); err != nil {
		return nil, err
	}
	return resp.Clusters, nil
}

// clusterID returns the Central-side ID of the cluster registered
// under name. The Sensor cluster's name is its kind-ocp cluster name
// (the example registers each Sensor under it).
func clusterID(ctx context.Context, a *centralapi.API, name string) (string, error) {
	known, err := clusters(ctx, a)
	if err != nil {
		return "", err
	}
	for _, c := range known {
		if c.Name == name {
			return c.ID, nil
		}
	}
	return "", fmt.Errorf("central lists no cluster named %q (known: %v)", name, known)
}

// clusterProfiles lists the compliance profiles Central knows for one
// cluster — the compliance integration's report of what the cluster's
// Compliance Operator carries. Until the integration has reported,
// Central answers this call with an empty body; that answer reads as
// "no profiles reported yet" (errProfilesNotReported) so the profiles
// wait polls on it inside its bound, never failing it as a JSON parse
// error that reads like a protocol failure. A parsed answer with zero
// profiles is a different state: Central answered with content, it
// just knows none.
func clusterProfiles(ctx context.Context, a *centralapi.API, clusterID string) ([]string, error) {
	var resp struct {
		Profiles []struct {
			Name string `json:"name"`
		} `json:"profiles"`
	}
	if err := a.Do(ctx, "GET", "/v2/compliance/profiles/cluster?cluster_id="+clusterID, nil, &resp); err != nil {
		if centralapi.IsEmptyAnswer(err) {
			return nil, errProfilesNotReported
		}
		return nil, err
	}
	names := make([]string, 0, len(resp.Profiles))
	for _, p := range resp.Profiles {
		names = append(names, p.Name)
	}
	return names, nil
}

// errProfilesNotReported is the profiles call's empty 200 answer:
// Central accepted the request, but the compliance integration has
// not reported the cluster's profiles yet. Only the profiles read may
// treat an empty answer this way — every other Central call still
// fails on one.
var errProfilesNotReported = errors.New("central answered the profiles call with an empty body — the compliance integration has not reported the cluster's profiles yet")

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
func createScanConfig(ctx context.Context, a *centralapi.API, req scanConfigRequest) (string, error) {
	var resp struct {
		ID string `json:"id"`
	}
	if err := a.Do(ctx, "POST", "/v2/compliance/scan/configurations", req, &resp); err != nil {
		return "", err
	}
	if resp.ID == "" {
		return "", fmt.Errorf("central created the scan configuration %q but answered with no ID", req.ScanName)
	}
	return resp.ID, nil
}
