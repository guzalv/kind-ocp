package main

import (
	"strings"
	"testing"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/kindocp"
)

func TestResolveConfigUsesKindOCPDefaults(t *testing.T) {
	cfg, err := resolveConfig(new(string), new(string), new(int))
	if err != nil {
		t.Fatalf("resolveConfig with no flags = %v", err)
	}
	if cfg.Prefix != config.DefaultPrefix || cfg.Count != config.DefaultCount || cfg.Profile != config.DefaultProfile {
		t.Errorf("defaults = %q/%d/%q, want kind-ocp's own", cfg.Prefix, cfg.Count, cfg.Profile)
	}
	if cfg.KindNodeImage != config.DefaultKindNodeImage {
		t.Error("the example does not run on the pinned node image")
	}
	if cfg.StateRoot == "" {
		t.Error("the state root did not resolve")
	}
}

func TestResolveConfigAppliesOverrides(t *testing.T) {
	prefix, stateRoot, count := "strimzi-demo", "/tmp/example-state", intPtr(3)
	cfg, err := resolveConfig(&prefix, &stateRoot, count)
	if err != nil {
		t.Fatalf("resolveConfig = %v", err)
	}
	if cfg.Prefix != "strimzi-demo" || cfg.Count != 3 || cfg.StateRoot != "/tmp/example-state" {
		t.Errorf("overrides not applied: %q/%d/%q", cfg.Prefix, cfg.Count, cfg.StateRoot)
	}
}

func intPtr(i int) *int { return &i }

// TestRequireEveryClusterRefusesASingleCluster pins the topology
// floor: the example replicates across clusters, so a prefix with one
// cluster cannot carry it, while two or more pass.
func TestRequireEveryClusterRefusesASingleCluster(t *testing.T) {
	for _, tc := range []struct {
		count int
		want  string
	}{
		{count: 1, want: "at least 2"},
		{count: 0, want: "at least 2"},
		{count: 2, want: ""},
		{count: 5, want: ""},
	} {
		err := requireEveryCluster(&config.Config{Count: tc.count})
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("count %d: unexpected refusal: %v", tc.count, err)
		case tc.want != "" && err == nil:
			t.Errorf("count %d: expected a refusal naming %q", tc.count, tc.want)
		case tc.want != "" && !strings.Contains(err.Error(), tc.want):
			t.Errorf("count %d: refusal %q does not name %q", tc.count, err, tc.want)
		}
	}
}

// TestDeleteCommandQuotesForCopyPaste pins the cleanup line: the
// prefix and state root are shell-quoted, and the empty --config pins
// the command against an ambient KIND_OCP_CONFIG.
func TestDeleteCommandQuotesForCopyPaste(t *testing.T) {
	cfg := &config.Config{Prefix: "pre fix", StateRoot: "/tmp/state root"}
	command := deleteCommand(cfg)
	if !strings.Contains(command, "--config ''") {
		t.Errorf("the cleanup command does not pin --config against an ambient config: %s", command)
	}
	if !strings.Contains(command, "'pre fix'") || !strings.Contains(command, "'/tmp/state root'") {
		t.Errorf("the cleanup command does not quote its arguments: %s", command)
	}
}

func TestJoinNamesListsEveryCluster(t *testing.T) {
	records := []kindocp.Record{{Name: "a-1"}, {Name: "a-2"}, {Name: "a-3"}}
	if got := joinNames(records); got != "a-1 a-2 a-3" {
		t.Errorf("joinNames = %q, want the cluster names space-joined", got)
	}
}
