package openshiftapicrds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stackrox/kind-ocp/internal/fscheck"
	"github.com/stackrox/kind-ocp/internal/kube"
	"github.com/stackrox/kind-ocp/layers"
)

// The CRD cache: the 33 manifests are fetched once per state root into
// a directory the framework provides (layers.Env.CacheDir → <state
// root>/cache/<layer>/<commit>), so the prefix's clusters share one
// fetch and a re-create after delete reuses it. The directory name is
// the pin — the commit the manifests were fetched from — so a pin bump
// never reuses another commit's files. A staged cache is just the
// manifest files, named by CRD:
//
//	<dir>/<crd name>.crd.yaml
//
// There is no index: every entry verifies against the build-time
// expected digest (ModuleDigests in pin_gen.go) — against the pin, not
// against anything the cache records about itself. A file that is
// missing, does not carry its expected digest, or is larger than every
// pinned manifest is fetched and atomically replaced — only that file.
// A file that is a symlink, or not a private caller-owned regular
// file, is refused: the state boundary's rule, never self-healed into
// a replacement. Two concurrent Applies of the same pin write
// identical bytes and are safe without locks; a single flight per
// cache directory keeps a cold concurrent wave from also downloading
// each source once per cluster — the first caller fetches,
// overlapping callers wait and share that one attempt (a failed one
// included), and each still serves itself from the cache it
// populated.

// crdFileSuffix extends a CRD's name into its cache file name, the
// PoC's staging convention.
const crdFileSuffix = ".crd.yaml"

// crdCache is one commit's cache directory.
type crdCache struct {
	dir string
}

// fileName is a CRD's cache file name.
func fileName(crdName string) string { return crdName + crdFileSuffix }

// flightMu and flights hold one in-flight load per cache directory,
// process-wide: the directory name embeds the pin, so one flight
// covers exactly one pin's cache. Create applies every cluster's
// layers concurrently, and without the flight a cold wave would
// download each pinned source once per cluster. The flight shares
// the attempt itself, never a result entry: it exists only while the
// attempt runs, so overlapping callers see one download — one failed
// download included, they all report it — while a later,
// non-overlapping call downloads again. Every caller still loads and
// verifies the bytes itself.
var (
	flightMu sync.Mutex
	flights  = map[string]*flight{}
)

// flight is one cache directory's in-flight load. The caller that
// created it runs the load-classify-fetch path and publishes the
// outcome; callers that arrive meanwhile wait for that one attempt.
type flight struct {
	done chan struct{}
	err  error // written once, before done closes
}

// takeFlight returns the cache directory's flight and whether this
// caller leads it: the leader creates the entry, everyone later
// joins it as a waiter.
func takeFlight(dir string) (f *flight, lead bool) {
	flightMu.Lock()
	defer flightMu.Unlock()
	if f, ok := flights[dir]; ok {
		return f, false
	}
	f = &flight{done: make(chan struct{})}
	flights[dir] = f
	return f, true
}

// end publishes the leader's outcome and retires the flight. The
// map entry leaves only when the attempt does, so a caller that
// grabs the flight in between still observes the outcome instead of
// downloading behind it. Only the leader calls end, and only on the
// flight it created.
func (f *flight) end(dir string, err error) {
	f.err = err
	close(f.done)
	flightMu.Lock()
	delete(flights, dir)
	flightMu.Unlock()
}

