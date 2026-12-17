// Package state manages kind-ocp's on-disk state: one directory per
// prefix under the state root, holding each cluster's kubeconfig
// (cluster-admin credentials) and record.
//
// The tree is a verified security boundary. Ancestors above the store
// root may be shared system directories (caller- or root-owned,
// owner-only writable unless sticky, symlinks resolved and verified
// hop by hop); the store root and below must be caller-owned, private
// (0700/0600), symlink-free, and ACL-free where ACLs can outdo the
// mode bits (see fscheck). Anything unverifiable fails closed, with
// the fix in the error. Operations act on the walk's fully-resolved
// path; delete additionally pins the directory by open handle and
// compares it (os.SameFile) with whatever later sits at the pinned
// path, and the state marker written at root creation gates recursive
// cleanup: unmarked roots are adopted only when empty, and cleanup
// removes only marked, verified trees.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stackrox/kind-ocp/internal/fscheck"
	"github.com/stackrox/kind-ocp/internal/safename"
)

// Record is the per-cluster state written by create, used by
// reuse-compatibility checks, list, and verify: written StatusPending
// before layers run, rewritten StatusComplete after they all succeed.
type Record struct {
	Name          string    `json:"name"`
	Context       string    `json:"context"`
	Profile       string    `json:"profile"`
	Layers        []string  `json:"layers"`
	KindNodeImage string    `json:"kindNodeImage"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"createdAt"`
	// Workers is the worker node count the cluster was created with:
	// 0 for the single control-plane-node shape. A mismatch refuses
	// reuse — kind-ocp does not add nodes to an existing cluster.
	Workers int `json:"workers,omitempty"`
	// InstanceID identifies the cluster instance this record was written
	// for: the kube-system namespace UID (see kube.ClusterInstanceID). A
	// cluster re-created under the same name is a different instance;
	// records carrying the old ID must not be trusted for it. An empty
	// ID means create was interrupted before the API answered; such a
	// record is never re-adopted.
	InstanceID string `json:"instanceId,omitempty"`
	// ControlPlaneContainerID is the identity of the cluster's
	// control-plane node container as the runtime assigns it (the
	// Docker container ID for kind), bound by create together with
	// InstanceID. Delete's proof compares it against the live candidate:
	// the kubeconfig the candidate exports names an endpoint and a CA
	// that came from the candidate, so a matching API answer alone does
	// not bind the cluster this run would delete to the one create
	// recorded. Create's reuse check compares it too, and never
	// replaces it: the identities the reuse check reads come through
	// the kubeconfig the live cluster exported, so they are data the
	// live cluster served. Empty on records that predate the binding:
	// create refuses to establish it on reuse, the plain delete's proof
	// refuses them, and --recover removes them.
	ControlPlaneContainerID string `json:"controlPlaneContainerId,omitempty"`
	// CreatorVersion is the kind-ocp version of the build that
	// created this cluster (internal/version.Version at create),
	// rewritten by every converging create run — a reuse re-applies
	// the layers, so the cluster's composition is that run's. Empty
	// on records that predate the field; "(unknown)" when the
	// creating build recorded no version. Verify compares it with
	// its own build's version and, on a recorded mismatch, names
	// the skew ahead of the per-layer checks it explains.
	CreatorVersion string `json:"creatorVersion,omitempty"`
}

// Record statuses.
const (
	// StatusPending marks a record whose create run did not finish; its
	// layers may be partially applied.
	StatusPending = "pending"
	// StatusComplete marks a record whose create run applied every layer.
	StatusComplete = "complete"
)

// The store's on-disk names.
const (
	markerName     = "kind-ocp-state.json"
	expectedName   = "expected-clusters"
	clustersDir    = "clusters"
	kubeconfigName = "kubeconfig"
	recordName     = "record.json"
	cacheDir       = "cache"
)

// marker is the content of the state marker file, written into the store
// root when kind-ocp creates it. Its presence and content are what make
// recursive cleanup safe: Removal.Remove only removes a tree kind-ocp
// marked as its own. Only the "tool" field is interpreted; unknown
// fields are ignored, so a field a newer binary writes can never make a
// tree kind-ocp owns unreadable. The marker is written once, at root
// creation, and never rewritten — the expected-cluster count lives in a
// sidecar, so no later write can invalidate the ownership proof.
type marker struct {
	Tool string `json:"tool"`
}

// ErrCorruptCount is returned by ExpectedClusters when the persisted
// expectation is present but not a count create could have written.
// Ownership never depends on the count — corrupt state, never a
// reason to refuse the tree.
var ErrCorruptCount = errors.New("a corrupt expected-cluster count")

