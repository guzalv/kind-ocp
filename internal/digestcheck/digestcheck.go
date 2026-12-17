// Package digestcheck resolves whether one digest-pinned image
// reference is still pullable at its registry, anonymously, the way
// kind nodes pull. It is the one resolution both consumers share —
// create's preflight (a dead digest refuses the create before
// anything is provisioned) and tools/check-pins' existence gate — so
// the two cannot disagree on a state.
//
// A reference resolves through four states:
//
//   - Resolvable: the registry serves a manifest for the digest (200,
//     proven a manifest or manifest index — a registry can answer 200
//     with an error document, and that is unknown, not existence);
//   - Missing: the registry answers 404 / manifest unknown;
//   - Unpullable: 401/403 even after the anonymous token handshake —
//     the token grants no pull action, and kind nodes pull
//     anonymously, so the pin fails every create anyway;
//   - Unknown: the registry could not be consulted (network, 5xx) or
//     rate-limited the read (a 429, or a 403 carrying a rate-limit
//     signal — ThrottleSignal) — advisory everywhere: unknown never
//     refuses a create and never fails a staleness run, and a
//     throttle is not a verdict on the digest.
//
// The three registries the repo's pins carry (quay.io, ghcr.io,
// docker.io — the last also pinned by its API host spelling,
// registry-1.docker.io) get the full anonymous token handshake their
// 401 challenges resolve through. They are also the reviewed hosts:
// kindocp's create preflight reads no reference on any other host
// (ReviewedRefHost), while check-pins keeps reading every host,
// because the tree's own pins are reviewed by being committed. A
// challenge from a host outside the table reads unknown, because the
// probe holds no handshake constants for it and a refusal would fail
// a create whose images pull fine.
//
// References are normalized the way the image pullers read them,
// before the request URL and before any deduplication: a name with no
// host means docker.io, a docker.io repository with a single path
// segment is an official image under library/, and the pullers' host
// rule (docker's splitDockerDomain) decides what is a host — a first
// segment carrying a dot, a port, localhost, or any uppercase
// character — so Registry/app pulls from the host Registry, never
// from Docker Hub. docker.io's legacy alias index.docker.io is one
// registry with docker.io; a pin spelled with the API host
// registry-1.docker.io keeps its spelling and its path untouched
// (registry-1.docker.io/golang is a different repository from
// docker.io/library/golang, whatever the shared API endpoint
// answers). Before any request URL is built, the split name is
// validated against the pullers' reference grammar (hostPattern,
// pathComponentPattern, tagPattern): a name that could steer the
// request's path or query — a "?", a "#", an uppercase repository, a
// malformed port, an empty tag — is a broken repo-side pin or a
// settings mistake and comes back as an error, never a
// classification, exactly like a missing digest.
//
// Reads go through the Fetcher interface: check-pins passes its
// bounded client, create passes this package's own bounded fetcher
// (fetcher.go). A malformed reference — no sha256:<64 hex> digest, or
// a name the reference grammar refuses — comes back as an error,
// never a classification: the caller fails the run or the create on
// it.
package digestcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Resolution is one pinned digest's resolution outcome against its
// registry.
type Resolution int

const (
	// Resolvable: the registry serves a manifest for the digest.
	Resolvable Resolution = iota
	// Missing: the registry answers 404 / manifest unknown.
	Missing
	// Unpullable: 401/403 even after the anonymous token handshake —
	// kind nodes pull anonymously, so every create using the pin
	// fails at rollout.
	Unpullable
	// Unknown: the registry could not be consulted — advisory.
	Unknown
)

// StatusCoder is a request's final non-200 status, as the fetcher's
// error type: a deterministic answer from the registry (a 404: the
// thing is not there) rather than an outage, which the resolution
// classifies differently. Both fetchers return *StatusError; anything
// else reads as an outage.
type StatusCoder interface {
	error
	StatusCode() int
}

// Fetcher performs the registry API reads the resolution needs: one
// GET with an optional Accept header and an optional Authorization
// header (the anonymous token handshake's second half). No consulted
// source is ever sent a credential: the tool holds none.
type Fetcher interface {
	Get(ctx context.Context, url, accept, authorization string) ([]byte, error)
}

// ManifestAccept names the manifest schemas the resolution parses, so
// the registry cannot pick a schema the caller does not parse.
const ManifestAccept = "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json"

