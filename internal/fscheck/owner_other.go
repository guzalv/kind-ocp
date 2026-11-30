//go:build !unix

package fscheck

import "os"

// Ownership has no portable representation here, so the ownership half
// of the policy is skipped; the mode and symlink checks still apply.
// kind-ocp's supported runtimes (macOS, Linux) are all unix.

func ownedByCurrentUser(_ string, _ os.FileInfo) error { return nil }

func ownedByUserOrRoot(_ string, _ os.FileInfo) error { return nil }
