package cli

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/guzalv/kind-ocp/internal/version"
)

// The version command prints exactly one line — name, version,
// GOOS/GOARCH — and resolves nothing: an ambient KIND_OCP_CONFIG that
// would break every other command must leave it alone, since the
// release smokes run it on machines and in containers that hold no
// kind-ocp configuration at all.
func TestVersionCommand(t *testing.T) {
	t.Setenv("KIND_OCP_CONFIG", "/nonexistent/ambient-config.yaml")

	stamp := "v0.0.0-version-test"
	orig := version.Version
	version.Version = stamp
	t.Cleanup(func() { version.Version = orig })

	var out, errOut bytes.Buffer
	root := newRootCmd(nil)
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil {
		t.Fatalf("version failed: %v", err)
	}
	want := "kind-ocp " + stamp + " " + runtime.GOOS + "/" + runtime.GOARCH + "\n"
	if out.String() != want {
		t.Errorf("stdout = %q, want %q", out.String(), want)
	}
	if errOut.String() != "" {
		t.Errorf("stderr = %q, want it empty", errOut.String())
	}
}