// loadCRDs returns the layer's 33 CRD manifests, from the cache when
// every entry verifies, and with only the missing or corrupt entries
// fetched and replaced otherwise. cached reports whether the cache
// served them without a fetch. The transport is a parameter so the
// fetch is unit-testable against a replaying transport. The layer
// refuses to run without a cache directory provider: fetching without
// a verified place to stage would refetch per cluster and apply bytes
// no re-verification ever covers.
func loadCRDs(ctx context.Context, env layers.Env, transport http.RoundTripper) (objs []*unstructured.Unstructured, cached bool, err error) {
	if env.CacheDir == nil {
		return nil, false, errors.New("the layer environment provides no cache directory (kindocp supplies one); refusing to fetch the openshift/api CRDs without a verified place to cache them")
	}
	dir, err := env.CacheDir(ModuleCommit)
	if err != nil {
		return nil, false, fmt.Errorf("preparing the CRD cache directory: %w", err)
	}
	cache := crdCache{dir: dir}

	for {
		f, lead := takeFlight(dir)
		if !lead {
			// One attempt per overlapping wave: wait for the
			// flight's outcome instead of downloading behind it.
			// A cancelled context abandons the wait; the flight
			// still completes for whoever keeps waiting.
			select {
			case <-f.done:
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
			if f.err != nil {
				return nil, false, f.err
			}
			// The flight populated the cache. Serve from it the
			// way any other load does — this caller's own
			// verified read — by looping into a fresh flight over
			// the cache the last one warmed, which loads without
			// fetching.
			continue
		}
		// The leader ends its flight whatever happens below, so no
		// waiter outlives it.
		defer func() { f.end(dir, err) }()
		objs, cached, err = cache.loadOrFetch(ctx, env, transport)
		return objs, cached, err
	}
}

// loadOrFetch is the flight leader's path: serve every entry the
// cache verifies, fetch and replace only the missing or corrupt ones.
func (c crdCache) loadOrFetch(ctx context.Context, env layers.Env, transport http.RoundTripper) ([]*unstructured.Unstructured, bool, error) {
	objs, missing, err := c.load()
	if err != nil {
		return nil, false, err
	}
	if len(missing) == 0 {
		return objs, true, nil
	}
	env.Log.Warn("refetching openshift/api CRD cache entries that are missing or do not verify",
		"dir", c.dir, "entries", len(missing))
	// fetch validates every download against the pin and returns the
	// decoded objects for exactly the missing entries, in order —
	// cached and fetched bytes carry the same pinned digest, so
	// re-reading the files the fetch just wrote would decode the same
	// bytes again for nothing.
	fetched, err := c.fetch(ctx, transport, missing)
	if err != nil {
		return nil, false, err
	}
	for i, idx := range missing {
		objs[idx] = fetched[i]
	}
	return objs, false, nil
}

// load reads and classifies every cache file, returning one slot per
// CRD source in table order — the decoded object where the entry
// verifies, nil where it is missing or does not — plus the indices of
// the nil slots (corruption heals by replacement). A file that cannot
// be read safely — a symlink, a shared or foreign file, an unreadable
// directory entry — is an error, not a gap: the state boundary's
// refusals are never self-healed.
func (c crdCache) load() (objs []*unstructured.Unstructured, missing []int, err error) {
	objs = make([]*unstructured.Unstructured, len(CRDSources))
	for i, src := range CRDSources {
		want, ok := ModuleDigests[src.Name]
		if !ok {
			// The digest table is generated from this very table; a
			// missing entry means the pin file is stale.
			return nil, nil, fmt.Errorf("the pin file records no expected digest for %s — regenerate it (go generate ./internal/layers/openshiftapicrds)", src.Name)
		}
		b, err := readCacheFile(c.file(src.Name))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errOversizedEntry) {
				missing = append(missing, i)
				continue
			}
			// A refusal or a read failure the boundary owns: never a
			// replacement trigger.
			return nil, nil, err
		}
		if got := sha256Hex(b); got != want {
			missing = append(missing, i)
			continue
		}
		obj, err := decodeCRD(b, src.Name)
		if err != nil {
			// The bytes carry the digest the pin generated from the
			// module, so a decode failure here means the pin file
			// disagrees with the module — fetching would return the
			// same bytes.
			return nil, nil, fmt.Errorf("cached %s carries its expected digest but is not the CRD it claims to be: %w — regenerate the pin file (go generate ./internal/layers/openshiftapicrds)", c.file(src.Name), err)
		}
		objs[i] = obj
	}
	return objs, missing, nil
}

