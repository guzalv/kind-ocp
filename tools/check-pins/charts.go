package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/stackrox/kind-ocp/examples/stackrox/chartpins"
)

// The StackRox charts source: the chart repository's own index, which
// records every published chart version with the tarball digest Helm
// verifies installs against. The tarballs are never fetched: the
// comparison is the index's digest for the pinned version against the
// recorded SHA-256, the same value the example's fetch verifies the
// tarball bytes against. Three signals, each reported distinctly:
// same-version digest change (the chart was re-published), a semantically
// newer plain X.Y.Z version per chart, and the appVersion pair — the two
// charts are released together per StackRox version, so both the pinned
// entries and the two newest entries must sit on one appVersion.
//
// Newest is determined by semantic comparison across the entry list,
// never by index order (Helm does not guarantee the index's ordering);
// entries whose version is not a plain X.Y.Z are skipped, and an entry
// missing the fields the determination reads refuses the whole
// comparison — an incomplete read never classifies. The index is
// upstream YAML read under a two-stage bounded parse: decoding
// straight into a map would run yaml.v3's duplicate-key check and
// alias expansion inside the decode where nothing bounds them, so the
// tree is built first and walked against shape bounds (see
// platformobjects' upstream.go for the full rationale).
const (
	// The URL builder refuses a repository constant naming any other
	// host structurally.
	chartsIndexHost = "charts.stackrox.io"
	chartIndexFile  = "index.yaml"

	// If the example ever renames a chart, the index lookup reports it
	// as unknown, visibly.
	centralChartName = "stackrox-central-services"
	securedChartName = "stackrox-secured-cluster-services"
)

// Bounds on one chart repository index. The live index is 363 KB,
// 16,557 parse nodes, 8 levels deep, at most 11 keys in one mapping;
// every bound keeps an order of magnitude of headroom while making
// the parse-and-walk a function of the bounds, not of what the
// endpoint serves.
const (
	maxChartIndexBytes = 4 << 20
	maxChartIndexDepth = 32
	maxChartIndexKeys  = 256
	maxChartIndexNodes = 1 << 18
)

var chartsHosts = []string{chartsIndexHost}

// checkCharts binds these from chartpins; the tests pass caller-built
// sets so the structural refusals are testable against broken values.
type chartPins struct {
	repository     string
	centralVersion string
	centralSHA256  string
	securedVersion string
	securedSHA256  string
}

// Error return means broken repo-side pins, which fail the run before
// any request is issued; every upstream problem is an unknown result.
func checkCharts(ctx context.Context, c *boundedClient) (result, error) {
	return checkChartsAgainst(ctx, c, chartPins{
		repository:     chartpins.Repository,
		centralVersion: chartpins.CentralChartVersion,
		centralSHA256:  chartpins.CentralChartSHA256,
		securedVersion: chartpins.SecuredChartVersion,
		securedSHA256:  chartpins.SecuredChartSHA256,
	})
}

