// Package fscheck enforces kind-ocp's on-disk security boundary.
//
// The state tree holds cluster-admin kubeconfigs, so every file and
// directory kind-ocp trusts must be verifiably private and caller-owned;
// a shared, restored, or tampered tree fails closed here.
//
// Managed entries (the per-prefix state directory and below) must be
// caller-owned, carry no group or other access bits, and not be
// symlinks; on macOS they must carry no extended ACL entries either.
// Ancestors may be shared system directories: caller- or root-owned,
// owner-only writable unless the sticky bit protects entry
// substitution (as on /tmp); ACL entries granting write access beyond
// the mode bits are refused there too, while denying entries and
// read-only grants are tolerated (macOS homes carry a harmless
// "everyone deny delete" entry), and ancestors are used through their
// symlink-resolved targets. On Linux the POSIX ACL mask is the mode's
// group bits, so the mode policy already covers ACLs there.
package fscheck

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/stackrox/kind-ocp/internal/shell"
)

// CheckPrivateFile verifies that path is a regular file, owned by the
// current user, with no group or other access bits and no extended ACL
// entries where ACLs can outdo the mode bits (macOS; on Linux the ACL
// mask is the mode's group bits) — the policy for every credential file
// kind-ocp reads or returns. A missing path is reported as an error
// wrapping fs.ErrNotExist.
func CheckPrivateFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err := checkPrivateFileInfo(path, info); err != nil {
		return err
	}
	return checkManagedACL(path)
}

// CheckWriteTarget verifies that path is safe to (re)write as a private
// credential: either absent, or already passing CheckPrivateFile.
// Writers that merge into or truncate an existing destination (kind's
// kubeconfig writer among them) must be handed a path that passes this
// check first, so they cannot be made to follow a symlink or rewrite a
// shared file.
func CheckWriteTarget(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := checkPrivateFileInfo(path, info); err != nil {
		return err
	}
	return checkManagedACL(path)
}

// checkPrivateFileInfo applies the mode, ownership, and type checks
// shared by every managed-file policy.
func checkPrivateFileInfo(path string, info os.FileInfo) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is a %s, not a regular file", path, kindOf(info))
	}
	if err := ownedByCurrentUser(path, info); err != nil {
		return err
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s has mode %04o; group and other access must be off (0600) — fix the permissions, or delete it and let kind-ocp recreate it", path, perm)
	}
	return nil
}

// CheckManagedDir verifies that path is a real directory, owned by the
// current user, with no group or other access bits and no extended ACL
// entries where ACLs can outdo the mode bits (macOS; on Linux the ACL
// mask is the mode's group bits) — the policy for every directory
// kind-ocp creates or trusts inside its state tree. A missing path is
// reported as an error wrapping fs.ErrNotExist.
func CheckManagedDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is a %s, not a directory", path, kindOf(info))
	}
	if err := ownedByCurrentUser(path, info); err != nil {
		return err
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s has mode %04o; group and other access must be off (0700) — fix the permissions, or delete it and let kind-ocp recreate it", path, perm)
	}
	return checkManagedACL(path)
}

// ErrUnsafeAncestor is wrapped by the ancestor policy's refusals of a
// writable, non-sticky directory: a directory above the managed region
// whose permissions would let another local user substitute or race the
// entries kind-ocp's safety depends on. The refusal's message names the
// chmod remedy; a caller can use the sentinel to offer pointing the
// state root at a private location instead.
var ErrUnsafeAncestor = errors.New("unsafe ancestor directory")

// CheckAncestorDir verifies that path is usable as an ancestor of the
// state tree: a real directory, owned by the current user or root, and
// writable by no one but its owner unless the sticky bit is set (which
// is what makes /tmp tolerable in the chain). path must already be
// symlink-resolved; a symlink here is an error.
func CheckAncestorDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is a %s, not a directory", path, kindOf(info))
	}
	if err := ownedByUserOrRoot(path, info); err != nil {
		return err
	}
	mode := info.Mode()
	perm := mode.Perm()
	if mode&fs.ModeSticky == 0 {
		// Without the sticky bit, write access for anyone but the
		// owner means another local user can substitute entries. The
		// remedy clears exactly the write bits that are set.
		switch perm & 0o022 {
		case 0o022:
			return fmt.Errorf("%w: %s is group- and world-writable (mode %04o); fix with chmod go-w %s",
				ErrUnsafeAncestor, path, perm, shell.Quote(path))
		case 0o020:
			return fmt.Errorf("%w: %s is group-writable (mode %04o); fix with chmod g-w %s",
				ErrUnsafeAncestor, path, perm, shell.Quote(path))
		case 0o002:
			return fmt.Errorf("%w: %s is world-writable (mode %04o); fix with chmod o-w %s",
				ErrUnsafeAncestor, path, perm, shell.Quote(path))
		}
	}
	return checkAncestorACL(path)
}

// CheckAncestorSymlink verifies a symlink entry the state walk is about
// to resolve and rely on: it must be owned by the current user or root —
// whoever can replace an entry must be trusted. The entry's target is
// the caller's to verify separately.
func CheckAncestorSymlink(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("%s is a %s, not a symlink", path, kindOf(info))
	}
	return ownedByUserOrRoot(path, info)
}

// kindOf names a directory entry for error messages.
func kindOf(info os.FileInfo) string {
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return "symlink"
	case info.IsDir():
		return "directory"
	default:
		return "file"
	}
}
