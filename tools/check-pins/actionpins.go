package main

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// inputDefault is one composite-action input default: the pin value
// and the file that enforces it.
type inputDefault struct {
	value string
	file  string
}

// actionUse is one remote action reference (`uses:`) with the files
// that pin it. Local uses (./… paths) are this repository's own
// actions, not pinned external inputs, and are never collected.
type actionUse struct {
	ref   string // repo@ref, e.g. actions/setup-go@d8cbb804…
	files []string
}

// consumerActionPins are the pin values the two excluded inventory
// entries report: the kind-ocp release from the repository-root
// VERSION file (the single source the actions resolve an empty
// kind_ocp_version input from at run time), and the toolchain pins
// from the consumer GitHub Actions' YAML. Read, never duplicated,
// so a bump in the enforcing files reaches the report without a
// tool change.
type consumerActionPins struct {
	// kindOCPVersion is the release tag the VERSION file carries.
	kindOCPVersion string
	// goVersion carries one entry per composite action, in the
	// order the files were read.
	goVersion []inputDefault
	// actionUses carries one entry per distinct remote reference, in
	// first-seen order, with every file that pins it.
	actionUses []actionUse
}

// actionYAML is the subset of a composite action's schema the tool
// reads: the input defaults and the steps' action references. yaml.v3
// ignores the fields this struct does not name.
type actionYAML struct {
	Inputs map[string]struct {
		Default string `yaml:"default"`
	} `yaml:"inputs"`
	Runs struct {
		Steps []struct {
			Uses string `yaml:"uses"`
		} `yaml:"steps"`
	} `yaml:"runs"`
}

// workflowYAML is the subset of a workflow's schema the tool reads:
// every job's steps' action references.
type workflowYAML struct {
	Jobs map[string]struct {
		Steps []struct {
			Uses string `yaml:"uses"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

// readConsumerActionPins reads the repository-root VERSION file, the
// two composite actions' input defaults, and the remote action
// references of all three YAML files. A missing or unreadable file,
// an unparseable YAML document, a VERSION file that is not exactly
// one release-tag token, an action without the kind_ocp_version
// input, an action whose kind_ocp_version input carries a default
// (the VERSION file is the single source; a YAML default would
// shadow it for unset inputs), or an action without the pinned
// go_version default is a structural failure: the report cannot be
// produced honestly.
func readConsumerActionPins(version, create, delete, selfTest string) (consumerActionPins, error) {
	var pins consumerActionPins
	resolved, err := readVersionFile(version)
	if err != nil {
		return pins, err
	}
	pins.kindOCPVersion = resolved
	for _, file := range []string{create, delete} {
		var a actionYAML
		if err := readYAML(file, &a); err != nil {
			return pins, err
		}
		kindOCP, ok := a.Inputs["kind_ocp_version"]
		if !ok {
			return pins, fmt.Errorf("%s: the kind_ocp_version input is missing; the explicit override is the action's contract (run from the repository root, or via make check-pins)", file)
		}
		if kindOCP.Default != "" {
			return pins, fmt.Errorf("%s: the kind_ocp_version input must declare no default (got %q) — the repository-root VERSION file is the single source, and a YAML default would shadow it for unset inputs", file, kindOCP.Default)
		}
		goVersion, ok := a.Inputs["go_version"]
		if !ok || goVersion.Default == "" {
			return pins, fmt.Errorf("%s: the go_version input has no default; the Go toolchain pin moved (run from the repository root, or via make check-pins)", file)
		}
		pins.goVersion = append(pins.goVersion, inputDefault{value: goVersion.Default, file: file})
		pins.collectUses(file, a.Runs.Steps)
	}

	var wf workflowYAML
	if err := readYAML(selfTest, &wf); err != nil {
		return pins, err
	}
	// Job order is map-iteration-random; sort the job names so the
	// collected uses are deterministic.
	jobs := make([]string, 0, len(wf.Jobs))
	for name := range wf.Jobs {
		jobs = append(jobs, name)
	}
	slices.Sort(jobs)
	for _, name := range jobs {
		pins.collectUses(selfTest, wf.Jobs[name].Steps)
	}
	return pins, nil
}

// collectUses records the remote action references of one file's
// steps. A reference already seen in another file extends that
// entry's file list instead of adding a duplicate line.
func (p *consumerActionPins) collectUses(file string, steps []struct {
	Uses string `yaml:"uses"`
}) {
	for _, step := range steps {
		if step.Uses == "" || strings.HasPrefix(step.Uses, "./") {
			continue
		}
		found := false
		for i, u := range p.actionUses {
			if u.ref == step.Uses {
				if !slices.Contains(u.files, file) {
					p.actionUses[i].files = append(p.actionUses[i].files, file)
				}
				found = true
				break
			}
		}
		if !found {
			p.actionUses = append(p.actionUses, actionUse{ref: step.Uses, files: []string{file}})
		}
	}
}

// readYAML reads and decodes one YAML document.
func readYAML(path string, out any) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading %s (run from the repository root, or via make check-pins): %w", path, err)
	}
	if err := yaml.Unmarshal(body, out); err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	return nil
}

// readVersionFile reads the repository-root VERSION file — the
// single source of the kind-ocp release the consumer actions
// install, the value an empty kind_ocp_version input resolves at
// run time. The accepted shape is one release-tag token with at
// most one terminal LF — the same bytes lib.sh's ko_resolve_version
// accepts, so the report line and the runtime default cannot
// disagree. Anything else — a missing, unreadable, blank,
// multiline, CR-carrying, NUL-carrying, or non-token file — is a
// structural failure naming the file and the run-from-root remedy:
// the report's kind-ocp release line could not be read honestly.
func readVersionFile(path string) (string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading %s (run from the repository root, or via make check-pins): %w", path, err)
	}
	// One terminal LF is the file's, not a second line; a second
	// one stays and fails the one-line check below.
	v := string(body)
	if strings.HasSuffix(v, "\n") {
		v = v[:len(v)-1]
	}
	if v == "" || strings.ContainsAny(v, "\n\r") || !isReleaseTagToken(v) {
		return "", fmt.Errorf("%s: the VERSION file must carry exactly one release-tag token (letters, digits, and . _ ~ ^ + < > / = -, one URL path, one line; run from the repository root, or via make check-pins)", path)
	}
	return v, nil
}

// isReleaseTagToken mirrors the guards the actions hold the resolved
// VERSION value to (lib.sh's ko_require_version_token and
// ko_require_release_tag): one token of the version charset that is
// also one URL path. The same rule at report time and at run time —
// no stricter, so no legitimate tag shape false-fails, and no
// weaker.
func isReleaseTagToken(v string) bool {
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("._~^+<>/=-", r)) {
			return false
		}
	}
	slashed := "/" + v + "/"
	return !strings.Contains(slashed, "/./") &&
		!strings.Contains(slashed, "/../") &&
		!strings.Contains(slashed, "//")
}