// digestHex matches a full 64-hex-character digest value.
var digestHex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// The pullers' reference grammar, applied to the split name before
// any request URL exists: a character the grammar refuses ("?", "#",
// "%", an uppercase repository, a malformed port) is exactly a
// character that could steer the request's path or query, so nothing
// grammar-invalid may reach a URL. hostPattern is the domain grammar
// — dot-separated labels of alphanumerics with inner hyphens, no
// leading or trailing hyphen, an optional numeric port, a bracketed
// IPv6 literal — with one allowance the pullers' host split forces: a
// single label without a dot (Registry, localhost:5000), because
// splitDockerDomain sends mixed-case bare names there. A path
// component is the repository grammar: lowercase alphanumerics
// separated by runs of ".", "_", "__", or "-".
const (
	hostLabel        = `[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?`
	pathComponentAlt = `[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*`
)

var (
	hostPattern          = regexp.MustCompile(`^(?:\[[0-9A-Fa-f:.]+\]|` + hostLabel + `(?:\.` + hostLabel + `)*)(?::[0-9]+)?$`)
	pathComponentPattern = regexp.MustCompile(`^` + pathComponentAlt + `$`)
	// tagPattern is the pullers' tag grammar: one word of word
	// characters, periods, and hyphens, at most 128 characters. An
	// empty tag matches nothing, so `repo:@sha256:…` is refused.
	tagPattern = regexp.MustCompile(`^\w[\w.-]{0,127}$`)
)

// Auth is one registry's anonymous-read shape: the endpoint and
// service name its bearer-token handshake uses. The endpoint is a
// fixed, documented location per registry, never read from a
// WWW-Authenticate challenge — upstream-controlled bytes must not
// steer a request URL.
type Auth struct {
	Endpoint string
	Service  string
}

// registry is one registry a pinned image can live on: the API host
// the manifest read goes to, and the anonymous handshake its 401
// challenges resolve through.
type registry struct {
	api  string
	auth Auth
}

// registries maps each pinned reference's host to its registry API
// and handshake. docker.io's API is served on registry-1.docker.io
// and its tokens come from auth.docker.io; the other two serve both
// on their own host. All endpoints are fixed, documented locations.
// registry-1.docker.io appears as its own key because a pin spelled
// with the API host keeps that host (the pullers do not rewrite it):
// its challenge resolves through the same docker.io handshake.
var registries = map[string]registry{
	"quay.io":              {api: "https://quay.io", auth: Auth{Endpoint: "https://quay.io/v2/auth", Service: "quay.io"}},
	"ghcr.io":              {api: "https://ghcr.io", auth: Auth{Endpoint: "https://ghcr.io/token", Service: "ghcr.io"}},
	"docker.io":            {api: "https://registry-1.docker.io", auth: Auth{Endpoint: "https://auth.docker.io/token", Service: "registry.docker.io"}},
	"registry-1.docker.io": {api: "https://registry-1.docker.io", auth: Auth{Endpoint: "https://auth.docker.io/token", Service: "registry.docker.io"}},
}

// AuthFor returns the anonymous handshake for one registry host, and
// false when the host is not one of the three registries above.
func AuthFor(host string) (Auth, bool) {
	reg, ok := registries[host]
	return reg.auth, ok
}

// ReviewedRefHost reports whether ref's normalized registry host is
// one of the reviewed registries — the hosts whose handshake
// constants this package carries, the only hosts create's preflight
// may read automatically. A reference on any other host is a layer
// setting's mirror override, and kindocp never probes it: the same
// config file that names the reference would be its only approval,
// and a verdict from the CLI's network path is not authoritative for
// the nodes' own pulls. Malformed references error, per parsePinned.
func ReviewedRefHost(ref string) (bool, error) {
	host, _, _, err := parsePinned(ref)
	if err != nil {
		return false, err
	}
	_, known := registries[host]
	return known, nil
}

// CanonicalRef renders one pinned reference in its canonical spelling:
// an explicit registry host, the docker.io library/ namespace expanded,
// and the digest alone — a riding tag is display provenance, so every
// spelling of one image (golang, docker.io/golang,
// index.docker.io/library/golang:tag) shares one canonical form. It is
// the preflight's deduplication key; a malformed reference is an error.
func CanonicalRef(ref string) (string, error) {
	host, path, hex, err := parsePinned(ref)
	if err != nil {
		return "", err
	}
	return host + "/" + path + "@sha256:" + hex, nil
}

