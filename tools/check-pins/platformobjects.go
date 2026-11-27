package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/guzalv/kind-ocp/assets"
	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/internal/layers/platformobjects"
)

// The platform-objects source: the managed content — the two upstream
// argument fields spliced into objects.yaml and the two SCC manifests
// that are all of sccs.yaml — compared against both pinned operator
// commits, in both directions:
//
//   - integrity: the committed asset's managed content against the
//     pinned commits' upstream bytes. A mismatch means the asset is
//     not what its pins produce — `make regenerate` would rewrite it —
//     which is drift in the committed content itself;
//   - staleness: the pinned commits' bytes against upstream HEAD. A
//     mismatch means upstream main moved the managed content and a pin
//     bump would pick it up.
//
// Drift is reported only when managed content actually differs. Commit
// movement alone — HEAD's bytes still matching the pinned commit's —
// is noise, exactly like the openshift/api checker's bare commit
// movement.
//
// Every fetch goes to GitHub's raw-content host at a full commit SHA
// or at HEAD (the default branch, resolved by GitHub); the pinned
// side's SHAs are immutable locators, so a fetch failure there is an
// unknown result naming the exceptional condition, and a HEAD fetch
// failure is an unknown result naming the outage — neither is drift,
// because neither is a completed comparison. The same holds for a
// body that parses as neither the bounded YAML the reader accepts nor
// the manifest it claims to be: whatever a 200 response carries, a
// rejected input is unknown, never drift — and the reads are bounded
// (see platformobjects.UpstreamArguments and
// platformobjects.ValidateSCCManifest), so a malformed body cannot
// stall or bloat the process past the whole report either.
const (
	// rawContentBase prefixes every platform-objects upstream fetch.
	rawContentBase = "https://raw.githubusercontent.com/openshift/"

	// upstreamHeadRef addresses each repo's default branch without
	// naming it: raw.githubusercontent resolves HEAD itself, so the
	// checker tracks no branch-name constant that could drift from the
	// repo's default.
	upstreamHeadRef = "HEAD"
)

// platformObjectsHosts lists exactly the hosts the platform-objects
// check consults: GitHub raw content. The driver builds the checker's
// bounded client over this allowlist.
var platformObjectsHosts = []string{"raw.githubusercontent.com"}

// managedSplice is one managed argument field: the upstream repo it
// comes from, the field name inside the operator's rendered default
// configuration, and the committed ConfigMap whose data.config.yaml
// carries it. The set is pinned against the committed asset's
// BEGIN/END UPSTREAM markers by TestManagedSplicesMatchTheAssetMarkers,
// so a splice tools/regenerate grows without updating this checker
// fails the build instead of silently escaping the weekly check.
type managedSplice struct {
	repo      string
	field     string
	namespace string
	name      string
}

var managedSplices = []managedSplice{
	{
		repo:      platformobjects.KubeAPIServerOperatorRepo,
		field:     "apiServerArguments",
		namespace: "openshift-kube-apiserver",
		name:      "config",
	},
	{
		repo:      platformobjects.KubeControllerManagerOperatorRepo,
		field:     "extendedArguments",
		namespace: "openshift-kube-controller-manager",
		name:      "config",
	},
}

// managedSCCNames are the two SCC manifests the sccs.yaml asset is
// built from, in the order the asset carries them.
var managedSCCNames = []string{"restricted-v2", "privileged"}

