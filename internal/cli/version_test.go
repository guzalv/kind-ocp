package cli

import (
	"testing"

	"github.com/stackrox/kind-ocp/internal/version"
)

// TestVersionCommand pins the contract: one line, exit 0, and no
// configuration, state, or Docker touch — a broken config that every
// state-touching command must refuse does not fail it.
func TestVersionCommand(t *testing.T) {
	t.Run("prints the build's version and succeeds", func(t *testing.T) {
		prov := &cliFakeProvisioner{clusters: map[string]bool{}}
		out, errOut, err := runCommand(t, prov, "version")
		if err != nil {
			t.Fatalf("version failed: %v", err)
		}
		if want := version.Version() + "\n"; out != want {
			t.Errorf("stdout = %q, want %q", out, want)
		}
		if errOut != "" {
			t.Errorf("stderr = %q, want nothing", errOut)
		}
	})

	t.Run("rejects arguments", func(t *testing.T) {
		prov := &cliFakeProvisioner{clusters: map[string]bool{}}
		if _, _, err := runCommand(t, prov, "version", "extra"); err == nil {
			t.Error("version extra succeeded; want an argument refusal")
		}
	})

	t.Run("reads no configuration", func(t *testing.T) {
		prov := &cliFakeProvisioner{clusters: map[string]bool{}}
		if _, _, err := runCommandEnv(t, prov,
			map[string]string{"KIND_OCP_CONFIG": "/nonexistent/kind-ocp.toml"},
			"version"); err != nil {
			t.Fatalf("version with an unreadable KIND_OCP_CONFIG failed: %v", err)
		}
	})
}
