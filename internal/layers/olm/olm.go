// Package olm implements the olm layer: it installs upstream OLM
// (operator-framework) from a pinned release onto the cluster.
//
// The release fetch is pinned twice: the version selects the release,
// and the default release's two manifest files are verified against
// reviewed SHA-256 digests before anything is decoded or applied —
// GitHub release assets are mutable under a tag, and these are the
// bytes applied with cluster-admin credentials. An overridden version
// has no reviewed digest and is trusted as pinned. The release ships
// two floating image references, which Apply closes: the
// catalog-operator's --configmapServerImage is replaced with the
// pinned configmapRegistryImage setting, and the operatorhubio-catalog
// CatalogSource (the public community catalog, which nothing kind-ocp
// targets consumes) is dropped rather than pinned.
//
// Settings (`layers.olm`, both optional): version (default v0.46.0)
// and configmapRegistryImage. Waits are bounded by fixed budgets, not
// settings (AC-3.1).
package olm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/guzalv/kind-ocp/internal/kube"
	"github.com/guzalv/kind-ocp/layers"
)

// Name is the layer's stable identifier.
const Name = "olm"

// The pinned release and the manifests that make it up; the manifest
// names are fixed by the release layout.
const (
	// DefaultVersion is the OLM release kind-ocp installs by default,
	// overridable through the layer's config section. The default's two
	// manifest files are verified against reviewed SHA-256 digests
	// (ReviewedReleaseDigests); an override has no reviewed digest, so
	// whoever sets it trusts the release publisher's bytes.
	DefaultVersion = "v0.46.0"

	// DefaultConfigmapRegistryImage is the pin for the one image
	// reference the OLM release leaves floating: the catalog-operator's
	// --configmapServerImage. The tag is the operator-registry version
	// this OLM release pins in its go.mod; overridable through the
	// configmapRegistryImage setting, e.g. for a mirror. Upstream
	// publishes no arm64 build of this image at any tag, but nothing
	// kind-ocp targets uses ConfigMap-based CatalogSources.
	DefaultConfigmapRegistryImage = "quay.io/operator-framework/configmap-operator-registry:v1.73.0@sha256:c59709eaadcb33651b7753399532cc636788394023383b54dffc166631627f54"

	crdsManifest = "crds.yaml"
	olmManifest  = "olm.yaml"
)

// defaultCatalogSource is the release's public community catalog, the
// CatalogSource Apply drops (see the package doc).
const defaultCatalogSource = "operatorhubio-catalog"

// releaseBaseURL is the GitHub release-asset prefix every OLM manifest
// is fetched from.
const releaseBaseURL = "https://github.com/operator-framework/operator-lifecycle-manager/releases/download"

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

// settings is the olm layer's resolved configuration: the two pins.
// Unset keys keep the defaults.
type settings struct {
	Version                string `yaml:"version"`
	ConfigmapRegistryImage string `yaml:"configmapRegistryImage"`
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
	return s, nil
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
	objs, err := fetchRelease(ctx, http.DefaultTransport, s.Version, fetchRetryWindow, fetchRetryInterval)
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
// verifies them against the reviewed digests before decoding, and
// decodes them into objects, CRD manifest first. Each manifest's
// GET goes through fetchManifestWithRetry — a transient failure of
// one delivery no longer deletes a half-built cluster. The retry
// budgets are parameters the unit tests shorten, the verify split's
// pattern. The transport is a parameter so the fetch and
// verification are unit-testable against a replaying transport.
func fetchRelease(ctx context.Context, transport http.RoundTripper, version string, retryWindow, retryInterval time.Duration) ([]*unstructured.Unstructured, error) {
	var objs []*unstructured.Unstructured
	for _, file := range []string{crdsManifest, olmManifest} {
		url, err := releaseManifestURL(version, file)
		if err != nil {
			return nil, err
		}
		body, err := fetchManifestWithRetry(ctx, transport, url, retryWindow, retryInterval)
		if err != nil {
			return nil, err
		}
		if err := verifyReviewedDigest(reviewedReleaseDigests, version, file, body); err != nil {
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
// because there an HTTP answer is a verdict, while this fetch's
// observed create failures were delivered statuses — a GitHub CDN
// `618 jwt:expired`, twice within one week, each failing a create
// run ~28 s in with the half-built cluster deleted — so a
// dial-only rule would not cover them. Retrying a delivered GET is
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
		body, err := kube.FetchManifest(retryCtx, transport, fetchTimeout, url)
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

// verifyReviewedDigest refuses manifest bytes that are not the reviewed
// ones. It runs only for the default release; an overridden version is
// trusted as pinned and skips the check. A default-release file with
// no recorded digest fails closed: a changed release layout must not
// silently skip verification.
func verifyReviewedDigest(digests map[string]string, version, file string, body []byte) error {
	if version != DefaultVersion {
		return nil
	}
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