// Store is the state directory for one prefix:
// <stateRoot>/<prefix>/clusters/<name>/{kubeconfig,record.json}.
type Store struct {
	root string
	// rootNames are root's path components; the last is the store root,
	// where the managed (strict) region begins.
	rootNames []string
}

// Open returns the store for one prefix. It does not touch the filesystem;
// directories are created on first write.
func Open(root string) *Store {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return &Store{root: root, rootNames: fscheck.PathNames(root)}
}

// Root returns the store's root directory as configured, for messages
// and display; file operations go through the walk-verified paths.
func (s *Store) Root() string { return s.root }

func (s *Store) clusterDir(name string) string {
	return filepath.Join(s.root, clustersDir, name)
}

func (s *Store) recordPath(name string) string {
	return filepath.Join(s.clusterDir(name), recordName)
}

// walk verifies — and when create is set, creates — every directory from
// the filesystem root down to the store root joined with extra, and
// returns the fully-resolved path it verified (fscheck.WalkDirNames
// carries the policy; the store adds its marker through the walk's root
// hook): ancestors get the ancestor policy (symlinks trusted and
// resolved hop by hop), the store root and below the managed policy
// (caller-owned, private, no symlinks, no ACL entries where ACLs can
// outdo the mode bits — see fscheck).
//
// The returned path contains no symlinks and is what later operations
// must use; its entries are not substitutable by another local user.
// With create, missing components are created 0700 and an existing
// unmarked root is adopted only when empty. Without create, a missing
// component ends the walk with an error wrapping fs.ErrNotExist ("no
// state"). Creation races fail closed; concurrent creators must ensure
// the store root (marker included) once before fanning out.
func (s *Store) walk(extra []string, create bool) (string, error) {
	if len(s.rootNames) == 0 {
		return "", fmt.Errorf("state root %s is the filesystem root; refusing to manage it", s.root)
	}
	names := append(append([]string(nil), s.rootNames...), extra...)
	resolved, err := fscheck.WalkDirNames(names, len(s.rootNames)-1, s.walkOptions(create, true))
	if err != nil {
		// ErrUnsafeAncestor already names its chmod remedy; this adds
		// the alternative for a user who cannot tighten a shared home
		// directory (umask 002 leaves other tooling's ~/.local 0775,
		// and the default state root lives under it). Only this walk
		// from the configured root is decorated; walks below an
		// already-verified root are pinned, and re-pointing the state
		// root mid-operation is exactly what their refusals forbid.
		if errors.Is(err, fscheck.ErrUnsafeAncestor) {
			err = fmt.Errorf("%w — or point --state-root (or XDG_STATE_HOME) at a private location", err)
		}
		return "", err
	}
	return resolved, nil
}

// walkResolved verifies a fully-resolved store root a previous walk
// returned, joined with extra, applying the same policies as walk. It
// follows no symlinks (a symlink in the resolved chain means an entry
// was substituted since) and never consults the configured state root,
// so a re-pointed alias cannot move a pinned operation onto another
// tree. With create, missing components are made 0700 and the root's
// marker is re-ensured — idempotently, since a previous walk already
// wrote it; without it, a missing component ends the walk with an
// error wrapping fs.ErrNotExist.
func (s *Store) walkResolved(root string, extra []string, create bool) (string, error) {
	rootNames := fscheck.PathNames(root)
	if len(rootNames) == 0 {
		return "", fmt.Errorf("state root %s is the filesystem root; refusing to manage it", root)
	}
	names := append(append([]string(nil), rootNames...), extra...)
	return fscheck.WalkDirNames(names, len(rootNames)-1, s.walkOptions(create, false))
}

// walkOptions builds the store's walk options. The marker hook is set
// exactly on creating walks, so a read-only walk never marks.
func (s *Store) walkOptions(create, followAliases bool) fscheck.WalkOptions {
	o := fscheck.WalkOptions{Create: create, FollowAliases: followAliases}
	if create {
		o.OnManagedRoot = ensureMarker
	}
	return o
}

// EnsureRoot verifies the store's ancestors and the store root itself,
// creating whatever is missing (0700, marker included); it is
// idempotent. It is the once-per-run step concurrent cluster creation
// must take before fanning out. It returns the fully-resolved root.
func (s *Store) EnsureRoot() (string, error) {
	return s.walk(nil, true)
}

