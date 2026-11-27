package platformobjects

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/guzalv/kind-ocp/internal/kube"
)

// Bounds on one upstream YAML document this package reads. The read is
// shared by tools/regenerate (fetched at the pinned commits) and
// tools/check-pins (also fetched at upstream HEAD, whatever a 200
// response there carries), so the bounds live with it. The managed
// files are small rendered configurations — the largest recorded today
// is the 7 KB kube-apiserver defaultconfig (254 parse nodes, 8 levels
// deep, at most 46 keys in one mapping) — and every bound below keeps
// at least an order of magnitude of headroom over those measurements
// while making the parse-and-decode work a function of the bounds, not
// of what an endpoint serves:
//
//   - the size cap bounds the parse itself (linear time, and
//     gopkg.in/yaml.v3 refuses nesting past 10,000 levels on its own,
//     which the cap keeps comfortably stack-safe);
//   - the tree walk below bounds what the map decode may be asked to
//     do: gopkg.in/yaml.v3 checks duplicate mapping keys pairwise when
//     decoding into a map — quadratic in the mapping's breadth, with
//     one retained diagnostic per matching pair — and expands anchor
//     aliases by multiplication, so the walk refuses duplicates,
//     aliases, non-scalar keys, and over-broad or over-deep shapes
//     before the decode runs. A body of repeated keys under these
//     bounds costs at most ~500k string comparisons at the decode;
//     without them, a 40 KB body of repeated keys already costs
//     billions (measured: 3.6 s and ~32M retained diagnostics), and
//     the 16 MiB HTTP cap alone never stops it.
//
// A document a bound refuses is an error like any other unreadable
// input: regenerate refuses it, and check-pins classifies it unknown —
// never drift, and never a failed run. The bounds also make the decode
// cheap enough (single-digit milliseconds at the caps) that
// interrupting it from the run context is unnecessary.
const (
	// maxUpstreamYAMLBytes caps one upstream YAML document before it
	// is parsed. 256 KiB is ~37× the largest managed file today.
	maxUpstreamYAMLBytes = 256 << 10

	// maxUpstreamYAMLDepth caps document nesting. Real depth is at
	// most 8 today.
	maxUpstreamYAMLDepth = 64

	// maxUpstreamYAMLKeys caps one mapping's key count. The largest
	// real mapping carries 46 keys today.
	maxUpstreamYAMLKeys = 1024

	// maxUpstreamYAMLNodes caps the whole document tree. The largest
	// real document parses to 254 nodes today.
	maxUpstreamYAMLNodes = 8192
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
// The document is read through parseBoundedYAML, so the bounds above
// apply to both consumers.
//
// repo, commit, and sourcePath name the provenance in error messages
// only; callers pass their own addressing (regenerate the pinned commit,
// check-pins also the HEAD fetch).
func UpstreamArguments(config []byte, repo, commit, sourcePath, field string) (map[string][]string, error) {
	root, err := parseBoundedYAML(config)
	if err != nil {
		return nil, fmt.Errorf("parsing %s@%s %s: %w", repo, commit, sourcePath, err)
	}
	var doc map[string]any
	if err := root.Decode(&doc); err != nil {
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

// parseBoundedYAML reads one YAML document under the bounds documented
// on the constants above and returns the document's root node, its map
// decode left to the caller. The parse happens in two stages on
// purpose: decoding straight into a map (yaml.Unmarshal with a map
// target) runs gopkg.in/yaml.v3's pairwise duplicate-key check and its
// alias expansion inside the decode, where nothing bounds them, while
// decoding into a yaml.Node builds only the tree — which the walk then
// checks against the shape bounds before any map decode runs. Exactly
// one non-null document is accepted: a second document that carries
// content is refused, and null trailing documents (a stream ending in
// a bare separator) are tolerated, the same convention manifest
// decoding uses.
func parseBoundedYAML(doc []byte) (*yaml.Node, error) {
	if len(doc) > maxUpstreamYAMLBytes {
		return nil, fmt.Errorf("the document is %d bytes, past the %d-byte bound", len(doc), maxUpstreamYAMLBytes)
	}
	dec := yaml.NewDecoder(bytes.NewReader(doc))
	var first yaml.Node
	if err := dec.Decode(&first); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the document is empty")
		}
		return nil, fmt.Errorf("parsing the YAML: %w", err)
	}
	for {
		var extra yaml.Node
		err := dec.Decode(&extra)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parsing the YAML: %w", err)
		}
		if !isNullDocument(&extra) {
			return nil, errors.New("carries more than one YAML document")
		}
	}
	if first.Kind != yaml.DocumentNode || len(first.Content) != 1 {
		return nil, errors.New("carries no YAML document")
	}
	root := first.Content[0]
	nodes := 0
	if err := boundYAMLTree(root, 1, &nodes); err != nil {
		return nil, err
	}
	return root, nil
}

