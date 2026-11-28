package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/guzalv/kind-ocp/internal/verify/compliance"
)

// The CO-proof crane source: the GitHub releases listing for
// google/go-containerregistry — the established listing walk verbatim
// (newestStableRelease: paged, five-page bound, drafts and
// prereleases skipped, plain vX.Y.Z tag discipline, null-page and
// missing-field refusals). The pin is a module version verified at
// install by the module proxy (compliance.CraneVersion), so there is
// no same-tag concept: the signal is newer release only, and the
// listing's newest stable tag is the module's newest version — the
// pinned module (github.com/google/go-containerregistry/cmd/crane)
// and the listing's repository are the same repository, which the
// listing base is derived from so the comparison stays tied to the
// pin: a pin moved to another repository would refuse structurally
// instead of silently comparing against the wrong upstream.
const (
	// craneModuleSuffix is the pinned module's shape: the crane
	// command's module inside the go-containerregistry repository. A
	// CraneModule that does not carry it is a source-policy change,
	// not a bump.
	craneModuleSuffix = "/cmd/crane"

	// craneModuleHost prefixes the module path of every module whose
	// repository the listing walk can consult: the walk reads
	// GitHub's releases API, so a module on any other host has no
	// listing to walk.
	craneModuleHost = "github.com/"

	// craneReleasesAPIBase prefixes the listing walk's URL, derived
	// from the pinned module's repository path.
	craneReleasesAPIBase = "https://api.github.com/repos/"
)

// craneHosts lists exactly the hosts the crane check consults:
// GitHub's releases API. The driver builds the checker's bounded
// client over this allowlist.
var craneHosts = []string{"api.github.com"}

// craneReleasesAPI renders the go-containerregistry releases-listing
// base from the pinned module path — the checker's and the tests' one
// spelling of it, so a fixture can never drift from the derivation.
// An error is a broken repo-side pin, returned before any request
// exists to issue: the module must be the crane command's module on
// github.com, and its repository path an owner/name pair — the shape
// GitHub's releases API addresses.
func craneReleasesAPI(module string) (string, error) {
	hosted, ok := strings.CutSuffix(module, craneModuleSuffix)
	if !ok || hosted == "" {
		return "", fmt.Errorf("the pinned crane module %q is not a %q module: the release-listing source derives its repository from the module path, and a different shape is a source-policy change, not a bump", module, craneModuleSuffix)
	}
	ownerRepo, ok := strings.CutPrefix(hosted, craneModuleHost)
	if !ok || strings.Count(ownerRepo, "/") != 1 || strings.Contains(ownerRepo, "//") {
		return "", fmt.Errorf("the pinned crane module %q is not a module on %s with an owner/name repository path: the release-listing source consults GitHub's releases API, and a module on another host is a source-policy change, not a bump", module, craneModuleHost)
	}
	return craneReleasesAPIBase + ownerRepo + "/releases", nil
}

// checkCrane runs the crane source check over the pins the enforcing
// code records (compliance.CraneModule and compliance.CraneVersion).
// It returns an error only for broken repo-side pins — a module that
// is not the crane command's module, or a version that is not a plain
// vX.Y.Z release tag — which fail the run before any request is
// issued; every upstream problem is an unknown result.
func checkCrane(ctx context.Context, c *boundedClient) (result, error) {
	return checkCraneAgainst(ctx, c, compliance.CraneModule, compliance.CraneVersion)
}

// checkCraneAgainst is checkCrane with the module and version as
// parameters, so the tests pin the structural refusals against broken
// values and build listings around caller-chosen versions (the
// checkOLMAgainst doctrine).
func checkCraneAgainst(ctx context.Context, c *boundedClient, module, version string) (result, error) {
	apiBase, err := craneReleasesAPI(module)
	if err != nil {
		return result{}, err
	}
	pinned, ok := releaseTagVersion(version)
	if !ok {
		return result{}, fmt.Errorf("the pinned crane version %q is not a plain vX.Y.Z release tag: the newest-release comparison consults releases by tag", version)
	}

	newest, newestVersion, err := newestStableRelease(ctx, c, apiBase)
	if err != nil {
		return unknownResult("the newest-go-containerregistry-release determination failed: %v", err), nil
	}
	if newerRelease(newestVersion, pinned) {
		return result{
			state: stateDrifted,
			details: []driftDetail{{
				kind: driftNewerRelease,
				text: fmt.Sprintf("go-containerregistry %s is the newest stable release; the pin is %s", newest, version),
			}},
		}, nil
	}
	return result{
		state:  stateCurrent,
		reason: fmt.Sprintf("no go-containerregistry release newer than %s exists (the listing's newest stable release is %s)", version, newest),
	}, nil
}
