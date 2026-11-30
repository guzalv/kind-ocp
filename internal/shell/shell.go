// Package shell renders command lines that kind-ocp prints for humans
// to copy and paste: a rendered argument must reassemble to the exact
// original word under any POSIX shell.
package shell

import (
	"regexp"
	"strings"
)

// safeWord matches the characters that carry no meaning to a POSIX
// shell in an unquoted word.
var safeWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// Quote renders s as a single POSIX shell word: shell-safe words pass
// through unchanged; anything else is single-quoted with embedded
// quotes escaped. The result parses back to exactly s.
func Quote(s string) string {
	if s != "" && safeWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