// isNullDocument reports whether one decoded document is empty content:
// a single null node, the shape a trailing bare separator produces.
func isNullDocument(n *yaml.Node) bool {
	return n.Kind == yaml.DocumentNode && len(n.Content) == 1 &&
		n.Content[0].Kind == yaml.ScalarNode && n.Content[0].Tag == "!!null"
}

// boundYAMLTree walks one parsed document tree and refuses every shape
// whose later map decoding would not be bounded work: nesting past
// maxUpstreamYAMLDepth, a mapping broader than maxUpstreamYAMLKeys, a
// tree larger than maxUpstreamYAMLNodes, anchor aliases (which decode
// by expansion), non-scalar mapping keys, and duplicate keys (which
// gopkg.in/yaml.v3 checks pairwise during a map decode, retaining one
// diagnostic per matching pair). Once the walk accepts a tree, the
// decode that follows does bounded work: at most
// maxUpstreamYAMLNodes decodes, and at most maxUpstreamYAMLKeys squared
// string comparisons per mapping. The walk recurses at most
// maxUpstreamYAMLDepth levels — it refuses deeper before descending —
// so its own recursion is bounded too.
func boundYAMLTree(n *yaml.Node, depth int, nodes *int) error {
	*nodes++
	if *nodes > maxUpstreamYAMLNodes {
		return fmt.Errorf("carries more than %d parsed nodes", maxUpstreamYAMLNodes)
	}
	if depth > maxUpstreamYAMLDepth {
		return fmt.Errorf("nests deeper than %d levels", maxUpstreamYAMLDepth)
	}
	switch n.Kind {
	case yaml.AliasNode:
		return fmt.Errorf("carries an anchor alias at line %d; aliases decode by expansion and this reader does not expand them", n.Line)
	case yaml.MappingNode:
		if len(n.Content)/2 > maxUpstreamYAMLKeys {
			return fmt.Errorf("carries a mapping with more than %d keys at line %d", maxUpstreamYAMLKeys, n.Line)
		}
		firstLine := make(map[string]int, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode {
				return fmt.Errorf("carries a non-scalar mapping key at line %d", key.Line)
			}
			if line, dup := firstLine[key.Value]; dup {
				return fmt.Errorf("line %d: mapping key %s already defined at line %d", key.Line, valueExcerpt(key.Value), line)
			}
			firstLine[key.Value] = key.Line
		}
	}
	for _, child := range n.Content {
		if err := boundYAMLTree(child, depth+1, nodes); err != nil {
			return err
		}
	}
	return nil
}

// valueExcerpt renders one upstream-derived string for an error
// message: long enough to recognize, short enough that no refused
// document can stretch a diagnostic past the report's needs.
func valueExcerpt(s string) string {
	if len(s) > 48 {
		return s[:48] + "…"
	}
	return s
}

// ValidateSCCManifest validates one fetched SCC manifest the way the
// writer does: exactly one YAML document, a
// security.openshift.io/v1 SecurityContextConstraints carrying the
// expected name, and every top-level field the pinned CRD marks
// required (the same set the layer's Verify reads live, so an upstream
// manifest that drops one fails here instead of in every later create
// run). tools/regenerate refuses a manifest that fails this check, so
// tools/check-pins validates every fetched copy with it before
// comparing bytes: an upstream body that is not the manifest it claims
// to be is an unknown result, never drift, and never a claim that
// regeneration would rewrite the committed asset — regeneration would
// refuse it instead. The read is bounded like UpstreamArguments'.
func ValidateSCCManifest(manifest []byte, wantName string) error {
	root, err := parseBoundedYAML(manifest)
	if err != nil {
		return err
	}
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("the manifest is a %s, want a mapping", nodeKindName(root.Kind))
	}
	for key, want := range map[string]string{
		"apiVersion": "security.openshift.io/v1",
		"kind":       "SecurityContextConstraints",
	} {
		if v := mappingValue(root, key); v == nil || v.Value != want {
			got := ""
			if v != nil {
				got = v.Value
			}
			return fmt.Errorf("the manifest's %s is %q, want %q", key, valueExcerpt(got), want)
		}
	}
	meta := mappingValue(root, "metadata")
	name := ""
	if meta != nil && meta.Kind == yaml.MappingNode {
		if v := mappingValue(meta, "name"); v != nil {
			name = v.Value
		}
	}
	if name != wantName {
		return fmt.Errorf("the manifest is named %q, want %q (has the upstream layout changed?)", valueExcerpt(name), wantName)
	}
	for _, field := range RequiredSCCFields {
		if mappingValue(root, field) == nil {
			return fmt.Errorf("carries no %q field, which the CRD requires (has the upstream manifest changed?)", field)
		}
	}
	return nil
}

