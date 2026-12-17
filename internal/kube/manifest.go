package kube

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// maxManifestBytes caps a manifest response: pinned manifests are a
// few hundred kilobytes; anything tens of megabytes is a misresolved
// URL, not a manifest.
const maxManifestBytes = 64 << 20

// maxRedirects bounds the redirect chain of one manifest fetch.
const maxRedirects = 10

// ErrRedirectRefused marks every redirect the policy refuses — a
// non-https hop, a hop to a host the caller did not review, or the
// chain bound — so a caller can classify the failure without quoting
// the redirect target, whose URL can carry a signed query.
var ErrRedirectRefused = errors.New("the manifest fetch refused a redirect hop")

// StatusError is FetchManifest's refusal for a non-200 answer,
// carrying the status code structurally so a caller can classify
// transient statuses without parsing the message.
type StatusError struct {
	URL     string
	Code    int
	Status  string
	Excerpt string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("fetching manifest %s: unexpected status %s%s", e.URL, e.Status, e.Excerpt)
}

// FetchManifest GETs one manifest file from rawURL and returns its
// bytes, undecoded (digest verification and caching need the exact
// bytes). The URL — and every URL the fetch is redirected to — must
// be absolute https: what comes back is applied with cluster-admin
// credentials, so no hop may downgrade the transport to plain text.
// Redirects are followed only to the initial host and to the hosts in
// allowedRedirectHosts — the caller's reviewed set (the OLM release
// fetch is redirected from github.com to
// release-assets.githubusercontent.com, whose URLs carry a signed
// query); a hop anywhere else is refused before its request exists.
// The Referer net/http derives from the previous request's URL on
// each hop is deleted before the hop goes out, so the signed first
// URL never crosses to any host, reviewed or not. The fetcher owns
// the http.Client, so the redirect policy is not a caller decision;
// the timeout bounds the whole fetch and must be positive.
func FetchManifest(ctx context.Context, transport http.RoundTripper, timeout time.Duration, rawURL string, allowedRedirectHosts ...string) ([]byte, error) {
	if timeout <= 0 {
		return nil, fmt.Errorf("manifest fetch timeout must be positive, got %s", timeout)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("manifest URL %q: %w", rawURL, err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("manifest URL %q: must be an absolute https URL", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("building request for %s: %w", rawURL, err)
	}
	client := &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: reviewedRedirect(u.Host, allowedRedirectHosts),
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, ErrRedirectRefused) {
			// net/http wraps the policy's error in a *url.Error whose
			// URL is the redirect target whole — a signed query on
			// GitHub assets. The policy's own error (a fixed reason,
			// at most the hop's host) is the whole diagnostic.
			var ue *url.Error
			if errors.As(err, &ue) {
				return nil, fmt.Errorf("fetching manifest %s: %w", rawURL, ue.Err)
			}
			return nil, fmt.Errorf("fetching manifest %s: %w", rawURL, ErrRedirectRefused)
		}
		return nil, fmt.Errorf("fetching manifest %s: %w", rawURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{
			URL:     rawURL,
			Code:    resp.StatusCode,
			Status:  resp.Status,
			Excerpt: bodyExcerpt(resp.Body),
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("fetching manifest %s: reading body: %w", rawURL, err)
	}
	if len(body) > maxManifestBytes {
		return nil, fmt.Errorf("fetching manifest %s: body exceeds %d bytes", rawURL, maxManifestBytes)
	}
	return body, nil
}

// reviewedRedirect is the redirect policy of FetchManifest's client:
// the initial host and the caller's reviewed hosts are the only
// destinations, every hop must be https, the chain is bounded at
// maxRedirects, and net/http's derived Referer — the previous
// request's URL, a signed query on GitHub release assets — is deleted
// on every hop before it goes out. A refusal names no redirect
// target, only the fixed sentinel reason, so the refused Location
// (upstream-controlled bytes) never reaches a diagnostic.
func reviewedRedirect(initialHost string, allowed []string) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Referer")
		if req.URL.Scheme != "https" {
			return fmt.Errorf("%w: a non-https hop", ErrRedirectRefused)
		}
		if req.URL.Host != initialHost && !slices.Contains(allowed, req.URL.Host) {
			return fmt.Errorf("%w: the hop host %q is outside the reviewed set", ErrRedirectRefused, req.URL.Host)
		}
		if len(via) >= maxRedirects {
			return fmt.Errorf("%w: stopped after %d redirects", ErrRedirectRefused, maxRedirects)
		}
		return nil
	}
}

// DecodeManifests decodes a multi-document YAML (or JSON) manifest into
// unstructured objects in document order — the apply order, since a
// manifest's namespaces precede the objects in them. A document that
// is not an object, and a stream with no objects at all, are errors.
func DecodeManifests(r io.Reader) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(r, 4096)
	var objs []*unstructured.Unstructured
	for {
		var obj unstructured.Unstructured
		if err := dec.Decode(&obj); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("decoding document %d: %w", len(objs)+1, err)
		}
		if len(obj.Object) == 0 {
			continue
		}
		objs = append(objs, &obj)
	}
	if len(objs) == 0 {
		return nil, errors.New("no objects in manifest")
	}
	return objs, nil
}

// bodyExcerpt renders a short, single-line excerpt of a non-200 body
// (the common failure is a 404 from a bad release version).
func bodyExcerpt(r io.Reader) string {
	b, err := io.ReadAll(io.LimitReader(r, 256))
	if err != nil || len(b) == 0 {
		return ""
	}
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return " (body: " + s + ")"
}