// SetExpectedClusters records the number of clusters create is setting
// out to build for this prefix, in a private file beside the state
// marker; Verify's count assertion reads it, never a count resolved at
// verify time.
//
// The expectation deliberately does not live in the marker: the marker
// is the ownership proof, and a failed count write must never
// invalidate it. The sidecar is replaced atomically — staged by
// os.CreateTemp in the same directory (the rename never crosses a
// filesystem) and renamed over the target only after a successful
// write and close, so a failed update leaves the previous expectation
// as it was. The staging file is unique per writer and exclusive
// (0600), so overlapping updates cannot rename each other's, and the
// target is preflighted (CheckWriteTarget): a symlink or shared file
// parked there is a refusal.
func (s *Store) SetExpectedClusters(count int) error {
	root, err := s.walk(nil, true)
	if err != nil {
		return err
	}
	path := filepath.Join(root, expectedName)
	if err := fscheck.CheckWriteTarget(path); err != nil {
		return fmt.Errorf("recording the expected cluster count: %w", err)
	}
	b := []byte(strconv.Itoa(count) + "\n")
	tmp, err := os.CreateTemp(root, "."+expectedName+".tmp-*")
	if err != nil {
		return fmt.Errorf("recording the expected cluster count: %w", err)
	}
	// Unconditional and deferred: any failure never leaves this writer's
	// staging file behind.
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("recording the expected cluster count: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("recording the expected cluster count: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("recording the expected cluster count: %w", err)
	}
	return nil
}

// ExpectedClusters returns the number of clusters the last create set
// out to build for this prefix, from the private file beside the marker.
// The marker must validate first — ownership gates every read — but only
// the marker's own validity: the count's shape never affects it (see
// ErrCorruptCount). found is false when the tree carries no such value
// (an older binary's tree); that is not an error — verify degrades to a
// SKIP, never a false FAIL. A present but non-integer or oversized
// value wraps ErrCorruptCount; the read is bounded.
func (s *Store) ExpectedClusters() (count int, found bool, err error) {
	root, err := s.walk(nil, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	// Ownership gates the read: a marker that does not validate is the
	// marker's own error; unknown fields pass untouched.
	if found, err := readMarker(root); err != nil || !found {
		return 0, false, err
	}
	path := filepath.Join(root, expectedName)
	if err := fscheck.CheckPrivateFile(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	defer func() { _ = f.Close() }()
	// One byte past the bound distinguishes "at" from "over" without a
	// stat call; an oversized file classifies as corrupt here, so its
	// length never becomes this process's allocation.
	b, err := io.ReadAll(io.LimitReader(f, maxExpectedBytes+1))
	if err != nil {
		return 0, false, err
	}
	if len(b) > maxExpectedBytes {
		return 0, false, fmt.Errorf("%w in %s: the file is longer than any count create writes", ErrCorruptCount, path)
	}
	count, err = strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false, fmt.Errorf("%w in %s: the file holds %s, not an integer create could have written",
			ErrCorruptCount, path, holdPreview(b))
	}
	return count, true, nil
}

// holdPreview names what a corrupt expectation file holds, for its
// error message; b is already bounded by maxExpectedBytes.
func holdPreview(b []byte) string {
	if s := strings.TrimSpace(string(b)); s != "" {
		return strconv.Quote(s)
	}
	return "nothing"
}

// maxExpectedBytes bounds the expectation-file read: a count create
// writes is at most three bytes ("64\n"), and the file's length is
// on-disk state this run did not write.
const maxExpectedBytes = 32

// ensureClusterDir creates the cluster's state directory (0700, marker
// included) if missing, after verifying every existing component, and
// returns the fully-resolved verified directory.
func (s *Store) ensureClusterDir(name string) (string, error) {
	dir, err := s.walk([]string{clustersDir, name}, true)
	return dir, err
}

// CacheDirFor returns the cache-directory callback bound to one layer
// (layers.CacheDirFunc's shape): calling it with the layer's content pin
// ("" for none) returns the walk-verified directory
// <root>/cache/<layer>[/<pin>], creating it (0700, marker included) if
// missing — one fetch shared by the prefix's clusters, gone with the
// prefix's state on delete.
//
// Binding the layer name here keeps a layer inside its own cache: the
// callback can address only its own directory under the one pin it
// passes. Layer name and pin go through safename.Name, which refuses
// case-variant, Unicode-normalizing, and path-shaped identifiers
// before any disk touch, never silently renaming them — the
// identifier is the key the registry and config file know the layer
// by.
func (s *Store) CacheDirFor(layer string) func(pin string) (string, error) {
	return func(pin string) (string, error) {
		if err := safename.Name(layer); err != nil {
			return "", fmt.Errorf("layer cache directory: %w", err)
		}
		if pin != "" {
			if err := safename.Name(pin); err != nil {
				return "", fmt.Errorf("cache pin: %w", err)
			}
			extra := []string{cacheDir, layer, pin}
			return s.walk(extra, true)
		}
		return s.walk([]string{cacheDir, layer}, true)
	}
}

// KubeconfigPath ensures the cluster's state directory and returns the
// fully-resolved kubeconfig path to hand the provisioner. It is also the
// write preflight: kind merges into an existing destination, so an
// existing kubeconfig must verify as a private, caller-owned regular
// file before any provider call — an exposed, foreign, or symlinked
// cached credential is refused.
func (s *Store) KubeconfigPath(name string) (string, error) {
	dir, err := s.ensureClusterDir(name)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, kubeconfigName)
	if err := fscheck.CheckWriteTarget(path); err != nil {
		return "", err
	}
	return path, nil
}