// checkCharts with the pin set as a parameter.
func checkChartsAgainst(ctx context.Context, c *boundedClient, pins chartPins) (result, error) {
	indexURL, err := chartsIndexURL(pins.repository)
	if err != nil {
		return result{}, err
	}
	for _, pin := range []struct{ chart, version string }{
		{centralChartName, pins.centralVersion},
		{securedChartName, pins.securedVersion},
	} {
		if _, ok := parseReleaseVersion(pin.version); !ok {
			return result{}, fmt.Errorf("the pinned %s version %q is not a plain X.Y.Z chart version: the newest-version comparison is semantic", pin.chart, pin.version)
		}
	}
	for _, digest := range []struct{ chart, sha string }{
		{centralChartName, pins.centralSHA256},
		{securedChartName, pins.securedSHA256},
	} {
		if !digestHex.MatchString(digest.sha) {
			return result{}, fmt.Errorf("the recorded %s SHA-256 %q is not a full 64-hex-character digest", digest.chart, digest.sha)
		}
	}

	body, err := c.get(ctx, indexURL)
	if err != nil {
		return unknownResult("fetching the chart repository index: %v", err), nil
	}
	root, err := parseBoundedChartIndex(body)
	if err != nil {
		return unknownResult("the chart repository index %v", err), nil
	}
	entries := mappingValue(root, "entries")
	if entries == nil || entries.Kind != yaml.MappingNode {
		return unknownResult("the chart repository index carries no entries mapping — not the Helm index shape the checker reads"), nil
	}

	central, err := chartRecord(entries, centralChartName, pins.centralVersion)
	if err != nil {
		return unknownResult("the chart repository index %v", err), nil
	}
	secured, err := chartRecord(entries, securedChartName, pins.securedVersion)
	if err != nil {
		return unknownResult("the chart repository index %v", err), nil
	}

	var details []driftDetail
	for _, chart := range []struct {
		name           string
		record         chartEntryRecord
		recordedSHA256 string
	}{
		{centralChartName, central, pins.centralSHA256},
		{securedChartName, secured, pins.securedSHA256},
	} {
		if chart.record.pinnedDigest != chart.recordedSHA256 {
			details = append(details, driftDetail{
				kind: driftSameTagDigest,
				text: fmt.Sprintf("the index's digest for %s %s is sha256:%s, not the recorded sha256:%s — the chart version was re-published",
					chart.name, chart.record.pinnedVersion, chart.record.pinnedDigest, chart.recordedSHA256),
			})
		}
		if newerRelease(chart.record.newestVersion, chart.record.pinnedVersionValue) {
			details = append(details, driftDetail{
				kind: driftNewerRelease,
				text: fmt.Sprintf("%s %s is the index's newest chart version; the pin is %s",
					chart.name, chart.record.newestVersionString, chart.record.pinnedVersion),
			})
		}
	}
	if central.pinnedAppVersion != secured.pinnedAppVersion {
		details = append(details, driftDetail{
			kind: driftVersionMismatch,
			text: fmt.Sprintf("the pinned charts sit on different appVersions: %s %s on %s, %s %s on %s — the pair is released together per StackRox version, so the pins must move together",
				centralChartName, central.pinnedVersion, central.pinnedAppVersion,
				securedChartName, secured.pinnedVersion, secured.pinnedAppVersion),
		})
	}
	// The newest-pair signal is its own fact only when at least one
	// chart's newest entry is not its pinned entry; otherwise the
	// pinned-pair detail above already reports the same two entries.
	bothNewestArePinned := central.newestVersionString == central.pinnedVersion &&
		secured.newestVersionString == secured.pinnedVersion
	if !bothNewestArePinned && central.newestAppVersion != secured.newestAppVersion {
		details = append(details, driftDetail{
			kind: driftVersionMismatch,
			text: fmt.Sprintf("the index's newest entries sit on different appVersions: %s %s on %s, %s %s on %s — a bump of both charts to their newest must pick one appVersion",
				centralChartName, central.newestVersionString, central.newestAppVersion,
				securedChartName, secured.newestVersionString, secured.newestAppVersion),
		})
	}

	if len(details) == 0 {
		return result{
			state: stateCurrent,
			reason: fmt.Sprintf("both pinned chart digests match the index's records; each chart's pinned version is the index's newest (%s %s, %s %s); the pinned pair and the index's newest pair sit on appVersion %s",
				centralChartName, central.pinnedVersion, securedChartName, secured.pinnedVersion, central.pinnedAppVersion),
		}, nil
	}
	return result{state: stateDrifted, details: details}, nil
}

type chartEntryRecord struct {
	pinnedVersion       string
	pinnedVersionValue  [3]int
	pinnedDigest        string
	pinnedAppVersion    string
	newestVersionString string
	newestVersion       [3]int
	newestAppVersion    string
}

