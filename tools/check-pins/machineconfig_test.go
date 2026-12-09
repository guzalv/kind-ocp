package main

// The machine-config source check's fixtures and refusal paths: the
// canned sources serve the committed manifests' real bytes (the
// layer's own render test pins them against SourceDigests) at both
// the pinned commit and the release branch, and the two recorded
// quay.io manifest lists at the pinned tags — under which the checker
// classifies current. The refusal paths pin what the checker must do
// when the upstreams move: a re-published tag in either registry, a
// branch that changed bytes, and a pin table that no longer describes
// its commit.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/internal/layers/machineconfig"
)

// machineConfigCommittedSources reads the layer's committed source
// manifests — the pinned commit's real bytes — keyed by file name.
func machineConfigCommittedSources(t *testing.T) map[string][]byte {
	t.Helper()
	dir := filepath.Join("..", "..", "internal", "layers", "machineconfig", "manifests", "sources")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading the layer's committed sources: %v", err)
	}
	out := map[string][]byte{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("reading the committed source %s: %v", e.Name(), err)
		}
		out[e.Name()] = b
	}
	if len(out) != len(machineconfig.SourceDigests) {
		t.Fatalf("the sources directory carries %d files, the pin table %d — the two have drifted apart", len(out), len(machineconfig.SourceDigests))
	}
	return out
}

// recordedMachineConfigManifestList reads the recorded live registry
// response for one pinned image tag (re-record together with a pin
// bump; the path derives from the tag, so a tag bump reads the new
// tag's fixture name). Its bytes hash to the pinned list digest,
// which the loader asserts.
func recordedMachineConfigManifestList(t *testing.T, repo, tag, listDigest string) string {
	t.Helper()
	stem := strings.ReplaceAll(repo, "/", "-") + "-" + tag
	path := filepath.Join("testdata", stem+"-manifest-list.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the recorded manifest list for the pinned tag at %s: %v — re-record the fixture together with the pin bump", path, err)
	}
	if got := "sha256:" + sha256HexOf(b); got != listDigest {
		t.Fatalf("the recorded manifest list for tag %s hashes to %s, not the pinned %s — re-record the fixture together with the pin bump", tag, got, listDigest)
	}
	return string(b)
}

// machineConfigImageManifestURL is one pinned tag's manifest-list
// URL, spelled once for the fixtures and the checker's tests.
func machineConfigImageManifestURL(repo, tag string) string {
	return "https://quay.io/v2/" + repo + "/manifests/" + tag
}

// machineConfigCannedFiles serves every source the machine-config
// check consults, with every pin-side value read from the enforcing
// constants: the committed manifests' bytes at the pinned commit and
// at the release branch, and the two recorded quay.io manifest
// lists. A mutation function sees every served file's URL.
func machineConfigCannedFiles(t *testing.T, mutate func(url string, resp fakeResponse) fakeResponse) map[string]fakeResponse {
	t.Helper()
	sources := machineConfigCommittedSources(t)
	files := map[string]fakeResponse{}
	for name, body := range sources {
		files[machineConfigManifestURL(machineconfig.OperatorCommit, name)] = fakeResponse{status: 200, body: string(body)}
		files[machineConfigManifestURL(machineconfig.OperatorBranch, name)] = fakeResponse{status: 200, body: string(body)}
	}
	files[machineConfigImageManifestURL("openshift/origin-machine-config-operator", machineconfig.OperatorImageTag)] = fakeResponse{
		status: 200, body: recordedMachineConfigManifestList(t, "openshift/origin-machine-config-operator", machineconfig.OperatorImageTag, machineconfig.OperatorImageListDigest),
	}
	files[machineConfigImageManifestURL("brancz/kube-rbac-proxy", machineconfig.KubeRbacProxyImageTag)] = fakeResponse{
		status: 200, body: recordedMachineConfigManifestList(t, "brancz/kube-rbac-proxy", machineconfig.KubeRbacProxyImageTag, machineconfig.KubeRbacProxyImageListDigest),
	}
	if mutate != nil {
		for u, resp := range files {
			files[u] = mutate(u, resp)
		}
	}
	return files
}

// TestCheckMachineConfigCurrent runs the checker against the canned
// sources and pins the current classification with its reason — both
// registries named, because the sidecar's is the check's second
// registry.
func TestCheckMachineConfigCurrent(t *testing.T) {
	tr := &fakeTransport{files: machineConfigCannedFiles(t, nil)}
	c, _ := apiTestClient(tr)
	res, err := checkMachineConfig(context.Background(), c)
	if err != nil {
		t.Fatalf("checkMachineConfig: %v", err)
	}
	if res.state != stateCurrent {
		t.Fatalf("state = %v, want current (reason %q, details %+v)", res.state, res.reason, res.details)
	}
	for _, want := range []string{"hash to the pin table", machineconfig.OperatorBranch, machineconfig.OperatorImageTag, machineconfig.KubeRbacProxyImageTag} {
		if !strings.Contains(res.reason, want) {
			t.Errorf("the current reason does not name %q: %s", want, res.reason)
		}
	}
}