// publishKubeconfigIn installs src — a kubeconfig the provider wrote
// elsewhere and an operation verified against the cluster's record — as
// the cluster's cached kubeconfig in dir, the resolved cluster
// directory. It is the only path by which provider output becomes tree
// content, and it is a copy, never a handoff of the source path: the
// source is staged outside the tree precisely so a refusal can discard
// it without touching the tree. name is only for error messages.
//
// src must verify as a private, caller-owned regular file (the provider
// verified its own write; this re-checks the bytes actually copied).
// The destination is preflighted like KubeconfigPath, and the content
// lands by exclusive-create temp file and rename, WriteRecord's shape:
// a reader sees the previous cache or the new one, never a partial
// file, and a failed publish leaves the previous cache intact.
func publishKubeconfigIn(name, dir, src string) error {
	dst := filepath.Join(dir, kubeconfigName)
	if err := fscheck.CheckWriteTarget(dst); err != nil {
		return err
	}
	if err := fscheck.CheckPrivateFile(src); err != nil {
		return fmt.Errorf("publishing the kubeconfig for %s: %w", name, err)
	}
	b, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("publishing the kubeconfig for %s: %w", name, err)
	}
	tmp, err := os.CreateTemp(dir, "."+kubeconfigName+".tmp-*")
	if err != nil {
		return fmt.Errorf("publishing the kubeconfig for %s: %w", name, err)
	}
	// Unconditional and deferred: any failure never leaves this
	// publisher's staging file behind.
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("publishing the kubeconfig for %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("publishing the kubeconfig for %s: %w", name, err)
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return fmt.Errorf("publishing the kubeconfig for %s: %w", name, err)
	}
	return nil
}

// writeRecordIn persists the record into dir, the resolved cluster
// directory (0600). An existing record.json must verify as a private,
// caller-owned regular file first.
//
// The record is staged and renamed like SetExpectedClusters: the temp
// file is created exclusively (0600) in the record's own directory, so
// the rename never crosses a filesystem, and only a fully written file
// replaces the target. A reader therefore sees the previous complete
// record or the new one, never partial JSON; a failed write leaves the
// previous record intact and no temp file behind.
func writeRecordIn(dir string, rec Record) error {
	path := filepath.Join(dir, recordName)
	if err := fscheck.CheckWriteTarget(path); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+recordName+".tmp-*")
	if err != nil {
		return fmt.Errorf("writing record %s: %w", path, err)
	}
	// Unconditional and deferred: any failure never leaves this writer's
	// staging file behind.
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing record %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing record %s: %w", path, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("writing record %s: %w", path, err)
	}
	return nil
}

// WriteRecord persists the cluster record (0600), creating the cluster
// directory as needed, through the configured state root. Operations
// that must stay pinned to one tree write through Tree instead.
func (s *Store) WriteRecord(rec Record) error {
	dir, err := s.ensureClusterDir(rec.Name)
	if err != nil {
		return err
	}
	return writeRecordIn(dir, rec)
}

// readRecordIn reads the record in dir, the resolved cluster directory.
// found is false when no record exists; that is not an error. The
// record file must verify as a private, caller-owned regular file — a
// record read through a non-private, symlinked, or foreign file is not
// trusted.
func readRecordIn(dir string) (rec Record, found bool, err error) {
	path := filepath.Join(dir, recordName)
	if err := fscheck.CheckPrivateFile(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Record{}, false, nil
		}
		return Record{}, false, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Record{}, false, err
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return Record{}, false, fmt.Errorf("parsing record %s: %w", path, err)
	}
	return rec, true, nil
}

