package platformobjects

import (
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// UpstreamArguments reads one managed argument field
// (apiServerArguments, extendedArguments) from an operator's rendered
// default configuration and returns it as the map of argument name to
// its values that the platform-objects ConfigMap blobs embed.
//
// The values are coerced to the strings the real types use — "true" for
// booleans, decimals for numbers — and anything else (a null, a nested
// object) is refused: it is not the shape the ConfigMap carries, and
// guessing a rendering for it would silently change what the layer
// applies.
//
// The function lives here, next to the pins it interprets, because two
// tools need the exact same reading of an upstream defaultconfig:
// tools/regenerate splices the field's value into the committed asset,
// and tools/check-pins compares the committed value against the
// upstream one. One implementation, so the two can never disagree about
// what the upstream content is — a checker with its own coercion would
// report false drift (or miss real drift) the moment the two readings
// diverged.
//
// repo, commit, and sourcePath name the provenance in error messages
// only; callers pass their own addressing (regenerate the pinned commit,
// check-pins also the HEAD fetch).
func UpstreamArguments(config []byte, repo, commit, sourcePath, field string) (map[string][]string, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(config, &doc); err != nil {
		return nil, fmt.Errorf("parsing %s@%s %s: %w", repo, commit, sourcePath, err)
	}
	raw, ok := doc[field]
	if !ok {
		return nil, fmt.Errorf("%s@%s %s carries no %q field (has the upstream schema changed?)", repo, commit, sourcePath, field)
	}
	arguments, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s@%s %s: %q is a %T, want a map of argument names to value lists", repo, commit, sourcePath, field, raw)
	}
	out := make(map[string][]string, len(arguments))
	for name, values := range arguments {
		list, ok := values.([]any)
		if !ok {
			return nil, fmt.Errorf("%s@%s %s: argument %q is a %T, want a list of values", repo, commit, sourcePath, name, values)
		}
		strs := make([]string, 0, len(list))
		for _, v := range list {
			s, err := coerceArgumentValue(v)
			if err != nil {
				return nil, fmt.Errorf("%s@%s %s: argument %q: %w", repo, commit, sourcePath, name, err)
			}
			strs = append(strs, s)
		}
		out[name] = strs
	}
	return out, nil
}

// coerceArgumentValue renders one upstream argument value as the string
// the ConfigMap's map[string][]string shape carries.
func coerceArgumentValue(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case bool:
		return strconv.FormatBool(x), nil
	case int:
		return strconv.Itoa(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), nil
	default:
		return "", fmt.Errorf("value %v is a %T, not a scalar with a string rendering", v, v)
	}
}

// SCCsAsset renders the full sccs.yaml content from the two pinned SCC
// manifests: the hand-authored header, then restricted-v2 and
// privileged verbatim, in that fixed order, separated by one document
// separator.
//
// Like UpstreamArguments, it lives here because two tools need the
// exact same layout: tools/regenerate writes the asset through it, and
// tools/check-pins compares the committed asset against it — one
// definition, so the checker can never accept (or flag) a layout the
// writer would not produce. The comparison is whole-file: any
// difference from what the pinned bytes produce — a prepended or
// edited document, a hand-edited header line, a stale pin reference —
// is content the writer would rewrite.
func SCCsAsset(restricted, privileged []byte) []byte {
	return []byte(sccsHeader() + string(restricted) + "---\n" + string(privileged))
}

// sccsHeader renders the hand-authored header of sccs.yaml, including
// the pins it was regenerated from. It is a constant of this package,
// not extracted from the previous file, so it survives even if
// sccs.yaml is deleted or corrupted.
func sccsHeader() string {
	var b strings.Builder
	b.WriteString("# Real SecurityContextConstraints, verbatim from cluster-kube-apiserver-operator's\n")
	b.WriteString("# bootkube bindata (the manifests OpenShift itself installs), at the pinned\n")
	b.WriteString("# commit below. The platform-objects layer installs these with create\n")
	b.WriteString("# semantics, never an apply: the real SecurityContextConstraints CRD requires\n")
	b.WriteString("# twelve top-level fields, five of them nullable — priority,\n")
	b.WriteString("# allowedCapabilities, defaultAddCapabilities, requiredDropCapabilities, and\n")
	b.WriteString("# volumes — which must stay PRESENT even when null, and an apply-path merge\n")
	b.WriteString("# strips explicit `key: null` fields, which then fails CRD validation\n")
	b.WriteString("# (\"missing required field\"). A plain create sends the object as-is, nulls\n")
	b.WriteString("# included; a re-run deletes and recreates. See the layer's package comment.\n")
	b.WriteString("#\n")
	b.WriteString("# Regenerated by tools/regenerate -- do not hand-edit. Source:\n")
	fmt.Fprintf(&b, "# cluster-kube-apiserver-operator@%s\n", KubeAPIServerOperatorCommit)
	fmt.Fprintf(&b, "#   %s\n", fmt.Sprintf(UpstreamSCCPathTemplate, "restricted-v2"))
	fmt.Fprintf(&b, "#   %s\n", fmt.Sprintf(UpstreamSCCPathTemplate, "privileged"))
	b.WriteString("\n")
	return b.String()
}
