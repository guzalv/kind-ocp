package main

import (
	"fmt"
	"strings"
)

// kindLibraryVersion reads the sigs.k8s.io/kind requirement from the
// module's go.mod — the enforcing location of the kind library pin
// (the node image's source policy tracks the two together). Both
// require forms are accepted: the single-line "require mod v1" and
// the block entry "\tmod v1"; trailing comments are ignored.
func kindLibraryVersion(gomod string) (string, error) {
	for _, line := range strings.Split(gomod, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if fields[len(fields)-2] == "sigs.k8s.io/kind" {
			return fields[len(fields)-1], nil
		}
	}
	return "", fmt.Errorf("go.mod carries no sigs.k8s.io/kind requirement")
}