// Record returns the record for a cluster, read through the configured
// state root. found is false when no record exists; that is not an
// error. Operations that must stay pinned to one tree read through
// Tree instead.
func (s *Store) Record(name string) (rec Record, found bool, err error) {
	dir, err := s.walk([]string{clustersDir, name}, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Record{}, false, nil
		}
		return Record{}, false, err
	}
	return readRecordIn(dir)
}

// Records returns all cluster records, sorted by name. An empty or missing
// store yields no records and no error. The state chain down to the
// clusters directory must pass the boundary checks first.
func (s *Store) Records() ([]Record, error) {
	dir, err := s.walk([]string{clustersDir}, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Record
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rec, found, err := s.Record(e.Name())
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// CheckKubeconfig verifies the cached kubeconfig of a cluster and returns
// its fully-resolved path: the state chain down to the cluster directory
// must pass the boundary checks, and the file must be a private,
// caller-owned regular file. A missing chain or file is reported as an
// error wrapping fs.ErrNotExist; anything that fails verification is
// reported as itself.
func (s *Store) CheckKubeconfig(name string) (string, error) {
	dir, err := s.walk([]string{clustersDir, name}, false)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, kubeconfigName)
	if err := fscheck.CheckPrivateFile(path); err != nil {
		return "", err
	}
	return path, nil
}

// requireMarker refuses trees that do not carry a valid state marker:
// recursive removal is restricted to trees kind-ocp can prove are its
// own.
func requireMarker(root string) error {
	found, err := readMarker(root)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf(
			"%s carries no %s; it is not recognized as kind-ocp state — kind-ocp will not remove it; if it is not needed, remove it manually",
			root, markerName)
	}
	return nil
}

// openRootDir takes an open handle on the directory a walk just
// verified — the pin a removal holds for its lifetime. An inode with
// an open reference cannot be reassigned, so whatever later sits at
// the pinned path can be compared against the held directory
// (os.SameFile) and told apart from it, even on a filesystem that
// recycles inode numbers.
func openRootDir(resolved string) (*os.File, error) {
	f, err := os.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("holding the state directory %s open: %w", resolved, err)
	}
	return f, nil
}

// Removal is the state half of one delete operation: the verified tree
// its record reads and its cleanup are pinned to — by path and by an
// open handle on the directory itself.
//
// RemovableRoot starts it before any lifecycle side effect. When state
// exists, the tree verified then is the tree every later step acts on:
// a configured state root that no longer resolves to exactly it is a
// refusal before any further write. When no state exists, the removal
// holds no root, reads hold nothing, and the cleanup removes nothing —
// state that appears mid-delete is never adopted.
//
// The pin is the directory, not the name: before every tree read,
// before every cluster deletion (CheckPinned), and before the cleanup,
// the held handle is compared (os.SameFile) with whatever currently
// sits at the pinned path. A rename carries
// identity along; a replacement at the same path is a refusal, and so
// is a pinned root that went missing — recreating it would strand the
// original, credentials included, wherever it was moved to. The
// caller owns the handle's lifetime: Close releases it, and the delete
// operation must call it on every return path. The pin makes a
// replacement detectable, not impossible; callers should serialize
// create and delete for the same prefix.
type Removal struct {
	store *Store
	root  string
	// rootDir is the open handle on the root directory this removal
	// verified; nil after Close. While open, its identity cannot be
	// reassigned, so a replacement at the pinned path is a refusal
	// (see openRootDir).
	rootDir *os.File
}

// Root returns the resolved tree this removal is pinned to — "" when
// no state existed when it started.
func (r *Removal) Root() string { return r.root }

// Close releases the removal's handle on its pinned directory. It is
// safe to call on a removal that never held one (no state existed) and
// more than once; after it, the removal's further steps are refused
// instead of silently losing their pin. The delete operation calls it
// on every return path.
func (r *Removal) Close() error {
	if r.rootDir == nil {
		return nil
	}
	err := r.rootDir.Close()
	r.rootDir = nil
	return err
}

// RemovableRoot verifies that the per-prefix state directory is either
// absent (a removal with no root) or verifiably kind-ocp state, and
// returns the delete operation pinned to the resolved root — holding
// the verified directory open until the operation's Close. The boundary
// check happens before any lifecycle side effect.
func (s *Store) RemovableRoot() (*Removal, error) {
	resolved, err := s.walk(nil, false)
	if errors.Is(err, fs.ErrNotExist) {
		return &Removal{store: s}, nil
	}
	if err != nil {
		return nil, err
	}
	// The pin is taken as close behind verification as it can be, so
	// the marker check runs with the directory already held.
	f, err := openRootDir(resolved)
	if err != nil {
		return nil, err
	}
	if err := requireMarker(resolved); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Removal{store: s, root: resolved, rootDir: f}, nil
}

