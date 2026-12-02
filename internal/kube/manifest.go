package kube

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
// Redirects to other https hosts are allowed (GitHub serves release
// assets from release-assets.githubusercontent.com). The fetcher owns
// the http.Client, so the redirect policy is not a caller decision;
// the timeout bounds the whole fetch and must be positive.
func FetchManifest(ctx context.Context, transport http.RoundTripper, timeout time.Duration, rawURL string) ([]byte, error) {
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
		CheckRedirect: httpsOnlyRedirect,
	}
	resp, err := client.Do(req)
	if err != nil {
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

// httpsOnlyRedirect is the redirect policy of FetchManifest's client:
// refuse a non-https hop before the redirected request is issued, and
// bound the chain at maxRedirects.
func httpsOnlyRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect to non-https URL %s", req.URL)
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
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