// mappingValue returns the value node of one scalar key inside a
// mapping node, or nil when the key is absent or the node is not a
// mapping.
func mappingValue(n *yaml.Node, key string) *yaml.Node {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Kind == yaml.ScalarNode && n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// nodeKindName renders one yaml node kind for an error message.
func nodeKindName(k yaml.Kind) string {
	switch k {
	case yaml.DocumentNode:
		return "document"
	case yaml.SequenceNode:
		return "sequence"
	case yaml.MappingNode:
		return "mapping"
	case yaml.AliasNode:
		return "alias"
	case yaml.ScalarNode:
		return "scalar"
	default:
		return fmt.Sprintf("node of kind %d", int(k))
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

// AssembleSCCsAsset builds the sccs.yaml content from the two pinned
// SCC manifests exactly the way tools/regenerate writes it: each
// manifest validated (ValidateSCCManifest), assembled through
// SCCsAsset, and the assembled stream validated in full. It is the
// writer's own procedure, shared with tools/check-pins, so the weekly
// checker computes the same product — and refuses the same inputs —
// as regeneration itself. Without the stream-level validation a
// manifest that passes the per-manifest gate alone can still break
// the assembled asset (a lost terminal newline merges the document
// separator into the manifest's last line and produces one
// SecurityContextConstraints instead of two), and a checker comparing
// only raw assembly bytes would then report drift for content
// regeneration refuses to write. Going through this one procedure is
// what makes the checker's claims about regeneration true.
func AssembleSCCsAsset(restricted, privileged []byte) ([]byte, error) {
	if err := ValidateSCCManifest(restricted, "restricted-v2"); err != nil {
		return nil, fmt.Errorf("the restricted-v2 SCC manifest: %w", err)
	}
	if err := ValidateSCCManifest(privileged, "privileged"); err != nil {
		return nil, fmt.Errorf("the privileged SCC manifest: %w", err)
	}
	content := SCCsAsset(restricted, privileged)
	if err := validateSCCStream(content); err != nil {
		return nil, err
	}
	return content, nil
}

// validateSCCStream checks the assembled sccs.yaml content — the bytes
// that would be committed, not just the fetched inputs: exactly the two
// expected SecurityContextConstraints, in order, each carrying every
// top-level field the pinned CRD marks required (the same set the
// layer's Verify reads live, so an upstream manifest that drops one —
// nullable or not — fails here, at regeneration time, instead of in
// every later create run).
func validateSCCStream(content []byte) error {
	objs, err := kube.DecodeManifests(bytes.NewReader(content))
	if err != nil {
		return fmt.Errorf("the assembled SCC stream does not decode: %w", err)
	}
	wantNames := []string{"restricted-v2", "privileged"}
	if len(objs) != len(wantNames) {
		return fmt.Errorf("the assembled SCC stream carries %d objects, want %d", len(objs), len(wantNames))
	}
	for i, obj := range objs {
		if obj.GetAPIVersion() != "security.openshift.io/v1" || obj.GetKind() != "SecurityContextConstraints" {
			return fmt.Errorf("the assembled SCC stream's object %d is a %s %s, want a security.openshift.io/v1 SecurityContextConstraints",
				i+1, obj.GetAPIVersion(), obj.GetKind())
		}
		if obj.GetName() != wantNames[i] {
			return fmt.Errorf("the assembled SCC stream's object %d is %q, want %q", i+1, obj.GetName(), wantNames[i])
		}
		for _, field := range RequiredSCCFields {
			if _, present := obj.Object[field]; !present {
				return fmt.Errorf("the assembled %s SCC carries no %q field, which the CRD requires (has the upstream manifest changed?)", obj.GetName(), field)
			}
		}
	}
	return nil
}