// requirePinnedResolution verifies that the configured state root still
// resolves to exactly root — the tree an operation verified and is
// pinned to. A root that resolves elsewhere, or no longer resolves at
// all, is a refusal before any further write.
func (s *Store) requirePinnedResolution(root string) error {
	now, err := s.walk(nil, false)
	switch {
	case err == nil && now == root:
		return nil
	case err == nil:
		return fmt.Errorf(
			"state root %s now resolves to %s, not the %s verified at the start of this operation — kind-ocp will not act on a tree it did not verify; point the state root back and re-run",
			s.root, now, root)
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf(
			"state root %s no longer resolves — this operation is pinned to the tree %s it verified and will not act on any other; point the state root back and re-run",
			s.root, root)
	default:
		return fmt.Errorf("state root %s no longer verifies: %w", s.root, err)
	}
}

// Tree is one create or verify operation's binding of the state tree:
// the verified root its record reads and cache publishes are pinned to,
// resolved once by OpenTree. Every step below resolves through the
// pinned root — never through the configured state root again, so an
// ancestor alias re-pointed mid-operation cannot move a record read
// onto another tree's records or a publish into another tree's cache —
// and every write first re-checks that the configured state root still
// resolves to exactly the pinned root, refusing with both trees named
// when it does not. This is delete's Removal discipline (held handle
// aside: create and verify publish into the tree, so the pin is the
// resolved path plus the re-check, and the refusal stops the write
// instead of a destructive handoff). Records approved and bytes
// published through one Tree always describe the same tree.
type Tree struct {
	store *Store
	root  string
}

// OpenTree resolves the store root through the configured state root,
// creating missing components (0700, marker included), and returns the
// operation pinned to the resolved root. The configured state root must
// keep resolving to that root for every later step of the operation.
func (s *Store) OpenTree() (*Tree, error) {
	resolved, err := s.walk(nil, true)
	if err != nil {
		return nil, err
	}
	return &Tree{store: s, root: resolved}, nil
}

// Root returns the resolved store root this tree is pinned to.
func (t *Tree) Root() string { return t.root }

// requirePinned refuses the step when the configured state root no
// longer resolves to exactly the pinned root.
func (t *Tree) requirePinned() error {
	return t.store.requirePinnedResolution(t.root)
}

// KubeconfigPath ensures the cluster's state directory below the pinned
// root and returns the fully-resolved kubeconfig path to hand the
// provider, preflighted as a write target like the store method's
// (KubeconfigPath's policy). The path is pinned: it never resolves
// through the configured state root again.
func (t *Tree) KubeconfigPath(name string) (string, error) {
	if err := t.requirePinned(); err != nil {
		return "", err
	}
	dir, err := t.store.walkResolved(t.root, []string{clustersDir, name}, true)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, kubeconfigName)
	if err := fscheck.CheckWriteTarget(path); err != nil {
		return "", err
	}
	return path, nil
}

// Record returns the cluster's record read through the pinned tree.
// found is false when no record exists; that is not an error. The read
// resolves through the pinned root only, so a state root re-pointed
// mid-operation cannot swap the record under the checks that gate a
// publish.
func (t *Tree) Record(name string) (rec Record, found bool, err error) {
	dir, err := t.store.walkResolved(t.root, []string{clustersDir, name}, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Record{}, false, nil
		}
		return Record{}, false, err
	}
	return readRecordIn(dir)
}

// WriteRecord persists the record through the pinned tree, refusing
// first when the configured state root no longer resolves to the pinned
// root: a re-pointed ancestor alias must stop the operation's writes,
// not redirect them into a tree the operation never verified. The write
// itself is the store method's shape (0600, staged and renamed).
func (t *Tree) WriteRecord(rec Record) error {
	if err := t.requirePinned(); err != nil {
		return err
	}
	dir, err := t.store.walkResolved(t.root, []string{clustersDir, rec.Name}, true)
	if err != nil {
		return err
	}
	return writeRecordIn(dir, rec)
}

// PublishKubeconfig installs src — a kubeconfig the provider wrote
// elsewhere and this operation verified against the record read through
// the same pinned tree — as the cluster's cached kubeconfig. It is the
// only path by which provider output becomes tree content (the store's
// publish gate, §3.4 of the design), and it refuses before any write
// when the configured state root no longer resolves to the pinned
// root: the bytes being published were approved against the pinned
// tree's record, and a state root re-pointed since must not carry them
// into another tree whose record never approved them.
func (t *Tree) PublishKubeconfig(name string, src string) error {
	if err := t.requirePinned(); err != nil {
		return err
	}
	dir, err := t.store.walkResolved(t.root, []string{clustersDir, name}, true)
	if err != nil {
		return err
	}
	return publishKubeconfigIn(name, dir, src)
}

