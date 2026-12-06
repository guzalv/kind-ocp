package main

// The service-ca source check's fixtures and refusal paths: the
// canned sources serve the committed manifests' real bytes (the
// layer's own render test pins them against SourceDigests) at both
// the pinned commit and the release branch, and the recorded quay.io
// manifest list at the pinned tag — under which the checker
// classifies current. The refusal paths pin what the checker must do
// when the upstreams move: a re-published tag, a branch that changed
// bytes, and a pin table that no longer describes its commit.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/internal/layers/serviceca"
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

// recordedServiceCAManifestList reads the recorded live registry
// response for the pinned image tag (re-record together with a pin
// bump; the path derives from OperatorImageTag, so a tag bump reads
// the new tag's fixture name). Its bytes hash to the pinned list
// digest, which the loader asserts.
func recordedServiceCAManifestList(t *testing.T) string {
	t.Helper()
	path := filepath.Join("testdata", "service-ca-"+serviceca.OperatorImageTag+"-manifest-list.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the recorded manifest list for the pinned tag at %s: %v — re-record the fixture together with the pin bump", path, err)
	}
	if got := "sha256:" + sha256HexOf(b); got != serviceca.OperatorImageListDigest {
		t.Fatalf("the recorded manifest list for tag %s hashes to %s, not the pinned %s — re-record the fixture together with the pin bump", serviceca.OperatorImageTag, got, serviceca.OperatorImageListDigest)
	}
	return string(b)
}

// serviceCAImageManifestURL is the pinned tag's manifest-list URL,
// spelled once for the fixtures and the checker's tests.
func serviceCAImageManifestURL() string {
	return "https://quay.io/v2/openshift/origin-service-ca-operator/manifests/" + serviceca.OperatorImageTag
}

// serviceCACannedFiles serves every source the service-ca check
// consults, with every pin-side value read from the enforcing
// constants: the committed manifests' bytes at the pinned commit and
// at the release branch, and the recorded quay.io manifest list. A
// mutation function sees every served file's URL.
func serviceCACannedFiles(t *testing.T, mutate func(url string, resp fakeResponse) fakeResponse) map[string]fakeResponse {
	t.Helper()
	sources := serviceCACommittedSources(t)
	files := map[string]fakeResponse{}
	for name, body := range sources {
		files[serviceCAManifestURL(serviceca.OperatorCommit, name)] = fakeResponse{status: 200, body: string(body)}
		files[serviceCAManifestURL(serviceca.OperatorBranch, name)] = fakeResponse{status: 200, body: string(body)}
	}
	files[serviceCAImageManifestURL()] = fakeResponse{status: 200, body: recordedServiceCAManifestList(t)}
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
	for _, want := range []string{"hash to the pin table", serviceca.OperatorBranch, serviceca.OperatorImageTag} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
}

// TestCheckServiceCADriftedOnBranchMovement pins the staleness half:
// a release branch whose bytes differ from the pinned commit's is
// content drift — a pin bump inside the cycle would pick it up — and
// the detail names the changed manifest.
func TestCheckServiceCADriftedOnBranchMovement(t *testing.T) {
	var changed string
	tr := &fakeTransport{files: serviceCACannedFiles(t, func(url string, resp fakeResponse) fakeResponse {
		if url == serviceCAManifestURL(serviceca.OperatorBranch, "05_deploy.yaml") {
			changed = url
			resp.body = resp.body + "# a branch edit\n"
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
	if len(res.details) != 1 || res.details[0].kind != driftContent {
		t.Fatalf("details = %+v, want one content-change detail", res.details)
	}
	if !strings.Contains(res.details[0].text, "05_deploy.yaml") || !strings.Contains(res.details[0].text, serviceca.OperatorBranch) {
		t.Errorf("the drift detail does not name the changed manifest and branch: %s", res.details[0].text)
	}
	_ = changed
}

// TestCheckServiceCADriftedOnAPinTableThatLiesAboutItsCommit pins the
// integrity half: the pinned commit serving bytes that do not hash to
// the pin table is the bump-without-refetch mistake, and the detail
// names it as such.
func TestCheckServiceCADriftedOnAPinTableThatLiesAboutItsCommit(t *testing.T) {
	tr := &fakeTransport{files: serviceCACannedFiles(t, func(url string, resp fakeResponse) fakeResponse {
		if url == serviceCAManifestURL(serviceca.OperatorCommit, "03_operator.cr.yaml") {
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

// TestCheckServiceCADriftedOnATagRePublish pins the image half: the
// 4.22 tag resolving to a different manifest list is same-tag digest
// drift, and the detail names the re-probe-and-re-pin-together path
// (the tag is not commit-mapped).
func TestCheckServiceCADriftedOnATagRePublish(t *testing.T) {
	tr := &fakeTransport{files: serviceCACannedFiles(t, func(url string, resp fakeResponse) fakeResponse {
		if url == serviceCAImageManifestURL() {
			// A valid list whose bytes hash to nothing pinned and
			// whose amd64 entry is a different digest.
			resp.body = fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.list.v2+json","manifests":[{"mediaType":"application/vnd.docker.distribution.manifest.v2+json","size":920,"digest":"sha256:%064d","platform":{"architecture":"amd64","os":"linux"}}]}`, 1)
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
		if d.kind == driftSameTagDigest && strings.Contains(d.text, "re-published") && strings.Contains(d.text, "re-pin together") {
			found = true
		}
	}
	if !found {
		t.Errorf("no detail names the tag re-publish with its re-pin path: %+v", res.details)
	}
}

// TestCheckServiceCAUnknownOnAFetchFailure pins the classification
// rule: an unreadable upstream is an unknown result naming the
// outage, never drift — an incomplete comparison never classifies.
func TestCheckServiceCAUnknownOnAFetchFailure(t *testing.T) {
	files := serviceCACannedFiles(t, nil)
	delete(files, serviceCAManifestURL(serviceca.OperatorCommit, "04_sa.yaml"))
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
