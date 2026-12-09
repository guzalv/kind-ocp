package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/guzalv/kind-ocp/internal/centralapi"
)

// centralAPI is the example's Central surface: the shared connection
// (internal/centralapi — the port-forward, the TLS policy, the admin
// authentication, the JSON request path) plus this recipe's own calls
// on top of it. The connection is shared with the consumer proof, so
// there is one credential-bearing implementation, not one per
// consumer.
type centralAPI struct {
	*centralapi.API
}

// newCentralAPI builds the example's client for one Central base URL.
func newCentralAPI(base, password string, caPEM []byte) (*centralAPI, error) {
	api, err := centralapi.New(base, password, caPEM)
	if err != nil {
		return nil, err
	}
	return &centralAPI{API: api}, nil
}

// pollInterval is the wait between Central API polls. A variable so the
// retry tests can drive it short.
var pollInterval = 5 * time.Second

// waitUntil sleeps for the poll interval or the remaining budget,
// whichever is shorter, so a near deadline fires on time.
func waitUntil(ctx context.Context, deadline time.Time) error {
	wait := pollInterval
	if remaining := time.Until(deadline); remaining < wait {
		wait = remaining
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

// waitForCentral polls Central's unauthenticated ping endpoint until it
// answers. A rolled-out Central deployment is not yet a serving Central;
// this is the gate between them.
func waitForCentral(ctx context.Context, a *centralAPI, timeout time.Duration, log *slog.Logger) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if lastErr = a.Ping(ctx); lastErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("central did not answer %s within %s (last error: %v)", a.Base()+"/v1/ping", timeout, lastErr)
		}
		log.Info("waiting for Central to answer", "last_error", lastErr.Error())
		if err := waitUntil(ctx, deadline); err != nil {
			return err
		}
	}
}

// generateCRS creates one cluster registration secret — the modern
// replacement for init bundles, deprecated by Central 5.0 — and returns
// its manifest, the value the secured-cluster chart expects under
// crs.file.
//
// The name is deterministic, so a re-run collides with the previous
// run's secret (Central refuses a name held by a non-revoked init
// bundle or CRS). The collision converges: the existing secret is
// revoked, a fresh one generated, and the following helm upgrade
// re-applies the fresh manifest to every Sensor cluster.
//
// A 401 is retried within a bounded window: an upgrade that changed
// the admin password rewrites central-htpasswd through a helm hook,
// and Central applies the new file on its own watcher's schedule.
func (a *centralAPI) generateCRS(ctx context.Context, name string, log *slog.Logger) (string, error) {
	deadline := time.Now().Add(credentialApplyTimeout)
	for {
		manifest, err := a.generateCRSConverging(ctx, name, log)
		if err == nil {
			return manifest, nil
		}
		if !centralapi.IsUnauthorized(err) || time.Now().After(deadline) {
			return "", err
		}
		log.Info("waiting for Central to apply the admin credentials", "last_error", err.Error())
		if err := waitUntil(ctx, deadline); err != nil {
			return "", err
		}
	}
}

// generateCRSConverging performs one attempt: generate, and when
// Central already holds a secret under the name, revoke it and generate
// a fresh one. A second conflict is returned, not looped: something
// outside this flow holds the name.
func (a *centralAPI) generateCRSConverging(ctx context.Context, name string, log *slog.Logger) (string, error) {
	manifest, err := a.generateCRSOnce(ctx, name)
	if err == nil {
		return manifest, nil
	}
	if !centralapi.IsConflict(err) {
		return "", err
	}
	log.Info("a cluster registration secret with this name already exists; revoking and regenerating it", "name", name)
	if err := a.revokeCRSNamed(ctx, name); err != nil {
		return "", fmt.Errorf("revoking the cluster registration secret of the previous run: %w", err)
	}
	return a.generateCRSOnce(ctx, name)
}

// credentialApplyTimeout bounds how long a 401 is treated as the
// credential-reload window rather than a wrong password. A variable so
// the retry test can drive it short.
var credentialApplyTimeout = 2 * time.Minute

func (a *centralAPI) generateCRSOnce(ctx context.Context, name string) (string, error) {
	var resp struct {
		CRS string `json:"crs"`
	}
	if err := a.Do(ctx, "POST", "/v1/cluster-init/crs", map[string]string{"name": name}, &resp); err != nil {
		return "", err
	}
	if resp.CRS == "" {
		return "", errors.New("central returned an empty cluster registration secret")
	}
	// The proto bytes field arrives base64-encoded in the JSON response.
	manifest, err := base64.StdEncoding.DecodeString(resp.CRS)
	if err != nil {
		return "", fmt.Errorf("decoding the cluster registration secret: %w", err)
	}
	if err := validateCRSManifest(string(manifest)); err != nil {
		return "", err
	}
	return string(manifest), nil
}

// validateCRSManifest checks that what Central returned is the secret
// manifest shape the chart consumes, so a malformed response fails here
// instead of inside helm's template rendering.
func validateCRSManifest(manifest string) error {
	var doc struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Data       struct {
			CRS string `yaml:"crs"`
		} `yaml:"data"`
	}
	if err := yaml.Unmarshal([]byte(manifest), &doc); err != nil {
		return fmt.Errorf("the cluster registration secret is not valid YAML: %w", err)
	}
	if doc.Kind != "Secret" || doc.Data.CRS == "" {
		return fmt.Errorf("the cluster registration secret is not a Secret carrying data.crs (kind %q)", doc.Kind)
	}
	return nil
}

