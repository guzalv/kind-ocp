// Package olm implements the olm layer: it installs upstream OLM
// (operator-framework) from a pinned release onto the cluster.
//
// The release fetch is pinned twice: the version selects the release,
// and both of the release's manifest files are verified against
// reviewed SHA-256 digests before anything is decoded or applied —
// GitHub release assets are mutable under a tag, and these are the
// bytes applied with cluster-admin credentials. The default release
// is verified against a compiled table of reviewed digests; an
// overridden version has no compiled review, so its settings must
// carry the digests the operator reviewed (crdManifestsDigest and
// olmManifestsDigest) — an override without them is a settings
// error, never an unverified install. The release ships
// two floating image references, which Apply closes: the
// catalog-operator's --configmapServerImage is replaced with the
// pinned configmapRegistryImage setting, and the operatorhubio-catalog
// CatalogSource (the public community catalog, which nothing kind-ocp
// targets consumes) is dropped rather than pinned.
//
// Settings (`layers.olm`, all optional): version (default v0.46.0),
// configmapRegistryImage, and — for a non-default version only — the
// two manifest digests. Waits are bounded by fixed budgets, not
// settings (AC-3.1).
package olm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "olm"

// The pinned release and the manifests that make it up; the manifest
// names are fixed by the release layout.
const (
	// DefaultVersion is the OLM release kind-ocp installs by default,
	// overridable through the layer's config section. Whichever release
	// runs, its two manifest files are verified against reviewed
	// SHA-256 digests before anything is applied: the default against
	// the compiled table (ReviewedReleaseDigests), an override against
	// the crdManifestsDigest and olmManifestsDigest settings, which
	// the override must carry — an override without them is a settings
	// error, never an unverified install.
	DefaultVersion = "v0.46.0"

	// DefaultConfigmapRegistryImage is the pin for the one image
	// reference the OLM release leaves floating: the catalog-operator's
	// --configmapServerImage. The tag is the operator-registry version
	// this OLM release pins in its go.mod; overridable through the
	// configmapRegistryImage setting, e.g. for a mirror. Upstream
	// publishes no arm64 build of this image at any tag, but nothing
	// kind-ocp targets uses ConfigMap-based CatalogSources.
	DefaultConfigmapRegistryImage = "quay.io/operator-framework/configmap-operator-registry:v1.73.0@sha256:c59709eaadcb33651b7753399532cc636788394023383b54dffc166631627f54"

	// DefaultOperatorImage is the operator image the default release's
	// olm.yaml pins in every Deployment Apply waits on — olm-operator,
	// catalog-operator, packageserver — so the image a create actually
	// pulls and rolls out. It is a compiled mirror of the verified
	// release's bytes: reviewedReleaseDigests freezes the manifests,
	// and this pin must name the image those manifests carry — bump it
	// together with DefaultVersion and the reviewed digests, and the
	// staleness gate resolves it like every other tree pin.
	DefaultOperatorImage = "quay.io/operator-framework/olm@sha256:4404599eb7b7736bdbd0f36260a60599f32acb6edeaf7d0c54bb10b36619e5fe"

	crdsManifest = "crds.yaml"
	olmManifest  = "olm.yaml"
)

// defaultCatalogSource is the release's public community catalog, the
// CatalogSource Apply drops (see the package doc).
const defaultCatalogSource = "operatorhubio-catalog"

// releaseBaseURL is the GitHub release-asset prefix every OLM manifest
// fetch starts from; the fetch is then redirected to a release asset
// host, the only additional destination the redirect policy reviews.
const releaseBaseURL = "https://github.com/operator-framework/operator-lifecycle-manager/releases/download"

// releaseAssetHosts is the reviewed redirect set for the release
// fetch: github.com serves the download URL's asset from
// release-assets.githubusercontent.com, whose URLs carry a signed
// query — a hop anywhere else is refused before its request exists.
var releaseAssetHosts = []string{"release-assets.githubusercontent.com"}