// Every entry must carry a string version, the pinned version must
// appear exactly once, and non-plain-X.Y.Z entries are skipped for the
// newest determination (the pinned entry itself is always a candidate,
// so a found pinned entry yields a newest). The pinned entry must
// carry its digest (bare or sha256:-prefixed) and its appVersion, and
// the newest entry its appVersion: a signal that cannot be read is not
// checked — an entry never mixes a classification with an unchecked
// signal. Every refusal is a fixed reason; no index bytes are echoed.
func chartRecord(entries *yaml.Node, chartName, pinnedVersion string) (chartEntryRecord, error) {
	list := mappingValue(entries, chartName)
	if list == nil || list.Kind != yaml.SequenceNode {
		return chartEntryRecord{}, fmt.Errorf("carries no entry list for the %s chart — not the Helm index shape the checker reads", chartName)
	}
	pinnedValue, _ := parseReleaseVersion(pinnedVersion)
	record := chartEntryRecord{
		pinnedVersion:      pinnedVersion,
		pinnedVersionValue: pinnedValue,
	}
	pinnedSeen, newestSeen := 0, false
	var newestEntry *yaml.Node
	for _, entry := range list.Content {
		if entry.Kind != yaml.MappingNode {
			return chartEntryRecord{}, fmt.Errorf("carries a non-mapping entry in the %s chart's list — not the Helm index shape the checker reads", chartName)
		}
		versionNode := mappingValue(entry, "version")
		if versionNode == nil || versionNode.Kind != yaml.ScalarNode || versionNode.Tag != "!!str" {
			return chartEntryRecord{}, fmt.Errorf("carries an entry without a string version in the %s chart's list — the newest-version determination reads every entry's version", chartName)
		}
		version := versionNode.Value
		if version == pinnedVersion {
			pinnedSeen++
			if pinnedSeen > 1 {
				return chartEntryRecord{}, fmt.Errorf("carries %d entries for %s %s — the index's own record is ambiguous", pinnedSeen, chartName, pinnedVersion)
			}
			digestNode := mappingValue(entry, "digest")
			if digestNode == nil || digestNode.Kind != yaml.ScalarNode {
				return chartEntryRecord{}, fmt.Errorf("carries no digest for %s %s — the same-version digest comparison cannot run", chartName, pinnedVersion)
			}
			digest, ok := chartDigest(digestNode.Value)
			if !ok {
				return chartEntryRecord{}, fmt.Errorf("carries a digest for %s %s that is not a full sha256 — the same-version digest comparison cannot run", chartName, pinnedVersion)
			}
			record.pinnedDigest = digest
			appVersion, ok := entryAppVersion(entry)
			if !ok {
				return chartEntryRecord{}, fmt.Errorf("carries no appVersion for %s %s — the appVersion pair signal cannot run", chartName, pinnedVersion)
			}
			record.pinnedAppVersion = appVersion
		}
		if value, ok := parseReleaseVersion(version); ok {
			if !newestSeen || newerRelease(value, record.newestVersion) {
				record.newestVersion, record.newestVersionString, newestSeen = value, version, true
				newestEntry = entry
			}
		}
	}
	if pinnedSeen == 0 {
		return chartEntryRecord{}, fmt.Errorf("carries no entry for %s %s — the same-version digest comparison cannot run (the repository may have dropped the version)", chartName, pinnedVersion)
	}
	// The pinned entry's own version is a plain X.Y.Z candidate, so
	// newestEntry cannot be nil here.
	newestAppVersion, ok := entryAppVersion(newestEntry)
	if !ok {
		return chartEntryRecord{}, fmt.Errorf("carries no appVersion for %s %s (the newest version) — the appVersion pair signal cannot run", chartName, record.newestVersionString)
	}
	record.newestAppVersion = newestAppVersion
	return record, nil
}

func entryAppVersion(entry *yaml.Node) (string, bool) {
	node := mappingValue(entry, "appVersion")
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag != "!!str" || node.Value == "" {
		return "", false
	}
	return node.Value, true
}

// The index digest field and the recorded pins carry the same sha256,
// with or without the sha256: prefix.
func chartDigest(value string) (string, bool) {
	hex, prefixed := strings.CutPrefix(value, "sha256:")
	if !prefixed {
		hex = value
	}
	if !digestHex.MatchString(hex) {
		return "", false
	}
	return hex, true
}

