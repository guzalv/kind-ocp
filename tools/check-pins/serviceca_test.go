package main

// The service-ca source check's fixtures and refusal paths: the
// canned sources serve the committed manifests' real bytes (the
// layer's own render test pins them against SourceDigests) at the
// pinned commit, under which the checker classifies current. The
// refusal paths pin what the checker must do when the upstream
// moves: a commit that no longer serves the pinned bytes. The
// origin-CI-era tag and branch halves retired with the re-pin
// (docs/PLAN.md §17); the deployed digest's authority is the
// deployed-image binding entry, its resolvability the existence
// gate.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/internal/layers/serviceca"
)

// serviceCACommittedSources reads the layer's committed source
// manifests — the pinned commit's real bytes — keyed by file name.
func serviceCACommittedSources(t *testing.T) map[string][]byte {
	t.Helper()
	dir := filepath.Join("..", "..", "internal", "layers", "serviceca", "manifests", "sources")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading the layer's committed sources: %v", err)
	}
	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("reading the committed source %s: %v", e.Name(), err)
		}
		out[e.Name()] = b
	}
	if len(out) != len(serviceca.SourceDigests) {
		t.Fatalf("the sources directory carries %d files, the pin table %d — the two have drifted apart", len(out), len(serviceca.SourceDigests))
	}
	return out
}

// serviceCACannedFiles serves every source the service-ca check
// consults, with every pin-side value read from the enforcing
// constants: the committed manifests' bytes at the pinned commit. A
// mutation function sees every served file's URL.
func serviceCACannedFiles(t *testing.T, mutate func(url string, resp fakeResponse) fakeResponse) map[string]fakeResponse {
	t.Helper()
	sources := serviceCACommittedSources(t)
	files := map[string]fakeResponse{}
	for name, body := range sources {
		files[serviceCAManifestURL(name)] = fakeResponse{status: 200, body: string(body)}
	}
	if mutate != nil {
		for u, resp := range files {
			files[u] = mutate(u, resp)
		}
	}
	return files
}

// TestCheckServiceCACurrent runs the checker against the canned
// sources and pins the current classification with its reason.
func TestCheckServiceCACurrent(t *testing.T) {
	tr := &fakeTransport{files: serviceCACannedFiles(t, nil)}
	c, _ := apiTestClient(tr)
	res, err := checkServiceCA(context.Background(), c)
	if err != nil {
		t.Fatalf("checkServiceCA: %v", err)
	}
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current (reason %q, details %+v)", res.state, res.reason, res.details)
	}
	for _, want := range []string{"hash to the pin table", "deployed-payload binding entry", "digest-existence gate"} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
}

// TestCheckServiceCADriftedOnAPinTableThatLiesAboutItsCommit pins the
// integrity half: the pinned commit serving bytes that do not hash to
// the pin table is the bump-without-refetch mistake, and the detail
// names it as such.
func TestCheckServiceCADriftedOnAPinTableThatLiesAboutItsCommit(t *testing.T) {
	tr := &fakeTransport{files: serviceCACannedFiles(t, func(url string, resp fakeResponse) fakeResponse {
		if url == serviceCAManifestURL("03_operator.cr.yaml") {
			resp.body = resp.body + "# a hand edit\n"
		}
		return resp
	})}
	c, _ := apiTestClient(tr)
	res, err := checkServiceCA(context.Background(), c)
	if err != nil {
		t.Fatalf("checkServiceCA: %v", err)
	}
	if res.state != stateDrifted {
		t.Fatalf("state = %v, want drifted (reason %q)", res.state, res.reason)
	}
	found := false
	for _, d := range res.details {
		if d.kind == driftContent && strings.Contains(d.text, "03_operator.cr.yaml") && strings.Contains(d.text, "re-fetch") {
			found = true
		}
	}
	if !found {
		t.Errorf("no detail names the pin-table integrity failure with its fix: %+v", res.details)
	}
}

// TestCheckServiceCAUnknownOnAFetchFailure pins the classification
// rule: an unreadable upstream is an unknown result naming the
// outage, never drift — an incomplete comparison never classifies.
func TestCheckServiceCAUnknownOnAFetchFailure(t *testing.T) {
	files := serviceCACannedFiles(t, nil)
	delete(files, serviceCAManifestURL("04_sa.yaml"))
	tr := &fakeTransport{files: files}
	c, _ := apiTestClient(tr)
	res, err := checkServiceCA(context.Background(), c)
	if err != nil {
		t.Fatalf("checkServiceCA: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown (reason %q)", res.state, res.reason)
	}
	if !strings.Contains(res.reason, "04_sa.yaml") {
		t.Errorf("the unknown reason does not name the unreadable manifest: %s", res.reason)
	}
}