// PinnedDigestURL builds the registry API URL that resolves one
// pinned image reference by digest, plus the repository path the
// token scope names and the anonymous handshake a 401 challenge
// resolves through (nil when the host is not one of the three pinned
// registries: the reference is then read directly, anonymously). The
// reference is normalized first (see CanonicalRef). A reference
// without a sha256:<64 hex> digest, without a repository path, or
// carrying an empty, ".", or ".." path segment is malformed and
// returns an error.
func PinnedDigestURL(ref string) (manifestURL, repository string, auth *Auth, err error) {
	host, path, hex, err := parsePinned(ref)
	if err != nil {
		return "", "", nil, err
	}
	api := "https://" + host
	var handshake *Auth
	if reg, known := registries[host]; known {
		api = reg.api
		// reg is a copy of the map value, so the pointer outlives the
		// lookup.
		handshake = &reg.auth
	}
	return api + "/v2/" + path + "/manifests/sha256:" + hex, path, handshake, nil
}

// parsePinned splits one pinned reference into its normalized host,
// repository path, and digest hex. The host rule is the pullers'
// (docker's splitDockerDomain): the first path segment is a registry
// only when a slash separates it from a repository and it carries a
// dot or a port, is localhost, or holds an uppercase character —
// anything else is a docker.io repository (a bare dotted name like
// example.builder included, which docker reads as
// docker.io/library/example.builder, never as a registry with no
// repository). docker.io's legacy alias index.docker.io becomes
// docker.io, and a docker.io repository with a single segment is an
// official image under library/ — registry-1.docker.io is no alias:
// the pullers keep its spelling and its path untouched.
func parsePinned(ref string) (host, path, hex string, err error) {
	name, digestPart, found := strings.Cut(ref, "@")
	if !found {
		return "", "", "", fmt.Errorf("the pinned image reference %q carries no @sha256 digest", ref)
	}
	hex, ok := strings.CutPrefix(digestPart, "sha256:")
	if !ok || !digestHex.MatchString(hex) {
		return "", "", "", fmt.Errorf("the pinned image reference %q carries digest %q, not sha256:<64 hex characters>", ref, digestPart)
	}
	// A tag riding along in the pin is display provenance; the digest
	// addresses the content. Tags only appear after the repository's
	// last path segment, and none of the pinned hosts carries a port.
	// The tag is validated before it is stripped: an unpullable
	// spelling (`repo:@sha256:…`) must not be probed as the different,
	// valid reference the strip would leave, green-lighting a form the
	// rollout then refuses.
	if i := strings.LastIndex(name, ":"); i >= 0 && !strings.Contains(name[i:], "/") {
		if !tagPattern.MatchString(name[i+1:]) {
			return "", "", "", fmt.Errorf("the pinned image reference %q is not a pullable image name: %q is not a valid tag (a word of alphanumerics, underscores, periods, and hyphens)", ref, name[i+1:])
		}
		name = name[:i]
	}
	first, rest, hasRest := strings.Cut(name, "/")
	switch {
	case hasRest && (strings.ContainsAny(first, ".:") || first == "localhost" || strings.ToLower(first) != first):
		// The pullers read a mixed-case first segment as a host even
		// without a dot (splitDockerDomain), so the probe must ask
		// that host, not reroute the repository to Docker Hub.
		host, path = first, rest
	default:
		// No host: the pullers read docker.io, and a single-segment
		// repository is an official image under library/.
		host, path = "docker.io", name
	}
	// docker.io's legacy alias is one registry, and its official images
	// live under library/ whatever spelling the pin carried;
	// registry-1.docker.io keeps its own spelling and path.
	switch host {
	case "docker.io", "index.docker.io":
		host = "docker.io"
		if !strings.Contains(path, "/") {
			path = "library/" + path
		}
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", "", "", fmt.Errorf("the pinned image reference %q carries the path segment %q", ref, segment)
		}
		if !pathComponentPattern.MatchString(segment) {
			return "", "", "", fmt.Errorf("the pinned image reference %q is not a pullable image name: the path segment %q is not a lowercase-alphanumeric repository component", ref, segment)
		}
	}
	if !hostPattern.MatchString(host) {
		return "", "", "", fmt.Errorf("the pinned image reference %q is not a pullable image name: %q is not a registry host (domain name, optional numeric port, or [IPv6])", ref, host)
	}
	return host, path, hex, nil
}

// isThrottle reports whether err is a refusal the fetcher marked as
// carrying a rate-limit signal (StatusError.Throttled): the registry
// never judged the read, so the verdict is advisory whatever the
// status says.
func isThrottle(err error) bool {
	var throttled interface{ Throttled() bool }
	return errors.As(err, &throttled) && throttled.Throttled()
}