// Enforces the reviewed destination: an https URL on
// charts.stackrox.io carrying no userinfo, path, query, or fragment.
// A repository constant naming anything else is a broken pin the
// caller fails the run on before any request exists to issue.
func chartsIndexURL(repository string) (string, error) {
	u, err := url.Parse(repository)
	if err != nil || u.Scheme != "https" || u.Host != chartsIndexHost || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("the pinned chart repository %q is not an https URL on %s with no path, query, or fragment: the charts-index source consults that host only, and a repository on another host is a source-policy change, not a bump", repository, chartsIndexHost)
	}
	return "https://" + chartsIndexHost + "/" + chartIndexFile, nil
}

// Reads one index under the documented bounds. Exactly one non-null
// YAML document is accepted; every parse failure is a fixed reason —
// never the parser's own diagnostic, which quotes upstream bytes.
func parseBoundedChartIndex(doc []byte) (*yaml.Node, error) {
	if len(doc) > maxChartIndexBytes {
		return nil, fmt.Errorf("is %d bytes, past the %d-byte bound", len(doc), maxChartIndexBytes)
	}
	dec := yaml.NewDecoder(bytes.NewReader(doc))
	var first yaml.Node
	if err := dec.Decode(&first); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("is empty")
		}
		return nil, errors.New("does not parse as YAML")
	}
	for {
		var extra yaml.Node
		err := dec.Decode(&extra)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errors.New("does not parse as YAML")
		}
		if !isNullChartDocument(&extra) {
			return nil, errors.New("carries more than one YAML document")
		}
	}
	if first.Kind != yaml.DocumentNode || len(first.Content) != 1 {
		return nil, errors.New("carries no YAML document")
	}
	root := first.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("is not a YAML mapping — not the Helm index shape the checker reads")
	}
	nodes := 0
	if err := boundChartIndexTree(root, 1, &nodes); err != nil {
		return nil, err
	}
	return root, nil
}

// A single null node: the shape a trailing bare separator produces.
func isNullChartDocument(n *yaml.Node) bool {
	return n.Kind == yaml.DocumentNode && len(n.Content) == 1 &&
		n.Content[0].Kind == yaml.ScalarNode && n.Content[0].Tag == "!!null"
}

// Refuses every shape whose reading would not be bounded work: deep
// nesting, wide mappings, oversized trees, anchor aliases (which
// decode by expansion), non-scalar keys, duplicate keys. The walk
// recurses at most maxChartIndexDepth levels — it refuses deeper
// before descending — so its own recursion is bounded too. Every
// refusal is a fixed reason; no document bytes are echoed.
func boundChartIndexTree(n *yaml.Node, depth int, nodes *int) error {
	*nodes++
	if *nodes > maxChartIndexNodes {
		return fmt.Errorf("carries more than %d parsed nodes", maxChartIndexNodes)
	}
	if depth > maxChartIndexDepth {
		return fmt.Errorf("nests deeper than %d levels", maxChartIndexDepth)
	}
	switch n.Kind {
	case yaml.AliasNode:
		return fmt.Errorf("carries an anchor alias at line %d; aliases decode by expansion and this reader does not expand them", n.Line)
	case yaml.MappingNode:
		if len(n.Content)/2 > maxChartIndexKeys {
			return fmt.Errorf("carries a mapping with more than %d keys at line %d", maxChartIndexKeys, n.Line)
		}
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode {
				return fmt.Errorf("carries a non-scalar mapping key at line %d", key.Line)
			}
			if seen[key.Value] {
				return fmt.Errorf("carries a duplicate mapping key at line %d", key.Line)
			}
			seen[key.Value] = true
		}
	}
	for _, child := range n.Content {
		if err := boundChartIndexTree(child, depth+1, nodes); err != nil {
			return err
		}
	}
	return nil
}

func mappingValue(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Kind == yaml.ScalarNode && n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}