// Record returns the cluster's record read through the tree this
// removal is pinned to. found is false when no record exists; that is
// not an error. The read is pinned and read-only: a removal with no
// root (no state existed) holds no records, and the tree is checked
// against the held handle first — a replaced or gone root is a
// refusal, never a silent switch to whatever now sits at the pinned
// path. Nothing is created, so a delete that has proven nothing yet
// leaves no state behind.
func (r *Removal) Record(name string) (rec Record, found bool, err error) {
	if r.root == "" {
		return Record{}, false, nil
	}
	if err := r.requirePinnedRoot(); err != nil {
		return Record{}, false, err
	}
	dir, err := r.store.walkResolved(r.root, []string{clustersDir, name}, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Record{}, false, nil
		}
		return Record{}, false, err
	}
	return readRecordIn(dir)
}

// CheckKubeconfig verifies the cluster's kubeconfig through the tree
// this removal is pinned to and returns its fully-resolved path. It
// never creates anything, so reading a cluster's identity before
// deleting it leaves no state behind. A missing chain or file is an
// error wrapping fs.ErrNotExist.
func (r *Removal) CheckKubeconfig(name string) (string, error) {
	if r.root == "" {
		return "", fmt.Errorf("no kind-ocp state tree to read %s's kubeconfig from: %w", name, fs.ErrNotExist)
	}
	if err := r.requirePinnedRoot(); err != nil {
		return "", err
	}
	dir, err := r.store.walkResolved(r.root, []string{clustersDir, name}, false)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, kubeconfigName)
	if err := fscheck.CheckPrivateFile(path); err != nil {
		return "", err
	}
	return path, nil
}

