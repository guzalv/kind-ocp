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

// consumerActionPins are the pin values read from the consumer
// GitHub Actions' YAML — the enforcing locations of the two excluded
// inventory entries' pins (the kind-ocp release both actions install,
// the Go toolchain, and the SHA-pinned third-party actions). Read,
// never duplicated, so a bump in the YAML reaches the report without
// a tool change.
type consumerActionPins struct {
	// kindOCPRelease and goVersion carry one entry per composite
	// action, in the order the files were read.
	kindOCPRelease []inputDefault
	goVersion      []inputDefault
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

// readConsumerActionPins reads the two composite actions' input
// defaults and the remote action references of all three files. A
// missing file, an unparseable YAML document, or an action without
// the pinned input defaults is a structural failure: the enforcing
// location of a reported pin is gone or reshaped, and the report
// cannot be produced honestly.
func readConsumerActionPins(create, delete, selfTest string) (consumerActionPins, error) {
	var pins consumerActionPins
	for _, file := range []string{create, delete} {
		var a actionYAML
		if err := readYAML(file, &a); err != nil {
			return pins, err
		}
		kindOCP, ok := a.Inputs["kind_ocp_version"]
		if !ok || kindOCP.Default == "" {
			return pins, fmt.Errorf("%s: the kind_ocp_version input has no default; the kind-ocp release pin moved (run from the repository root, or via make check-pins)", file)
		}
		goVersion, ok := a.Inputs["go_version"]
		if !ok || goVersion.Default == "" {
			return pins, fmt.Errorf("%s: the go_version input has no default; the Go toolchain pin moved (run from the repository root, or via make check-pins)", file)
		}
		pins.kindOCPRelease = append(pins.kindOCPRelease, inputDefault{value: kindOCP.Default, file: file})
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