// The release's operator Deployments, in the olm namespace: facts of
// the release, not configuration.
const (
	operatorNamespace     = "olm"
	olmOperatorDeployment = "olm-operator"
	catalogDeployment     = "catalog-operator"
)

// operatorsAPI is the API group/version installing OLM provides; Verify
// checks the server serves it.
const operatorsAPI = "operators.coreos.com/v1alpha1"

// fetchTimeout bounds one manifest download.
const fetchTimeout = 2 * time.Minute

// Wait budgets: fixed constants, not settings (AC-3.1).
const (
	// crdEstablishedTimeout bounds the wait for the release's CRDs to
	// reach Established after they are applied.
	crdEstablishedTimeout = 2 * time.Minute

	// rolloutTimeout bounds each operator Deployment's rollout wait in
	// Apply and each of Verify's reads.
	rolloutTimeout = 10 * time.Minute
)

// versionPattern matches an OLM release tag: v-prefixed semver with an
// optional pre-release suffix. Anything else — a floating "latest", a
// path-injecting "../x" — is rejected when the URL is built, instead
// of surfacing as a 404 or a URL pointing somewhere else at fetch
// time.
var versionPattern = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

// settings is the olm layer's resolved configuration: the two pins
// and, for an overridden version, the digests its manifests are
// verified against. Unset keys keep the defaults.
type settings struct {
	Version                string `yaml:"version"`
	ConfigmapRegistryImage string `yaml:"configmapRegistryImage"`
	CrdManifestsDigest     string `yaml:"crdManifestsDigest"`
	OlmManifestsDigest     string `yaml:"olmManifestsDigest"`
}

func defaultSettings() settings {
	return settings{
		Version:                DefaultVersion,
		ConfigmapRegistryImage: DefaultConfigmapRegistryImage,
	}
}

func decodeSettings(env layers.Env) (settings, error) {
	s := defaultSettings()
	if err := env.DecodeSettings(Name, &s); err != nil {
		return settings{}, err
	}
	if _, err := releaseManifestURL(s.Version, crdsManifest); err != nil {
		return settings{}, err
	}
	if s.ConfigmapRegistryImage == "" {
		return settings{}, errors.New("configmapRegistryImage must be a non-empty image reference")
	}
	if err := s.validateDigests(); err != nil {
		return settings{}, err
	}
	return s, nil
}

// digestPattern matches a bare SHA-256 digest: 64 lowercase hex
// characters, the shape the verification compares.
var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// validateDigests keeps an explicitly selected version reproducible:
// a non-default release must carry reviewed digests for both manifest
// files, and the default release must not (it keeps the compiled,
// reviewed table). It is plan-time validation, pure: no fetch and no
// hashing — the bytes are compared only when they are fetched at
// apply time.
func (s settings) validateDigests() error {
	if s.Version == DefaultVersion {
		if s.CrdManifestsDigest != "" || s.OlmManifestsDigest != "" {
			return fmt.Errorf("layers.olm.crdManifestsDigest/olmManifestsDigest are only valid with a non-default version: %s is verified against the compiled reviewed table — drop the digest settings or set version to a non-default release", DefaultVersion)
		}
		return nil
	}
	if s.CrdManifestsDigest == "" || s.OlmManifestsDigest == "" {
		return fmt.Errorf("OLM %s: an overridden version requires reviewed sha256 digests for both release manifests — set layers.olm.crdManifestsDigest and layers.olm.olmManifestsDigest to the digests of the release's %s and %s, or drop the version override (the default %s is verified against the compiled table)",
			s.Version, crdsManifest, olmManifest, DefaultVersion)
	}
	for _, d := range []struct{ key, digest string }{
		{"crdManifestsDigest", s.CrdManifestsDigest},
		{"olmManifestsDigest", s.OlmManifestsDigest},
	} {
		if !digestPattern.MatchString(d.digest) {
			return fmt.Errorf("layers.olm.%s must be a sha256 digest (64 lowercase hex characters), got %q", d.key, d.digest)
		}
	}
	return nil
}