// TestCheckMachineConfigDriftedOnBranchMovement pins the staleness
// half: a release branch whose bytes differ from the pinned commit's
// is content drift — a pin bump inside the cycle would pick it up —
// and the detail names the changed manifest.
func TestCheckMachineConfigDriftedOnBranchMovement(t *testing.T) {
	tr := &fakeTransport{files: machineConfigCannedFiles(t, func(url string, resp fakeResponse) fakeResponse {
		if url == machineConfigManifestURL(machineconfig.OperatorBranch, "0000_80_machine-config_04_deployment.yaml") {
			resp.body = resp.body + "# a branch edit\n"
		}
		return resp
	})}
	c, _ := apiTestClient(tr)
	res, err := checkMachineConfig(context.Background(), c)
	if err != nil {
		t.Fatalf("checkMachineConfig: %v", err)
	}
	if res.state != stateDrifted {
		t.Fatalf("state = %v, want drifted (reason %q)", res.state, res.reason)
	}
	if len(res.details) != 1 || res.details[0].kind != driftContent {
		t.Fatalf("details = %+v, want one content-change detail", res.details)
	}
	if !strings.Contains(res.details[0].text, "0000_80_machine-config_04_deployment.yaml") || !strings.Contains(res.details[0].text, machineconfig.OperatorBranch) {
		t.Errorf("the drift detail does not name the changed manifest and branch: %s", res.details[0].text)
	}
}

// TestCheckMachineConfigDriftedOnAPinTableThatLiesAboutItsCommit pins
// the integrity half: the pinned commit serving bytes that do not
// hash to the pin table is the bump-without-refetch mistake, and the
// detail names it as such.
func TestCheckMachineConfigDriftedOnAPinTableThatLiesAboutItsCommit(t *testing.T) {
	tr := &fakeTransport{files: machineConfigCannedFiles(t, func(url string, resp fakeResponse) fakeResponse {
		if url == machineConfigManifestURL(machineconfig.OperatorCommit, "0000_80_machine-config_02_images.configmap.yaml") {
			resp.body = resp.body + "# a hand edit\n"
		}
		return resp
	})}
	c, _ := apiTestClient(tr)
	res, err := checkMachineConfig(context.Background(), c)
	if err != nil {
		t.Fatalf("checkMachineConfig: %v", err)
	}
	if res.state != stateDrifted {
		t.Fatalf("state = %v, want drifted (reason %q)", res.state, res.reason)
	}
	found := false
	for _, d := range res.details {
		if d.kind == driftContent && strings.Contains(d.text, "0000_80_machine-config_02_images.configmap.yaml") && strings.Contains(d.text, "re-fetch") {
			found = true
		}
	}
	if !found {
		t.Errorf("no detail names the pin-table integrity failure with its fix: %+v", res.details)
	}
}

// TestCheckMachineConfigDriftedOnATagRePublish pins the image half
// for both registries: a pinned tag resolving to a different
// manifest list is same-tag digest drift, and the detail names the
// re-pin path — together with the operator commit for the origin tag
// (not commit-mapped), and the upstream release line plus the
// executable re-scan for the brancz sidecar.
func TestCheckMachineConfigDriftedOnATagRePublish(t *testing.T) {
	republishedList := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.list.v2+json","manifests":[{"mediaType":"application/vnd.docker.distribution.manifest.v2+json","size":920,"digest":"sha256:%064d","platform":{"architecture":"amd64","os":"linux"}}]}`, 1)
	for _, tc := range []struct {
		name string
		url  string
		want string
	}{
		{
			name: "operator image",
			url:  machineConfigImageManifestURL("openshift/origin-machine-config-operator", machineconfig.OperatorImageTag),
			want: "re-pin together with the operator commit",
		},
		{
			name: "kube-rbac-proxy sidecar",
			url:  machineConfigImageManifestURL("brancz/kube-rbac-proxy", machineconfig.KubeRbacProxyImageTag),
			want: "re-scan its executable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &fakeTransport{files: machineConfigCannedFiles(t, func(url string, resp fakeResponse) fakeResponse {
				if url == tc.url {
					resp.body = republishedList
				}
				return resp
			})}
			c, _ := apiTestClient(tr)
			res, err := checkMachineConfig(context.Background(), c)
			if err != nil {
				t.Fatalf("checkMachineConfig: %v", err)
			}
			if res.state != stateDrifted {
				t.Fatalf("state = %v, want drifted (reason %q)", res.state, res.reason)
			}
			found := false
			for _, d := range res.details {
				if d.kind == driftSameTagDigest && strings.Contains(d.text, "re-published") && strings.Contains(d.text, tc.want) {
					found = true
				}
			}
			if !found {
				t.Errorf("no detail names the tag re-publish with its re-pin path (%q): %+v", tc.want, res.details)
			}
		})
	}
}

// TestCheckMachineConfigUnknownOnAFetchFailure pins the
// classification rule: an unreadable upstream is an unknown result
// naming the outage, never drift — an incomplete comparison never
// classifies.
func TestCheckMachineConfigUnknownOnAFetchFailure(t *testing.T) {
	files := machineConfigCannedFiles(t, nil)
	delete(files, machineConfigManifestURL(machineconfig.OperatorCommit, "0000_80_machine-config_00_rbac.yaml"))
	tr := &fakeTransport{files: files}
	c, _ := apiTestClient(tr)
	res, err := checkMachineConfig(context.Background(), c)
	if err != nil {
		t.Fatalf("checkMachineConfig: %v", err)
	}
	if res.state != stateUnknown {
		t.Fatalf("state = %v, want unknown (reason %q)", res.state, res.reason)
	}
	if !strings.Contains(res.reason, "0000_80_machine-config_00_rbac.yaml") {
		t.Errorf("the unknown reason does not name the unreadable manifest: %s", res.reason)
	}
}