// KubeconfigNames returns the names of every cluster directory in the
// tree this removal is pinned to that holds a kubeconfig file, sorted
// by name — the read-only enumeration behind the empty-daemon probe,
// pinned the same way: a removal with no root holds nothing, and a
// replaced or gone root is a refusal, never a silent switch to
// whatever now sits at the pinned path. The probe reads caches, not
// records: a cache with no record beside it is the interrupted first
// create's shape (create publishes its export before the record
// write, so a run that dies or fails between the two leaves an
// answering cache nothing names), and the `kubeconfig` command's
// export and a lost record's leftover are the same shape — erasing an
// answering cache would remove the only local export of a live
// cluster, so the probe must see it recorded or not. A directory with
// no kubeconfig is skipped: a record whose kubeconfig is absent is
// dead by absence, keeping the genuinely-gone cleanup working when
// the original daemon is down. A record that exists must still pass
// the private-file policy — a shared or symlinked record under the
// tree is a tamper signal, and acting past it could erase records
// behind a live cluster — but it is never decoded: a damaged record
// must not strand a genuinely-gone tree behind a JSON error
// (candidate ownership still reads records strictly; see Record).
func (r *Removal) KubeconfigNames() ([]string, error) {
	if r.root == "" {
		return nil, nil
	}
	if err := r.requirePinnedRoot(); err != nil {
		return nil, err
	}
	clusters, err := r.store.walkResolved(r.root, []string{clustersDir}, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(clusters)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir, err := r.store.walkResolved(r.root, []string{clustersDir, e.Name()}, false)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if err := fscheck.CheckPrivateFile(filepath.Join(dir, recordName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if _, err := os.Lstat(filepath.Join(dir, kubeconfigName)); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		out = append(out, e.Name())
	}
	// os.ReadDir returns entries sorted by name, so out is sorted.
	return out, nil
}

// CheckPinned verifies, without reading or creating anything, that the
// tree this removal is pinned to is still the one every later step
// acts on: the pinned path must still hold the held directory, and the
// configured state root must still resolve to it. Delete calls it
// immediately before each destructive handoff, so a tree replaced or
// re-pointed while the operation was between reads stops the run
// before the handoff — the cleanup's own refusal would arrive only
// after the clusters are already gone. A removal that holds no root
// (no state existed) pins nothing and passes.
func (r *Removal) CheckPinned() error {
	if r.root == "" {
		return nil
	}
	if err := r.requirePinnedRoot(); err != nil {
		return err
	}
	return r.store.requirePinnedResolution(r.root)
}

// requirePinnedRoot verifies, immediately before a tree read or the
// cleanup, that the directory at the pinned root is still the one this
// removal verified. A root that is gone is a refusal — the step will
// not recreate the tree it is pinned to, because the original would
// survive the cleanup unrecognized. A different directory at the same
// path is a refusal too.
func (r *Removal) requirePinnedRoot() error {
	cur, err := os.Lstat(r.root)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf(
			"the state directory %s this operation is pinned to is gone — kind-ocp will not recreate it; re-run the operation",
			r.root)
	}
	if err != nil {
		return fmt.Errorf("checking the state directory %s: %w", r.root, err)
	}
	return r.requireSameEntry(cur)
}

// requireSameEntry refuses a directory at the pinned root that is not
// the one this removal's handle holds: os.SameFile compares the held
// directory with the pinned path's current entry — a rename does not
// disturb it, and a replacement never passes while the handle is open.
func (r *Removal) requireSameEntry(cur os.FileInfo) error {
	if r.rootDir == nil {
		return fmt.Errorf("the removal's handle on the state directory %s is closed; the operation is finished — re-run it", r.root)
	}
	pinned, err := r.rootDir.Stat()
	if err != nil {
		return fmt.Errorf("checking the state directory %s this operation is pinned to: %w", r.root, err)
	}
	if !os.SameFile(pinned, cur) {
		return fmt.Errorf(
			"the directory at %s is not the kind-ocp state tree this operation verified — it was replaced; kind-ocp will not act on it; re-run the operation",
			r.root)
	}
	return nil
}

// Remove removes the tree this removal is pinned to — never a different
// one. It does not end the operation: a refusal leaves the pin in place,
// so the caller can fix what the refusal named and call Remove again;
// releasing the pin is the caller's job (Close).
//
// The pinned tree is identified before anything else: already gone means
// nothing to remove (a no-op, never a recreation), and a different
// directory at the pinned path is a refusal that leaves every tree in
// place — removing the replacement would report success while erasing
// state this removal never verified. The configured state root must
// also still resolve to exactly the pinned tree. A removal that never
// held a root (no state existed) removes nothing. The tree is
// re-verified — chain, policies, and marker — immediately before the
// removal; those steps are sequential, not atomic, so a substitution
// between them is caught by the held handle at the next step, never
// prevented here.
func (r *Removal) Remove() error {
	if r.root == "" {
		return nil
	}
	cur, err := os.Lstat(r.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // the pinned tree is already gone; nothing to remove
	}
	if err != nil {
		return err
	}
	if err := r.requireSameEntry(cur); err != nil {
		return err
	}
	if err := r.store.requirePinnedResolution(r.root); err != nil {
		return err
	}
	if _, err := r.store.walkResolved(r.root, nil, false); err != nil {
		return err
	}
	if err := requireMarker(r.root); err != nil {
		return err
	}
	if err := os.RemoveAll(r.root); err != nil {
		return fmt.Errorf("removing state dir %s: %w", r.store.root, err)
	}
	return nil
}

// ensureMarker makes sure the store root carries a valid state marker. A
// present but unreadable, malformed, or foreign marker is an error, not a
// rewrite: a tree kind-ocp cannot prove its own is one it must not touch.
func ensureMarker(root string) error {
	found, err := readMarker(root)
	if err != nil || found {
		return err
	}
	// No marker: only an empty root may be adopted.
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("inspecting %s: %w", root, err)
	}
	if len(entries) != 0 {
		return fmt.Errorf(
			"%s exists but is not kind-ocp state (no %s and not empty); kind-ocp will not write into it — remove it, or point the state root elsewhere",
			root, markerName)
	}
	if err := writeMarker(root); err != nil {
		return fmt.Errorf("writing the state marker in %s: %w", root, err)
	}
	return nil
}

// readMarker reads and validates the state marker in root. found is
// false without an error when no marker exists; a present but
// unreadable, malformed, or foreign marker is an error. Only the "tool"
// field is interpreted — every other field, whatever shape it carries,
// is ignored.
func readMarker(root string) (found bool, err error) {
	path := filepath.Join(root, markerName)
	if err := fscheck.CheckPrivateFile(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var m marker
	if err := json.Unmarshal(b, &m); err != nil {
		return false, fmt.Errorf("parsing %s: %w", path, err)
	}
	if m.Tool != "kind-ocp" {
		return false, fmt.Errorf("%s does not identify kind-ocp state (tool %q)", path, m.Tool)
	}
	return true, nil
}

// writeMarker creates the state marker (0600). A concurrent writer that
// got there first is fine as long as its marker is valid.
func writeMarker(root string) error {
	b, err := json.Marshal(marker{Tool: "kind-ocp"})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(root, markerName), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if !os.IsExist(err) {
			return err
		}
		_, err = readMarker(root)
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