// crsSummary is one cluster registration secret's metadata as Central
// lists it; the secret material itself is never listed.
type crsSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// listCRSs lists the cluster registration secrets Central holds
// (revoked ones are not listed).
func (a *centralAPI) listCRSs(ctx context.Context) ([]crsSummary, error) {
	var resp struct {
		Items []crsSummary `json:"items"`
	}
	if err := a.Do(ctx, "GET", "/v1/cluster-init/crs", nil, &resp); err != nil {
		return nil, err
	}
	return resp.Items, nil
}

// revokeCRSNamed revokes the one cluster registration secret Central
// holds under the name, freeing it for a fresh one. Central reports a
// failing revocation inside a 200 answer, so the reported errors and
// the coverage of the revoked id are both checked.
//
// The listing must hold exactly one entry under the name: Central's
// store rejects a second non-revoked bundle or CRS under a held name
// and the listing omits revoked entries. An ambiguous listing is
// refused rather than revoked on a guess.
func (a *centralAPI) revokeCRSNamed(ctx context.Context, name string) error {
	summaries, err := a.listCRSs(ctx)
	if err != nil {
		return err
	}
	var ids []string
	for _, s := range summaries {
		if s.Name == name {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) == 0 {
		return fmt.Errorf("central lists no cluster registration secret named %q, so the recipe cannot free the name — the conflicting object must be removed in Central, or the run needs a different prefix", name)
	}
	if len(ids) > 1 {
		return fmt.Errorf("central lists %d cluster registration secrets named %q (%s), so the recipe cannot pick which to revoke — remove the extras in Central or use a different prefix", len(ids), name, strings.Join(ids, ", "))
	}
	var resp struct {
		RevokedIDs []string `json:"revokedIds"`
		Errors     []struct {
			ID    string `json:"id"`
			Error string `json:"error"`
		} `json:"crsRevocationErrors"`
	}
	if err := a.Do(ctx, "PATCH", "/v1/cluster-init/crs/revoke", map[string][]string{"ids": ids}, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		refusals := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			refusals = append(refusals, fmt.Sprintf("%s: %s", e.ID, e.Error))
		}
		return fmt.Errorf("central refused the revocation (%s)", strings.Join(refusals, "; "))
	}
	if !slices.Contains(resp.RevokedIDs, ids[0]) {
		return fmt.Errorf("central's answer does not report %q as revoked", ids[0])
	}
	return nil
}

// clusterHealth is one cluster's registration state as Central reports
// it.
type clusterHealth struct {
	Name   string
	Status string // overall health status label: HEALTHY, DEGRADED, …
}

// clusters lists the clusters Central knows about and their overall
// health status.
func (a *centralAPI) clusters(ctx context.Context) ([]clusterHealth, error) {
	var resp struct {
		Clusters []struct {
			Name         string `json:"name"`
			HealthStatus struct {
				OverallHealthStatus string `json:"overallHealthStatus"`
			} `json:"healthStatus"`
		} `json:"clusters"`
	}
	if err := a.Do(ctx, "GET", "/v1/clusters", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]clusterHealth, 0, len(resp.Clusters))
	for _, c := range resp.Clusters {
		out = append(out, clusterHealth{Name: c.Name, Status: c.HealthStatus.OverallHealthStatus})
	}
	return out, nil
}

// waitForHealthyClusters polls Central until every named Sensor cluster
// is registered and reports HEALTHY — the example's proof that a pod on
// one cluster reached Central's NodePort on another and stays connected.
func waitForHealthyClusters(ctx context.Context, a *centralAPI, names []string, timeout time.Duration, log *slog.Logger) error {
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		clusters, err := a.clusters(ctx)
		if err == nil {
			missing, unhealthy := classify(clusters, names)
			if len(missing) == 0 && len(unhealthy) == 0 {
				for _, c := range clusters {
					log.Info("cluster healthy in Central", "cluster", c.Name, "status", c.Status)
				}
				return nil
			}
			if summary := fmt.Sprintf("missing: %v; unhealthy: %v", missing, unhealthy); summary != last {
				log.Info("waiting for Sensor clusters in Central", "summary", summary)
				last = summary
			}
		} else if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("central's cluster list failed within %s: %w", timeout, err)
			}
			missing, unhealthy := classify(clusters, names)
			return fmt.Errorf("not every Sensor cluster became healthy within %s (missing: %v; unhealthy: %v)",
				timeout, missing, unhealthy)
		}
		if err := waitUntil(ctx, deadline); err != nil {
			return err
		}
	}
}

// classify splits the expected names into those Central does not know
// yet and those it knows but does not report HEALTHY.
func classify(clusters []clusterHealth, names []string) (missing, unhealthy []string) {
	byName := make(map[string]string, len(clusters))
	for _, c := range clusters {
		byName[c.Name] = c.Status
	}
	for _, name := range names {
		status, ok := byName[name]
		switch {
		case !ok:
			missing = append(missing, name)
		case status != "HEALTHY":
			unhealthy = append(unhealthy, fmt.Sprintf("%s (%s)", name, status))
		}
	}
	return missing, unhealthy
}