// manifestDigests returns the digest table the fetched release bytes
// are verified against: the settings' reviewed digests for an
// overridden version, the compiled table for the default.
func (s settings) manifestDigests() map[string]string {
	if s.Version != DefaultVersion {
		return map[string]string{
			crdsManifest: s.CrdManifestsDigest,
			olmManifest:  s.OlmManifestsDigest,
		}
	}
	return reviewedReleaseDigests
}

// releaseManifestURL builds the download URL for one file of an OLM
// release and validates the version (see versionPattern).
func releaseManifestURL(version, file string) (string, error) {
	if !versionPattern.MatchString(version) {
		return "", fmt.Errorf("invalid OLM version %q: must be a release tag like %q", version, DefaultVersion)
	}
	return fmt.Sprintf("%s/%s/%s", releaseBaseURL, version, file), nil
}

// Layer installs upstream OLM. It is stateless; construct once.
type Layer struct{}

// Name returns "olm".
func (Layer) Name() string { return Name }

// ValidateSettings checks the layer's section at plan time through the
// same decode Apply runs.
func (Layer) ValidateSettings(env layers.Env) error {
	_, err := decodeSettings(env)
	return err
}

// preflightFetchWindow bounds the preflight's fetch of an overridden
// release's manifest, alongside the caller's context (cancellation
// aborts it mid-flight). Shorter than Apply's fetchRetryWindow: a
// preflight that cannot read the release is advisory (the image probe
// is skipped and Apply refetches with its own bounds), while a healthy
// fetch is single-digit seconds.
const preflightFetchWindow = 30 * time.Second

// PinnedImages returns the layer's resolved registry images for
// create's digest preflight: the operator image the release's
// Deployments run, which every rollout waits on. The default
// release's image is the compiled mirror (DefaultOperatorImage); a
// non-default release's images ride its own bytes, so the release's
// olm.yaml — the manifest that carries the Deployments — is fetched
// through the caller's context and the same bounded retry Apply uses,
// and verified against the settings' reviewed digest before the
// Deployment images are read out (overrideReleaseImages). The
// configmap-registry image stays out: no built-in target creates a
// ConfigMap-based CatalogSource, so a create never pulls it (the
// staleness gate still resolves the pin).
func (Layer) PinnedImages(ctx context.Context, env layers.Env) ([]layers.PinnedImage, error) {
	s, err := decodeSettings(env)
	if err != nil {
		return nil, err
	}
	if s.Version == DefaultVersion {
		return []layers.PinnedImage{{Ref: DefaultOperatorImage}}, nil
	}
	refs, err := overrideReleaseImages(ctx, env.Log, http.DefaultTransport, s)
	if err != nil {
		return nil, err
	}
	out := make([]layers.PinnedImage, 0, len(refs))
	for _, ref := range refs {
		out = append(out, layers.PinnedImage{Ref: ref})
	}
	return out, nil
}

// overrideReleaseImages reads the selected non-default release's
// Deployment images out of its own verified olm.yaml — the compiled
// mirror belongs to the default release alone, so probing it here
// would refuse healthy creates when the default's image dies. The
// fetch runs through fetchManifestWithRetry (bounded by
// preflightFetchWindow and the caller's context, so a cancelled create
// stops it) and the bytes are verified against the settings' reviewed
// digest before anything is decoded, exactly like Apply. A fetch
// failure is advisory — the probe holds no verdict on bytes it could
// not read, and Apply refetches with its own bounds — so it logs and
// returns no targets; a digest mismatch or a decode failure of
// verified bytes is a deterministic settings mistake and refuses the
// create. transport is the injection point the unit tests replay
// fixtures through.
func overrideReleaseImages(ctx context.Context, log *slog.Logger, transport http.RoundTripper, s settings) ([]string, error) {
	url, err := releaseManifestURL(s.Version, olmManifest)
	if err != nil {
		// decodeSettings already validated the version; guard anyway.
		return nil, err
	}
	body, err := fetchManifestWithRetry(ctx, transport, url, preflightFetchWindow, fetchRetryInterval)
	if err != nil {
		if log != nil {
			log.Warn("could not read the selected OLM release's manifest at preflight; skipping its image probe (Apply refetches with its own bounds)",
				"version", s.Version, "reason", preflightFetchReason(err))
		}
		return nil, nil
	}
	if err := verifyReviewedDigest(s.manifestDigests(), s.Version, olmManifest, body); err != nil {
		return nil, err
	}
	objs, err := kube.DecodeManifests(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("manifest %s: %w", url, err)
	}
	return deploymentImages(objs), nil
}