// Resolve classifies one pinned digest against its registry: a direct
// read, then — on a 401/403 challenge from one of the three pinned
// registries — the registry's anonymous token handshake and one
// authorized retry. The final status classifies: 200 (proven a
// manifest) Resolvable, 404 Missing, 401/403 after the token
// Unpullable, a refusal carrying a rate-limit signal (ThrottleSignal)
// Unknown — a throttle is not a verdict on the digest — anything else
// Unknown. reason is set only for Unknown.
// A challenge from a registry outside the table reads Unknown, not
// Unpullable: the pullers complete handshakes the probe cannot, and a
// refusal would fail a create whose images pull fine. A failure of
// the token handshake itself (any status the auth endpoint answers)
// reads Unknown too: no authorized manifest request ran, so no
// manifest verdict exists.
func Resolve(ctx context.Context, f Fetcher, ref string) (Resolution, string, error) {
	manifestURL, repository, auth, err := PinnedDigestURL(ref)
	if err != nil {
		return Unknown, "", err
	}
	var body []byte
	if auth != nil {
		body, err = ReadWithHandshake(ctx, f, manifestURL, repository, *auth)
	} else {
		body, err = f.Get(ctx, manifestURL, ManifestAccept, "")
	}
	if err == nil {
		if verr := ValidateManifest(body); verr != nil {
			return Unknown, fmt.Sprintf("the registry's answer is not a manifest: %v", verr), nil
		}
		return Resolvable, "", nil
	}
	// The handshake itself failed before any authorized manifest
	// request ran: the auth endpoint's status is not a manifest
	// verdict, whatever it answered.
	var authErr *AuthError
	if errors.As(err, &authErr) {
		return Unknown, authErr.Error(), nil
	}
	if auth == nil {
		// A registry the table does not carry: the direct read is the
		// whole probe, and a challenge reads unknown, not unpullable —
		// the pullers complete handshakes the probe cannot, and a
		// refusal would fail a create whose images pull fine.
		var status StatusCoder
		if errors.As(err, &status) && (status.StatusCode() == http.StatusUnauthorized || status.StatusCode() == http.StatusForbidden) {
			return Unknown, "the registry challenged the anonymous read, and the probe holds no handshake constants for it", nil
		}
	}
	var status StatusCoder
	switch {
	case errors.As(err, &status) && status.StatusCode() == http.StatusNotFound:
		return Missing, "", nil
	case isThrottle(err):
		// A rate limit is not a verdict on the digest: the registry
		// never answered the read, so a throttled 403 must not refuse
		// a create whose images would pull fine.
		return Unknown, "the registry rate-limited the read (a 429 or a 403 carrying a rate-limit signal); the digest was not judged", nil
	case errors.As(err, &status) && (status.StatusCode() == http.StatusUnauthorized || status.StatusCode() == http.StatusForbidden):
		return Unpullable, "", nil
	default:
		return Unknown, err.Error(), nil
	}
}

// ReadWithHandshake reads manifestURL, performing auth's anonymous
// bearer handshake when the direct read is refused with a 401/403
// challenge: the challenge, one token request, one authorized retry.
// It is the shared read shape of the digest resolution and the
// same-tag registry checks: the direct read, and any error that is
// not a challenge, return unchanged. A throttled refusal is not a
// challenge — it returns before any token is requested, because a
// token read against the same limit can only replace the advisory
// throttle with a denial. A failure of the token request itself
// returns as *AuthError, so no caller can read the auth endpoint's
// status as a manifest verdict.
func ReadWithHandshake(ctx context.Context, f Fetcher, manifestURL, repository string, auth Auth) ([]byte, error) {
	body, err := f.Get(ctx, manifestURL, ManifestAccept, "")
	if err == nil {
		return body, nil
	}
	if isThrottle(err) {
		// Not a challenge: the registry never judged the read, and
		// the handshake's token request faces the same limit.
		return nil, err
	}
	var status StatusCoder
	if !errors.As(err, &status) || (status.StatusCode() != http.StatusUnauthorized && status.StatusCode() != http.StatusForbidden) {
		return nil, err
	}
	token, terr := AnonymousToken(ctx, f, auth, repository)
	if terr != nil {
		return nil, &AuthError{Reason: terr.Error()}
	}
	return f.Get(ctx, manifestURL, ManifestAccept, "Bearer "+token)
}

