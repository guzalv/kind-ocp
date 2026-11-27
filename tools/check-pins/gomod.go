package main

import (
	"fmt"
	"strings"
)

// kindLibraryVersion reads the sigs.k8s.io/kind requirement from the
// module's go.mod — the enforcing location of the kind library pin
// (the node image's source policy tracks the two together). Only
// require directives count: exclude and replace lines that name the
// module are not requirements, and a replace placed before the
// require block must not shadow the requirement. Both require forms
// are accepted: the block entry "\tmod v1" and the single-line
// "require mod v1"; trailing comments are ignored.
func kindLibraryVersion(gomod string) (string, error) {
	const module = "sigs.k8s.io/kind"
	inBlock := false
	for _, line := range strings.Split(gomod, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch {
		case inBlock && fields[0] == ")":
			inBlock = false
		case inBlock && fields[0] == module:
			if len(fields) < 2 {
				continue
			}
			return fields[1], nil
		case !inBlock && fields[0] == "require":
			if len(fields) >= 3 && fields[1] == module {
				return fields[2], nil
			}
			if len(fields) == 2 && fields[1] == "(" {
				inBlock = true
			}
		}
	}
	return "", fmt.Errorf("go.mod carries no sigs.k8s.io/kind requirement")
}
