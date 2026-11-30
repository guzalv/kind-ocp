//go:build unix

package main

import (
	"fmt"
	"os"
	"syscall"
)

// checkValuesLinkCount refuses a values file with more than one name
// (hard link): one of its names may be a file this run rewrites in
// place (a cluster record, a kubeconfig), and the write would replace
// contents the startup check accepted. A file's other names cannot be
// enumerated, so every multiply-linked values file is refused; the
// remedy is an independent copy (cp, not ln).
func checkValuesLinkCount(path string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: the link count of the values file cannot be determined", path)
	}
	if st.Nlink > 1 {
		return fmt.Errorf("the values file %s has %d links: one of its names may be a file this run rewrites in place (a cluster record, a kubeconfig), which would replace its contents after the check accepted them — make an independent copy (cp, not ln) and pass the copy",
			path, st.Nlink)
	}
	return nil
}