// AuthError marks a failure of the anonymous token handshake itself:
// the manifest was never read with authorization, so no manifest
// verdict exists — the resolution classifies it Unknown, and a broken
// or refusing auth endpoint must not read as a missing or unpullable
// pin. It deliberately does not wrap its cause, so the auth
// endpoint's status can never masquerade as the manifest request's.
type AuthError struct {
	Reason string
}

func (e *AuthError) Error() string {
	return "obtaining the registry's anonymous read token: " + e.Reason
}

// AnonymousToken obtains one anonymous pull-scoped token from the
// registry's fixed token endpoint — no credentials, the handshake
// docker and crane perform. The token value crosses only into the
// Authorization header of the retry; it is never quoted in a
// diagnostic.
func AnonymousToken(ctx context.Context, f Fetcher, auth Auth, repository string) (string, error) {
	body, err := f.Get(ctx, AnonymousTokenURL(auth, repository), "", "")
	if err != nil {
		return "", err
	}
	var token struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &token); err != nil || token.Token == "" {
		return "", errors.New("the registry's auth endpoint did not answer a usable token")
	}
	return token.Token, nil
}

// AnonymousTokenURL renders the anonymous token request URL for one
// registry and repository.
func AnonymousTokenURL(auth Auth, repository string) string {
	q := url.Values{
		"service": {auth.Service},
		"scope":   {"repository:" + repository + ":pull"},
	}
	return auth.Endpoint + "?" + q.Encode()
}

// registryDescriptor is the descriptor shape both the image manifest
// and the manifest index carry.
type registryDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      *int64 `json:"size"`
}

// registryManifestShape is the part of a registry image manifest or
// manifest index the validation reads: the schema version, the image
// manifest's config and layer descriptors, and the index's manifest
// descriptors.
type registryManifestShape struct {
	SchemaVersion int                  `json:"schemaVersion"`
	Manifests     []registryDescriptor `json:"manifests"`
	Config        *registryDescriptor  `json:"config"`
	Layers        []registryDescriptor `json:"layers"`
}

// ValidateManifest refuses a 200 body that is not a registry image
// manifest or manifest index — the two shapes the resolution is
// defined on. A registry can answer 200 with an error document or a
// maintenance page; classifying such a body would misreport, so the
// shape is proven first. Recognizable means valid descriptors: an
// image manifest carries a config and at least one layer, an index
// carries at least one manifest, and every descriptor carries a
// mediaType, a full sha256 digest, and a size that is present and not
// negative.
func ValidateManifest(body []byte) error {
	var shape registryManifestShape
	if err := json.Unmarshal(body, &shape); err != nil {
		return fmt.Errorf("the registry's body does not parse as JSON")
	}
	if shape.SchemaVersion != 2 {
		return fmt.Errorf("the registry's body does not carry schemaVersion 2")
	}
	switch {
	case len(shape.Manifests) > 0:
		for _, manifest := range shape.Manifests {
			if !validDescriptor(manifest) {
				return fmt.Errorf("the registry's body is a manifest index with an invalid manifest descriptor")
			}
		}
	case shape.Config != nil:
		if !validDescriptor(*shape.Config) {
			return fmt.Errorf("the registry's body is an image manifest with an invalid config descriptor")
		}
		if len(shape.Layers) == 0 {
			return fmt.Errorf("the registry's body is an image manifest with no layer descriptors")
		}
		for _, layer := range shape.Layers {
			if !validDescriptor(layer) {
				return fmt.Errorf("the registry's body is an image manifest with an invalid layer descriptor")
			}
		}
	default:
		return fmt.Errorf("the registry's body is neither an image manifest nor a manifest index (no image config, no manifest list)")
	}
	return nil
}

// validDescriptor reports whether one descriptor carries every field
// the OCI descriptor schema requires: a mediaType, a full sha256
// digest, and a size that is present and not negative.
func validDescriptor(d registryDescriptor) bool {
	return d.MediaType != "" && validDescriptorDigest(d.Digest) && d.Size != nil && *d.Size >= 0
}

// validDescriptorDigest reports whether digest is a full sha256
// digest — the digest form the enforcing pins and every descriptor
// the readers read carry.
func validDescriptorDigest(digest string) bool {
	hexRun, ok := strings.CutPrefix(digest, "sha256:")
	return ok && digestHex.MatchString(hexRun)
}

// ValidDescriptorDigest reports whether digest is a full sha256
// digest. Exported for the staleness checks that validate pin tables
// and manifests against the same digest form.
func ValidDescriptorDigest(digest string) bool {
	return validDescriptorDigest(digest)
}