// preflightFetchReason renders one release-manifest fetch failure as a
// fixed class plus the numeric status — never the raw error. The
// shared downloader's failures quote upstream bytes: a non-200 answer
// carries a body excerpt, a refused redirect carries the hop's URL
// with its signed query, and the preflight logs even on runs that
// never reach Apply. Apply keeps the full error (the excerpt is the
// established diagnostic for a refused release fetch); the preflight's
// advisory log must not relay upstream text.
func preflightFetchReason(err error) string {
	var status *kube.StatusError
	if errors.As(err, &status) {
		return fmt.Sprintf("http status %d", status.Code)
	}
	switch {
	case errors.Is(err, kube.ErrRedirectRefused):
		return "the fetch refused a redirect hop"
	case errors.Is(err, context.Canceled):
		return "the fetch was cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "the fetch timed out"
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Timeout() {
		return "the fetch timed out"
	}
	return "the fetch could not read the release asset"
}

// deploymentImages reads the digest-pinned container images the
// release's Deployment pods pull at rollout — the refs kind nodes
// pull anonymously. Images without a sha256 digest are skipped: they
// are not pins, and the probe resolves pins only. The configmap-registry
// reference never appears: it rides the catalog-operator's args, not a
// container image, and Apply pins it separately. Duplicates (the
// release's three Deployments share one image) collapse to one ref,
// first occurrence kept.
func deploymentImages(objs []*unstructured.Unstructured) []string {
	var refs []string
	seen := make(map[string]bool)
	for _, obj := range objs {
		if obj.GetKind() != "Deployment" {
			continue
		}
		for _, field := range []string{"containers", "initContainers"} {
			raw, _, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", field)
			if err != nil {
				continue
			}
			for _, c := range raw {
				container, ok := c.(map[string]any)
				if !ok {
					continue
				}
				image, _, err := unstructured.NestedString(container, "image")
				if err != nil || image == "" || !strings.Contains(image, "@sha256:") || seen[image] {
					continue
				}
				seen[image] = true
				refs = append(refs, image)
			}
		}
	}
	return refs
}

// Apply converges the cluster to the pinned OLM release: fetch both
// release manifests, close the release's floating image references,
// server-side apply the CRDs, wait for them to be Established, apply
// the remaining objects, then wait for both operator Deployments'
// rollouts. Re-running is a converge: server-side apply of the same
// content under the same field manager is a no-op, so a retry after a
// partial failure completes what is missing.
func (l Layer) Apply(ctx context.Context, env layers.Env) error {
	s, err := decodeSettings(env)
	if err != nil {
		return err
	}
	env.Log.Info("installing OLM", "version", s.Version)

	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	objs, err := fetchRelease(ctx, http.DefaultTransport, s, fetchRetryWindow, fetchRetryInterval)
	if err != nil {
		return err
	}
	objs, err = pinReleaseImages(objs, s.ConfigmapRegistryImage)
	if err != nil {
		return fmt.Errorf("closing the OLM release's floating image references: %w", err)
	}
	crds, rest := partitionCRDs(objs)
	manager := kube.LayerFieldManager(Name)

	if err := client.Apply(ctx, manager, crds); err != nil {
		return fmt.Errorf("applying OLM CRDs: %w", err)
	}
	// No object of the CRDs' kinds may be applied before this passes:
	// the apiserver rejects such objects until the CRD is established.
	if err := kube.WaitForCRDsEstablished(ctx, client.Dynamic, crdEstablishedTimeout, crdNames(crds)); err != nil {
		return fmt.Errorf("waiting for OLM CRDs: %w", err)
	}
	if err := client.Apply(ctx, manager, rest); err != nil {
		return fmt.Errorf("applying OLM resources: %w", err)
	}
	for _, deployment := range []string{olmOperatorDeployment, catalogDeployment} {
		if err := kube.WaitForDeploymentRolledOut(ctx, client.Clientset, operatorNamespace, deployment, rolloutTimeout); err != nil {
			return err
		}
	}
	return nil
}

// Verify checks the layer's postconditions and mutates nothing: both
// operator Deployments Available, and the operators.coreos.com/v1alpha1
// API served. Each read is bounded by rolloutTimeout.
func (l Layer) Verify(ctx context.Context, env layers.Env) error {
	return l.verify(ctx, env, rolloutTimeout)
}

// verify is Verify with an explicit read budget, so the bounded-read
// regression test can drive it short.
func (l Layer) verify(ctx context.Context, env layers.Env, readTimeout time.Duration) error {
	// Validate the same settings Apply does, so a configuration
	// mistake fails Verify with the mistake, not a cluster error.
	if _, err := decodeSettings(env); err != nil {
		return err
	}
	client, err := kube.NewClient(env.KubeconfigPath)
	if err != nil {
		return fmt.Errorf("building Kubernetes clients: %w", err)
	}
	for _, deployment := range []string{olmOperatorDeployment, catalogDeployment} {
		readCtx, cancel := context.WithTimeout(ctx, readTimeout)
		d, err := client.Clientset.AppsV1().Deployments(operatorNamespace).Get(readCtx, deployment, metav1.GetOptions{})
		cancel()
		if err != nil {
			return fmt.Errorf("reading deployment %s/%s: %w", operatorNamespace, deployment, err)
		}
		if available, why := kube.DeploymentAvailable(d); !available {
			return fmt.Errorf("deployment %s/%s is not Available: %s", operatorNamespace, deployment, why)
		}
	}
	// The discovery read gets the same bound: the caller's context can
	// be unbounded (the CLI passes context.Background).
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	served, err := kube.GroupVersionServed(readCtx, client.Discovery, operatorsAPI)
	cancel()
	if err != nil {
		return err
	}
	if !served {
		return fmt.Errorf("API %s is not served (the OLM CRDs are missing or not established)", operatorsAPI)
	}
	return nil
}

// fetchRelease downloads both manifests of the pinned release,
// verifies them against the settings' effective digest table
// (manifestDigests) before decoding, and decodes them into objects,
// CRD manifest first. Each manifest's GET goes through
// fetchManifestWithRetry — a transient failure of one delivery no
// longer deletes a half-built cluster. The retry budgets are
// parameters the unit tests shorten. The transport is a parameter so
// the fetch and verification are unit-testable against a replaying
// transport.
func fetchRelease(ctx context.Context, transport http.RoundTripper, s settings, retryWindow, retryInterval time.Duration) ([]*unstructured.Unstructured, error) {
	digests := s.manifestDigests()
	var objs []*unstructured.Unstructured
	for _, file := range []string{crdsManifest, olmManifest} {
		url, err := releaseManifestURL(s.Version, file)
		if err != nil {
			return nil, err
		}
		body, err := fetchManifestWithRetry(ctx, transport, url, retryWindow, retryInterval)
		if err != nil {
			return nil, err
		}
		if err := verifyReviewedDigest(digests, s.Version, file, body); err != nil {
			return nil, err
		}
		fileObjs, err := kube.DecodeManifests(bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("manifest %s: %w", url, err)
		}
		objs = append(objs, fileObjs...)
	}
	return objs, nil
}

// fetchRetryWindow bounds one manifest fetch's whole retry sequence —
// every attempt and every wait alike, the route-shim fetch mode's
// rule: a final attempt that starts just before the deadline cannot
// spend a request timeout beyond it, because the window's own
// deadline is the attempt's context.
const fetchRetryWindow = 2 * time.Minute

// fetchRetryInterval spaces the manifest fetch's retries.
const fetchRetryInterval = 5 * time.Second

// fetchManifestWithRetry performs one release-manifest GET with the
// bounded retry the route-shim fetch mode established, widened by one
// recorded difference: the fetch mode retries dial failures only,
// because there an HTTP answer is a verdict, while this fetch has
// observed delivered failure statuses — a GitHub CDN `618
// jwt:expired` among them — so a dial-only rule would not cover
// them. Retrying a delivered GET is
// safe here because the GET is idempotent and every 200 answer is
// verified against the reviewed digest before anything is applied:
// a corrupted or re-served body cannot pass as the reviewed bytes.
// The retry set: dial failures (the request never left), 408 and
// 429 (the server's own retry signals), the 5xx class, and 618 (the
// observed nonstandard status, outside both classes). Everything
// else — 403, 404, a body over the cap, a decoding failure — fails
// exactly once. The window and interval are parameters so the unit
// tests can drive the loop with short budgets.
func fetchManifestWithRetry(ctx context.Context, transport http.RoundTripper, url string, window, interval time.Duration) ([]byte, error) {
	retryCtx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	for {
		body, err := kube.FetchManifest(retryCtx, transport, fetchTimeout, url, releaseAssetHosts...)
		if err == nil {
			return body, nil
		}
		if !retryableFetchError(err) || retryCtx.Err() != nil {
			return nil, err
		}
		select {
		case <-retryCtx.Done():
			return nil, err
		case <-time.After(interval):
		}
	}
}

// retryableFetchError classifies one manifest-fetch failure for the
// bounded retry: the dial failures and transient statuses
// fetchManifestWithRetry documents, and nothing else.
func retryableFetchError(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var statusErr *kube.StatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	switch {
	case statusErr.Code == http.StatusRequestTimeout,
		statusErr.Code == http.StatusTooManyRequests,
		statusErr.Code >= 500 && statusErr.Code <= 599,
		statusErr.Code == 618:
		return true
	}
	return false
}

// reviewedReleaseDigests maps the default release's manifest files to
// their reviewed SHA-256 digests — the table the fetched bytes are
// verified against, and tools/check-pins reads to compare the live
// assets against the review. Bump together with DefaultVersion. The
// table is fixed package data.
var reviewedReleaseDigests = map[string]string{
	crdsManifest: "2ecd51a33dfa00a5abcae7bf47bcc4eea6c6d6b4212bb36d6b887aa6ef6d63c5",
	olmManifest:  "3a6cd5caea67bedc11464ad443fa0826d3777d7f1b4f2dfa00766a739f2ab44c",
}

// ReviewedReleaseDigests returns a copy of the default release's
// reviewed manifest digests. A copy, so an advisory reader cannot
// modify the verification table.
func ReviewedReleaseDigests() map[string]string {
	return maps.Clone(reviewedReleaseDigests)
}

// verifyReviewedDigest refuses manifest bytes that are not the
// reviewed ones. The table it verifies against is the caller's
// effective table — the compiled reviewed digests for the default
// release, the settings' digests for an override — so every fetched
// manifest is verified, whatever version it names. A file with no
// recorded digest fails closed: a changed release layout must not
// silently skip verification.
func verifyReviewedDigest(digests map[string]string, version, file string, body []byte) error {
	want, ok := digests[file]
	if !ok {
		return fmt.Errorf("OLM %s has no reviewed digest for %s; the release layout changed — revisit the olm layer's release pins",
			version, file)
	}
	if got := sha256Hex(body); got != want {
		return fmt.Errorf("OLM %s %s does not match its reviewed digest: got sha256:%s, want sha256:%s — the release's bytes are not what was reviewed",
			version, file, got, want)
	}
	return nil
}

// sha256Hex returns the hex-encoded SHA-256 of b.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// partitionCRDs splits objects into CustomResourceDefinitions and
// everything else, preserving order in both: the CRDs must be applied
// and Established before any object of their kinds is applied.
func partitionCRDs(objs []*unstructured.Unstructured) (crds, rest []*unstructured.Unstructured) {
	for _, obj := range objs {
		if obj.GetKind() == "CustomResourceDefinition" {
			crds = append(crds, obj)
		} else {
			rest = append(rest, obj)
		}
	}
	return crds, rest
}

// crdNames returns the CRD object names — what the Established wait
// polls, in apply order.
func crdNames(crds []*unstructured.Unstructured) []string {
	names := make([]string, 0, len(crds))
	for _, obj := range crds {
		names = append(names, obj.GetName())
	}
	return names
}

// configmapServerImageArg is the catalog-operator flag whose value the
// OLM release leaves floating at :latest.
const configmapServerImageArg = "--configmapServerImage="

// pinReleaseImages closes the two floating image references the OLM
// release manifest ships (see the package doc), touching nothing else.
// The argument rewrite fails closed — a release whose catalog-operator
// Deployment is missing, or carries no --configmapServerImage
// argument, is an error rather than a silent pass-through, because the
// layer would otherwise configure an image reference it never pinned;
// only an explicit version bump reaches a changed release layout, and
// that bump should hit this error, not a floating default.
func pinReleaseImages(objs []*unstructured.Unstructured, configmapRegistryImage string) ([]*unstructured.Unstructured, error) {
	pinned := make([]*unstructured.Unstructured, 0, len(objs))
	for _, obj := range objs {
		if obj.GetKind() == "CatalogSource" && obj.GetName() == defaultCatalogSource {
			continue
		}
		pinned = append(pinned, obj)
	}
	found := false
	for _, obj := range pinned {
		if obj.GetKind() != "Deployment" || obj.GetName() != catalogDeployment || obj.GetNamespace() != operatorNamespace {
			continue
		}
		found = true
		// NestedFieldNoCopy, not the Nested* accessors: those deep-copy,
		// and the rewritten arguments must land in the object that gets
		// applied.
		rawContainers, _, err := unstructured.NestedFieldNoCopy(obj.Object, "spec", "template", "spec", "containers")
		if err != nil {
			return nil, fmt.Errorf("reading the %s Deployment's containers: %w", catalogDeployment, err)
		}
		containers, ok := rawContainers.([]any)
		if !ok {
			return nil, fmt.Errorf("reading the %s Deployment's containers: not a list", catalogDeployment)
		}
		replaced := false
		for _, c := range containers {
			container, ok := c.(map[string]any)
			if !ok {
				continue
			}
			rawArgs, _, err := unstructured.NestedFieldNoCopy(container, "args")
			if err != nil {
				return nil, fmt.Errorf("reading the %s container's args: %w", catalogDeployment, err)
			}
			args, ok := rawArgs.([]any)
			if !ok {
				continue
			}
			for i, a := range args {
				if arg, ok := a.(string); ok && strings.HasPrefix(arg, configmapServerImageArg) {
					args[i] = configmapServerImageArg + configmapRegistryImage
					replaced = true
				}
			}
		}
		if !replaced {
			return nil, fmt.Errorf("the %s/%s Deployment carries no %s argument; the OLM release layout changed — revisit the olm layer's image pins",
				operatorNamespace, catalogDeployment, configmapServerImageArg)
		}
	}
	if !found {
		return nil, fmt.Errorf("the release manifest contains no %s/%s Deployment; the OLM release layout changed — revisit the olm layer's image pins",
			operatorNamespace, catalogDeployment)
	}
	return pinned, nil
}