// fetch downloads the sources at the given CRDSources indices from the
// pinned commit, validates every download against the build-time
// expected digest and the CRD identity, atomically replaces each cache
// entry, and returns the decoded objects in index order. A download
// that does not match its expected digest is refused — the pin, not
// the response, decides which bytes may be cached and applied — and
// nothing is written for it.
func (c crdCache) fetch(ctx context.Context, transport http.RoundTripper, indices []int) ([]*unstructured.Unstructured, error) {
	objs := make([]*unstructured.Unstructured, 0, len(indices))
	for _, idx := range indices {
		src := CRDSources[idx]
		url, err := ManifestURL(ModuleCommit, src.Path)
		if err != nil {
			return nil, err
		}
		b, err := kube.FetchManifest(ctx, transport, fetchTimeout, url)
		if err != nil {
			return nil, err
		}
		obj, err := validateManifest(b, src)
		if err != nil {
			return nil, fmt.Errorf("manifest %s: %w (the pinned commit's content changed? bump the pin and revisit the layer's CRDSources table)", url, err)
		}
		if err := c.writeFile(fileName(src.Name), b); err != nil {
			return nil, err
		}
		objs = append(objs, obj)
	}
	return objs, nil
}

// validateManifest checks bytes against the build-time expectation for
// src and returns them decoded as the CRD they claim to be.
func validateManifest(b []byte, src CRDSource) (*unstructured.Unstructured, error) {
	want, ok := ModuleDigests[src.Name]
	if !ok {
		return nil, fmt.Errorf("the pin file records no expected digest for %s — regenerate it (go generate ./internal/layers/openshiftapicrds)", src.Name)
	}
	if got := sha256Hex(b); got != want {
		return nil, fmt.Errorf("bytes do not match the pinned digest: got sha256:%s, want sha256:%s", got, want)
	}
	// Belt and braces: the digest is generated from the module, whose
	// files are pinned to decode as the CRD they claim to be, so this
	// cannot fail for matching bytes — but refuse clearly if it does.
	return decodeCRD(b, src.Name)
}

func (c crdCache) file(crdName string) string { return filepath.Join(c.dir, fileName(crdName)) }

// writeFile atomically installs one cache file: the bytes go to a
// private temporary file that is renamed over the destination. An
// existing destination must verify as a private, caller-owned regular
// file first (fscheck.CheckWriteTarget) — a symlinked or foreign cache
// file is refused, never written through.
func (c crdCache) writeFile(name string, b []byte) error {
	dst := filepath.Join(c.dir, name)
	if err := fscheck.CheckWriteTarget(dst); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.dir, "."+name+".tmp-*")
	if err != nil {
		return fmt.Errorf("staging %s: %w", dst, err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("staging %s: %w", dst, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("staging %s: %w", dst, err)
	}
	// CreateTemp already made the temporary file private (0600); the
	// rename keeps its mode.
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("staging %s: %w", dst, err)
	}
	return nil
}

// errOversizedEntry marks a cache file larger than every pinned
// manifest: it cannot be one. load classifies it like a digest
// mismatch — fetched and replaced — because the file itself verified
// as a private, caller-owned regular file.
var errOversizedEntry = errors.New("cache entry is larger than every pinned manifest")

// readCacheFile reads one cache file after verifying it is a private,
// caller-owned regular file: a cache read through a symlinked or
// shared file is refused, not trusted. The read is bounded by
// ModuleMaxManifestBytes: the file's length is caller-owned data, so
// no cache read allocates for more of it than the pin says an entry
// can be.
func readCacheFile(path string) ([]byte, error) {
	if err := fscheck.CheckPrivateFile(path); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	// One byte past the bound distinguishes "at the bound" from "over
	// it" without a stat call — a size read before the open is a bound
	// the file can change after, and the read is the honest one.
	b, err := io.ReadAll(io.LimitReader(f, ModuleMaxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > ModuleMaxManifestBytes {
		return nil, errOversizedEntry
	}
	return b, nil
}

// sha256Hex returns the hex-encoded SHA-256 of b.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