// checkPlatformObjects runs the platform-objects managed-content
// check. It never returns an error: its inputs are repo constants and
// the committed assets, and every upstream problem is an unknown
// result.
func checkPlatformObjects(ctx context.Context, c *boundedClient) (result, error) {
	var details []driftDetail
	for _, s := range managedSplices {
		commit, err := pinnedOperatorCommit(s.repo)
		if err != nil {
			return result{}, err
		}
		pinned, head, err := fetchArgumentField(ctx, c, s, commit)
		if err != nil {
			return unknownResult("%v", err), nil
		}
		committed, err := committedArgument(assets.PlatformObjectsObjects, s)
		if err != nil {
			return unknownResult("reading the committed managed content: %v", err), nil
		}
		if !reflect.DeepEqual(committed, pinned) {
			details = append(details, driftDetail{
				kind: driftContent,
				text: fmt.Sprintf("the committed %s/%s ConfigMap's %s differs from %s@%s's upstream %s — make regenerate would rewrite it",
					s.namespace, s.name, s.field, s.repo, abbrev(commit), s.field),
			})
		}
		if !reflect.DeepEqual(pinned, head) {
			details = append(details, driftDetail{
				kind: driftContent,
				text: fmt.Sprintf("upstream main's %s moved: %s at HEAD differs from the pinned %s — a pin bump would pick it up",
					s.repo, s.field, abbrev(commit)),
			})
		}
	}

	// The SCCs are whole upstream files; the committed asset must be
	// byte-exactly what the pinned bytes produce — and upstream HEAD
	// must still match the pinned bytes. Both sides go through the
	// writer's own validated assembly
	// (platformobjects.AssembleSCCsAsset: each manifest validated as
	// the manifest it claims to be, then the assembled stream
	// validated as exactly the two SecurityContextConstraints the
	// asset carries), and both pairs are assembled before any drift is
	// reported. A pair that does not assemble is an unknown result,
	// never drift: regeneration would refuse it — not rewrite anything
	// — so neither drift claim ("make regenerate would rewrite it",
	// "a pin bump would pick it up") would be true, and whatever a
	// 200 response carries, an input the writer refuses is not a
	// completed comparison.
	kasCommit := platformobjects.KubeAPIServerOperatorCommit
	pinnedSCCs := make(map[string][]byte, len(managedSCCNames))
	headSCCs := make(map[string][]byte, len(managedSCCNames))
	for _, name := range managedSCCNames {
		path := fmt.Sprintf(platformobjects.UpstreamSCCPathTemplate, name)
		pinnedBytes, err := c.get(ctx, rawContentURL(platformobjects.KubeAPIServerOperatorRepo, kasCommit, path))
		if err != nil {
			return unknownResult("fetching the pinned %s SCC manifest: %v", name, err), nil
		}
		headBytes, err := c.get(ctx, rawContentURL(platformobjects.KubeAPIServerOperatorRepo, upstreamHeadRef, path))
		if err != nil {
			return unknownResult("fetching the %s SCC manifest at upstream HEAD: %v", name, err), nil
		}
		pinnedSCCs[name], headSCCs[name] = pinnedBytes, headBytes
	}
	pinnedAsset, err := platformobjects.AssembleSCCsAsset(pinnedSCCs["restricted-v2"], pinnedSCCs["privileged"])
	if err != nil {
		return unknownResult("the pinned SCC manifests from %s@%s do not assemble into the sccs.yaml asset the writer would produce: %v — make regenerate would refuse them the same way, so this is not a completed comparison",
			platformobjects.KubeAPIServerOperatorRepo, abbrev(kasCommit), err), nil
	}
	if _, err := platformobjects.AssembleSCCsAsset(headSCCs["restricted-v2"], headSCCs["privileged"]); err != nil {
		return unknownResult("the SCC manifests at upstream HEAD do not assemble into the sccs.yaml asset the writer would produce: %v — a pin bump would refuse them the same way, so staleness is not a completed comparison",
			err), nil
	}
	if detail, differs := sccsIntegrityDetail(assets.PlatformObjectsSCCs, pinnedAsset); differs {
		details = append(details, detail)
	}
	for _, name := range managedSCCNames {
		if !bytes.Equal(pinnedSCCs[name], headSCCs[name]) {
			details = append(details, driftDetail{
				kind: driftContent,
				text: fmt.Sprintf("upstream main's %s moved: the %s SCC manifest at HEAD differs from the pinned %s — a pin bump would pick it up",
					platformobjects.KubeAPIServerOperatorRepo, name, abbrev(kasCommit)),
			})
		}
	}

	if len(details) == 0 {
		return result{state: stateCurrent}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

// sccsIntegrityDetail compares the committed sccs.yaml against the
// pinned bytes' assembled product — pinnedAsset, what
// platformobjects.AssembleSCCsAsset produced and validated the same
// way the writer validates what it writes — whole-file: a prepended or
// edited document, a hand-edited header line, or a stale pin reference
// all differ from what the pinned bytes produce, and make regenerate
// would rewrite every one of them. differs is false only when the
// committed asset is byte-identical to the pinned bytes' product.
func sccsIntegrityDetail(committed string, pinnedAsset []byte) (detail driftDetail, differs bool) {
	if committed == string(pinnedAsset) {
		return driftDetail{}, false
	}
	return driftDetail{
		kind: driftContent,
		text: fmt.Sprintf("the committed sccs.yaml is not what the pinned upstream SCC manifests from %s@%s produce — make regenerate would rewrite it",
			platformobjects.KubeAPIServerOperatorRepo, abbrev(platformobjects.KubeAPIServerOperatorCommit)),
	}, true
}

// pinnedOperatorCommit maps one managed repo to its pinned commit —
// the pins' enforcing location is internal/layers/platformobjects, and
// this reads them from there.
func pinnedOperatorCommit(repo string) (string, error) {
	switch repo {
	case platformobjects.KubeAPIServerOperatorRepo:
		return platformobjects.KubeAPIServerOperatorCommit, nil
	case platformobjects.KubeControllerManagerOperatorRepo:
		return platformobjects.KubeControllerManagerOperatorCommit, nil
	}
	return "", fmt.Errorf("no pinned operator commit for repo %q — a managed splice names a repo the pins do not carry", repo)
}

// fetchArgumentField reads one managed argument field from its
// operator's rendered default configuration, at the pinned commit and
// at upstream HEAD, using the same extraction tools/regenerate
// splices with (platformobjects.UpstreamArguments — one reading of an
// upstream defaultconfig, shared by the writer and this checker).
func fetchArgumentField(ctx context.Context, c *boundedClient, s managedSplice, commit string) (pinned, head map[string][]string, err error) {
	path := platformobjects.UpstreamDefaultConfigPath
	pinnedBytes, err := c.get(ctx, rawContentURL(s.repo, commit, path))
	if err != nil {
		return nil, nil, fmt.Errorf("fetching the pinned upstream %s: %v", path, err)
	}
	headBytes, err := c.get(ctx, rawContentURL(s.repo, upstreamHeadRef, path))
	if err != nil {
		return nil, nil, fmt.Errorf("fetching %s at upstream HEAD: %v", path, err)
	}
	pinned, err = platformobjects.UpstreamArguments(pinnedBytes, s.repo, commit, path, s.field)
	if err != nil {
		return nil, nil, err
	}
	head, err = platformobjects.UpstreamArguments(headBytes, s.repo, upstreamHeadRef, path, s.field)
	if err != nil {
		return nil, nil, err
	}
	return pinned, head, nil
}

// committedArgument reads one managed argument map out of the
// committed objects.yaml asset: the splice's ConfigMap, its
// data.config.yaml JSON blob, and the managed field inside that blob.
// The ConfigMap must be exactly one — the layer applies documents in
// order under one field manager, so a second copy is a real ambiguity,
// not a variant.
func committedArgument(objectsAsset string, s managedSplice) (map[string][]string, error) {
	objs, err := kube.DecodeManifests(strings.NewReader(objectsAsset))
	if err != nil {
		return nil, fmt.Errorf("the objects.yaml asset does not decode: %w", err)
	}
	var found *unstructured.Unstructured
	for _, obj := range objs {
		if obj.GetKind() != "ConfigMap" || obj.GetNamespace() != s.namespace || obj.GetName() != s.name {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("the objects.yaml asset carries two %s/%s ConfigMaps", s.namespace, s.name)
		}
		found = obj
	}
	if found == nil {
		return nil, fmt.Errorf("the objects.yaml asset carries no %s/%s ConfigMap (was the asset reshaped?)", s.namespace, s.name)
	}
	blob, ok, err := unstructured.NestedString(found.Object, "data", "config.yaml")
	if err != nil || !ok || blob == "" {
		return nil, fmt.Errorf("the %s/%s ConfigMap carries no config.yaml data (was the asset reshaped?)", s.namespace, s.name)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(blob), &fields); err != nil {
		return nil, fmt.Errorf("the %s/%s ConfigMap's config.yaml is not valid JSON: %v", s.namespace, s.name, err)
	}
	raw, ok := fields[s.field]
	if !ok {
		return nil, fmt.Errorf("the %s/%s ConfigMap's config.yaml carries no %q field (was the asset reshaped?)", s.namespace, s.name, s.field)
	}
	var args map[string][]string
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("the %s/%s ConfigMap's %q field is not a map of argument names to value lists: %v", s.namespace, s.name, s.field, err)
	}
	return args, nil
}

// rawContentURL builds the raw-content URL for one file at one ref.
func rawContentURL(repo, ref, path string) string {
	return rawContentBase + repo + "/" + ref + "/" + path
}
